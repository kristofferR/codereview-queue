//go:build linux || darwin

package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

func TestFixerFleetAllowlist(t *testing.T) {
	dir := t.TempDir()
	const entry = `{"repo":"O/r","provider":"fixture","model":"test","effort":"high","prs":[1,3],"instructions":" Use bun. "}`
	const good = `{"interval":"10s","concurrency":4,"models":[{"name":"gpt-6.2-sol","provider":"fixture","efforts":["low","high"]},{"name":"test","provider":"fixture"}],"max_attempts":3,"repos":[` + entry + `]}`
	fleet, err := parseFixerFleet([]byte(good), dir, "host")
	if err != nil {
		t.Fatal(err)
	}
	f := fleet.repos[0]
	if f.instructions != "Use bun." || f.repo != "o/r" || !f.prs[3] || f.prs[2] || f.Runner() != "t3" || f.model.Effort != "high" || f.validator != "" || fleet.concurrency != 4 || fleet.interval != 10*time.Second {
		t.Fatal("scope, model or publication default changed", fleet)
	}
	st := fleet.status
	if len(st.Models) != 2 || st.Models[0].Title != "GPT-6.2-Sol" || len(st.Models[0].Efforts) != 2 || st.MaxAttempts != 3 || !st.Logs || st.Entries[0] != (fixerEntry{Repo: "o/r", Provider: "fixture", Model: "test", Effort: "high"}) ||
		st.allows("o/r", v3.Fixes{Model: "gpt-6.2-sol", Effort: "high"}) != nil || st.allows("o/r", v3.Fixes{Effort: "low"}) == nil {
		t.Fatalf("what may be chosen changed: %+v", st)
	}
	for _, change := range [][2]string{
		{entry, ""}, {entry, entry + "," + strings.ToLower(entry)},
		{"Use bun.", strings.Repeat("Use bun. ", 1000)}, {"10s", "500ms"}, {"4", "5"}, {"4", "0"},
		{`"prs"`, `"pr"`}, {`"prs"`, `"prs":[1],"prs"`}, {`"prs"`, `"PRs"`}, {`"prs"`, `"prs":[1],"pr\u017f"`},
		{"[1,3]", "[]"}, {"[1,3]", "null"}, {"[1,3]", "[1,1]"}, {"[1,3]", "[0]"},
		{`"model"`, `"publish":true,"model"`}, {`"model"`, `"runner":"unknown","model"`},
		{`"model"`, `"validate":"/check","model"`}, {`"model":"test"`, `"model":""`},
		{`"high"]`, `"max"]`}, {`"name":"test"`, `"name":"gpt-6.2-sol"`}, {`"name":"test"`, `"name":"--yolo"`}, {`"name":"test"`, `"name":"Model A"`}, {`"max_attempts":3`, `"max_attempts":0`}, {`"max_attempts":3`, `"max_attempts":21`},
	} {
		data := strings.Replace(good, change[0], change[1], 1)
		if _, err := parseFixerFleet([]byte(data), dir, "host"); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
	if err := fixerCommand(t.Context(), dir, []string{"--fleet", "fleet.json", "--check"}, io.Discard); err == nil {
		t.Fatal("relative file accepted")
	}
}

func fleetJob(repo, host string, pr int) v3.Decision {
	p := v3.Pull{Target: v3.Target{Repo: repo, PR: pr, Head: strings.Repeat("a", 40)}, HeadRepo: repo, ManagedHead: true,
		BaseHead: strings.Repeat("b", 40), BaseBranch: "main", DefaultBranch: "main", Branch: "patch", Merge: "fix"}
	return v3.Decision{Action: "fix", Pull: p, PolicyRevision: 1, AutofixHost: host, FixPlan: &v3.FixPlan{}}
}

// mark records w as a claim of this fixer.
func (f fixer) mark(t *testing.T, w v3.Work) string {
	t.Helper()
	path := f.markerPath(w.Receipt)
	if err := reserveFix(path, fixerReceipt{w.Target, w.Host, w.Receipt, f.validatorID, w.Runner}); err != nil {
		t.Fatal(err)
	}
	return path
}

func serveFixerFixture(t *testing.T, dir string, handler http.HandlerFunc) {
	t.Helper()
	listener, err := listenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: handler}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
}

func TestFixerFleetRunnerFence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the codex runner requires Linux")
	}
	dir := t.TempDir()
	data, err := os.ReadFile("../../examples/v3/fixer-fleet.json")
	if err != nil {
		t.Fatal(err)
	}
	fleet, err := parseFixerFleet(data, dir, "host")
	if err != nil || len(fleet.repos) != 2 || fleet.repos[0].Runner() != "codex" || fleet.repos[1].Runner() != "t3" {
		t.Fatal("invalid mixed runner example", err)
	}
	first, second := fleet.repos[1], fleet.repos[0]
	view := snapshot{PolicyRevision: 1, Host: "host", Fixes: []string{first.repo}, Active: []string{first.repo, second.repo},
		Jobs: []v3.Decision{fleetJob(first.repo, "host", 7), fleetJob(second.repo, "host", 12)}}
	view.Jobs[1].Findings = []v3.Finding{{ID: "thread:1", Path: "main.go", Title: "fix"}}
	if b := fleet.selectJobs(view, nil); len(b.jobs) != 1 || b.jobs[0].Pull.Repo != first.repo || len(b.problems) != 1 || !strings.Contains(b.problems[0].Problem, "crq repos add "+second.repo+" --autofix") {
		t.Fatal("fixed a repository where it is off", b)
	}
	view.Fixes, view.Host = view.Active, "elsewhere"
	if b := fleet.selectJobs(view, nil); len(b.jobs) != 0 || len(b.problems) != 2 || !strings.Contains(b.problems[0].Problem, "elsewhere") {
		t.Fatal("claimed for another machine", b)
	}
	view.Host = "host"
	second.prs[6] = true
	unlocated := fleetJob(second.repo, "host", 6)
	view.Jobs = append([]v3.Decision{unlocated}, view.Jobs...)
	b := fleet.selectJobs(view, nil)
	if len(b.jobs) != 2 || len(b.problems) != 1 || b.problems[0].PR != 6 {
		t.Fatal(b)
	}
	serveFixerFixture(t, dir, func(w http.ResponseWriter, r *http.Request) {
		var e v3.WorkEvent
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil || e.Action != "auto_claim" || e.Repo != second.repo || e.Runner != "codex" {
			t.Errorf("incorrect claim: %v %+v", err, e)
		}
		http.Error(w, "stop before launch", http.StatusConflict)
	})
	for _, d := range b.jobs {
		if d.Pull.Repo == second.repo {
			if err := second.process(t.Context(), d, &fixResult{}); err == nil || !strings.Contains(err.Error(), "stop before launch") {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatal("missing codex job")
}

func TestFixerFleetPropagationDisabled(t *testing.T) {
	f := fixer{repo: "o/a", dir: t.TempDir(), host: "host", propagate: true, prs: map[int]bool{1: true, 2: true, 3: true}}
	fleet := fixerFleet{concurrency: 2, repos: []fixer{f}}
	view := snapshot{PolicyRevision: 1, Host: f.host, Fixes: []string{f.repo}, Active: []string{f.repo},
		Jobs: []v3.Decision{fleetJob(f.repo, f.host, 1), fleetJob(f.repo, f.host, 2), fleetJob(f.repo, f.host, 3)}}
	d := &view.Jobs[0]
	d.Work = &v3.WorkStatus{Work: v3.Work{Target: d.Pull.Target, Receipt: 5, Host: f.host, Runner: "t3", Phase: "question"}}
	f.mark(t, d.Work.Work)
	view.Jobs[2].Pull.Behind = true
	view.Jobs[2].AutofixBlocked = "behind"
	q := fleet.candidates(view, nil)[0]
	if len(q.resume) != 1 || q.resume[0].Pull.PR != 1 || len(q.launch) != 1 || q.launch[0].Pull.PR != 2 {
		t.Fatalf("ordinary work lost when stack permission was withdrawn: %d resumes, %d launches", len(q.resume), len(q.launch))
	}
}

func TestMismatchedDependencyInputsDoNotStarveFleet(t *testing.T) {
	f := fixer{repo: "o/a", host: "host", dir: t.TempDir()}
	first := fleetJob(f.repo, f.host, 1)
	fleet := fixerFleet{repos: []fixer{f}, concurrency: 1, inputMismatch: map[string]fixResult{
		first.Pull.Key(): {Repo: f.repo, PR: 1, Phase: "manual_review", skippedHead: first.Pull.Head},
	}}
	view := snapshot{PolicyRevision: 1, Active: []string{f.repo}, Fixes: []string{f.repo}, Host: f.host,
		Jobs: []v3.Decision{first, fleetJob(f.repo, f.host, 2)}}
	if got := fleet.selectJobs(view, nil); len(got.jobs) != 1 || got.jobs[0].Pull.PR != 2 || len(got.problems) != 1 || got.problems[0].PR != 1 {
		t.Fatal("first PR consumed another slot", got)
	}
	view.Jobs[0].Pull.Head = strings.Repeat("c", 40)
	if got := fleet.selectJobs(view, nil); len(got.jobs) != 1 || got.jobs[0].Pull.PR != 1 || len(got.problems) != 0 {
		t.Fatal("new commit did not get its own check", got)
	}
}

func TestFixerFleetFairRefillAndRecovery(t *testing.T) {
	dir := t.TempDir()
	fleet := fixerFleet{concurrency: 2}
	// Another repository's rules changed last, which is none of their business.
	view := snapshot{PolicyRevision: 2, Host: "host", Fixes: []string{"o/a", "o/b", "o/c"}, Active: []string{"o/a", "o/b", "o/c"}}
	for _, repo := range view.Active {
		fleet.repos = append(fleet.repos, fixer{repo: repo, dir: dir, host: "host"})
		view.Jobs = append(view.Jobs, fleetJob(repo, "host", 1), fleetJob(repo, "host", 2))
	}
	check := func(active map[string]bool, want ...string) {
		t.Helper()
		b := fleet.selectJobs(view, active)
		var got []string
		for _, d := range b.jobs {
			got = append(got, d.Pull.Key())
		}
		if len(b.problems) > 0 || !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v, problems %v", got, want, b.problems)
		}
	}
	check(nil, "o/a#1", "o/b#1")
	check(map[string]bool{"o/a#1": true}, "o/c#1")
	d := &view.Jobs[0]
	d.Work = &v3.WorkStatus{Work: v3.Work{Target: d.Pull.Target, Receipt: 5, Host: "host", Runner: "t3", Phase: "question"}}
	fleet.repos[0].mark(t, d.Work.Work)
	check(nil, "o/a#1", "o/b#1")
	d.Work.Phase = "recovery"
	check(nil, "o/c#1", "o/a#1")
	// A different runner still owns one slot. Do not adopt that receipt.
	d.Work.Runner, d.Work.Receipt = "codex", 6
	check(nil, "o/b#1")
	check(nil, "o/c#1")
	fleet.concurrency = 1
	check(nil)
	d.Work.Phase = "claimed"
	d.Work.Expired = true
	check(nil, "o/a#2") // nobody works on it, but it is not this fixer's
}

func TestFixerReportsUnboundSources(t *testing.T) {
	dir := t.TempDir()
	f := fixer{dir: dir, repo: "o/r", host: "host", runner: "codex"}
	fleet := fixerFleet{dir: dir, repos: []fixer{f}, concurrency: 1}
	c, _ := startWith(t, dir, func(c *control) {
		c.host = f.host
	})
	cli(t, dir, "rule", "set", "gate", f.repo, "--require", "codex")
	p := fleetJob(f.repo, f.host, 1).Pull
	p.Threads = map[string]bool{"thread:1": false}
	req := v3.Request{Target: p.Target, Reviewer: "codex"}
	seen := v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{
		{Request: req, Result: "clean", Observed: time.Now().UTC()},
		{Request: req, Result: "findings", Unbound: true, Body: "private evidence", Observed: time.Now().UTC(),
			Findings: []v3.Finding{{ID: "thread:1", Path: "main.go", Title: "stale"}}},
	}}
	for _, e := range []v3.Event{{Repo: &v3.RepoRecord{Repo: f.repo, Options: v3.Options{Autofix: new(true)}}}, seen} {
		if err := c.store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	view, err := fleet.overview(t.Context())
	if err != nil || len(view.Jobs) != 1 || len(view.Jobs[0].FixEvidence) != 0 {
		t.Fatal("unexpected overview", view, err)
	}
	view.Active, view.Fixes = []string{f.repo}, []string{f.repo}
	b := fleet.selectJobs(view, nil)
	if len(b.jobs) != 0 || len(b.problems) != 1 || b.problems[0].Phase != "manual_review" ||
		!strings.Contains(b.problems[0].Problem, "verified location") {
		t.Fatal("expected source diagnostic before a claim", b, view.Jobs[0].Action, view.Jobs[0].AutofixBlocked)
	}
}

func TestScopedFixerLaunch(t *testing.T) {
	for _, runner := range []string{"t3", "codex"} {
		t.Run(runner, func(t *testing.T) {
			dir := t.TempDir()
			f := fixer{dir: dir, repo: "o/r", host: "host", runner: runner}
			if err := json.Unmarshal([]byte(`["src/","top.go"]`), &f.coverage); err != nil {
				t.Fatal(err)
			}
			p := fleetJob(f.repo, f.host, 1).Pull
			p.Threads = map[string]bool{"thread:1": false}
			review := func(path string) v3.Event {
				return v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{
					Request: v3.Request{Target: p.Target, Reviewer: "codex"}, Result: "findings", Observed: time.Now().UTC(),
					Findings: []v3.Finding{{ID: "thread:1", Title: "fix this", Path: path}},
				}}}
			}
			c, _ := startWith(t, dir, func(c *control) {
				c.host = f.host
				c.active = &authority{owned: owns(f.repo), check: func(context.Context, v3.Target, bool) error { return nil }}
				var err error
				c.intake, err = intake.New(intake.Config{Repos: []string{f.repo}, WebhookPerHour: 360000},
					func(context.Context, []string, func(string, int)) error { return nil },
					func(context.Context, string, int) error { return c.store.Apply(review("other/one.go")) })
				if err != nil {
					t.Fatal(err)
				}
			})
			cli(t, dir, "rule", "set", "gate", f.repo, "--require", "codex")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			co := coordinator{socket: filepath.Join(dir, "control.sock"), automatic: true, coverage: f.coverage}
			claim := v3.WorkEvent{Action: "claim", Target: p.Target, Host: f.host, Runner: runner}
			for _, e := range []v3.Event{{Repo: &v3.RepoRecord{Repo: f.repo, Options: v3.Options{Autofix: new(true)}}}, review("other/one.go")} {
				if err := c.store.Apply(e); err != nil {
					t.Fatal(err)
				}
			}
			d, err := c.current(f.repo, p.PR)
			if err != nil {
				t.Fatal(err)
			}
			if b := f.candidates([]v3.Decision{d}, nil); len(b.launch) != 0 || len(b.problems) != 1 ||
				b.problems[0].Phase != "manual_review" || !strings.Contains(b.problems[0].Problem, "allowed_paths") {
				t.Fatal("outside profile should not spend a claim", b, d)
			}
			if _, err := co.send(ctx, claim); err == nil || !strings.Contains(err.Error(), "allowed_paths") {
				t.Fatal("stale overview claimed out-of-scope evidence", err)
			}
			if err := c.store.Apply(review("src/one.go")); err != nil {
				t.Fatal(err)
			}
			d, err = co.send(ctx, claim)
			if err != nil {
				t.Fatal("in-scope claim", err)
			}
			co.owner = d.Work.Work
			start := v3.WorkEvent{Action: "start"}
			if runner == "t3" {
				start.ProjectID = "project"
			}
			if _, err := co.send(ctx, start); err == nil || !strings.Contains(err.Error(), "allowed_paths") {
				t.Fatal("launched after a changed location", err)
			}
			d, err = c.current(f.repo, p.PR)
			if err != nil || d.Work.Phase != "claimed" || d.Work.Attempts != 0 {
				t.Fatal("refresh spent an attempt", d.Work, err)
			}
		})
	}
}

// What becomes of a claim after its fixer ended, was restarted or lost an answer.
func TestFixerGoesOnWithItsOwnClaims(t *testing.T) {
	commit := strings.Repeat("c", 40)
	validated := func(d *v3.Decision, path string) {
		d.Work.Commit, d.Work.PublishUntil = commit, time.Now().Add(-time.Minute)
		if err := reserveFix(path+".validated", commit); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, runner, phase string
		change              func(d *v3.Decision, path string)
		only, occupied      int
		due                 bool
		over, problem       string
	}{
		{name: "a local worker of a fixer that is gone", runner: "codex", phase: "running", occupied: 1},
		{name: "and once its claim ran out", runner: "codex", phase: "running", change: func(d *v3.Decision, _ string) { d.Work.Expired = true }, occupied: 1, due: true, over: v3.OutcomeRestarted},
		{name: "claimed a moment ago", runner: "t3", phase: "claimed", occupied: 1},
		{name: "claimed, and never started", runner: "t3", phase: "claimed", change: func(d *v3.Decision, _ string) { d.Work.Expired = true }, due: true, over: v3.OutcomeRestarted},
		{name: "a T3 thread goes on without a fixer", runner: "t3", phase: "running", change: func(d *v3.Decision, _ string) { d.Work.Expired = true }, occupied: 1, due: true},
		{name: "it failed, but nobody settled it", runner: "codex", phase: "failed", change: func(d *v3.Decision, _ string) { d.Work.Outcome = v3.OutcomeWorker }, due: true, over: v3.OutcomeWorker},
		{name: "it failed, and nobody said why", runner: "t3", phase: "failed", due: true, over: v3.OutcomeWorker},
		{name: "somebody stopped its thread in T3", runner: "t3", phase: "canceled"},
		{name: "somebody stopped it here, but it was done", runner: "t3", phase: "finished", change: func(d *v3.Decision, _ string) { d.Work.Commit, d.Work.CancelRequested = commit, true }, due: true, over: "stopped"},
		{name: "somebody stopped it, and it still runs", runner: "t3", phase: "running", change: func(d *v3.Decision, _ string) { d.Work.CancelRequested = true }, occupied: 1, due: true},
		{name: "it found nothing to change", runner: "t3", phase: "finished", due: true, over: v3.OutcomeNothing},
		{name: "it left a mess", runner: "t3", phase: "finished", change: func(d *v3.Decision, _ string) { d.Work.Dirty = true }, due: true, over: v3.OutcomeUnusable},
		{name: "ready to publish", runner: "t3", phase: "finished", change: func(d *v3.Decision, _ string) { d.Work.Commit = commit }, due: true},
		{name: "ready, but read again first", runner: "t3", phase: "finished", change: func(d *v3.Decision, _ string) { d.Work.Commit, d.Unverified, d.Pull.BaseHead = commit, true, commit }},
		{name: "the base moved", runner: "t3", phase: "finished", change: func(d *v3.Decision, _ string) { d.Work.Commit, d.Pull.BaseHead = commit, commit }, due: true, over: v3.OutcomeOutdated},
		{name: "fixes were switched off", runner: "t3", phase: "finished", change: func(d *v3.Decision, _ string) { d.Work.Commit, d.AutofixHost = commit, "" }, due: true, over: v3.OutcomeKept},
		{name: "its file leaves this one out now", runner: "t3", phase: "finished", only: 2, change: func(d *v3.Decision, _ string) { d.Work.Commit = commit }, due: true, over: v3.OutcomeKept},
		{name: "and it may have been pushed before that", runner: "t3", phase: "finished", only: 2, change: validated, due: true},
		{name: "ended while it was validated", runner: "t3", phase: "finished", change: func(d *v3.Decision, path string) {
			d.Work.Commit = commit
			if err := reserveFix(path+".publish", commit); err != nil {
				t.Fatal(err)
			}
		}, due: true, over: v3.OutcomeRestarted},
		{name: "the push was not confirmed", runner: "t3", phase: "finished", change: validated, due: true},
		{name: "nor was it when somebody stopped it", runner: "t3", phase: "finished", change: func(d *v3.Decision, path string) {
			validated(d, path)
			d.Work.CancelRequested = true
		}, due: true},
		{name: "GitHub has more by now", runner: "t3", phase: "finished", change: func(d *v3.Decision, path string) {
			validated(d, path)
			d.Work.Pushed, d.Pull.Head = true, strings.Repeat("d", 40)
		}, due: true, over: "pushed"},
		{name: "GitHub has it", runner: "t3", phase: "finished", change: func(d *v3.Decision, path string) {
			validated(d, path)
			d.Work.Pushed, d.Pull.Head = true, commit
		}, due: true},
		{name: "the rules changed after the grant", runner: "t3", phase: "finished", change: func(d *v3.Decision, path string) {
			validated(d, path)
			d.Work.Pushed, d.Pull.Head = true, commit
			d.Work.PolicyRevision++
		}, problem: "policy changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixer{repo: "o/a", dir: t.TempDir(), host: "host", runner: tc.runner, validator: "/check", validatorID: "checks"}
			if tc.only != 0 {
				f.prs = map[int]bool{tc.only: true}
			}
			d := fleetJob(f.repo, f.host, 1)
			p := d.Pull
			d.Work = &v3.WorkStatus{Work: v3.Work{Target: p.Target, Receipt: 5, Host: f.host, Runner: tc.runner, Phase: tc.phase, PolicyRevision: d.PolicyRevision,
				Branch: p.Branch, BaseBranch: p.BaseBranch, BaseHead: p.BaseHead}}
			path := f.mark(t, d.Work.Work)
			if tc.change != nil {
				tc.change(&d, path)
			}
			next := fleetJob(f.repo, f.host, 2)
			next.Findings = []v3.Finding{{ID: "one", Head: next.Pull.Head, Path: "src.go"}}
			view := snapshot{Jobs: []v3.Decision{d, next}, PolicyRevision: d.PolicyRevision, Active: []string{f.repo}, Host: f.host, Fixes: []string{f.repo}}
			fleet := fixerFleet{repos: []fixer{f}, concurrency: 1}
			q := fleet.candidates(view, nil)[0]
			if q.occupied != tc.occupied || len(q.resume) == 1 != tc.due || len(q.launch) != 1 {
				t.Fatalf("%d occupied, %d to go on with, %d to begin", q.occupied, len(q.resume), len(q.launch))
			}
			if tc.problem == "" && len(q.problems) > 0 || tc.problem != "" && (len(q.problems) != 1 || !strings.Contains(q.problems[0].Problem, tc.problem) || q.problems[0].Receipt != 5) {
				t.Fatal(q.problems)
			}
			want := tc.over
			if want == "stopped" || want == "pushed" {
				want = ""
			}
			if outcome, over, _ := f.over(d); over != (tc.over != "") || over && outcome != want {
				t.Fatal(outcome, over)
			}
			f.validator, f.runner = "", tc.runner
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if due, err := f.due(d); err != nil || due {
				t.Fatal("went on with somebody else's claim", err)
			}
		})
	}
}

// An entry for an owner or for everything covers what no line names, as soon as
// fixes are on there. The most precise entry counts as a whole.
func TestFixerFleetWideEntries(t *testing.T) {
	const entry = `{"repo":%q,"provider":"fixture","model":%q,"publish":true,"validate":"checks"%s}`
	file := func(lines ...string) string { return `{"repos":[` + strings.Join(lines, ",") + `]}` }
	fleet, err := parseFixerFleet([]byte(file(fmt.Sprintf(entry, "*", "every", ""), fmt.Sprintf(entry, "example/app", "named", `,"prs":[2]`), fmt.Sprintf(entry, "Example/*", "owner", ""))), t.TempDir(), "host")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{fmt.Sprintf(entry, "*", "m", `,"prs":[1]`), fmt.Sprintf(entry, "example/*", "m", `,"propagate":true`), fmt.Sprintf(entry, "*/app", "m", ""),
		strings.Replace(fmt.Sprintf(entry, "*", "m", ""), `"checks"`, `"/profile.json"`, 1), strings.Replace(fmt.Sprintf(entry, "*", "m", ""), `true`, `false`, 1)} {
		if _, err := parseFixerFleet([]byte(file(bad)), t.TempDir(), "host"); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	view := snapshot{Fixes: []string{"example/app", "example/site", "other/app"}, Jobs: []v3.Decision{fleetJob("other/off", "host", 1), fleetJob("other/begun", "host", 1)}}
	view.Jobs[1].Work = &v3.WorkStatus{Work: v3.Work{Host: "host", Runner: "t3", Phase: "running"}}
	var got []string
	for _, f := range fleet.covered(view) {
		got = append(got, f.repo+" "+f.model.Name)
	}
	if !slices.Equal(got, []string{"example/site owner", "other/app every", "other/begun every"}) {
		t.Fatal(got)
	}
	fleet.repos = append(fleet.repos, fleet.covered(view)...)
	if again := fleet.covered(view); len(again) != 0 {
		t.Fatal("covered twice", again)
	}
}

// Only a look at GitHub that begins after the grant ended tells that a push
// never arrived. Until then, and without an answer, the claim stays.
func TestLostPush(t *testing.T) {
	commit, other := strings.Repeat("c", 40), strings.Repeat("d", 40)
	for i, tc := range []struct {
		name    string
		ended   bool
		answer  func(d *v3.Decision) bool // false for no answer
		outcome string
		err     string
	}{
		{"it can still arrive", false, func(*v3.Decision) bool { return true }, "", "does not have the push yet"},
		{"GitHub does not answer", true, func(*v3.Decision) bool { return false }, "", "cannot ask GitHub"},
		{"it was not read", true, func(d *v3.Decision) bool { d.Unverified = true; return true }, "", "unconfirmed"},
		{"it never arrived", true, func(*v3.Decision) bool { return true }, v3.OutcomeKept, "does not have the push"},
		{"somebody else pushed", true, func(d *v3.Decision) bool { d.Pull.Head = other; return true }, v3.OutcomeOutdated, "somebody else"},
		{"it did arrive, though somebody stopped it", true, func(d *v3.Decision) bool {
			d.Work.Pushed, d.Work.CancelRequested, d.Pull.Head = true, true, commit
			return true
		}, "", ""},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			f := fixer{repo: "o/a", dir: dir, host: "host", validator: "/check", validatorID: "checks"}
			d := fleetJob(f.repo, f.host, 1)
			until := time.Now().Add(time.Minute)
			if tc.ended {
				until = time.Now().Add(-time.Second)
			}
			d.Work = &v3.WorkStatus{Work: v3.Work{Target: d.Pull.Target, Receipt: 5, Host: f.host, Runner: "t3", Phase: "finished", Commit: commit, PublishUntil: until}}
			if err := reserveFix(f.mark(t, d.Work.Work)+".validated", commit); err != nil {
				t.Fatal(err)
			}
			serveFixerFixture(t, dir, func(w http.ResponseWriter, r *http.Request) {
				answer := d
				work := *d.Work
				answer.Work = &work
				if r.Method != http.MethodPost || r.URL.Path != "/api/refresh" {
					t.Errorf("asked for something else: %s %s", r.Method, r.URL)
				}
				if !tc.answer(&answer) {
					http.Error(w, "GitHub is away", http.StatusServiceUnavailable)
					return
				}
				writeJSON(w, answer)
			})
			// Also if its file leaves this pull request out by now.
			f.prs = map[int]bool{2: true}
			err := f.attempt(t.Context(), &coordinator{socket: filepath.Join(dir, "control.sock"), automatic: true, owner: d.Work.Work}, d, &fixResult{})
			if outcomeOf(err) != tc.outcome || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatal(tc.name, outcomeOf(err), err)
			}
		})
	}
}

// A repository that only a wide entry covers is locked before anything is chosen
// there, and what began until then takes its slot.
func TestWideEntryLooksAgain(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fleet, err := parseFixerFleet([]byte(`{"repos":[{"repo":"*","provider":"fixture","model":"test"}]}`), dir, "host")
	if err != nil {
		t.Fatal(err)
	}
	fleet.once = true
	begun, waiting := fleetJob("o/r", "host", 1), fleetJob("o/r", "host", 2)
	begun.Work = &v3.WorkStatus{Work: v3.Work{Target: begun.Pull.Target, Host: "host", Runner: "t3", Phase: "question", Receipt: 9}}
	reads := 0
	serveFixerFixture(t, dir, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/overview" {
			t.Errorf("began a second fix: %s", r.URL)
		}
		view := snapshot{PolicyRevision: 1, Host: "host", Fixes: []string{"o/r"}, Active: []string{"o/r"}, Jobs: []v3.Decision{waiting}}
		if reads++; reads > 1 {
			view.Jobs = append(view.Jobs, begun)
		}
		writeJSON(w, view)
	})
	if err := fleet.run(t.Context(), io.Discard); err != nil || reads != 2 {
		t.Fatal(reads, err)
	}
}

// A page can only say why a pull request is left alone if the fixer tells.
func TestFixerSaysWhatItLeavesAlone(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fleet, err := parseFixerFleet([]byte(`{"repos":[{"repo":"o/r","provider":"fixture","model":"test"}]}`), dir, "host")
	if err != nil {
		t.Fatal(err)
	}
	fleet.once, fleet.status.File = true, "/etc/fixer.json"
	d := fleetJob("o/r", "host", 1)
	d.FixPlan.Fixes.Model = "unknown"
	serveFixerFixture(t, dir, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, snapshot{Host: "host", Fixes: []string{"o/r"}, Active: []string{"o/r"}, Jobs: []v3.Decision{d}})
	})
	left := func() string {
		_ = fleet.run(t.Context(), io.Discard)
		return (&control{dir: dir}).fixerStatus().Left["o/r#1"]
	}
	if got := left(); !strings.Contains(got, "names no models to choose from") {
		t.Fatal(got)
	}
	d.FixPlan.Fixes.Model = ""
	fleet.repos[0].prs = map[int]bool{2: true}
	if got := left(); got != "the fixer's file leaves this pull request out" {
		t.Fatal(got)
	}
	if q := fleet.candidates(snapshot{Host: "host", Fixes: []string{"o/r"}, Active: []string{"o/r"}, Jobs: []v3.Decision{d}}, nil)[0]; len(q.problems) != 0 || len(q.excluded) != 1 {
		t.Fatal("what the owner of the file wants is no problem", q.problems)
	}
	// Whatever keeps it from telling must not keep it from fixing.
	if err := os.Mkdir(fixerStatusPath(dir)+".new", 0700); err != nil {
		t.Fatal(err)
	}
	was := fleet.status.Left
	if err := fleet.tell(snapshot{}, fixBatch{}); err == nil || len(fleet.status.Left) != len(was) {
		t.Fatal("took a failure for told", err)
	}
	if err := os.Remove(fixerStatusPath(dir) + ".new"); err != nil {
		t.Fatal(err)
	}
	d.Action = "wait"
	if got := left(); got != "" {
		t.Fatal("still says", got)
	}
}

// A fix uses what somebody chose, if the file allows it, and nothing instead.
func TestFixerChoosesTheModel(t *testing.T) {
	fleet, err := parseFixerFleet([]byte(`{"models":[{"name":"luna","provider":"p","efforts":["low"]},{"name":"sol","provider":"p","efforts":["low","high"]},{"name":"opus","provider":"other"}],
		"repos":[{"repo":"o/r","provider":"p","model":"luna","effort":"low"}]}`), t.TempDir(), "host")
	if err != nil {
		t.Fatal(err)
	}
	f, d := fleet.repos[0], fleetJob("o/r", "host", 1)
	for _, tc := range []struct{ model, effort, want string }{
		{"", "", "luna low"}, {"sol", "", "sol "}, {"sol", "high", "sol high"}, {"luna", "", "luna low"}, {"opus", "", ""}, {"", "high", ""}, {"unknown", "", ""},
	} {
		d.FixPlan.Fixes = v3.Fixes{Model: tc.model, Effort: tc.effort}
		m, err := f.choose(d)
		if (err == nil) != (tc.want != "") || err == nil && m.Name+" "+m.Effort != tc.want {
			t.Errorf("%s %s: got %v, %v", tc.model, tc.effort, m, err)
		}
		if q := f.candidates([]v3.Decision{d}, nil); len(q.launch) == 1 != (tc.want != "") || len(q.problems) == 1 != (tc.want == "") {
			t.Errorf("%s %s: %+v", tc.model, tc.effort, q)
		}
	}
	// And after its own failure it waits, longer each time.
	d.FixPlan = &v3.FixPlan{Tries: 2}
	d.Work = &v3.WorkStatus{Work: v3.Work{Target: d.Pull.Target, Host: "host", Runner: "t3", Phase: "failed", Outcome: v3.OutcomeWorker, Acknowledged: true}}
	for minutes, begins := range map[int]bool{9: false, 11: true} {
		d.Work.Updated = time.Now().Add(-time.Duration(minutes) * time.Minute)
		if q := f.candidates([]v3.Decision{d}, nil); len(q.launch) == 1 != begins {
			t.Errorf("%d minutes after the second try: %+v", minutes, q)
		}
	}
}

func TestFixerFleetHostBeforeTransfer(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, name := range []string{"HOME", "XDG_STATE_HOME", "CRQ_V3_DIR"} {
		t.Setenv(name, "")
	}
	writer := filepath.Join(dir, "missing-writer")
	for _, name := range []string{"git", "t3", "validator"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	path := filepath.Join(dir, "fleet.json")
	data := fmt.Sprintf(`{"repos":[{"repo":"O/R","prs":[2,1],"provider":"fake","model":"test","publish":true,"validate":%q}]}`, filepath.Join(dir, "validator"))
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--fleet", path, "--check-host"}
	check := func(want bool) {
		t.Helper()
		var out bytes.Buffer
		err := run(t.Context(), append([]string{"fixer"}, args...), nil, &out)
		var got struct {
			Passed bool            `json:"host_checks_passed"`
			Repos  []fixerHostRepo `json:"repos"`
		}
		if (err == nil) != want || json.Unmarshal(out.Bytes(), &got) != nil || got.Passed != want ||
			len(got.Repos) != 1 || got.Repos[0].Repo != "o/r" || !slices.Equal(got.Repos[0].PRs, []int{1, 2}) ||
			len(got.Repos[0].ValidatorSHA256) != 64 || strings.Contains(out.String(), dir) || !got.Repos[0].Publish || (len(got.Repos[0].Problems) == 0) != want ||
			strings.Contains(out.String(), `"ready"`) || strings.Contains(out.String(), `"eligible"`) {
			t.Fatalf("unexpected host-only report: %v %s", err, out.String())
		}
	}
	check(true)
	if err := run(t.Context(), append([]string{"--dir", writer, "fixer"}, args...), nil, io.Discard); err != nil {
		t.Fatal("host check used a missing writer directory", err)
	}
	for _, cmd := range [][]string{
		{"fixer", "--fleet", path, "--check"},
		{"fixer", "--fleet", path, "--once"},
		{"fixer", "o/r", "--once", "--provider", "fake", "--model", "test"},
		{"review", "audit", "o/r", "1", "--id", "test", "--head", "abc", "--source", ".", "--check"},
	} {
		if err := run(t.Context(), cmd, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "CRQ_DIR") && !errors.Is(err, errElsewhere) {
			t.Fatal("writer command lacks directory guard", cmd, err)
		}
	}
	if err := os.Remove(filepath.Join(dir, "t3")); err != nil {
		t.Fatal(err)
	}
	check(false)
	for _, mode := range []string{"--check", "--once"} {
		if err := fixerCommand(t.Context(), writer, append(args, mode), io.Discard); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Fatal("ambiguous check mode", mode, err)
		}
	}
	if _, err := os.Stat(writer); !os.IsNotExist(err) {
		t.Fatal("host check created a writer directory", err)
	}
}

// Neither blocked claim may prevent the other repository from reaching
// the writer. Unexpected commands fail here, before any external process.
func TestFixerFleetCheckAndSharedLocks(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rawHost, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	host := strings.ToLower(rawHost)
	for _, name := range []string{"git", "t3", "validate"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 1\n", filepath.Join(dir, "ran"))), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := fmt.Sprintf(`{"concurrency":2,"repos":[
        {"repo":"o/a","prs":[2],"provider":"fake","model":"test","publish":true,"validate":%q},
        {"repo":"o/b","provider":"fake","model":"test"}]}`, filepath.Join(dir, "validate"))
	path := filepath.Join(dir, "fleet.json")
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	view := snapshot{PolicyRevision: 1, Host: host, Fixes: []string{"o/a", "o/b", "o/c"}, Active: []string{"o/a", "o/b", "o/c"},
		Jobs: []v3.Decision{fleetJob("o/c", host, 1), fleetJob("o/a", host, 1), fleetJob("o/a", host, 2), fleetJob("o/b", host, 2), fleetJob("o/b", host, 3)}}
	var reads atomic.Int32
	claims := make(chan v3.WorkEvent, 8)
	release := make(chan struct{})
	serveFixerFixture(t, dir, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/overview":
			reads.Add(1)
			json.NewEncoder(w).Encode(view)
		case "POST /api/work":
			var e v3.WorkEvent
			if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
				t.Error(err)
			}
			claims <- e
			select {
			case <-release:
			case <-r.Context().Done():
			}
			http.Error(w, "simulated interrupted claim", http.StatusConflict)
		default:
			t.Errorf("unexpected request %v", r.URL)
			http.NotFound(w, r)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	args := []string{"--fleet", path, "--once"}
	check := func(ready bool) {
		t.Helper()
		var b bytes.Buffer
		err := fixerCommand(ctx, dir, append(args, "--check"), &b)
		var got fixerReadiness
		if (err == nil) != ready || json.Unmarshal(b.Bytes(), &got) != nil || got.Ready != ready || len(got.Repos) != 2 ||
			!got.Repos[0].Publish || got.Repos[1].Publish || got.Repos[0].Eligible != 1 || got.Repos[1].Eligible != 2 {
			t.Fatalf("invalid read-only report: %v %s", err, b.String())
		}
		if !ready && !strings.Contains(b.String(), "already has a fixer") {
			t.Fatal("undetected lock", got)
		}
	}
	check(true)
	locks, _ := filepath.Glob(filepath.Join(dir, "fixer-*"))
	if len(locks) != 0 || len(claims) != 0 || reads.Load() != 1 {
		t.Fatal("check created files, requested work or fetched more than once", locks)
	}
	done := make(chan error, 1)
	go func() { done <- fixerCommand(ctx, dir, args, io.Discard) }()
	var got []string
	for range 2 {
		select {
		case e := <-claims:
			if e.Action != "auto_claim" || e.Runner != "t3" || e.Host != host {
				t.Fatal(e)
			}
			got = append(got, e.Key())
		case err := <-done:
			t.Fatal("stopped before claims", err)
		case <-ctx.Done():
			t.Fatal("one repository stalled the other")
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"o/a#2", "o/b#2"}) || reads.Load() != 2 {
		t.Fatalf("crossed allowlist or read each repo separately: %v (%d views)", got, reads.Load())
	}
	if err := fixerCommand(ctx, dir, []string{"o/b", "--once", "--provider", "fake", "--model", "test"}, io.Discard); err == nil || !strings.Contains(err.Error(), "already has a fixer") {
		t.Fatal(err)
	}
	explicit := []string{"O/B", "3", "--head", view.Jobs[4].Pull.Head, "--source", dir, "--provider", "fake", "--model", "test"}
	if err := fixCommand(ctx, dir, explicit, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "already has a fixer") {
		t.Fatal("explicit launch bypassed fleet limit", err)
	}
	check(false)
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "o/a#2") || !strings.Contains(err.Error(), "o/b#2") {
		t.Fatal(err)
	}
	check(true)
	if _, err := os.Stat(filepath.Join(dir, "ran")); !os.IsNotExist(err) || len(claims) > 0 || reads.Load() != 4 {
		t.Fatal("unexpected execution, extra reads or extra claims", err, reads.Load())
	}
}
