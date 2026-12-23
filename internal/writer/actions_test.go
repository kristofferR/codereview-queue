//go:build linux || darwin

package writer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

const pageHost = "127.0.0.1:7788"

// press sends what a page sends when somebody presses a button.
func press(c *control, path, body string, change func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "http://"+pageHost+"/api/dashboard/"+path, strings.NewReader(body))
	r.Header.Set("Origin", "http://"+pageHost)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CRQ-Dashboard", "1")
	if change != nil {
		change(r)
	}
	w := httptest.NewRecorder()
	c.web(pageHost).ServeHTTP(w, r)
	return w
}

func pressed(t *testing.T, c *control, path, body string, status int, says string) string {
	t.Helper()
	w := press(c, path, body, nil)
	if w.Code != status || !strings.Contains(w.Body.String(), says) || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("%s %s: %d %s, want %d with %q", path, body, w.Code, w.Body, status, says)
	}
	return w.Body.String()
}

// Another site, a form, a script without the header or a rebound name must not
// reach what a page of this dashboard can do.
func TestOnlyItsOwnPagesPressAnything(t *testing.T) {
	c, stop := startNative(t, filepath.Join(t.TempDir(), "w"), new(nativeGateway))
	defer stop()
	const body = `{"repo":"o/r","pr":1,"reason":"x"}`
	for name, change := range map[string]func(*http.Request){
		"no origin":         func(r *http.Request) { r.Header.Del("Origin") },
		"another site":      func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") },
		"another port":      func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:9999") },
		"another scheme":    func(r *http.Request) { r.Header.Set("Origin", "https://"+pageHost) },
		"a sandboxed frame": func(r *http.Request) { r.Header.Set("Origin", "null") },
		"a form":            func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		"no header":         func(r *http.Request) { r.Header.Del("X-CRQ-Dashboard") },
	} {
		if w := press(c, "hold", body, change); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"not_allowed"`) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	behindTLS := func(r *http.Request) {
		r.Header.Set("Origin", "https://"+pageHost)
		r.Header.Set("X-Forwarded-Proto", "https")
	}
	if w := press(c, "hold", body, behindTLS); w.Code == http.StatusForbidden {
		t.Errorf("refused its own page behind a proxy: %s", w.Body)
	}
	for _, path := range []string{"event", "take", "work", "policy", "reviewer", "agent", "report", "repos"} {
		if w := press(c, path, `{}`, nil); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("a page reached %s: %d %s", path, w.Code, w.Body)
		}
	}
	// The routes themselves stay on the private socket.
	w := httptest.NewRecorder()
	c.web(pageHost).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "http://"+pageHost+"/api/hold", strings.NewReader(body)))
	if w.Code == http.StatusOK {
		t.Error("the route of the command is open too")
	}
}

func TestAskingAgainPostsOnce(t *testing.T) {
	for _, lose := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost=%t", lose), func(t *testing.T) {
			dir, gw := filepath.Join(t.TempDir(), "w"), new(nativeGateway)
			c, stop := startNative(t, dir, gw)
			defer func() { stop() }()
			cli(t, dir, "reviewers", "set", "*", "--must-answer", "codex")
			cli(t, dir, "repos", "add", "o/r")
			eventually(t, "codex is asked", func() bool { return len(gw.posted()) == 1 })
			target := func() (p v3.Target) {
				c.store.Read(func(s *v3.State) { p = s.Jobs["o/r#1"].Pull.Target })
				return p
			}()
			ask := fmt.Sprintf(`{"repo":"o/r","pr":1,"head":%q,"reviewer":"codex"}`, target.Head)
			pressed(t, c, "ask", ask, 409, "a moment ago")
			pressed(t, c, "ask", strings.Replace(ask, target.Head, strings.Repeat("b", 40), 1), 409, `"code":"moved"`)
			pressed(t, c, "ask", strings.Replace(ask, "codex", "greptile", 1), 409, "does not review")
			pressed(t, c, "without", strings.Replace(ask, target.Head, strings.Repeat("b", 40), 1), 409, `"code":"moved"`)

			// Codex answers without a finding. Now a person wants another look.
			at := time.Now().UTC()
			if err := c.store.Apply(v3.Event{Pull: pullOf(c), Snapshot: true, Reviews: []v3.Review{{Request: v3.Request{Target: target, Reviewer: "codex"}, Result: "clean", Observed: at}}}); err != nil {
				t.Fatal(err)
			}
			gw.mu.Lock()
			gw.lose = lose
			gw.mu.Unlock()
			body := strings.Replace(ask, fmt.Sprintf(`"head":%q,`, target.Head), "", 1)
			pressed(t, c, "ask", body, 200, `"accepted":true`)
			eventually(t, "codex is asked again", func() bool { return len(gw.posted()) == 2 })
			pressed(t, c, "ask", body, 409, "")

			// Neither time nor a restart sends it a third time.
			stop()
			c, stop = startNative(t, dir, gw)
			eventually(t, "it is read again", func() bool {
				var fresh bool
				c.store.Read(func(s *v3.State) { fresh = !s.Jobs["o/r#1"].Unverified })
				return fresh
			})
			time.Sleep(200 * time.Millisecond)
			if n := len(gw.posted()); n != 2 {
				t.Fatalf("posted %d comments", n)
			}
		})
	}
}

// Cancelling a round, going on with it and a restart in between never repeat a
// request that was sent.
func TestCancellingPostsNothingTwice(t *testing.T) {
	dir, gw := filepath.Join(t.TempDir(), "w"), new(nativeGateway)
	c, stop := startNative(t, dir, gw)
	defer func() { stop() }()
	cli(t, dir, "reviewers", "set", "*", "--must-answer", "codex,cubic")
	cli(t, dir, "repos", "add", "o/r")
	eventually(t, "both are asked", func() bool { return len(gw.posted()) == 2 })
	head := pullOf(c).Head
	body := fmt.Sprintf(`{"repo":"o/r","pr":1,"head":%q}`, head)
	pressed(t, c, "cancel", strings.Replace(body, head, strings.Repeat("b", 40), 1), 409, `"code":"moved"`)
	pressed(t, c, "cancel", strings.Replace(body, "}", `,"undo":true}`, 1), 409, "was not cancelled")
	heard := make(chan v3.Decision, 1)
	go func(c *control) {
		d, _ := c.decision(t.Context(), "o/r", 1, true)
		heard <- d
	}(c)
	pressed(t, c, "cancel", body, 200, `"accepted":true`)
	pressed(t, c, "cancel", body, 409, "cancelled already")
	pressed(t, c, "ask", strings.Replace(body, "}", `,"reviewer":"codex"}`, 1), 409, "restart it first")
	select { // whoever waited in crq next or crq wait
	case d := <-heard:
		if d.Action != "blocked" || d.Reason != "the review round of this commit was cancelled" {
			t.Fatal(d.Action, d.Reason)
		}
		r := agentView{Decision: d, Enabled: true}.plan(agentCheckout{head: head})
		if r.Action != "blocked" || r.Reason != d.Reason || r.Converged {
			t.Fatal(r.Action, r.Reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an agent goes on waiting")
	}
	fresh := func() {
		t.Helper()
		eventually(t, "it is read again", func() bool {
			var fresh bool
			c.store.Read(func(s *v3.State) { fresh = !s.Jobs["o/r#1"].Unverified })
			return fresh
		})
	}
	stop()
	c, stop = startNative(t, dir, gw)
	fresh()
	c.store.Read(func(s *v3.State) {
		if d, _ := s.Why("o/r", 1, time.Now().UTC()); d.Action != "blocked" || d.CancelledAt.IsZero() {
			t.Fatal("forgot it", d.Action, d.Reason)
		}
	})
	cli(t, dir, "cancel", "o/r", "1", head, "--undo")
	fresh()
	time.Sleep(200 * time.Millisecond)
	if posted := gw.posted(); len(posted) != 2 {
		t.Fatal(posted)
	}
	c.store.Read(func(s *v3.State) {
		if d, _ := s.Why("o/r", 1, time.Now().UTC()); d.Action != "wait" || !d.CancelledAt.IsZero() {
			t.Fatal("does not go on", d.Action, d.Reason)
		}
	})

	// Right after a push that crq has not seen, it never cancels the commit before.
	gw.mu.Lock()
	gw.head = strings.Repeat("d", 40)
	gw.mu.Unlock()
	eventually(t, "it is cancelled", func() bool {
		return run(t.Context(), []string{"--dir", dir, "cancel", "o/r", "1"}, strings.NewReader(""), io.Discard) == nil
	})
	c.store.Read(func(s *v3.State) {
		if d, _ := s.Why("o/r", 1, time.Now().UTC()); d.Pull.Head != strings.Repeat("d", 40) || d.CancelledAt.IsZero() {
			t.Fatal(d.Pull.Head, d.Reason)
		}
	})
}

func TestWhatACancelledRoundOffers(t *testing.T) {
	q := newEvening(t)
	q.clock(23, 0)
	p := q.pull("example/app", 400, "One more")
	q.see(p)
	look := func() (row pullRow, offers string) {
		t.Helper()
		view := (&control{}).boardView(q.s, q.at)
		row = view.Pulls[slices.IndexFunc(view.Pulls, func(r pullRow) bool { return r.PR == p.PR })]
		for _, a := range row.Actions {
			offers += " " + a.ID
			if a.ID == "merge" && a.Unavailable == "" {
				t.Fatal("offers to merge it")
			}
		}
		return row, offers + " "
	}
	if _, offers := look(); !strings.Contains(offers, " cancel ") || strings.Contains(offers, " restart ") {
		t.Fatal(offers)
	}
	q.ask("codex", p)
	q.do(v3.Event{Cancel: &v3.Cancel{Target: p.Target}})
	row, offers := look()
	if row.Turn.Turn != v3.TurnYou || row.Code != "round_cancelled" || row.Cancelled.IsZero() || row.Next != nil ||
		!strings.Contains(offers, " merge ") || !strings.Contains(offers, " restart ") || strings.Contains(offers, " cancel ") || strings.Contains(offers, " ask ") {
		t.Fatalf("%+v offers%s", row, offers)
	}
	page, err := (&control{}).pullPage(q.s, p.Key(), q.at)
	if err != nil || page.Rounds[0].Cancelled.IsZero() || page.Log[0].Text != "Review round cancelled" {
		t.Fatal(page.Rounds, page.Log, err)
	}
	q.clock(23, 30)
	for _, lane := range (&control{}).board(q.s, q.at).timeline(time.Hour, time.Hour).Reviewers {
		for _, r := range lane.Requests {
			if r.Key == p.Key() && (r.State != "unanswered" || !r.End.Equal(row.Cancelled)) {
				t.Fatalf("%+v", r)
			}
		}
		if slices.ContainsFunc(lane.Planned, func(s plannedSpan) bool { return s.Key == p.Key() }) {
			t.Fatal("still plans it")
		}
	}

	// A request that was on its way when it was cancelled is shown as well.
	p = q.pull("example/app", 401, "Yet another one")
	q.see(p)
	receipt := q.do(v3.Event{Reserve: &v3.Request{Target: p.Target, Reviewer: "codex"}})
	q.do(v3.Event{Cancel: &v3.Cancel{Target: p.Target}})
	q.at = q.at.Add(time.Second)
	q.do(v3.Event{Delivery: &v3.Delivery{Status: "posted", Handoff: receipt, CommentID: 77, CreatedAt: q.at, Actor: "alex"}})
	if !slices.ContainsFunc((&control{}).board(q.s, q.at).timeline(time.Hour, time.Hour).Reviewers, func(lane reviewerLane) bool {
		return slices.ContainsFunc(lane.Requests, func(r requestSpan) bool { return r.Key == p.Key() && r.State == "unanswered" })
	}) {
		t.Fatal("leaves out what was sent")
	}
}

// A stack is merged as a whole, so not over a layer that nobody approved.
func TestMergingAStackWaitsForEveryLayer(t *testing.T) {
	q := newEvening(t)
	q.clock(23, 0)
	below, above := q.pull("example/app", 400, "Below"), q.pull("example/app", 401, "Above")
	below.Stack, below.StackBase, above.Stack, above.StackBase = "4", "main", "4", "main"
	above.BaseBranch, above.BaseHead = below.Branch, below.Head
	q.see(below)
	q.see(above)
	q.see(above, q.review(above, "codex", "clean"))
	offer := func() action {
		t.Helper()
		view := (&control{}).boardView(q.s, q.at)
		row := view.Pulls[slices.IndexFunc(view.Pulls, func(r pullRow) bool { return r.PR == above.PR })]
		i := slices.IndexFunc(row.Actions, func(a action) bool { return a.ID == "merge" })
		if row.Code != "ready_to_merge" || i < 0 || row.Actions[i].Unavailable == "" {
			t.Fatalf("%+v %+v", row.Turn, row.Actions)
		}
		return row.Actions[i]
	}
	q.do(v3.Event{Cancel: &v3.Cancel{Target: below.Target}})
	if a := offer(); a.Command != "" || !strings.Contains(a.Unavailable, below.Key()+", which is not ready") {
		t.Fatalf("%+v", a)
	}
	q.do(v3.Event{Cancel: &v3.Cancel{Target: below.Target, Undo: true}})
	q.see(below, q.review(below, "codex", "clean"))
	if a := offer(); a.Command != "gh stack merge 4 --squash" {
		t.Fatalf("%+v", a)
	}
}

func pullOf(c *control) *v3.Pull {
	var p v3.Pull
	c.store.Read(func(s *v3.State) { p = s.Jobs["o/r#1"].Pull })
	return &p
}

func TestGoingOnWithoutAReviewer(t *testing.T) {
	q := newEvening(t)
	q.clock(23, 0)
	p := q.pull("example/app", 400, "Something large")
	p.Labels = []string{"large"}
	q.see(p, q.review(p, "codex", "clean"))
	do := func(in reviewerSteering) error {
		t.Helper()
		in.Repo, in.PR = p.Repo, p.PR
		events, err := without(q.s, q.at, in)
		if err != nil {
			return err
		}
		e, err := together(events)
		if err == nil {
			q.do(e)
		}
		return err
	}
	offers := func() string {
		view, out := (&control{}).boardView(q.s, q.at), []string{}
		for _, a := range view.Pulls[slices.IndexFunc(view.Pulls, func(r pullRow) bool { return r.PR == p.PR })].Actions {
			out = append(out, strings.TrimSpace(a.ID+" "+a.Reviewer))
		}
		return strings.Join(out, ", ")
	}
	if got := offers(); !strings.Contains(got, "without coderabbit") || strings.Contains(got, "without codex") {
		t.Fatal(got)
	}
	if err := do(reviewerSteering{Reviewer: "coderabbit", Undo: true}); err == nil {
		t.Fatal("took back what nobody said")
	}
	if err := do(reviewerSteering{Reviewer: "coderabbit"}); err != nil {
		t.Fatal(err)
	}
	if d, err := q.s.Why(p.Repo, p.PR, q.at); err != nil || d.Action != "done" || len(d.Reviewers) != 1 {
		t.Fatalf("still waits: %s, %v", d.Reason, err)
	}
	if got := offers(); !strings.HasPrefix(got, "merge") || !strings.Contains(got, "with coderabbit") {
		t.Fatal(got)
	}
	if err := do(reviewerSteering{Reviewer: "codex"}); err == nil || !strings.Contains(err.Error(), "last required") {
		t.Fatal("nobody would have reviewed it", err)
	}
	// It also holds for the next commit, and goes away with the pull request.
	p.Head = strings.Repeat("e", 40)
	q.see(p, q.review(p, "codex", "clean"))
	if d, _ := q.s.Why(p.Repo, p.PR, q.at); d.Action != "done" {
		t.Fatal(d.Reason)
	}
	other := q.pull("example/app", 401, "Something else")
	other.Labels = []string{"large"}
	q.see(other)
	p.Closed, p.Merged, p.Merge = true, true, ""
	q.see(p)
	p = other
	if err := do(reviewerSteering{Reviewer: "coderabbit"}); err != nil {
		t.Fatal(err)
	}
	left := 0
	for _, r := range q.s.Policy.Rules {
		if strings.HasPrefix(r.ID, "without-") {
			left++
		}
	}
	if left != 1 {
		t.Fatalf("%d rules are left", left)
	}
	// A rule for exactly this pull request can say otherwise.
	exact := v3.Rule{ID: "exact", Scope: v3.Scope{Repo: p.Repo, PRs: []int{p.PR}, Label: "large"}, Reviewers: map[string]v3.Selection{"greptile": {Mode: "required"}}}
	q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: exact.ID, Set: &exact}})
	if err := do(reviewerSteering{Reviewer: "greptile"}); err == nil || !strings.Contains(err.Error(), "rule exact") || strings.Contains(offers(), "without greptile") {
		t.Fatal("a rule that would do nothing", err, offers())
	}
	q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: exact.ID}})
	if err := do(reviewerSteering{Reviewer: "coderabbit", Undo: true}); err != nil {
		t.Fatal(err)
	}
	if d, _ := q.s.Why(p.Repo, p.PR, q.at); len(d.Reviewers) != 2 {
		t.Fatal("did not take it back", d.Reviewers)
	}
}

// merges answers what a page asks to merge, as the sender does.
func merges(t *testing.T, c *control) {
	c.merges = make(chan personMerge)
	ctx, stop := context.WithCancel(t.Context())
	var done sync.WaitGroup
	done.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ask := <-c.merges:
				ask.reply <- c.mergeFor(ctx, ask.merge)
			case <-time.After(c.nextLook(time.Second)):
				c.mergeReady(ctx)
			}
		}
	})
	t.Cleanup(func() { stop(); done.Wait() })
}

func TestAPageMerges(t *testing.T) {
	one := fmt.Sprintf(`{"pulls":[{"repo":"o/r","pr":7,"head":"77aa"},{"repo":"o/r","pr":1,"head":%q}],"method":"rebase"}`, reportHead)
	t.Run("one after the other", func(t *testing.T) {
		g := &mergeWriter{result: "merged"}
		c := g.open(t, filepath.Join(t.TempDir(), "writer"), "")
		merges(t, c)
		got := pressed(t, c, "merge", one, 200, `{"key":"o/r#1","result":"merged","text":"Merged with rebase."}`)
		if !strings.Contains(got, `{"key":"o/r#7","result":"refused"`) || len(g.ops) != 1 || g.ops[0].Method != "rebase" {
			t.Fatal(got, g.ops)
		}
	})
	t.Run("GitHub takes its time", func(t *testing.T) {
		g := &mergeWriter{result: "pending"}
		c := g.open(t, filepath.Join(t.TempDir(), "writer"), "")
		start := time.Now()
		sent := c.mergeFor(t.Context(), v3.Merge{Target: g.pull.Target, Base: "main", Method: "squash", Person: true})
		if sent.receipt == 0 || time.Since(start) > mergePollSoon {
			t.Fatal("every other request waits for this merge", sent, time.Since(start))
		}
		ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer stop()
		if got := c.mergeOutcome(ctx, v3.Merge{Target: g.pull.Target}, sent.receipt); got.Result != "accepted" {
			t.Fatal(got)
		}
	})
	t.Run("no method", func(t *testing.T) {
		g := &mergeWriter{result: "merged"}
		c := g.open(t, filepath.Join(t.TempDir(), "writer"), "")
		merges(t, c)
		if pressed(t, c, "merge", fmt.Sprintf(`{"pulls":[{"repo":"o/r","pr":1,"head":%q}]}`, reportHead), 200, "choose one"); len(g.ops) != 0 {
			t.Fatal(g.ops)
		}
		if pressed(t, c, "merge", `{"pulls":[{"repo":"o/r","pr":1}],"method":"squash"}`, 400, "name the commit"); len(g.ops) != 0 {
			t.Fatal("merged what nobody looked at", g.ops)
		}
	})
	t.Run("it changed", func(t *testing.T) {
		g := &mergeWriter{result: "merged"}
		c := g.open(t, filepath.Join(t.TempDir(), "writer"), "squash")
		merges(t, c)
		g.pull.Head, g.found = strings.Repeat("b", 40), nil
		if pressed(t, c, "merge", one, 200, "newer commit"); len(g.ops) != 0 {
			t.Fatal(g.ops)
		}
	})
	t.Run("GitHub refuses", func(t *testing.T) {
		g := &mergeWriter{reply: &gh.MergeRefusal{Reason: "the repository does not allow the rebase merge method"}}
		c := g.open(t, filepath.Join(t.TempDir(), "writer"), "")
		merges(t, c)
		pressed(t, c, "merge", one, 200, `"result":"refused","text":"The repository does not allow the rebase merge method."`)
	})
}

// A lost reply is not a no. Pressing again must not send another merge.
func TestALostMergeIsNotSentAgain(t *testing.T) {
	g := &mergeWriter{reply: gh.ErrMergeUnconfirmed}
	c := g.open(t, filepath.Join(t.TempDir(), "writer"), "")
	m := v3.Merge{Target: g.pull.Target, Base: "main", Method: "squash", Person: true}
	c.active.check = func(context.Context, v3.Target, bool) error { return nil }
	c.mergeNext = map[string]time.Time{}
	if err := c.mergeOne(t.Context(), g, m); !errors.Is(err, gh.ErrMergeUnconfirmed) {
		t.Fatal(err)
	}
	if got := c.mergeFor(t.Context(), m); got.receipt != 0 || got.refused == "" || len(g.ops) != 1 {
		t.Fatalf("%+v after %d requests", got, len(g.ops))
	}
}

func TestReleasingAClaimNobodyHolds(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge = "fix"
	f.seed(f.snapshot("clean"))
	claim := f.report("fix", "next")
	body := fmt.Sprintf(`{"repo":"o/r","pr":1,"receipt":%d,"reason":"that session is gone"}`, claim.Receipt)
	pressed(t, f.c, "release", body, 409, "may still be working on it")
	pressed(t, f.c, "release", strings.Replace(body, "that session is gone", "", 1), 400, "needs a reason")

	// Long after its lease, on a journal of its own.
	q := newEvening(t)
	q.clock(20, 30)
	p := q.pull("example/app", 500, "Left behind")
	p.Merge, p.Conflict, p.Reason = "fix", true, "merge conflict"
	q.see(p, q.review(p, "codex", "clean"))
	receipt := q.do(v3.Event{Work: &v3.WorkEvent{Target: p.Target, Action: "claim", Host: "agent-1", Machine: "studio", Runner: "manual", Lease: v3.Duration(v3.ManualLease), FixBase: p.Head}})
	q.clock(23, 0)
	view := (&control{}).boardView(q.s, q.at)
	row := view.Pulls[slices.IndexFunc(view.Pulls, func(r pullRow) bool { return r.PR == p.PR })]
	if row.Code != "agent_lost" || !slices.ContainsFunc(row.Actions, func(a action) bool { return a.ID == "release" && a.Receipt == receipt }) {
		t.Fatalf("%s %+v", row.Code, row.Actions)
	}
}

// A fixer that stopped reporting can still be at work. Only its own machine can
// tell, so a page only says what to run there.
func TestAPageDoesNotReleaseAFixer(t *testing.T) {
	q := newEvening(t)
	q.do(v3.Event{Repo: &v3.RepoRecord{Repo: "example/app", Options: v3.Options{Autofix: new(true)}}})
	q.clock(20, 30)
	p := q.pull("example/app", 501, "Left behind")
	p.Merge, p.Conflict, p.Reason = "fix", true, "merge conflict"
	q.see(p, q.review(p, "codex", "clean"))
	receipt := q.do(v3.Event{Work: &v3.WorkEvent{Target: p.Target, Action: "claim", Host: "desk", Runner: "t3"}})
	q.clock(23, 0)
	view := (&control{}).boardView(q.s, q.at)
	row := view.Pulls[slices.IndexFunc(view.Pulls, func(r pullRow) bool { return r.PR == p.PR })]
	i := slices.IndexFunc(row.Actions, func(a action) bool { return a.ID == "release" })
	if row.Code != "agent_lost" || i < 0 || row.Actions[i].Unavailable == "" || !strings.Contains(row.Actions[i].Command, fmt.Sprintf("--abandon %d", receipt)) {
		t.Fatalf("%s %+v", row.Code, row.Actions)
	}
}

// Nothing here can start a fix, and the page says so.
func TestAFixIsNeverPretended(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge = "fix"
	f.seed(f.snapshot("clean"))
	got := pressed(t, f.c, "fix", `{"repo":"o/r","pr":1}`, 409, `"code":"no_runner"`)
	if !strings.Contains(got, "crq next o/r 1") || !strings.Contains(got, "https://github.com/o/r/pull/1") {
		t.Fatal(got)
	}
	pressed(t, f.c, "fix", `{"repo":"o/r","pr":9}`, 404, `"code":"unknown"`)
	f.report("fix", "next")
	pressed(t, f.c, "fix", `{"repo":"o/r","pr":1}`, 409, `"code":"not_now"`)
}

// threadWriter remembers what was done to review threads.
type threadWriter struct {
	mergeWriter
	did   []string
	stuck bool // GitHub closes no thread
}

func (g *threadWriter) GraphQL(ctx context.Context, q string, vars map[string]any, out any) error {
	switch {
	case strings.Contains(q, "addPullRequestReviewThreadReply"):
		g.did = append(g.did, fmt.Sprint("reply ", vars["threadId"], ": ", vars["body"]))
		return json.Unmarshal([]byte(`{"addPullRequestReviewThreadReply":{"comment":{"id":"c","url":"u"}}}`), out)
	case strings.Contains(q, "resolveReviewThread") && g.stuck:
		return errors.New("something went wrong")
	case strings.Contains(q, "resolveReviewThread"):
		g.did = append(g.did, fmt.Sprint("resolve ", vars["id"]))
		return json.Unmarshal(fmt.Appendf(nil, `{"resolveReviewThread":{"thread":{"id":%q,"isResolved":true}}}`, vars["id"]), out)
	case strings.Contains(q, "... on PullRequestReviewThread"):
		return json.Unmarshal([]byte(`{"node":{"repository":{"nameWithOwner":"o/r","viewerCanAdminister":true}}}`), out)
	}
	return g.mergeWriter.GraphQL(ctx, q, vars, out)
}

func TestThreadsOfThisPullRequestOnly(t *testing.T) {
	g := new(threadWriter)
	c := g.mergeWriter.open(t, filepath.Join(t.TempDir(), "writer"), "")
	c.active.client = g
	g.pull.Threads = map[string]bool{"thread:T1": false, "thread:T2": true}
	if err := c.intake.Refresh(t.Context(), "o/r", 1); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"thread:T2", "thread:OTHER"} {
		pressed(t, c, "threads", fmt.Sprintf(`{"repo":"o/r","pr":1,"threads":[%q],"do":"resolve"}`, id), 409, "not open on this pull request")
	}
	pressed(t, c, "threads", `{"repo":"o/r","pr":1,"threads":["thread:T1"],"do":"decline"}`, 400, "with a reason")
	pressed(t, c, "threads", `{"repo":"o/r","pr":1,"head":"77aa","threads":["thread:T1"],"do":"decline","reason":"no"}`, 409, `"code":"moved"`)
	if len(g.did) != 0 {
		t.Fatal("wrote although it refused", g.did)
	}
	pressed(t, c, "threads", fmt.Sprintf(`{"repo":"o/r","pr":1,"head":%q,"threads":["thread:T1","thread:T1"],"do":"decline","reason":"no","keep_open":true}`, reportHead), 200, `"accepted":true`)
	pressed(t, c, "threads", `{"repo":"o/r","pr":1,"threads":["thread:T1"],"do":"resolve"}`, 200, `"accepted":true`)
	if !slices.Equal(g.did, []string{"reply T1: no", "resolve T1"}) {
		t.Fatal(g.did)
	}
	g.stuck = true
	pressed(t, c, "threads", `{"repo":"o/r","pr":1,"threads":["thread:T1"],"do":"decline","reason":"no"}`, 503, `GitHub did not close that thread. Resolve it, and do not decline it again.","code":"partly"`)
	replied := []gh.DeclinedThread{{ThreadID: "T1", URL: "u1", Resolved: true}, {ThreadID: "T2", URL: "u2"}}
	for _, tc := range []struct {
		done     []gh.DeclinedThread
		keepOpen bool
		err      error
		want     string
	}{
		{replied, false, errors.New("no"), "The reply is at u2, but GitHub did not close that thread. Resolve it, and do not decline it again. 1 of 3 threads have no reply yet."},
		{replied[:1], false, errors.New("no"), "2 of 3 threads have no reply yet."},
		{replied, true, errors.New("no"), "1 of 3 threads have no reply yet."},
		{replied[:1], false, gh.ErrUnconfirmed, "GitHub's answer about the thread after u1 was lost. Decline it again with the same reason, and crq looks for that reply first. 1 of 3 threads have no reply yet."},
	} {
		if got := whatIsLeft(tc.done, 3, tc.keepOpen, tc.err); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
}
