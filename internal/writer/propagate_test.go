package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

type stackServer struct {
	t         *testing.T
	dir, host string
	parent    v3.Pull
	child     atomic.Pointer[v3.Pull]
	answer    v3.Review
	scope     v3.Import
	denied    atomic.Int32
	checks    [3]atomic.Int32
}

func stackServerFixture(t *testing.T, dir, host string, parent, child v3.Pull, base string) *stackServer {
	t.Helper()
	g := &stackServer{t: t, dir: dir, host: host, parent: parent}
	g.child.Store(&child)
	g.scope = v3.Import{SHA256: strings.Repeat("7", 64), Repos: []string{"o/r"}, Primary: "audit", FenceID: "pilot", WriterHost: host,
		Policy: v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]"}},
			Rules: []v3.Rule{{ID: "base", Scope: v3.Scope{Repo: "o/r"}, Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}}}}}}
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	old := parent
	old.Head = base
	var history bytes.Buffer
	appendEvent := func(e v3.Event) {
		t.Helper()
		e.Version, e.At = v3.JournalVersion, at
		if err := json.NewEncoder(&history).Encode(e); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}
	appendEvent(v3.Event{Import: &g.scope})
	appendEvent(v3.Event{Pull: &old, Snapshot: true, Reviews: []v3.Review{{Request: v3.Request{Target: old.Target, Reviewer: "audit"},
		Observed: at, Result: "findings", Findings: []v3.Finding{{ID: "note", Title: "fix", Head: base}}}}})
	appendEvent(v3.Event{Work: &v3.WorkEvent{Target: old.Target, Host: host, Action: "claim", Runner: "t3"}})
	work := func(w v3.WorkEvent) {
		w.Target, w.Host, w.Receipt = old.Target, host, 3
		appendEvent(v3.Event{Work: &w})
	}
	work(v3.WorkEvent{Action: "start", ProjectID: "project"})
	work(v3.WorkEvent{Action: "bind", ThreadID: "thread"})
	work(v3.WorkEvent{Action: "finished", Commit: parent.Head})
	work(v3.WorkEvent{Action: "begin_publish", Commit: parent.Head})
	g.answer = v3.Review{Request: v3.Request{Target: parent.Target, Reviewer: "audit"}, Result: "clean", Observed: at}
	appendEvent(v3.Event{Pull: &parent, Snapshot: true, Reviews: []v3.Review{g.answer}})
	work(v3.WorkEvent{Action: "ack", Reason: "confirmed"})
	appendEvent(v3.Event{Pull: &child, Snapshot: true})
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), history.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *stackServer) start(enabled bool) (*control, func()) {
	t := g.t
	return startWith(t, g.dir, func(c *control) {
		var err error
		c.intake, err = intake.New(intake.Config{Repos: g.scope.Repos, WebhookPerHour: 360000}, func(context.Context, []string, func(string, int)) error { return nil },
			func(ctx context.Context, repo string, pr int) error {
				p := *g.child.Load()
				var reviews []v3.Review
				if pr == g.parent.PR {
					p = g.parent
					reviews = []v3.Review{g.answer}
				}
				err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
					e, changed := s.Observation(p, reviews)
					if !changed {
						return e, errUnchanged
					}
					return e, nil
				})
				if errors.Is(err, errUnchanged) {
					return nil
				}
				return err
			})
		if err != nil {
			t.Fatal(err)
		}
		c.active = &authority{scope: &g.scope, check: func(_ context.Context, target v3.Target, writing bool) error {
			if writing {
				g.checks[target.PR].Add(1)
			}
			if int32(target.PR) == g.denied.Load() {
				return errors.New("ownership changed")
			}
			return nil
		}}
		if c.configurePropagation("o/r") == nil {
			t.Fatal("permitted a repository without a fixer")
		}
		if enabled {
			c.fixHosts = map[string]string{"o/r": g.host}
			if err := c.configurePropagation("o/r"); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func testStackPair() (v3.Pull, v3.Pull) {
	p := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: strings.Repeat("c", 40)}, ManagedHead: true, HeadRepo: "o/r",
		Stack: "8", StackBase: "main", DefaultBranch: "main", BaseBranch: "main", BaseHead: strings.Repeat("a", 40), Branch: "parent", Merge: "ready"}
	child := p
	child.PR, child.Head, child.Branch, child.BaseBranch, child.BaseHead = 2, strings.Repeat("d", 40), "child", p.Branch, p.Head
	child.Behind, child.Merge = true, "fix"
	return p, child
}

func TestStackOperation(t *testing.T) {
	dir := t.TempDir()
	parent, child := testStackPair()
	g := stackServerFixture(t, dir, "host", parent, child, strings.Repeat("b", 40))
	ctx := t.Context()
	_, stop := g.start(true)
	cli(t, dir, "refresh", "o/r", "1")
	cli(t, dir, "refresh", "o/r", "2")
	var preview stackView
	if err := json.Unmarshal([]byte(cli(t, dir, "propagate", "o/r", "2")), &preview); err != nil || !preview.Enabled || preview.Plan == nil {
		t.Fatal("preview", preview, err)
	}
	grant := v3.StackGrant{StackPlan: *preview.Plan, Commit: strings.Repeat("e", 40), Validator: strings.Repeat("f", 64)}
	raw, _ := json.Marshal(v3.Event{Propagation: &v3.Propagation{StackGrant: grant}})
	if err := run(ctx, []string{"--dir", dir, "event", string(raw)}, nil, io.Discard); err == nil {
		t.Fatal("raw event granted publication")
	}
	send := stackRequest{Repo: "o/r", PR: 2, Publish: &grant}
	for _, pr := range []int32{1, 2} {
		g.denied.Store(pr)
		if _, err := send.call(ctx, dir); err == nil {
			t.Fatal("ignored changed ownership", pr)
		}
	}
	g.denied.Store(0)
	v, err := send.call(ctx, dir)
	if err != nil || v.Receipt == 0 || v.Digest != grant.Digest() || g.checks[1].Load() < 2 || g.checks[2].Load() < 2 {
		t.Fatal("grant", v, err)
	}
	if _, err := send.call(ctx, dir); err == nil {
		t.Fatal("granted the same send twice")
	}
	confirm := stackRequest{Repo: "o/r", PR: 2, Confirm: v.Digest}
	if _, err := confirm.call(ctx, dir); err == nil {
		t.Fatal("accepted an unverified push")
	}
	if err := run(ctx, []string{"--dir", dir, "propagate", "o/r", "2", "--dispose", v.Digest, "--reason", "too soon"}, nil, io.Discard); err == nil {
		t.Fatal("disposed an active grant")
	}
	stop()
	child.Head, child.Behind, child.Merge = grant.Commit, false, "wait"
	g.child.Store(&child)
	_, stop = g.start(false)
	defer stop()
	if _, err := send.call(ctx, dir); err == nil {
		t.Fatal("sent while disabled")
	}
	var result stackView
	if err := json.Unmarshal([]byte(cli(t, dir, "propagate", "o/r", "2", "--confirm", v.Digest)), &result); err != nil || result.Receipt != v.Receipt || !result.Released {
		t.Fatal("confirmation", result, err)
	}
	for _, args := range [][]string{{}, {"--confirm", v.Digest}} {
		var saved stackView
		out := cli(t, dir, append([]string{"propagate", "o/r", "2"}, args...)...)
		if json.Unmarshal([]byte(out), &saved) != nil || saved.Outcome != "confirmed" || saved.Digest != v.Digest || saved.Receipt != v.Receipt {
			t.Fatal("lost confirmation receipt", out)
		}
		if len(args) == 0 && (saved.Plan != nil || !strings.Contains(saved.PlanError, "behind")) {
			t.Fatal("missing reason for current plan ineligibility", out)
		}
	}
}
