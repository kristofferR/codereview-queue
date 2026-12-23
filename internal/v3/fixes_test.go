package v3

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// A fixer tries again after its own failures, on the same commit or on its last
// push, until its tries are used up or somebody else pushes.
func TestTriesInARow(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true), FixAttempts: new(3)}}})
	head := func(n int) string { return fmt.Sprintf("%040x", n) }
	found := func(h string) {
		p.Head = h
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now.Add(time.Second),
			Findings: []Finding{{ID: "review:" + h, Title: "bug", Head: h}}}}})
	}
	step := func(action, outcome string, more ...func(*WorkEvent)) {
		w := WorkEvent{Target: p.Target, Action: action, Host: "studio", Outcome: outcome}
		if action == "claim" {
			w.Runner, w.Model, w.Effort = "codex", "gpt-6.2-sol", "high"
		} else {
			running := j.s.Jobs[p.Key()].Work
			w.Target, w.Receipt = running.Target, running.Receipt
		}
		for _, change := range more {
			change(&w)
		}
		j.record(Event{Work: &w})
	}
	try := func() {
		step("claim", "")
		step("start", "")
		step("bind", "")
	}
	fail := func(outcome string) {
		step("failed", outcome)
		step("ack", outcome, func(w *WorkEvent) { w.Reason = "settled by the fixer" })
	}
	plan := func() (FixPlan, string) {
		t.Helper()
		d, err := j.s.Why("o/r", 1, j.s.Now)
		if err != nil || d.Action != "fix" || d.FixPlan == nil {
			t.Fatal(d.Action, d.Reason, err)
		}
		return *d.FixPlan, d.AutofixBlocked
	}
	claim := func() Event {
		return Event{Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "studio", Runner: "codex", Model: "m"}}
	}

	found(head(1))
	try()
	if j.s.Jobs["o/r#1"].Fixes()[0].Text != "Working on 1 finding." {
		t.Fatal(j.s.Jobs["o/r#1"].Fixes()[0])
	}
	fail(OutcomeWorker)
	if got, blocked := plan(); got.Tries != 1 || blocked != "" {
		t.Fatal("does not try again after a failure", got, blocked)
	}
	try() // the second one pushes
	clean := false
	step("finished", "", func(w *WorkEvent) { w.Commit, w.Dirty = head(2), &clean })
	if f := j.s.Jobs["o/r#1"].Fixes()[0]; f.Result != "running" || !f.Ended.IsZero() {
		t.Fatal("its commit is not checked yet", f)
	}
	found(head(2))
	step("ack", "")
	if got, blocked := plan(); got.Tries != 2 || blocked != "" {
		t.Fatal("its own push is not a new start", got, blocked)
	}
	try()
	fail(OutcomeChecks)
	const gaveUp = "The fixer tried 3 times. Its commit did not pass the checks."
	if got, blocked := plan(); got.Tries != 3 || blocked != gaveUp || got.GaveUp() != gaveUp {
		t.Fatal(got, blocked)
	}
	j.refuses(claim(), gaveUp)
	for i, s := range j.both() { // also after a restart from a snapshot
		var got []string
		for _, f := range s.Jobs["o/r#1"].Fixes() {
			got = append(got, f.Result+" "+f.Model)
		}
		if !slices.Equal(got, []string{"failed gpt-6.2-sol", "pushed gpt-6.2-sol", "failed gpt-6.2-sol"}) {
			t.Fatal(i, got)
		}
	}

	found(head(9)) // somebody else pushed
	if got, blocked := plan(); got.Tries != 0 || blocked != "" {
		t.Fatal(got, blocked)
	}
	try()
	fail(OutcomeNothing) // and trying the same again would change nothing either
	const unchanged = "The fixer tried once. It changed nothing."
	if _, blocked := plan(); blocked != unchanged {
		t.Fatal(blocked)
	}
	j.refuses(claim(), unchanged)

	// Somebody who had it in between does not use up a try.
	found(head(10))
	try()
	fail(OutcomeWorker)
	step("claim", "", func(w *WorkEvent) { w.Target, w.Runner, w.Model, w.Effort = p.Target, "manual", "", "" })
	step("finished", "")
	step("ack", "")
	if got, blocked := plan(); got.Tries != 1 || blocked != "" {
		t.Fatal(got, blocked)
	}
	try()
}

// An older program kept only the last claim in its snapshot.
func TestAnOlderJournalHasNoReplacedFixes(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true)}}})
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now.Add(time.Second),
		Findings: []Finding{{ID: "review:1", Title: "bug", Head: p.Head}}}}})
	job := j.s.Jobs[p.Key()]
	job.Work = &Work{Target: p.Target, Runner: "codex", Receipt: 1, Phase: "failed", Acknowledged: true}
	for version, want := range map[uint8]int{27: 0, 28: 1} {
		job.fixes, j.s.version = nil, version
		if j.s.retire(job); len(job.fixes) != want {
			t.Errorf("version %d keeps %d", version, len(job.fixes))
		}
	}
}

func TestWhatAFixStartsFor(t *testing.T) {
	const minor, major = "![P3 Badge](https://img.shields.io/badge/P3-lightgrey) A nit", "![P1 Badge](https://img.shields.io/badge/P1-orange) A bug"
	j, p := nativeJournal(t)
	signIn := func(login string) {
		bot := j.s.Policy.Reviewers["codex"]
		bot.Login = login
		j.s.Policy.Reviewers["codex"] = bot
	}
	signIn(dialect.CodexBotLogin)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true), FixFrom: new("major")}}})
	see := func(id string, bodies ...string) {
		p.Head = fmt.Sprintf("%040x", len(j.s.Jobs)+int(j.s.Seq))
		var all []Review
		done := map[string]bool{}
		for thread := range p.Threads {
			done[thread] = true
		}
		p.Threads = done
		for i, body := range bodies {
			f := Finding{ID: fmt.Sprint(id, p.Head, i), Title: "bug", Head: p.Head}
			if id == "thread:" {
				f.Head, p.Threads[f.ID] = "", false
			}
			all = append(all, Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now.Add(time.Duration(i) * time.Second), Body: body, Findings: []Finding{f}})
		}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: all})
	}
	for _, tc := range []struct {
		id     string
		bodies []string
		starts bool
	}{
		{"thread:", []string{minor}, false},
		{"thread:", []string{minor, major}, true},
		{"thread:", []string{"Allow the queue to go on, which says nothing of how bad it is"}, true},
		{"comment:9:", []string{"One finding, and a link with utm_medium=" + minor}, true}, // a summary says more than that finding
	} {
		see(tc.id, tc.bodies...)
		d, err := j.s.Why("o/r", 1, j.s.Now)
		if err != nil || d.Action != "fix" || strings.Contains(d.AutofixBlocked, "major or more serious") == tc.starts {
			t.Errorf("%v: %s %q %v", tc.bodies, d.Action, d.AutofixBlocked, err)
		}
		// A replay never asks what a text means.
		if err := j.s.Check(Event{At: j.s.Now, Version: JournalVersion, Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "studio", Runner: "codex"}}); err != nil {
			t.Errorf("%v: %v", tc.bodies, err)
		}
	}

	// Texts that list their findings: two minor ones, and one that is major.
	for _, tc := range []struct {
		file, login, from string
		findings          int
	}{{"coderabbit/findings-counted-file.md", dialect.CodeRabbitLogin, "major", 2}, {"v3/codzee-summary.md", dialect.CodzeeLogin, "critical", 1}} {
		body, err := os.ReadFile("../dialect/testdata/" + tc.file)
		if err != nil {
			t.Fatal(err)
		}
		see("thread:") // which leaves nothing open
		signIn(tc.login)
		j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true), FixFrom: new(tc.from)}}})
		p.Head = fmt.Sprintf("%040x", j.s.Seq)
		r := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now.Add(time.Second), Body: string(body)}
		for i, f := range dialect.ListedFindings(tc.login, r.Body) {
			r.Findings = append(r.Findings, Finding{ID: fmt.Sprint("listed:", p.Head, i), Title: f.Title, Path: f.Path, Line: f.Line, Head: p.Head})
		}
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{r}})
		if d, err := j.s.Why("o/r", 1, j.s.Now); err != nil || len(d.Findings) != tc.findings || !strings.Contains(d.AutofixBlocked, tc.from+" or more serious") {
			t.Errorf("%s: %d findings, %q %v", tc.file, len(d.Findings), d.AutofixBlocked, err)
		}
	}
}

// Where only the checks on GitHub test a fix, a clean review alone never makes
// its commit done. A check that never comes is a person's business.
func TestAFixWaitsForItsChecks(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Autofix: new(true), Merge: new("squash")}}})
	see := func(result string, findings ...Finding) {
		j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: result, Observed: j.s.Now.Add(time.Second), Findings: findings}}})
	}
	step := func(e WorkEvent) {
		e.Target, e.Host = p.Target, "studio"
		if e.Action != "claim" {
			e.Receipt = j.s.Jobs[p.Key()].Work.Receipt
		}
		j.record(Event{Work: &e})
	}
	skipped := []Check{{Name: "deploy", State: "pass", PassReason: "skipped"}}
	p.Checks = skipped
	see("findings", Finding{ID: "review:1", Title: "bug", Head: p.Head})
	step(WorkEvent{Action: "claim", Runner: "codex"})
	step(WorkEvent{Action: "start"})
	step(WorkEvent{Action: "bind"})
	commit, clean := strings.Repeat("f", 40), false
	step(WorkEvent{Action: "finished", Commit: commit, Dirty: &clean})
	grant := WorkEvent{Target: p.Target, Host: "studio", Receipt: j.s.Jobs[p.Key()].Work.Receipt, Action: "begin_publish", Commit: commit, NeedsChecks: true}
	j.refuses(Event{Work: &grant}, "has no checks on GitHub")
	p.Checks = []Check{{Name: "test", State: "pass"}}
	see("findings", Finding{ID: "review:1", Title: "bug", Head: p.Head})
	if err := j.s.checkWork(grant, j.s.Now, 29); err == nil {
		t.Fatal("an older journal knows no such grant")
	}
	j.record(Event{Work: &grant})

	old := p.Target
	p.Head, p.Checks = commit, skipped
	see("clean")
	j.record(Event{Work: &WorkEvent{Target: old, Host: "studio", Receipt: grant.Receipt, Action: "ack"}})
	decide := func(want, turn string, after time.Duration) {
		t.Helper()
		for i, s := range j.both() {
			now := s.Now.Add(after)
			d, err := s.Why("o/r", 1, now)
			if got := s.Turn(d, now); err != nil || d.Action != want || got.Code != turn {
				t.Fatalf("%d: %s (%s), %s %q, %v", i, d.Action, d.Reason, got.Code, got.Reason, err)
			}
			if _, err := s.CheckMerge(Merge{Target: p.Target, Base: "main", Method: "squash"}, now); (err == nil) != (want == "done") {
				t.Fatalf("%d: merges: %v", i, err)
			}
		}
	}
	decide("wait", "checks_running", time.Minute)
	decide("blocked", "merge_blocked", time.Hour)
	p.Merge, p.Reason = "wait", "waiting for CI: test" // which is required, and never began
	see("clean")
	decide("wait", "checks_running", time.Minute)
	decide("blocked", "merge_blocked", time.Hour)
	p.Merge, p.Reason = "ready", ""
	see("clean")
	j.s.Jobs[p.Key()].Work, j.s.Jobs[p.Key()].fixes = nil, nil // however long ago it was, or on whichever pull request
	decide("blocked", "merge_blocked", time.Hour)
	// Another one with the same commit, where a check ran. And then a check here
	// that began, but was skipped in the end.
	other := p
	other.PR, other.Branch, other.Checks = 2, "copy", []Check{{Name: "test", State: "pass"}}
	j.record(Event{Pull: &other, Snapshot: true})
	p.Merge, p.Checks = "wait", []Check{{Name: "test", State: "pending"}}
	see("clean")
	p.Merge, p.Checks = "ready", skipped
	see("clean")
	decide("blocked", "merge_blocked", time.Hour)
	// However long ago it was, as long as the pull request is open.
	j.s.untested["old"], j.s.untested["gone"] = UntestedFix{Granted: j.s.Now}, UntestedFix{Granted: j.s.Now.Add(-2 * keepUntested)}
	j.s.untested[commit] = UntestedFix{Granted: j.s.Now.Add(-2 * keepUntested), Seen: j.s.Now.Add(-2 * keepUntested)}
	j.s.grantUntested("new")
	if _, kept := j.s.untested[commit]; !kept || len(j.s.untested) != 3 {
		t.Fatal(j.s.untested)
	}
	delete(j.s.untested, "old")
	delete(j.s.untested, "new")
	p.Checks = []Check{{Name: "test", State: "pass"}}
	see("clean")
	decide("done", "auto_merge", time.Minute)
}
