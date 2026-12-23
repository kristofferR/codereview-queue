//go:build linux || darwin

package writer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

func TestFixRecoveryThroughWriterRestart(t *testing.T) {
	src, dir := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git: %v: %s", err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "test: create a local fixture", "--allow-empty")
	head := git("rev-parse", "HEAD")
	var err error
	// The fake CLI leaves an unacknowledged launch, then returns a question
	// until the test records an actual interruption.
	script := `#!/bin/sh
set -eu
case "$1 $2" in
 "project add") echo "Added project project ($4) at $5." ;;
 "thread start")
    test ! -e ../title
    echo "$5" > ../title
    cat > ../prompt
    echo '{}' ;;
 "thread list"|"thread show")
    state='"status":"running","pendingRequestCount":1'
    if test -f ../limited; then state='"status":"failed","snoozed":false'; fi
    if test -f ../stopped; then state='"status":"interrupted"'; fi
    thread=$(printf '{"projectId":"project","threadId":"existing","title":"%s",%s}' "$(cat ../title)" "$state")
    if test "$2" = list; then echo "[$thread]"; else echo "{\"thread\":$thread}"; fi ;;
 *) exit 1 ;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "t3"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: head}, Merge: "fix", Reason: "fixture CI failure", ManagedHead: true,
		Conflict: true, Checks: []v3.Check{{ID: "test", Name: "decoder tests", State: "fail"}}}
	event := v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{
		Request: v3.Request{Target: p.Target, Reviewer: "codex"}, Result: "findings", Observed: time.Now().UTC(),
		Body: "The empty string can reach the decoder", Findings: []v3.Finding{{ID: "one", Title: "Check this boundary", Path: "pkg/decode.go", Line: 82}},
	}}}
	var reads atomic.Int32
	c, stop := startWith(t, dir, func(c *control) {
		c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}},
			func(context.Context, []string, func(string, int)) error { return nil },
			func(context.Context, string, int) error {
				reads.Add(1)
				return c.store.Apply(event)
			})
		if err != nil {
			t.Fatal(err)
		}
	})
	cli(t, dir, "rule", "set", "review", "o/r", "--require", "codex")
	if err := c.store.Apply(event); err != nil {
		t.Fatal(err)
	}
	args := []string{"--dir", dir, "autofix", "o/r", "1", "--source", src, "--head", head, "--provider", "codex", "--model", "sample", "--prompt", "-"}
	err = run(t.Context(), args, strings.NewReader("notes for the fixer"), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "launch identity unconfirmed") || reads.Load() != 1 {
		t.Fatalf("expected one verified launch and a lost receipt: reads=%d err=%v", reads.Load(), err)
	}
	stop()
	start(t, dir) // no live intake needed to recover existing work
	var d v3.Decision
	decision := func(args ...string) {
		t.Helper()
		d = v3.Decision{}
		if err := json.Unmarshal([]byte(cli(t, dir, args...)), &d); err != nil || d.Work == nil {
			t.Fatal(err)
		}
		if args[0] == "autofix" && (d.DecisionPacket != nil || len(d.AdvisoryLabels) != 0) {
			t.Fatalf("checkout command %v returned inspection advice: %+v", args, d.Advice)
		}
	}
	decision("status", "o/r", "1")
	if d.Work.Phase != "starting" {
		t.Fatal(d.Work)
	}
	receipt := strconv.FormatUint(d.Work.Receipt, 10)
	if err := run(t.Context(), []string{"--dir", dir, "autofix", "o/r", "1", "--abandon", receipt, "--reason", "timeout"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "unconfirmed T3 launch") {
		t.Fatal("lost launch needs recovery before abandonment", err)
	}
	base := filepath.Join(dir, "fix-"+receipt)
	prompt, err := os.ReadFile(filepath.Join(base, "prompt"))
	if err != nil || !strings.Contains(string(prompt), "notes for the fixer") ||
		!strings.Contains(string(prompt), `"conflict":true`) || !strings.Contains(string(prompt), "decoder tests") ||
		!strings.Contains(string(prompt), "empty string can reach the decoder") ||
		!strings.Contains(string(prompt), `"path":"pkg/decode.go","line":82`) {
		t.Fatalf("stdin prompt: %s %v", prompt, err)
	}
	decision("autofix", "o/r", "1", "--resume", receipt)
	if d.Work.Phase != "question" || d.Work.ThreadID != "existing" || d.Work.Attempts != 1 {
		t.Fatal(d.Work)
	}
	decision("status", "o/r", "1")
	if d.DecisionPacket == nil || d.DecisionPacket.Kind != "worker_question" {
		t.Fatalf("missing inspection advice: %+v", d.Advice)
	}
	decision("autofix", "o/r", "1", "--cancel", receipt)
	if d.Work.Phase != "question" || !d.Work.CancelRequested {
		t.Fatal("request falsely reported cancellation")
	}
	if err := os.WriteFile(filepath.Join(base, "limited"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	decision("autofix", "o/r", "1", "--resume", receipt)
	if d.Work.Phase != "recovery" || d.Action != "blocked" || d.Work.Acknowledged {
		t.Fatal("automatic recovery lost its reservation", d.Work)
	}
	for _, option := range []string{"--ack", "--cleanup"} {
		if err := run(t.Context(), []string{"--dir", dir, "autofix", "o/r", "1", option, receipt}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "automatically resume") {
			t.Fatal("released a recoverable thread", option, err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "stopped"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	decision("autofix", "o/r", "1", "--resume", receipt)
	if d.Work.Phase != "canceled" || d.Work.Acknowledged {
		t.Fatal(d.Work)
	}
	decision("autofix", "o/r", "1", "--ack", receipt)
	if !d.Work.Acknowledged {
		t.Fatal(d.Work)
	}
	decision("autofix", "o/r", "1", "--cleanup", receipt)
	if _, err := os.Stat(filepath.Join(base, "checkout")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup: %v", err)
	}
	if git("rev-parse", "HEAD") != head || git("status", "--porcelain") != "" {
		t.Fatal("source was modified")
	}
}

func TestLaunchRefreshSeesPendingCI(t *testing.T) {
	for _, runner := range []string{"t3", "codex"} {
		t.Run(runner, func(t *testing.T) {
			testLaunchRefresh(t, runner, "pending CI")
		})
	}
}

func TestCodexBindRequiresUnchangedFindings(t *testing.T) {
	testLaunchRefresh(t, "codex", "assignment changed")
}

func testLaunchRefresh(t *testing.T, runner, want string) {
	var changed atomic.Bool
	changed.Store(runner == "t3")
	p := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: strings.Repeat("a", 40)}, ManagedHead: true, Merge: "fix"}
	p.Threads = map[string]bool{"thread:1": false, "thread:2": false}
	seen := v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: v3.Request{Target: p.Target, Reviewer: "codex"}, Result: "findings",
		Observed: time.Now().UTC(), Findings: []v3.Finding{{ID: "thread:1", Title: "fix", Path: "main.go"}, {ID: "thread:2", Title: "other", Path: "check.go"}}}}}
	dir := t.TempDir()
	c, _ := startWith(t, dir, func(c *control) {
		c.host = "local"
		scheduler, err := intake.New(intake.Config{Repos: []string{"o/r"}, WebhookPerHour: 360000},
			func(context.Context, []string, func(string, int)) error { return nil },
			func(context.Context, string, int) error {
				next := p
				if changed.Load() && want == "assignment changed" {
					// The remaining work still qualifies for a fix on this head.
					next.Threads = map[string]bool{"thread:1": true, "thread:2": false}
					remaining := seen.Reviews[0]
					remaining.Findings = remaining.Findings[1:]
					return c.store.Apply(v3.Event{Pull: &next, Snapshot: true, Reviews: []v3.Review{remaining}})
				}
				if changed.Load() {
					next.Checks = []v3.Check{{Name: "test", State: "pending"}}
				}
				return c.store.Apply(v3.Event{Pull: &next, Snapshot: true, Reviews: seen.Reviews})
			})
		if err != nil {
			t.Fatal(err)
		}
		c.intake = scheduler
	})
	cli(t, dir, "rule", "set", "gate", "o/r", "--require", "codex")
	if err := c.store.Apply(seen); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d, err := c.work(ctx, workRequest{WorkEvent: v3.WorkEvent{Target: p.Target, Host: "local", Runner: runner, Action: "claim"}})
	if err != nil || d.Work == nil || d.AutofixHost != "local" {
		t.Fatal(d, err)
	}
	launch := workRequest{WorkEvent: v3.WorkEvent{Target: p.Target, Host: "local", Receipt: d.Work.Receipt, Action: "start"}}
	wantPhase := "claimed"
	if runner == "codex" {
		if _, err := c.work(ctx, launch); err != nil {
			t.Fatal(err)
		}
		changed.Store(true)
		launch.Action, wantPhase = "bind", "starting"
	} else {
		launch.ProjectID = "test"
	}
	_, err = c.work(ctx, launch)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("expected launch to stop on %q, got %v", want, err)
	}
	d, err = c.decision(ctx, p.Repo, p.PR, false)
	if err != nil || d.Work.Phase != wantPhase || d.Work.MayStart || d.Work.Attempts != 0 {
		t.Fatal("a rejected launch spent an attempt", d.Work, err)
	}
}

func TestFixLaunchDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	start(t, dir)
	for _, op := range []string{"claim", "start"} {
		body := fmt.Sprintf(`{"repo":"o/r","pr":1,"head":"a","host":"test","action":"%s","runner":"t3"}`, op)
		if err := run(t.Context(), []string{"--dir", dir, "work", body}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "is off") {
			t.Fatal(err)
		}
	}
}

// What the reviewers wrote and this machine's own file are checked with the
// claim, in the same step, because both can change after a fixer has looked.
func TestAutomaticClaimAsksThisMachine(t *testing.T) {
	dir := t.TempDir()
	p := fleetJob("o/r", "studio", 1).Pull
	req := v3.Request{Target: p.Target, Reviewer: "codex"}
	p.Threads = map[string]bool{"thread:1": false}
	seen := v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: req, Result: "findings", Observed: time.Now().UTC(),
		Body: "![P3 Badge](https://img.shields.io/badge/P3-green) A nit", Findings: []v3.Finding{{ID: "thread:1", Title: "A nit", Path: "main.go"}}}}}
	c, _ := startWith(t, dir, func(c *control) {
		c.host, c.dir = "studio", dir
		c.active = &authority{owned: owns("o/r"), check: func(context.Context, v3.Target, bool) error { return nil }}
		var err error
		c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}, WebhookPerHour: 360000},
			func(context.Context, []string, func(string, int)) error { return nil },
			func(context.Context, string, int) error { return c.store.Apply(seen) })
		if err != nil {
			t.Fatal(err)
		}
	})
	for _, e := range []v3.Event{
		{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "gate", Scope: v3.Scope{Repo: "o/r"}, Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}},
		{Repo: &v3.RepoRecord{Repo: "o/r", Options: v3.Options{Autofix: new(true), FixFrom: new("major")}}},
		seen,
	} {
		if err := c.store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	try := func(retry bool, want string) *v3.WorkStatus {
		t.Helper()
		d, err := c.work(t.Context(), workRequest{WorkEvent: v3.WorkEvent{Target: p.Target, Host: "studio", Runner: "codex", Action: "auto_claim", Retry: retry}})
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("expected %q, got %v", want, err)
		}
		return d.Work
	}
	try(false, "no open finding is major")
	if err := c.store.Apply(v3.Event{Repo: &v3.RepoRecord{Repo: "o/r", Options: v3.Options{Autofix: new(true)}}}); err != nil {
		t.Fatal(err)
	}
	w := try(false, "")
	for _, action := range []string{"failed", "ack"} {
		if _, err := c.work(t.Context(), workRequest{WorkEvent: v3.WorkEvent{Target: p.Target, Host: "studio", Receipt: w.Receipt, Action: action, Outcome: v3.OutcomeWorker}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := (fixerStatus{MaxAttempts: 1}).write(dir); err != nil {
		t.Fatal(err)
	}
	try(false, "The fixer tried once.")
	try(true, "") // because somebody asked for it
}
