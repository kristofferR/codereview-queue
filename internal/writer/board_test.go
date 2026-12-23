package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

var updateExamples = flag.Bool("update", false, "rewrite the answers in testdata/dashboard")

// example compares an answer with the one in testdata/dashboard, which the
// pages are built against.
func example(t *testing.T, name string, answer any) {
	t.Helper()
	got, err := json.MarshalIndent(answer, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "dashboard", name)
	if *updateExamples {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs. Check the change, then run go test ./internal/writer -run %s -update\n%s", path, t.Name(), firstDifference(want, got))
	}
}

func firstDifference(want, got []byte) string {
	a, b := strings.Split(string(want), "\n"), strings.Split(string(got), "\n")
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return fmt.Sprintf("line %d:\n- %s\n+ %s", i+1, a[i], b[i])
		}
	}
	return fmt.Sprintf("%d lines became %d", len(a), len(b))
}

// evening is a queue with a bit of everything, seen just after midnight.
type evening struct {
	t  *testing.T
	s  *v3.State
	at time.Time
}

func (q *evening) do(e v3.Event) uint64 {
	q.t.Helper()
	e.At, e.Version = q.at, v3.JournalVersion
	seq, err := q.s.Apply(e)
	if err != nil {
		q.t.Fatalf("%s: %v", q.at.Format(time.TimeOnly), err)
	}
	return seq
}

func (q *evening) clock(hour, minute int) {
	day := 23
	if hour > 12 {
		day = 22
	}
	q.at = time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC)
}

func (q *evening) pull(repo string, pr int, title string) v3.Pull {
	return v3.Pull{Target: v3.Target{Repo: repo, PR: pr, Head: fmt.Sprintf("%040x", pr*7919)}, Title: title, Author: "alex", Branch: fmt.Sprintf("topic-%d", pr),
		BaseBranch: "main", DefaultBranch: "main", BaseHead: strings.Repeat("b", 40), HeadRepo: repo, ManagedHead: true, Merge: "ready",
		Opened: q.at.Add(-3 * time.Hour), Size: &v3.Size{Additions: pr * 3, Deletions: pr / 4, Files: 1 + pr%9},
		Checks: []v3.Check{{Name: "build", AppSlug: "github-actions", State: "pass", URL: "https://github.com/" + repo + "/actions/runs/9/job/" + fmt.Sprint(pr)}}}
}

func (q *evening) see(p v3.Pull, reviews ...v3.Review) {
	q.t.Helper()
	q.do(v3.Event{Pull: &p, Snapshot: true, Reviews: reviews})
}

func (q *evening) ask(name string, p v3.Pull) {
	q.t.Helper()
	next := q.s.NextCommand(name, q.at)
	if next == nil || next.Target != p.Target {
		q.t.Fatalf("%s is not next for %s: %+v", p.Key(), name, next)
	}
	receipt := q.do(v3.Event{Reserve: &next.Request})
	q.at = q.at.Add(time.Second)
	q.do(v3.Event{Delivery: &v3.Delivery{Status: "posted", Handoff: receipt, CommentID: int64(receipt), CreatedAt: q.at, Actor: "alex"}})
}

func (q *evening) review(p v3.Pull, name, result string, more ...v3.Finding) v3.Review {
	return v3.Review{Request: v3.Request{Target: p.Target, Reviewer: name}, Result: result, Observed: q.at, Findings: more,
		URL: fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", p.Repo, p.PR, p.PR)}
}

func newEvening(t *testing.T) *evening {
	q := &evening{t: t, s: v3.New()}
	q.clock(18, 0)
	day, none := v3.Duration(12*time.Hour), v3.Duration(time.Hour)
	q.do(v3.Event{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}}})
	for _, r := range []v3.RepoRecord{
		{Repo: v3.Everywhere, Options: v3.Options{Commands: new(true)}},
		{Repo: "example/*", Options: v3.Options{}},
		{Repo: "example/app"}, {Repo: "example/site", Options: v3.Options{Merge: new("squash")}},
		{Repo: "example/old"}, {Repo: "example/old", Removed: true, Reason: "archived"},
	} {
		q.do(v3.Event{Repo: &r})
	}
	for _, r := range []v3.Rule{
		{ID: "reviewers", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}, "coderabbit": {Mode: "optional"}, "greptile": {Mode: "off"}}, Only: true, Deadline: &day},
		{ID: "large", Scope: v3.Scope{Repo: "example/app", Label: "large"}, Reviewers: map[string]v3.Selection{"coderabbit": {Mode: "required"}}, Deadline: &none, DeadlineFor: "coderabbit", OnTimeout: v3.TimeoutSkip},
		{ID: "site", Scope: v3.Scope{Repo: "example/site"}, Reviewers: map[string]v3.Selection{"greptile": {Mode: "optional"}}},
	} {
		q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: r.ID, Set: &r}})
	}
	q.do(v3.Event{Outage: &v3.Outage{Reviewer: "greptile", Owner: "example", Since: q.at.Add(-10 * time.Hour), Means: "out of credits", Evidence: "example/site#9"}})

	// Six finished ones say how long an answer usually takes.
	for i := range 6 {
		q.clock(19, i*8)
		p := q.pull("example/app", 80+i, "Earlier work")
		p.Labels = []string{"large"}
		q.see(p)
		q.ask("codex", p)
		q.ask("coderabbit", p)
		q.at = q.at.Add(2 * time.Minute)
		codex := q.review(p, "codex", "clean")
		q.see(p, codex, q.review(p, "coderabbit", "running"))
		q.at = q.at.Add(4 * time.Minute)
		p.Closed, p.Merged, p.Merge = true, true, ""
		q.see(p, codex, q.review(p, "coderabbit", "clean"))
	}
	return q
}

func TestBoard(t *testing.T) {
	q := newEvening(t)
	app := func(pr int, title string) v3.Pull { return q.pull("example/app", pr, title) }
	thread := func(p v3.Pull, id int, title, path string, line int, body string) v3.Review {
		p.Threads[fmt.Sprintf("thread:T%d", id)] = false
		r := q.review(p, "codex", "findings", v3.Finding{ID: fmt.Sprintf("thread:T%d", id), Title: title, Path: path, Line: line,
			URL: fmt.Sprintf("https://github.com/%s/pull/%d#discussion_r%d", p.Repo, p.PR, id)})
		r.Body, r.URL = body, r.Findings[0].URL
		return r
	}

	q.clock(21, 0)
	held := app(100, "Drop the old settings page")
	q.see(held)
	q.do(v3.Event{Hold: &v3.Hold{Target: held.Target, Reason: "waiting for the design"}})
	draft := app(101, "Try another parser")
	draft.Draft = true
	q.see(draft)
	bump := app(102, "Bump esbuild from 0.27.1 to 0.27.2")
	bump.Author, bump.SkipReason = "dependabot[bot]", "author is skipped"
	q.see(bump)

	q.clock(21, 10)
	ready := app(103, "Keep the window size after a restart")
	q.see(ready)
	q.ask("codex", ready)
	q.clock(21, 12)
	q.see(ready, q.review(ready, "codex", "clean"))

	// Two rounds, and the second is not over either.
	q.clock(21, 20)
	broken := app(104, "Retry a dropped connection")
	broken.Threads = map[string]bool{}
	q.see(broken)
	q.ask("codex", broken)
	q.clock(21, 23)
	first := thread(broken, 1, "Close the socket on error", "net/dial.go", 41, "**<sub><sub>![P2 Badge](https://img.shields.io/badge/P2-orange?style=flat)</sub></sub>  Close the socket on error**\n\nThe error path returns without closing it.")
	q.see(broken, first)
	q.clock(22, 1)
	broken.Head, broken.Threads = strings.Repeat("4", 40), map[string]bool{"thread:T1": true}
	broken.Conflict, broken.Merge, broken.Reason = true, "fix", "merge conflict"
	broken.PriorResolutions, broken.Prior = map[string]string{"thread:T1": "codex"}, map[string]v3.Witness{"codex": {Head: first.Head, Observed: first.Observed}}
	q.see(broken)
	q.ask("codex", broken)
	q.clock(22, 4)
	q.see(broken, thread(broken, 2, "Retry forever when the server is gone", "net/retry.go", 214, "**<sub><sub>![P1 Badge](https://img.shields.io/badge/P1-orange?style=flat)</sub></sub>  Retry forever when the server is gone**\n\nThe loop has no upper bound."),
		thread(broken, 3, "Sleep ignores the context", "net/retry.go", 230, "**<sub><sub>![P2 Badge](https://img.shields.io/badge/P2-orange?style=flat)</sub></sub>  Sleep ignores the context**"))

	q.clock(22, 30)
	fixing := app(105, "Reconnect after a dropped notification")
	fixing.Threads = map[string]bool{}
	q.see(fixing)
	q.ask("codex", fixing)
	q.clock(22, 33)
	q.see(fixing, thread(fixing, 4, "Unsubscribe before subscribing again", "app/notify.go", 88, "**<sub><sub>![P2 Badge](https://img.shields.io/badge/P2-orange?style=flat)</sub></sub>  Unsubscribe before subscribing again**"))
	// CodeRabbit answers one, and says that was the last for a while.
	q.clock(23, 40)
	large := []v3.Pull{app(106, "Move the store to SQLite"), app(107, "Split the renderer")}
	for i := range large {
		large[i].Labels = []string{"large"}
		q.see(large[i])
		q.ask("codex", large[i])
		q.at = q.at.Add(2 * time.Minute)
		if i == 0 {
			large[i].Merge, large[i].Reason = "fix", "CI failed: build"
			large[i].Checks[0].State = "fail"
		}
		reviews := []v3.Review{q.review(large[i], "codex", "clean")}
		if i == 1 {
			until := time.Date(2026, 12, 23, 0, 19, 0, 0, time.UTC)
			limit := q.review(large[i], "coderabbit", "retry")
			limit.Unbound, limit.RetryAt = true, &until
			reviews = append(reviews, limit)
		}
		q.see(large[i], reviews...)
	}

	q.clock(23, 48)
	stopped := app(111, "Rename the export command")
	q.see(stopped)
	q.ask("codex", stopped)
	q.do(v3.Event{Cancel: &v3.Cancel{Target: stopped.Target}})

	q.clock(23, 52)
	q.do(v3.Event{Work: &v3.WorkEvent{Target: fixing.Target, Action: "claim", Host: "agent-1", Machine: "studio", Agent: "Claude", Runner: "manual",
		Lease: v3.Duration(v3.ManualLease), FixBase: fixing.Head}})

	q.clock(23, 58)
	site := q.pull("example/site", 12, "New front page")
	q.see(site)
	q.ask("codex", site)
	checks := app(108, "Faster startup")
	checks.Checks[0].State, checks.Merge, checks.Reason = "pending", "wait", "waiting for CI: build"
	q.see(checks)
	q.ask("codex", checks)
	q.clock(0, 1)
	q.see(site, q.review(site, "codex", "clean"), q.review(site, "coderabbit", "running"))
	q.see(checks, q.review(checks, "codex", "clean"))
	q.clock(0, 2)
	last := app(109, "Explain the sync settings")
	q.see(last)
	q.do(v3.Event{Prioritize: &last.Target})
	q.ask("codex", last)

	q.clock(0, 4)
	c := &control{host: "studio"}
	view := c.boardView(q.s, q.at)
	example(t, "dashboard.json", view)
	page, err := c.pullPage(q.s, broken.Key(), q.at)
	if err != nil {
		t.Fatal(err)
	}
	example(t, "pr.json", page)
	example(t, "timeline.json", c.board(q.s, q.at).timeline(time.Hour, 45*time.Minute))
	example(t, "activity.json", activityOf(q.s, func(v3.Activity) bool { return true }, 0, 25))

	// And what its fixer allows, though none runs yet.
	c.dir = t.TempDir()
	allowed := fixerStatus{Machine: "studio", Since: q.at.Add(-26 * time.Hour), File: "/home/me/.config/crq/fixer-fleet.json", MaxAttempts: 10, Logs: true,
		Models: []fixerModel{{Name: "gpt-6.2-sol", Title: "GPT-6.2 Sol", Provider: "codex", Efforts: []string{"low", "medium", "high", "xhigh"}},
			{Name: "gpt-6.2-luna", Title: "GPT-6.2 Luna", Provider: "codex", Efforts: []string{"low", "medium"}}},
		Entries: []fixerEntry{{Repo: "example/app", Provider: "codex", Model: "gpt-6.2-luna", Effort: "medium", Publish: true}}}
	if err := allowed.write(c.dir); err != nil {
		t.Fatal(err)
	}
	example(t, "settings.json", c.settingsView(q.s, q.at))
	preview, err := c.preview(q.s, q.at, new(q.s.SettingsRevision()), []settingsChange{
		{Reviewers: &reviewerList{Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}, "coderabbit": {Mode: "off"}, "cubic": {Mode: "required"}}}},
		{RemoveRule: "large"},
	})
	if err != nil {
		t.Fatal(err)
	}
	example(t, "settings-preview.json", preview)

	// The same evening, with crq's own fixer on one of them.
	q.do(v3.Event{Repo: &v3.RepoRecord{Repo: "example/app", Options: v3.Options{Autofix: new(true), FixAttempts: new(12)}}})
	q.do(v3.Event{Repo: &v3.RepoRecord{Repo: "example/site", Options: v3.Options{Autofix: new(true), Merge: new("squash")}}})
	q.do(v3.Event{Work: &v3.WorkEvent{Target: broken.Target, Action: "claim", Host: "studio", Runner: "t3"}})
	lock, err := lockFixer(fleetLock(c.dir))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	c.process.version, c.process.started, c.process.account, c.process.login = "3.0.0", q.at.Add(-4*time.Hour), evenGitHub{q.at}, new("alex")
	c.process.tools = []toolView{{Name: "gh", Purpose: "signs crq in to GitHub", Required: true, Found: true, Path: "/usr/bin/gh", Version: "2.94.0"}}
	if c.intake, err = intake.New(intake.Config{Repos: []string{"example/site"}, WebhookPerHour: 1, PollPerHour: 1},
		func(context.Context, []string, func(string, int)) error { return nil }, func(context.Context, string, int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	c.intake.RecordScan("example/site", github.Listing{Err: gh.ErrNotFound})
	system := c.system(q.s, q.at, c.process.account.Requests(time.Hour))
	system.Journal.Path, system.Journal.Bytes, system.Journal.Limit = "/home/me/.local/state/crq/journal", 6_487_190, 8<<20
	example(t, "system.json", system)

	// And one that the fixer has tried twice, and is on for the third time.
	idle := app(110, "Close idle connections")
	found := func(minute int, titles ...string) {
		q.clock(0, minute)
		var all []v3.Finding
		for i, title := range titles {
			all = append(all, v3.Finding{ID: fmt.Sprintf("review:%d%d", minute, i), Title: title, Path: "net/pool.go", Line: 40 + 30*i, Head: idle.Head})
		}
		q.see(idle, q.review(idle, "codex", "findings", all...))
	}
	fix := func(minute int, model string, steps ...v3.WorkEvent) {
		q.clock(0, minute)
		receipt := q.do(v3.Event{Work: &v3.WorkEvent{Target: idle.Target, Action: "claim", Host: "studio", Runner: "codex", Model: model, Effort: "high"}})
		for _, step := range append([]v3.WorkEvent{{Action: "start"}, {Action: "bind"}}, steps...) {
			step.Target, step.Host, step.Receipt = idle.Target, "studio", receipt
			q.at = q.at.Add(50 * time.Second)
			q.do(v3.Event{Work: &step})
		}
	}
	commit, clean := strings.Repeat("7", 40), false
	found(6, "Close the pool on shutdown", "Count idle connections once", "The timer is never stopped")
	fix(7, "gpt-6.2-luna", v3.WorkEvent{Action: "failed", Outcome: v3.OutcomeChecks}, v3.WorkEvent{Action: "ack", Outcome: v3.OutcomeChecks, Reason: "settled by the fixer"})
	fix(15, "gpt-6.2-sol", v3.WorkEvent{Action: "finished", Commit: commit, Dirty: &clean})
	last2 := idle.Target
	idle.Head = commit
	found(19, "The timer is never stopped")
	q.do(v3.Event{Work: &v3.WorkEvent{Target: last2, Action: "ack", Host: "studio", Receipt: q.s.Jobs[idle.Key()].Work.Receipt}})
	fix(24, "gpt-6.2-sol")
	receipt := q.s.Jobs[idle.Key()].Work.Receipt
	if err := errors.Join(os.Mkdir(filepath.Join(c.dir, "fixes"), 0o700), os.WriteFile(autofix.LogPath(c.dir, receipt), []byte("2026-12-23 UTC\n00:24:00 Fixing example/app#110 at 7777777777 with gpt-6.2-sol, high. This is try 3 of 10.\n00:24:50 The checkout is ready. This is what it has to fix:\n  net/pool.go:40 The timer is never stopped\n00:24:50 Codex wrote:\n  The timer is never stopped, so each request leaks one.\n00:25:40 It gets net/pool.go, 212 lines from line 1.\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if page, err = c.pullPage(q.s, idle.Key(), q.at); err != nil {
		t.Fatal(err)
	}
	example(t, "pr-fixes.json", page)
	log, err := c.fixLog(q.s, receipt)
	if err != nil {
		t.Fatal(err)
	}
	example(t, "log.json", log)

	// This machine allows no more tries, also while the pull request is read again.
	if allowed.MaxAttempts = 3; allowed.write(c.dir) != nil {
		t.Fatal("not written")
	}
	for _, action := range []string{"failed", "ack"} {
		q.do(v3.Event{Work: &v3.WorkEvent{Target: idle.Target, Action: action, Host: "studio", Receipt: receipt, Outcome: v3.OutcomeUnusable}})
	}
	for range 2 {
		if page, err = c.pullPage(q.s, idle.Key(), q.at); err != nil {
			t.Fatal(err)
		}
		const tried = "The fixer tried 3 times. The model's answer could not be used."
		i := slices.IndexFunc(page.Pull.Actions, func(a action) bool { return a.ID == "fix" })
		if page.Pull.Code != "fix_gave_up" || page.Pull.Reason != tried || i < 0 || page.Pull.Actions[i].Unavailable != tried+" An agent has to do it." {
			t.Fatalf("%+v %+v", page.Pull.Turn, page.Pull.Actions)
		}
		q.do(v3.Event{Invalidate: []v3.Target{idle.Target}})
	}
}

// evenGitHub is a client that has been at it for a while.
type evenGitHub struct{ now time.Time }

func (evenGitHub) CheckWrites() error                    { return nil }
func (evenGitHub) Login(context.Context) (string, error) { return "alex", nil }
func (g evenGitHub) Requests(time.Duration) gh.RequestReport {
	return gh.RequestReport{Window: "1h0m0s", Counted: 902, Quota: []gh.QuotaSeen{{Resource: "core", Limit: 5000, Remaining: 3871, Reset: g.now.Add(37 * time.Minute)},
		{Resource: "graphql", Limit: 5000, Remaining: 4410, Reset: g.now.Add(12 * time.Minute)}},
		Rows: []gh.RequestRow{{Caller: "crq@studio", Route: "/graphql", Counted: 540, Seen: g.now}, {Caller: "crq@studio", Route: "/repos/*/*/pulls", Counted: 251, Seen: g.now},
			{Caller: "crq-resolve@laptop", Route: "/graphql", Counted: 111, Seen: g.now.Add(-9 * time.Minute)}, {Caller: "crq-next@laptop", Route: "/graphql", Free: 7, Seen: g.now.Add(-30 * time.Minute)}}}
}

func TestBoardRoutes(t *testing.T) {
	dir := t.TempDir()
	c, _ := start(t, dir)
	cli(t, dir, "status")
	const host = "127.0.0.1:7788"
	get := func(path string, want int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		c.web(host).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://"+host+path, nil))
		if rec.Code != want || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if got := get("/api/dashboard", 200); !strings.Contains(got, `"pulls":[]`) || !strings.Contains(got, `"notices":[]`) {
		t.Fatal("an empty list is still a list:", got)
	}
	if got := get("/api/pr/o/r/1", 404); !strings.Contains(got, `"code":"unknown"`) {
		t.Fatal(got)
	}
	// A log can hold private source, so a page has to ask for it itself.
	c.dir = dir
	if err := errors.Join((fixerStatus{Logs: true}).write(dir), os.Mkdir(filepath.Join(dir, "fixes"), 0o700), os.WriteFile(autofix.LogPath(dir, 7), []byte("text"), 0o600)); err != nil {
		t.Fatal(err)
	}
	get("/api/log/7", 403)
	log := func(want int) string {
		t.Helper()
		rec, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://"+host+"/api/log/7", nil)
		r.Header.Set("X-CRQ-Dashboard", "1")
		if c.web(host).ServeHTTP(rec, r); rec.Code != want {
			t.Fatal(rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if got := log(200); !strings.Contains(got, `"text":"text"`) || !strings.Contains(got, `"live":false`) {
		t.Fatal(got)
	}
	if err := (fixerStatus{Logs: false}).write(dir); err != nil { // it stays on that machine
		t.Fatal(err)
	}
	if got := log(404); !strings.Contains(got, `"code":"unknown"`) {
		t.Fatal(got)
	}
	// What the journal could not do may name a local path. Pages get a sentence.
	c.noteDispatch("codex", errors.New("write /home/me/journal: disk full"), time.Now())
	if got := get("/api/dashboard", 200); !strings.Contains(got, "reviewer_refused") || strings.Contains(got, "/home/me") {
		t.Fatal(got)
	}
}

// One account that is out says nothing about another owner's.
func TestAReviewerIsOutOnlyWhereItIsOut(t *testing.T) {
	q := newEvening(t)
	state := func() string {
		for _, r := range (&control{}).boardView(q.s, q.at).Reviewers {
			if r.Name == "greptile" {
				return r.State
			}
		}
		return ""
	}
	if got := state(); got != "out" {
		t.Fatal(got)
	}
	q.do(v3.Event{Repo: &v3.RepoRecord{Repo: "other/app"}})
	if got := state(); got != "ready" {
		t.Fatal("one account speaks for all:", got)
	}
}
