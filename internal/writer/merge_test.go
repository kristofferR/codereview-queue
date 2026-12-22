//go:build linux || darwin

package writer

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

const mergeCommit = "9999999999999999999999999999999999999999"

// mergeWriter stands in for GitHub. Nothing here can reach a real one.
type mergeWriter struct {
	pilotGateway
	ops    []gh.MergeOperation
	reply  error  // what the merge request returns
	result string // where the accepted merge stands
	forgot bool   // GitHub no longer knows the request
	checks int
	revoke int // the ownership check that fails
	pull   v3.Pull
	found  []v3.Review
}

func (g *mergeWriter) CheckMergeGateway(context.Context) error { return nil }

func (g *mergeWriter) MergeOnce(_ context.Context, op gh.MergeOperation) (gh.MergeReceipt, error) {
	g.ops = append(g.ops, op)
	return gh.MergeReceipt{Request: "630b9d5e-3f2a-4f7e"}, g.reply
}

func (g *mergeWriter) ReadAsyncMerge(_ context.Context, _ string, _ int, request string) (out gh.AsyncMerge, err error) {
	if request != "630b9d5e-3f2a-4f7e" {
		return out, errors.New("unexpected merge request")
	}
	if g.forgot {
		return out, gh.ErrNotFound
	}
	if out.Status = g.result; g.result == "merged" {
		out.Details.SHA = mergeCommit
	}
	return out, nil
}

// open starts a writer on dir with a pull request that finished an hour ago.
func (g *mergeWriter) open(t *testing.T, dir, method string) *control {
	t.Helper()
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	policy := v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]"}},
		Rules: []v3.Rule{{ID: "base", Scope: v3.Scope{Repo: "o/r"}, Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}}}}}
	start := time.Now().UTC().Add(-time.Hour)
	fresh := false
	store.Read(func(s *v3.State) { fresh = s.Seq == 0 })
	if fresh {
		g.pull = v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: reportHead}, Branch: "feature", ManagedHead: true, HeadRepo: "o/r",
			BaseHead: strings.Repeat("a", 40), BaseBranch: "main", DefaultBranch: "main", Merge: "ready"}
		g.found = []v3.Review{{Request: v3.Request{Target: g.pull.Target, Reviewer: "audit"}, Result: "clean", Observed: start}}
		for _, e := range []v3.Event{{At: start, Policy: &policy}, {At: start, Repo: &v3.RepoSettings{Repo: "o/r", Merge: method}},
			{At: start, Pull: &g.pull, Snapshot: true, Reviews: g.found}} {
			if err := store.Apply(e); err != nil {
				t.Fatal(err)
			}
		}
	}
	c := newControl(store)
	c.active = &authority{scope: &v3.Import{Repos: []string{"o/r"}}, client: g, check: func(context.Context, v3.Target, bool) error {
		if g.checks++; g.checks == g.revoke {
			return errors.New("ownership moved")
		}
		return nil
	}}
	c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}, WebhookPerHour: 360000},
		func(context.Context, []string, func(string, int)) error { return nil },
		func(context.Context, string, int) error {
			err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
				e, changed := s.Observation(g.pull, g.found)
				if !changed {
					return v3.Event{}, errUnchanged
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
	go c.intake.Run(t.Context())
	return c
}

func (c *control) pass(t *testing.T) *v3.MergeRecord {
	t.Helper()
	clear(c.mergeNext) // no need to wait between passes
	c.mergeReady(t.Context())
	var m *v3.MergeRecord
	c.store.Read(func(s *v3.State) { m = s.LastMerge("o/r#1") })
	return m
}

func TestFinishedPullRequestMergesOnce(t *testing.T) {
	g := &mergeWriter{result: "pending"}
	c := g.open(t, filepath.Join(t.TempDir(), "writer"), "squash")
	if d, err := c.current("o/r", 1); err != nil || d.Action != "done" || d.AutoMerge != "squash on the next pass" {
		t.Fatalf("before the merge: %+v, %v", d, err)
	}
	want := gh.MergeOperation{Repo: "o/r", PR: 1, Head: reportHead, Base: "main", Method: "squash"}
	for _, step := range []struct{ result, status string }{{"pending", v3.MergeAccepted}, {"pending", v3.MergeAccepted}, {"merged", v3.MergeMerged}, {"merged", v3.MergeMerged}} {
		g.result = step.result
		if m := c.pass(t); m == nil || m.Status != step.status || len(g.ops) != 1 || g.ops[0] != want {
			t.Fatalf("after %q: %+v, sent %+v", step.result, m, g.ops)
		}
		if d, err := c.current("o/r", 1); err != nil || d.Action != "wait" {
			t.Fatalf("a merging pull request says %s: %v", d.Action, err)
		}
	}
	if m := c.pass(t); m.Commit != mergeCommit {
		t.Fatalf("lost the merge commit: %+v", m)
	}
}

func TestMergeStaysOffAndStopsOnLateChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		method string
		revoke int
		change func(*mergeWriter)
		status string
	}{
		"not opted in":     {},
		"ownership moved":  {method: "squash", revoke: 2, status: v3.MergeBlocked},
		"found on recheck": {method: "squash", change: func(g *mergeWriter) { g.pull.Merge, g.pull.Reason = "wait", "CI restarted" }},
		"pushed":           {method: "squash", change: func(g *mergeWriter) { g.pull.Head, g.found = strings.Repeat("b", 40), nil }},
	} {
		t.Run(name, func(t *testing.T) {
			g := &mergeWriter{revoke: tc.revoke}
			c := g.open(t, filepath.Join(t.TempDir(), "writer"), tc.method)
			if tc.change != nil {
				tc.change(g)
			}
			m := c.pass(t)
			if len(g.ops) != 0 || (m == nil) != (tc.status == "") || m != nil && (m.Status != tc.status || m.RetryAt.IsZero()) {
				t.Fatalf("sent %+v, recorded %+v", g.ops, m)
			}
		})
	}
}

// Nothing but the pull request itself settles a merge whose answer was lost.
func TestLostMergeReplyIsReadNeverResent(t *testing.T) {
	for name, tc := range map[string]struct {
		pull   func(*v3.Pull)
		status string
	}{
		"merged":              {func(p *v3.Pull) { p.Closed, p.Merged = true, true }, v3.MergeMerged},
		"merged after a push": {func(p *v3.Pull) { p.Closed, p.Merged, p.Head = true, true, strings.Repeat("b", 40) }, v3.MergeBlocked},
		"closed":              {func(p *v3.Pull) { p.Closed = true }, v3.MergeBlocked},
		"still open":          {func(*v3.Pull) {}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := &mergeWriter{reply: gh.ErrMergeUnconfirmed}
			dir := filepath.Join(t.TempDir(), "writer")
			c := g.open(t, dir, "squash")
			if m := c.pass(t); m == nil || m.Status != "" || len(g.ops) != 1 {
				t.Fatalf("expected the reservation to stay open: %+v", m)
			}
			c.store.Close()
			if tc.pull(&g.pull); g.pull.Head != reportHead {
				g.found = nil
			}
			c = g.open(t, dir, "")
			if err := c.intake.Refresh(t.Context(), "o/r", 1); err != nil {
				t.Fatal(err)
			}
			if m := c.pass(t); m.Status != tc.status || len(g.ops) != 1 {
				t.Fatalf("settled as %+v after %d requests", m, len(g.ops))
			}
		})
	}
}

// GitHub is done with a request once it fails or is forgotten. A merge queue
// may still merge the commit, so only the pull request settles that.
func TestAcceptedMergeWithoutAMergeResult(t *testing.T) {
	for result, want := range map[string]string{"failed": v3.MergeBlocked, "": v3.MergeBlocked, "enqueued": v3.MergeAccepted} {
		g := new(mergeWriter)
		c := g.open(t, filepath.Join(t.TempDir(), "writer"), "squash")
		c.pass(t)
		g.result, g.forgot = result, result == ""
		if m := c.pass(t); m.Status != want || len(g.ops) != 1 {
			t.Fatalf("%q settled as %+v after %d requests", result, m, len(g.ops))
		}
		if result != "enqueued" {
			continue
		}
		g.pull.Closed, g.pull.Merged = true, true
		if err := c.intake.Refresh(t.Context(), "o/r", 1); err != nil {
			t.Fatal(err)
		}
		if m := c.pass(t); m.Status != v3.MergeMerged {
			t.Fatalf("a queued merge settled as %+v", m)
		}
	}
}
