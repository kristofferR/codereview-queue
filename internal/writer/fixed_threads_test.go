//go:build linux || darwin

package writer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

// fixedThread is GitHub with one review thread, which an unattended fix was
// pushed for. Its reviewer has looked at that fix and is content.
type fixedThread struct {
	mergeWriter
	c        *control
	receipt  uint64
	said     []map[string]any
	resolved string // who did
	did      []string
	stop     string // the process stops right after GitHub did this
	hide     bool   // GitHub does not show the last comment yet
	read     func() // happens before the thread is read, once
	after    func() // happens between the line and the resolving
	gone     bool
	refuse   error // instead of resolving it
	cancel   func()
}

func said(login, kind, body string) map[string]any {
	return map[string]any{"author": map[string]string{"login": login, "__typename": kind}, "viewerDidAuthor": login == "alex",
		"body": body, "url": "u", "replyTo": map[string]string{"id": "root"}}
}

func (g *fixedThread) GraphQL(ctx context.Context, q string, vars map[string]any, out any) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	do := func(what, answer string) error {
		g.did = append(g.did, what)
		if g.stop != "" && strings.HasPrefix(what, g.stop) {
			g.stop = ""
			g.cancel()
			return gh.ErrUnconfirmed
		}
		return json.Unmarshal([]byte(answer), out)
	}
	switch {
	case strings.Contains(q, "addPullRequestReviewThreadReply"):
		body := vars["body"].(string)
		g.said = append(g.said, said("alex", "User", body))
		if g.after != nil {
			g.after()
		}
		return do("reply "+body, `{"addPullRequestReviewThreadReply":{"comment":{"url":"u"}}}`)
	case strings.Contains(q, "resolveReviewThread") && g.refuse != nil:
		return g.refuse
	case strings.Contains(q, "resolveReviewThread"):
		g.resolved = "alex"
		return do("resolve", `{"resolveReviewThread":{"thread":{"id":"T1","isResolved":true}}}`)
	case strings.Contains(q, "... on PullRequestReviewThread") && vars["id"] == "T0":
		return errors.New("GitHub cannot read this one")
	case strings.Contains(q, "... on PullRequestReviewThread"):
		if g.read != nil {
			g.read()
			g.read = nil
		}
		if g.gone {
			return json.Unmarshal([]byte(`{"node":null}`), out)
		}
		shown := g.said
		if g.hide && len(shown) > 1 {
			shown = shown[:len(shown)-1]
		}
		data, err := json.Marshal(map[string]any{"viewer": map[string]string{"login": "alex"}, "node": map[string]any{"isResolved": g.resolved != "",
			"repository":  map[string]any{"nameWithOwner": "o/r", "viewerCanAdminister": true},
			"pullRequest": map[string]any{"number": 1, "headRefOid": g.pull.Head}, "comments": map[string]any{"totalCount": len(shown), "nodes": shown}}})
		return errors.Join(err, json.Unmarshal(data, out))
	}
	return g.mergeWriter.GraphQL(ctx, q, vars, out)
}

// sameGitHub is what another process sees, which knows nothing of earlier replies.
type sameGitHub struct{ *fixedThread }

func newFixedThread(t *testing.T, more ...v3.Finding) (*fixedThread, string) {
	t.Helper()
	g := &fixedThread{said: []map[string]any{said("audit", "Bot", "The pool leaks")}}
	dir := filepath.Join(t.TempDir(), "writer")
	g.restart(t, dir)
	do := func(e v3.Event) {
		t.Helper()
		if err := g.c.store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	window := v3.Duration(3 * time.Hour)
	do(v3.Event{RuleEdit: &v3.RuleEdit{ID: "time", Set: &v3.Rule{ID: "time", Deadline: &window}}})
	do(v3.Event{Repo: &v3.RepoRecord{Repo: "o/r", Options: v3.Options{Autofix: new(true), Merge: new("squash")}}})
	leak := v3.Finding{ID: "thread:T1", Title: "The pool leaks", Path: "net/pool.go", Line: 40}
	g.pull.Checks = []v3.Check{{Name: "test", State: "pass"}}
	g.pull.Threads = map[string]bool{leak.ID: false}
	for _, f := range more {
		g.pull.Threads[f.ID] = false
	}
	see := func(old bool, result string, found ...v3.Finding) {
		t.Helper()
		request := v3.Request{Target: g.pull.Target, Reviewer: "audit"}
		g.found = nil
		if old {
			for _, f := range append([]v3.Finding{leak}, more...) {
				f.Title = "Earlier head · " + f.Title
				g.found = append(g.found, v3.Review{Request: request, Unbound: true, Result: "findings", Observed: time.Now().UTC().Add(-time.Minute), Findings: []v3.Finding{f}})
			}
		}
		if result != "" {
			g.found = append(g.found, v3.Review{Request: request, Result: result, Observed: time.Now().UTC(), Findings: found})
		}
		g.look(t)
	}
	see(false, "findings", append([]v3.Finding{leak}, more...)...)
	clean, old, commit := false, g.pull.Target, strings.Repeat("f", 40)
	for _, e := range []v3.WorkEvent{{Action: "claim", Runner: "codex"}, {Action: "start"}, {Action: "bind"}, {Action: "finished", Commit: commit, Dirty: &clean}, {Action: "begin_publish", Commit: commit}, {Action: "ack"}} {
		if e.Action == "ack" {
			g.pull.Head = commit
			see(true, "")
		}
		e.Target, e.Host, e.Receipt = old, "studio", g.receipt
		do(v3.Event{Work: &e})
		g.c.store.Read(func(s *v3.State) { g.receipt = s.Jobs["o/r#1"].Work.Receipt })
	}
	see(true, "clean")
	log, err := autofix.OpenLog(dir, g.receipt)
	if err != nil {
		t.Fatal(err)
	}
	log.Close()
	return g, dir
}

func (g *fixedThread) restart(t *testing.T, dir string) {
	t.Helper()
	if g.c != nil {
		g.c.store.Close()
	}
	g.c = g.mergeWriter.open(t, dir, "")
	g.c.active.client, g.c.dir = &sameGitHub{g}, dir
}

func (g *fixedThread) look(t *testing.T) {
	t.Helper()
	if err := g.c.intake.Refresh(t.Context(), "o/r", 1); err != nil {
		t.Fatal(err)
	}
}

func (g *fixedThread) resolve(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g.cancel = cancel
	clear(g.c.fixedNext)
	for range 8 { // as often as what it records wakes the sender
		before := len(g.did)
		if g.c.resolveFixed(ctx); len(g.did) > before+1 {
			t.Fatal("more than one write at a time", g.did)
		}
	}
}

func (g *fixedThread) action(t *testing.T) string {
	t.Helper()
	d, err := g.c.current("o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	return d.Action
}

// closed is the next read, where the thread is resolved.
func (g *fixedThread) closed(t *testing.T) {
	t.Helper()
	g.pull.Threads = map[string]bool{"thread:T1": true}
	g.found = g.found[len(g.found)-1:]
	g.look(t)
}

func (g *fixedThread) log(t *testing.T, dir string) string {
	t.Helper()
	text, err := os.ReadFile(autofix.LogPath(dir, g.receipt))
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// From the push of a fix to the merge, and nobody touched it. What crq stopped in
// the middle of is finished later, and nothing is written twice.
func TestTheThreadOfAFixIsResolvedOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		stop      string
		hide      bool // the line after the restart
		readFirst bool // the pull request is read before the thread
	}{
		"in one go":                    {},
		"stopped after the line":       {stop: "reply"},
		"the line is not shown yet":    {stop: "reply", hide: true},
		"stopped after resolving":      {stop: "resolve"},
		"it was seen before the queue": {stop: "resolve", readFirst: true},
	} {
		t.Run(name, func(t *testing.T) {
			g, dir := newFixedThread(t)
			if got := g.action(t); got != "fix" {
				t.Fatal(got)
			}
			g.stop = tc.stop
			g.resolve(t)
			if g.hide = tc.hide; tc.stop != "" {
				g.restart(t, dir)
			}
			if tc.readFirst {
				g.closed(t)
			}
			g.resolve(t)
			g.resolve(t)
			if !slices.Equal(g.did, []string{"reply Fixed in fffffff.", "resolve"}) {
				t.Fatal(g.did)
			}
			g.closed(t)
			if got := g.action(t); got != "done" {
				t.Fatal(got)
			}
			g.c.pass(t)
			if len(g.ops) != 1 {
				t.Fatal("it did not merge", g.ops)
			}
			if text := g.log(t, dir); strings.Count(text, `Audit looked at it and does not report "The pool leaks" any more. Its thread is resolved.`) != 1 {
				t.Fatal(text)
			}
			var said []string
			g.c.store.Read(func(s *v3.State) {
				for _, a := range s.Activity() {
					if text, _ := a.Says(); a.Kind == "thread_resolved" {
						said = append(said, text)
					}
				}
			})
			if !slices.Equal(said, []string{"Resolved after its fix, Audit does not report it any more: The pool leaks"}) {
				t.Fatal(said)
			}
		})
	}
}

func TestAThreadThatIsNotForUs(t *testing.T) {
	other := "because somebody else wrote in it."
	for name, tc := range map[string]struct {
		setup func(g *fixedThread)
		did   int
		log   string
	}{
		"a person asked something":  {func(g *fixedThread) { g.said = append(g.said, said("sam", "User", "Is that so?")) }, 0, other},
		"the account's owner did":   {func(g *fixedThread) { g.said = append(g.said, said("alex", "User", "Fixed in part.")) }, 0, other},
		"they named another commit": {func(g *fixedThread) { g.said = append(g.said, said("alex", "User", "Fixed in 1234567.")) }, 0, other},
		"another bot did":           {func(g *fixedThread) { g.said = append(g.said, said("other", "Bot", "Me too")) }, 0, other},
		"a person began it":         {func(g *fixedThread) { g.said[0] = said("audit", "User", "The pool leaks") }, 0, "because its reviewer did not begin it."},
		"it is resolved":            {func(g *fixedThread) { g.resolved = "sam" }, 0, ""},
		"the branch moved":          {func(g *fixedThread) { g.read = func() { g.pull.Head = strings.Repeat("e", 40) } }, 0, ""},
		"they named our commit":     {func(g *fixedThread) { g.said = append(g.said, said("alex", "User", "Fixed in fffffff.")) }, 0, other},
		"the reviewer found it again": {func(g *fixedThread) {
			request := v3.Request{Target: g.pull.Target, Reviewer: "audit"}
			g.pull.Threads["thread:T2"] = false
			g.found = append(g.found, v3.Review{Request: request, Result: "findings", Observed: time.Now().UTC(), Findings: []v3.Finding{{ID: "thread:T2", Title: "Still", Path: "net/pool.go", Line: 44}}})
		}, 0, ""},
		"its reviewer wrote more":    {func(g *fixedThread) { g.said = append(g.said, said("audit", "Bot", "The timeout still leaks it.")) }, 0, "because its reviewer wrote more in it."},
		"its reviewer answered":      {func(g *fixedThread) { g.after = func() { g.said = append(g.said, said("audit", "Bot", "Not quite.")) } }, 1, "because its reviewer wrote more in it."},
		"it is gone":                 {func(g *fixedThread) { g.gone = true }, 0, "because it is gone."},
		"a person answered the line": {func(g *fixedThread) { g.after = func() { g.said = append(g.said, said("sam", "User", "No")) } }, 1, other},
		"the reviewer found something after it": {func(g *fixedThread) {
			g.after = func() {
				g.pull.Threads["thread:T2"] = false
				g.found = append(g.found, v3.Review{Request: v3.Request{Target: g.pull.Target, Reviewer: "audit"}, Result: "findings", Observed: time.Now().UTC(),
					Findings: []v3.Finding{{ID: "thread:T2", Title: "The caller leaks", Path: "net/dial.go", Line: 44}}})
			}
		}, 1, ""},
		"somebody pushed after it":  {func(g *fixedThread) { g.after = func() { g.pull.Head = strings.Repeat("e", 40) } }, 1, ""},
		"somebody else resolved it": {func(g *fixedThread) { g.after = func() { g.resolved = "sam" } }, 1, "Its thread is resolved."},
	} {
		t.Run(name, func(t *testing.T) {
			g, dir := newFixedThread(t)
			tc.setup(g)
			g.resolve(t)
			g.resolve(t)
			text := g.log(t, dir)
			if len(g.did) != tc.did || (tc.log == "") != (text == "") || tc.log != "" && strings.Count(text, tc.log) != 1 {
				t.Fatalf("%v, %s", g.did, text)
			}
		})
	}
	t.Run("GitHub refuses to resolve it", func(t *testing.T) {
		g, dir := newFixedThread(t)
		g.refuse = &gh.APIError{Status: 403}
		g.resolve(t)
		g.resolve(t) // not before a while has passed
		if len(g.did) != 1 || g.resolved != "" {
			t.Fatal(g.did)
		}
		// The line is there, although GitHub does not show it.
		g.restart(t, dir)
		g.refuse, g.hide = nil, true
		var next []v3.FixedThread
		g.c.store.Read(func(s *v3.State) {
			next = s.NextFixed(func(string) bool { return false }, time.Now().UTC().Add(tidyRetry+time.Minute))
		})
		if len(next) != 1 {
			t.Fatal(next)
		}
		if _, err := g.c.resolveThread(t.Context(), g.c.active.client.(threadClient), next[0]); err != nil || !slices.Equal(g.did, []string{"reply Fixed in fffffff.", "resolve"}) {
			t.Fatal(g.did, err)
		}
	})
	t.Run("crq may not write now", func(t *testing.T) {
		g, _ := newFixedThread(t)
		g.revoke = g.checks + 1
		if g.resolve(t); len(g.did) != 0 {
			t.Fatal(g.did)
		}
	})
	t.Run("another one cannot be read", func(t *testing.T) {
		g, _ := newFixedThread(t, v3.Finding{ID: "thread:T0", Title: "A race", Path: "net/dial.go", Line: 7})
		if g.resolve(t); len(g.did) != 2 {
			t.Fatal(g.did)
		}
	})
}

// A person closes a thread that crq had only announced. Its reviewer has looked at
// the fix, so nobody has to look again.
func TestSomebodyElseClosesAReservedThread(t *testing.T) {
	g, dir := newFixedThread(t)
	g.stop = "reply"
	g.resolve(t)
	g.restart(t, dir)
	g.resolved = "sam"
	g.closed(t)
	if got := g.action(t); got != "done" {
		t.Fatal(got)
	}
	g.resolve(t)
	if text := g.log(t, dir); len(g.did) != 1 || !strings.Contains(text, "Its thread is resolved.") {
		t.Fatal(g.did, text)
	}
}

// A thread that is deleted after crq announced it does not stay announced.
func TestAReservedThreadThatIsGone(t *testing.T) {
	g, dir := newFixedThread(t)
	g.stop = "reply"
	g.resolve(t)
	g.restart(t, dir)
	g.gone = true
	g.resolve(t)
	g.c.store.Read(func(s *v3.State) {
		if left := s.NextFixed(func(string) bool { return false }, time.Now().UTC().Add(time.Hour)); len(left) != 0 {
			t.Fatal(left)
		}
	})
}
