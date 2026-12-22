package autofix

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func fixture(t *testing.T) (Checkout, v3.Work) {
	t.Helper()
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(base, "local source")
	git(t, base, "init", "--quiet", source)
	commit(t, source)
	head := git(t, source, "rev-parse", "HEAD")
	c, err := Local(base, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Prepare(t.Context(), source, head); err != nil {
		t.Fatal(err)
	}
	return c, v3.Work{Target: v3.Target{Repo: "o/r", PR: 1, Head: head}, Host: "local", Receipt: 7, Runner: "t3", Phase: "starting"}
}

func commit(t *testing.T, dir string) {
	t.Helper()
	git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "test: create a local fixture")
}

func TestCheckoutRetainsUnpublishedAndIgnoredWork(t *testing.T) {
	c, w := fixture(t)
	ctx := t.Context()
	if err := c.Prepare(ctx, c.Path, w.Head); err == nil {
		t.Fatal("overwrote previous checkout")
	}
	if err := c.Cleanup(ctx, w); err == nil {
		t.Fatal("removed unacknowledged work")
	}
	commit(t, c.Path)
	saved, err := c.Inspect(ctx, w.Head)
	if err != nil || saved.Commit == "" || saved.Dirty {
		t.Fatalf("checkpoint %+v %v", saved, err)
	}
	w.Acknowledged, w.Commit = true, saved.Commit
	if err := c.Cleanup(ctx, w); err == nil {
		t.Fatal("removed unpublished commit")
	}
	w.Pushed = true
	if err := os.MkdirAll(filepath.Join(c.root, "objects.git", "info"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.root, "objects.git", "info", "exclude"), []byte("*.local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(c.Path, "work.local")
	if err := os.WriteFile(left, []byte("untracked"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.Cleanup(ctx, w); err == nil {
		t.Fatal("removed ignored work")
	}
	if err := os.Remove(left); err != nil {
		t.Fatal(err)
	}
	// A background tool can outlive its T3 run without changing any file.
	tool := exec.CommandContext(ctx, "sleep", "30")
	tool.Dir = c.Path
	if err := tool.Start(); err != nil {
		t.Fatal(err)
	}
	busyErr := c.Cleanup(ctx, w)
	_ = tool.Process.Kill()
	_ = tool.Wait()
	if busyErr == nil || !strings.Contains(busyErr.Error(), "idle") {
		t.Fatalf("active checkout removed or unexpected failure: %v", busyErr)
	}
	if err := c.Cleanup(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.Path); !os.IsNotExist(err) {
		t.Fatal("checkout still present")
	}
	if _, err := os.Stat(c.root); err != nil {
		t.Fatal("lost the object store")
	}
}

// The title is all that ties a thread to its claim until that is recorded.
func TestThreadBelongsToOneClaim(t *testing.T) {
	w := v3.Work{Target: v3.Target{Repo: "o/r", PR: 1}, Receipt: 7}
	for title, want := range map[string]bool{
		"crq o/r#1 fix 7": true, "crq-v3 o/r#1 fix 7": true, // started before 3.0
		"crq-v3 o/r#1 fix 8": false, "crq-v3 o/r#2 fix 7": false, "crq-v3 o/r#1 fix 71": false, "o/r#1 fix 7": false,
	} {
		if (thread{Title: title}).launched(w) != want {
			t.Errorf("%q: expected %t", title, want)
		}
	}
}

func TestT3BindsExactCheckoutAndRecoversLostLaunch(t *testing.T) {
	c, w := fixture(t)
	ctx := t.Context()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "must-not-be-passed")
	t.Setenv("CRQ_V3_WEBHOOK_SECRET", "must-not-be-passed")
	t.Setenv("T3CODE_THREAD_ID", "must-not-be-passed")
	script := `#!/bin/sh
set -eu
test -z "${GH_TOKEN-}${CRQ_V3_WEBHOOK_SECRET-}${T3CODE_THREAD_ID-}" || exit 14
case "$1 $2" in
  "project add") test "$5" = "$PWD"; echo "Added project project-a ($4) at $5." ;;
  "thread start")
    test "$3 $4 $5" = "--json --title crq o/r#1 fix 7"
    shift 5
    test "$*" = "--provider codex --model local-test --option reasoningEffort=high project-a -"
    cat > ../prompt
    echo start >> ../starts
    echo '{"threadId":"thread-b","projectId":"project-a","runId":"run-c"}' ;;
  "thread list")
    test "$4 $5" = "--project project-a"
    echo '[{"threadId":"thread-b","projectId":"project-a","title":"crq o/r#1 fix 7"}]' ;;
  "thread show")
    test "$3 $4 $5 $6" = "--json --messages 0 thread-b"
    cat ../status ;;
  *) exit 13 ;;
esac`
	if err := os.WriteFile(filepath.Join(bin, "t3"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var err error
	other := w
	other.Runner = "codex"
	if _, err := c.Project(ctx, other); err == nil {
		t.Fatal("registered a project for a different runner")
	}
	if w.ProjectID, err = c.Project(ctx, w); err != nil || w.ProjectID != "project-a" {
		t.Fatalf("project: %q %v", w.ProjectID, err)
	}
	d := v3.Decision{Pull: v3.Pull{Target: w.Target, Reason: "CI failed"}, Work: &v3.WorkStatus{Work: w, MayStart: true, LeaseUntil: time.Now().Add(v3.WorkLease)}}
	denied := d
	denied.Work = &v3.WorkStatus{Work: w, MayStart: true, LeaseUntil: d.Work.LeaseUntil}
	denied.Work.Phase = "claimed"
	if _, err := c.Start(ctx, denied, Model{"codex", "local-test", "high"}, ""); err == nil {
		t.Fatal("matching identity without a start grant reached T3")
	}
	denied.Work.Phase, denied.Hold = "starting", "paused"
	if _, err := c.Start(ctx, denied, Model{"codex", "local-test", "high"}, ""); err == nil {
		t.Fatal("held grant reached T3")
	}
	if id, err := c.Start(ctx, d, Model{"codex", "local-test", "high"}, "instructions from stdin"); err != nil || id != "thread-b" {
		t.Fatalf("launch: %q %v", id, err)
	}
	if w.ThreadID, err = c.Recover(ctx, w); err != nil || w.ThreadID != "thread-b" {
		t.Fatalf("recover: %q %v", w.ThreadID, err)
	}
	b, err := os.ReadFile(filepath.Join(c.root, "prompt"))
	if err != nil || !strings.Contains(string(b), "instructions from stdin") || !strings.Contains(string(b), w.Head) {
		t.Fatalf("prompt: %q %v", b, err)
	}
	for _, guard := range []string{
		"Work only inside this checkout. Do not push, merge, post comments or reviews, access GitHub, mutate remote state, change branches, configure Git, add remotes or worktrees, or remove the checkout.",
		"Do not use credentials, request or escalate permissions, contact external services, delegate work, start background jobs, control crq or T3, or access their state or any other checkout.",
		"Do not execute untrusted code.",
	} {
		if !strings.Contains(string(b), guard) {
			t.Errorf("missing worker boundary %q", guard)
		}
	}
	w.Phase = "running"
	for _, tc := range []struct{ state, expected string }{
		{`"status":"running","pendingRequestCount":1`, "question"},
		{`"status":"running","activeRunId":"run-c"`, "heartbeat"},
		{`"status":"idle","latestRunId":"run-c","pendingBackgroundTasks":[{}]`, "heartbeat"},
		{`"status":"failed","snoozed":true`, "recovery"},
		{`"status":"failed","snoozed":false`, "recovery"},
		{`"status":"failed","settled":true`, "failed"},
		{`"status":"failed","archived":true`, "failed"},
		{`"status":"interrupted"`, "canceled"},
		{`"status":"idle","latestRunId":"run-c"`, "finished"},
		{`"status":"idle","latestRunId":"run-c","worktreePath":"/another"`, ""},
		{`"status":"idle"`, ""},
	} {
		state := `{"error":null,"thread":{"threadId":"thread-b","projectId":"project-a",` + tc.state + `}}`
		if err := os.WriteFile(filepath.Join(c.root, "status"), []byte(state), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := c.Progress(ctx, w)
		if got != tc.expected || (err == nil) != (got != "") {
			t.Errorf("progress %s: %s %v", tc.state, got, err)
		}
	}
	starts, err := os.ReadFile(filepath.Join(c.root, "starts"))
	if err != nil || string(starts) != "start\n" {
		t.Fatalf("started another thread %q %v", starts, err)
	}
}
