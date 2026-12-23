//go:build linux || darwin

package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

func TestFixerOwnsOneLoopPerRepo(t *testing.T) {
	dir := t.TempDir()
	start(t, dir)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	reader, writer := io.Pipe()
	defer reader.Close()
	args := []string{"o/r", "--provider", "local-test", "--model", "test"}
	done := make(chan error, 1)
	go func() {
		defer writer.Close()
		done <- fixerCommand(ctx, dir, args, writer)
	}()
	// The first scan is disabled. The loop retains its reservation across
	// scans, even when another process requests just one batch.
	var first fixResult
	if err := json.NewDecoder(reader).Decode(&first); err != nil || !strings.Contains(first.Problem, "does not review") {
		t.Fatal(first, err)
	}
	once := func() error { return fixerCommand(t.Context(), dir, append(args, "--once"), io.Discard) }
	if err := once(); err == nil || !strings.Contains(err.Error(), "already has a fixer") {
		t.Fatal("second process crossed the concurrency limit", err)
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal("loop did not stop", err)
	}
	if err := once(); err == nil || !strings.Contains(err.Error(), "does not review") {
		t.Fatal("reservation survived coordinator shutdown", err)
	}
}

func TestFixerRespectsScopeAndReservesCapacity(t *testing.T) {
	f := fixer{dir: t.TempDir(), repo: "o/r", host: "local", prs: map[int]bool{2: true, 3: true}}
	fleet := fixerFleet{repos: []fixer{f}, concurrency: 2}
	selectJobs := func(jobs ...v3.Decision) fixBatch {
		return fleet.selectJobs(snapshot{Jobs: jobs, PolicyRevision: 1, Host: f.host, Active: []string{f.repo}, Fixes: []string{f.repo}}, nil)
	}
	job := func(pr int) v3.Decision {
		p := v3.Pull{Target: v3.Target{Repo: f.repo, PR: pr, Head: strings.Repeat("a", 40)}, HeadRepo: f.repo, ManagedHead: true,
			BaseHead: strings.Repeat("b", 40), BaseBranch: "main", DefaultBranch: "main", Branch: "fix", Merge: "fix"}
		return v3.Decision{Action: "fix", Pull: p, PolicyRevision: 1, AutofixHost: f.host, FixPlan: &v3.FixPlan{}}
	}
	first, second, third := job(1), job(2), job(3)
	first.Work = &v3.WorkStatus{Work: v3.Work{Target: first.Pull.Target, Host: f.host, Receipt: 7, Runner: "t3", Phase: "recovery"}}
	selected := func(jobs ...v3.Decision) []v3.Decision {
		t.Helper()
		batch := selectJobs(jobs...)
		if len(batch.problems) != 0 {
			t.Fatal(batch.problems)
		}
		return batch.jobs
	}
	if got := selected(first, second, third); len(got) != 1 || got[0].Pull.PR != 2 {
		t.Fatal("did not reserve a slot for an existing out-of-scope worker", got)
	}
	// One damaged record must not discard the other eligible job in the same scan.
	broken := job(4)
	broken.Work = &v3.WorkStatus{Work: v3.Work{Target: broken.Pull.Target, Host: f.host, Runner: "t3", Receipt: 8, Phase: "finished"}}
	f.prs[4] = true
	if err := os.WriteFile(f.markerPath(8), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	batch := selectJobs(broken, third)
	if len(batch.jobs) != 1 || batch.jobs[0].Pull.PR != 3 || len(batch.problems) != 1 || batch.problems[0].Receipt != 8 {
		t.Fatal("marker failures were not scoped to their PRs", batch)
	}
	published := third
	prior := published.Pull.Target
	prior.Head = strings.Repeat("c", 40)
	published.Work = &v3.WorkStatus{Work: v3.Work{Target: prior, Runner: "t3", Phase: "finished", Pushed: true, Acknowledged: true, Commit: published.Pull.Head}}
	published.Reviewers = []v3.ReviewerStatus{{AnsweredHead: prior.Head}}
	if got := selected(published); len(got) != 0 {
		t.Fatal("fixer spent another attempt before a review of its own publication")
	}
	published.Reviewers[0].AnsweredHead = published.Pull.Head
	if got := selected(published); len(got) != 1 {
		t.Fatal("fixer ignored review evidence from the new head")
	}
	for _, mutate := range []func(*v3.Decision){
		func(d *v3.Decision) { d.Pull.HeadRepo = "fork/r" },
		func(d *v3.Decision) { d.Pull.ReviewBlocked = true },
		func(d *v3.Decision) { d.Pull.ManagedHead = false },
		func(d *v3.Decision) { d.Pull.Branch = "main" },
		func(d *v3.Decision) { d.Pull.BaseHead = "" },
		func(d *v3.Decision) { d.Pull.Merge = "wait" },
		func(d *v3.Decision) { d.Pull.Checks = []v3.Check{{State: "pending"}} },
		func(d *v3.Decision) { d.AutofixHost = "other" },
		func(d *v3.Decision) { d.Findings = []v3.Finding{{ID: "thread-reply:42"}} },
		func(d *v3.Decision) { d.Unverified = true },
		func(d *v3.Decision) {
			d.Work = &v3.WorkStatus{Work: v3.Work{Target: d.Pull.Target, Receipt: 9, Runner: "t3", Phase: "running", Host: f.host}}
		},
	} {
		d := third
		mutate(&d)
		if got := selected(d); len(got) != 0 {
			t.Fatalf("offered ineligible job %+v", d)
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--prs", ""}, "positive PR number"},
		{[]string{"--prs", "0"}, "positive PR number"},
		{[]string{"--concurrency", "5"}, "concurrency 1 to 4"},
		{[]string{"--publish"}, "requires both --publish and --validate"},
		{[]string{"--validate", "./check", "--publish"}, "absolute executable path"},
	} {
		if err := fixerCommand(t.Context(), f.dir, append([]string{f.repo, "--provider", "fake", "--model", "fake", "--once"}, tc.args...), io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("flags %q expected %q, got %v", tc.args, tc.want, err)
		}
	}
}

func TestFixerResume(t *testing.T) {
	for _, mode := range []string{"sent", "unsent", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			testAutomaticFix(t, mode)
		})
	}
}

func testAutomaticFix(t *testing.T, mode string) {
	dir := t.TempDir()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GH_CONFIG_DIR", dir)
	t.Setenv("GH_TOKEN", "fixture")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "GIT_ALLOW_PROTOCOL=file", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git("init", "-q", "--bare", "remote.git")
	git("init", "-q", "source")
	git("-C", "source", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "fixture")
	git("--git-dir=remote.git", "fetch", "-q", "./source", "HEAD:refs/heads/patch")
	head := git("--git-dir=remote.git", "rev-parse", "refs/heads/patch")
	script := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -e\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A disconnected push can still update the remote. The next pass must
	// wait for independent observation and must never repeat that push.
	script("git", fmt.Sprintf(`protocol="$GIT_ALLOW_PROTOCOL"
export GIT_ALLOW_PROTOCOL=file
if test "$protocol" = https; then
    case " $* " in *" push "*) echo push >> "$HOME/actions"; if test %t = true; then exit 25; fi;; esac
    %q -c %q "$@"
    case " $* " in *" push "*) exit 25;; esac
    exit 0
fi
exec %q "$@"
`, mode == "unsent", realGit, "url.file://"+filepath.Join(dir, "remote.git")+".insteadOf=https://github.com/o/r.git", realGit))
	script("t3", `test -z "$GH_TOKEN$GITHUB_TOKEN"
case "$1 $2" in
 "project add") echo "Added project project ($4) at $5." ;;
 "thread start")
    echo start >> "$HOME/actions"
    echo "$5" > ../title
    cat > ../prompt
    echo fix > change
    git add change
    git -c user.name=Test -c user.email=test@example.invalid commit -qm "fix: address the fixture"
    echo '{}' ;;
 "thread list")
    state='"status":"running"'
    if test -e "$HOME/answered"; then state='"status":"completed","latestRunId":"run"'; fi
    printf '[{"threadId":"mcp:thread","projectId":"project","title":"%s",%s}]' "$(cat ../title)" "$state" ;;
 "thread show")
    if test -e "$HOME/answered"; then
        # T3 keeps the program of a session open for a while.
        if test -e "$HOME/lingers"; then rm "$HOME/lingers"; sleep 3 >/dev/null 2>&1 & fi
        echo '{"thread":{"threadId":"mcp:thread","projectId":"project","status":"completed","latestRunId":"run"}}'
    else
        echo '{"thread":{"threadId":"mcp:thread","projectId":"project","status":"running","pendingRequestCount":1}}'
    fi ;;
 *) exit 1 ;;
esac
`)
	script("validate", fmt.Sprintf(`test -z "$GH_TOKEN$GITHUB_TOKEN"
echo validate >> %q
test "$(cat change)" = fix
echo looks good
test %t = false
`, filepath.Join(dir, "actions"), mode == "invalid"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: head}, Branch: "patch", BaseBranch: "main", DefaultBranch: "main", BaseHead: strings.Repeat("b", 40), ManagedHead: true, HeadRepo: "o/r", Merge: "fix", Reason: "fixture CI failure", Checks: []v3.Check{{Name: "CI", State: "fail"}}}
	before := v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: v3.Request{Target: p.Target, Reviewer: "codex"}, Result: "clean", Observed: time.Now().UTC()}}}
	observe := func(c *control) error {
		current, err := os.ReadFile(filepath.Join(dir, "remote.git", "refs", "heads", "patch"))
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(current)) == head {
			return c.store.Apply(before)
		}
		next := p
		next.Head, next.Merge = strings.TrimSpace(string(current)), "wait"
		next.Checks = []v3.Check{{Name: "CI", State: "pending"}}
		return c.store.Apply(v3.Event{Pull: &next, Snapshot: true})
	}
	writer := func(active bool) (*control, func()) {
		return startWith(t, dir, func(c *control) {
			if active {
				c.active = &authority{owned: owns(p.Repo), check: func(context.Context, v3.Target, bool) error { return nil },
					reviewer: func(context.Context, v3.Command) error { return errors.New("this test asks nobody") }}
			}
			c.intake, err = intake.New(intake.Config{Repos: []string{p.Repo}, WebhookPerHour: 360000},
				func(context.Context, []string, func(string, int)) error { return nil },
				func(context.Context, string, int) error { return observe(c) })
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	c, stop := writer(false)
	for _, e := range []v3.Event{
		{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "gate", Scope: v3.Scope{Repo: p.Repo}, Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}},
		{Repo: &v3.RepoRecord{Repo: p.Repo, Options: v3.Options{Autofix: new(true), FixAttempts: new(2)}}},
	} {
		if err := c.store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.intake.Refresh(t.Context(), p.Repo, p.PR); err != nil {
		t.Fatal(err)
	}
	args := []string{"o/r", "--provider", "local-test", "--model", "test", "--once", "--publish", "--validate", filepath.Join(dir, "validate")}
	if mode == "sent" {
		path := filepath.Join(dir, "fleet.json")
		config := fmt.Sprintf(`{"repos":[{"repo":"o/r","prs":[1],"provider":"local-test","model":"test","publish":true,"validate":%q}]}`, filepath.Join(dir, "validate"))
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		args = []string{"--fleet", path, "--once"}
	}
	once := func(problem string) fixResult {
		t.Helper()
		var b bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		err := run(ctx, append([]string{"--dir", dir, "fixer"}, args...), nil, &b)
		if (err == nil) != (problem == "") || err != nil && !strings.Contains(err.Error(), problem) {
			t.Fatalf("expected %q, got %v %s", problem, err, b.String())
		}
		var result fixResult
		if err := json.Unmarshal(b.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	once("does not review")
	stop()
	c, stop = writer(true)
	if err := c.intake.Refresh(t.Context(), p.Repo, p.PR); err != nil {
		t.Fatal(err)
	}
	r := once("launch identity unconfirmed")
	stop()
	c, _ = writer(true)
	if err := c.intake.Refresh(t.Context(), p.Repo, p.PR); err != nil {
		t.Fatal(err)
	}
	if got := once(""); got.Receipt != r.Receipt || got.Phase != "question" {
		t.Fatal("lost the original thread", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "answered"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if mode == "sent" {
		if err := os.WriteFile(filepath.Join(dir, "lingers"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "invalid" {
		once("validation failed")
	} else {
		once("push was not confirmed")
	}
	// No discovery sweep has happened. The fixer must request an independent
	// read for a lost push reply, never a second push.
	phase := "published"
	actions := "start\nvalidate\npush\n"
	if mode == "invalid" {
		phase, actions = "idle", "start\nvalidate\n"
	} else if mode == "unsent" {
		once("GitHub does not have the push yet")
		phase = ""
	}
	if got := once(map[string]string{"unsent": "GitHub does not have the push yet"}[mode]); mode != "unsent" && got.Phase != phase {
		t.Fatal("unexpected outcome after independent observation", got)
	}
	if mode == "invalid" {
		// It has waited for a while now, and tries for the second and last time.
		pause := fixPause
		fixPause = 0
		defer func() { fixPause = pause }()
		second := once("launch identity unconfirmed")
		if got := once("validation failed"); got.Receipt != second.Receipt || got.Receipt == r.Receipt || got.Phase != v3.OutcomeChecks {
			t.Fatal("expected a second try", got)
		}
		if got := once(""); got.Phase != phase {
			t.Fatal("tried more often than it may", got)
		}
		r, actions = second, actions+actions
	}
	actual, err := os.ReadFile(filepath.Join(dir, "actions"))
	if err != nil || string(actual) != actions {
		t.Fatalf("unexpected side effects %q %v", actual, err)
	}
	d, err := c.current(p.Repo, 1)
	confirmed, tries := mode == "sent", strings.Count(actions, "start")
	if err != nil || d.Work == nil || d.Work.Receipt != r.Receipt || d.Work.Attempts != tries || d.Work.Acknowledged != (mode != "unsent") || d.Work.Pushed != confirmed {
		t.Fatal("incorrect final receipt", d.Work, err)
	}
	if gaveUp := "The fixer tried 2 times. Its commit did not pass the checks."; mode == "invalid" && d.AutofixBlocked != gaveUp {
		t.Fatal(d.AutofixBlocked)
	}
	log, err := os.ReadFile(autofix.LogPath(dir, r.Receipt))
	if err != nil {
		t.Fatal(err)
	}
	text := string(log)
	for _, line := range map[string][]string{
		"sent":    {"This is try 1 of 2.", "The check CI fails.", "T3 thread mcp:thread.", "asks something in T3", "It made the commit", "Running validate", "  looks good", "It passed.", "Pushing it to patch.", "Nobody confirmed the push", "GitHub has it."},
		"unsent":  {"This is try 1 of 2.", "Nobody confirmed the push"},
		"invalid": {"This is try 2 of 2.", "Its commit did not pass the checks.", "  validation failed"},
	}[mode] {
		if !strings.Contains(text, line) {
			t.Errorf("%q is not in the log:\n%s", line, text)
		}
		_, text, _ = strings.Cut(text, line)
	}
	if d.Work.Model != "test" {
		t.Fatal("the journal does not know the model", d.Work.Model)
	}
	_, err = os.Stat(filepath.Join(dir, fmt.Sprintf("fix-%d", r.Receipt), "checkout"))
	if !confirmed && err != nil || confirmed && !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected checkout retention", err)
	}
}

// A worker of this machine goes on while crq serve is restarted, though every
// pull request is read again after that. The fixer then settles what became of it.
func TestLocalWorkerOutlivesTheServer(t *testing.T) {
	dir := t.TempDir()
	p := fleetJob("o/r", "studio", 1).Pull
	p.Threads = map[string]bool{"thread:1": false}
	seen := v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: v3.Request{Target: p.Target, Reviewer: "codex"}, Result: "findings",
		Observed: time.Now().UTC(), Body: "A bug", Findings: []v3.Finding{{ID: "thread:1", Title: "A bug", Path: "main.go"}}}}}
	reads := true
	serve := func() (*control, func()) {
		return startWith(t, dir, func(c *control) {
			c.host, c.dir = "studio", dir
			c.active = &authority{owned: owns("o/r"), check: func(context.Context, v3.Target, bool) error { return nil }}
			var err error
			c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}, WebhookPerHour: 360000},
				func(context.Context, []string, func(string, int)) error { return nil },
				func(context.Context, string, int) error {
					if !reads {
						return errors.New("GitHub is away")
					}
					return c.store.Apply(seen)
				})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	c, stop := serve()
	for _, e := range []v3.Event{
		{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "gate", Scope: v3.Scope{Repo: "o/r"}, Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}},
		{Repo: &v3.RepoRecord{Repo: "o/r", Options: v3.Options{Autofix: new(true)}}},
		seen,
	} {
		if err := c.store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	f := fixer{dir: dir, repo: "o/r", host: "studio", runner: "codex", model: autofix.Model{Provider: "codex", Name: "sol", Effort: "high"}}
	co := coordinator{socket: filepath.Join(dir, "control.sock"), automatic: true}
	send := func(e v3.WorkEvent) v3.Decision {
		t.Helper()
		d, err := co.send(t.Context(), e)
		if err != nil {
			t.Fatal(err)
		}
		co.owner = d.Work.Work
		return d
	}
	send(claim(p.Target, "studio", "codex", f.model))
	f.mark(t, co.owner)
	var err error
	if co.checkout, err = autofix.Local(dir, co.owner.Receipt); err != nil {
		t.Fatal(err)
	}
	send(v3.WorkEvent{Action: "start"})
	send(v3.WorkEvent{Action: "bind"})
	reads = false
	_, err = co.proposal(t.Context(), func(ctx context.Context) (autofix.Proposal, error) {
		stop()
		time.Sleep(200 * time.Millisecond) // a few heartbeats find nobody
		c, stop = serve()
		time.Sleep(200 * time.Millisecond)
		return autofix.Proposal{}, errors.Join(ctx.Err(), autofix.ErrNoEdits)
	}, 20*time.Millisecond)
	if !errors.Is(err, autofix.ErrNoEdits) || errors.Is(err, context.Canceled) {
		t.Fatal("the restart stopped the worker", err)
	}
	d, err := c.current("o/r", 1)
	if err != nil || d.Work.Phase != "running" || !d.Unverified {
		t.Fatal(d.Work, err)
	}
	var r fixResult
	if err := f.settle(t.Context(), co, outcomeOf(err), nil, &r); err != nil || r.Phase != "" {
		t.Fatal("settled a claim without knowing how it ended", r, err)
	}
	if err := f.settle(t.Context(), co, v3.OutcomeNothing, nil, &r); err != nil || r.Phase != v3.OutcomeNothing {
		t.Fatal(r, err)
	}
	if d, err = c.current("o/r", 1); err != nil || !d.Work.Acknowledged || d.Work.Outcome != v3.OutcomeNothing || d.Work.Effort != "high" {
		t.Fatal(d.Work, err)
	}
}

func TestFixLogsAreTidied(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, now := fixer{dir: dir, repo: "o/r", host: "studio"}, time.Now()
	jobs := []v3.Decision{{Work: &v3.WorkStatus{Work: v3.Work{Receipt: 60}}}}
	left := func(receipt uint64) bool {
		_, err := os.Stat(filepath.Join(dir, fmt.Sprintf("fix-%d", receipt)))
		return err == nil
	}
	if err := tidyFixes(t.Context(), dir, jobs, now); err != nil {
		t.Fatal("there are none yet", err)
	}
	old := now.Add(-keepLogsFor - time.Hour)
	ends := map[uint64]fixEnd{3: {v3.OutcomeKept, true}, 4: {v3.OutcomeChecks, true}, 5: {v3.OutcomeChecks, true}, 50: {v3.OutcomeKept, true}}
	for receipt := uint64(1); receipt <= keepLogs+6; receipt++ {
		f.log(receipt).Say("Fixing")
		record := f.markerPath(receipt)
		err := errors.Join(os.MkdirAll(filepath.Join(dir, fmt.Sprintf("fix-%d", receipt), "checkout"), 0700), os.WriteFile(record, []byte("{}"), 0600))
		if receipt != 2 && receipt != 60 { // which are still open, or were settled by a person
			end, set := ends[receipt]
			if !set {
				end = fixEnd{Outcome: published}
			}
			data, _ := json.Marshal(end)
			err = errors.Join(err, os.WriteFile(record+".done", data, 0600))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{autofix.LogPath(dir, 50), autofix.LogPath(dir, 60), f.markerPath(5) + ".done", f.markerPath(50) + ".done"} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := tidyFixes(t.Context(), dir, jobs, now); err != nil {
		t.Fatal(err)
	}
	for receipt, want := range map[uint64]struct{ log, checkout, record bool }{
		1:            {},                  // more than a hundred since
		2:            {true, true, true},  // nobody said how it ended
		3:            {false, true, true}, // a person has to push it
		4:            {false, true, true}, // it did not pass, and that was today
		5:            {},                  // or two weeks ago
		5 + 1:        {true, false, true}, // the hundredth, and GitHub has all of it
		50:           {false, true, true},
		60:           {true, true, true}, // a thread that has been quiet for long
		keepLogs + 6: {true, false, true},
	} {
		_, logErr := os.Stat(autofix.LogPath(dir, receipt))
		_, recordErr := os.Stat(f.markerPath(receipt))
		if logErr == nil != want.log || left(receipt) != want.checkout || recordErr == nil != want.record {
			t.Errorf("fix %d: log %v, checkout %v, record %v", receipt, logErr == nil, left(receipt), recordErr == nil)
		}
	}
	var out bytes.Buffer
	if err := fixerCommand(t.Context(), dir, []string{"log", "50"}, &out); err == nil || !strings.Contains(err.Error(), "no log of the fix 50") {
		t.Fatal(err)
	}
	go func() {
		log := f.log(2)
		defer log.Close()
		time.Sleep(50 * time.Millisecond)
		log.Say("Still at it")
		f.logDone(2, fixEnd{Outcome: v3.OutcomeNothing})
	}()
	if err := fixerCommand(t.Context(), dir, []string{"log", "2", "--follow"}, &out); err != nil || !strings.Contains(out.String(), "Fixing\n") || !strings.Contains(out.String(), "Still at it\n") {
		t.Fatal(out.String(), err)
	}
}
