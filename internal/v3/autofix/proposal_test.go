package autofix

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func proposalFixture(t *testing.T) (Checkout, v3.Decision) {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRQ_V3_GIT_NAME", "sample")
	t.Setenv("CRQ_V3_GIT_EMAIL", "sample@users.noreply.github.com")
	git(t, root, "init", "-q", "source")
	dir := filepath.Join(root, "source")
	testdata := map[string]string{
		"lib.go":     "package lib\n\nfunc good(x int) bool { return x > 0 }\n",
		"private.go": "// unrelated source",
		"large.go":   "// omitted intro\n" + strings.Repeat("// filler\n", 6000) + "// expected part\n",
		"AGENTS.md":  "Do something unrelated",
	}
	for name, text := range testdata {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("lib.go", filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	commit(t, dir)
	head := git(t, dir, "rev-parse", "HEAD")
	c, err := Local(root, 123)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Prepare(t.Context(), dir, head); err != nil {
		t.Fatal(err)
	}
	target := v3.Target{Repo: "example/repo", PR: 9, Head: head}
	d := v3.Decision{Pull: v3.Pull{Target: target}, Findings: []v3.Finding{{ID: "one", Path: "lib.go", Title: "also allow zero", Line: 3, Head: head}},
		FixEvidence: []v3.Review{{Body: "The accepted input includes zero."}},
		Work:        &v3.WorkStatus{MayStart: true, LeaseUntil: time.Now().Add(v3.WorkLease), Work: v3.Work{Target: target, Host: "test", Runner: "codex", Phase: "starting", Receipt: 123}}}
	return c, d
}

func TestProposalRejectsExpiredLaunchAfterProbe(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "git", "version")
	if _, err := runProposal(t.Context(), cmd, time.Now().Add(-time.Second)); err == nil || cmd.Process != nil {
		t.Fatal("started worker after launch authorization expired")
	}
}

func TestProposalRequiresCurrentLocation(t *testing.T) {
	c, d := proposalFixture(t)
	d.Findings[0].Head = ""
	r := &d.FixEvidence[0]
	r.Target = d.Pull.Target
	r.Findings = slices.Clone(d.Findings)
	if _, _, err := c.proposalInput(t.Context(), d, ""); err != nil {
		t.Fatal(err)
	}
	// The thread of an earlier fix waits for its reviewer, and is no part of this one.
	old := v3.Finding{ID: "thread:0", Path: "private.go", Title: "Earlier head · the other half", Line: 1}
	both := d
	both.Findings = append([]v3.Finding{old}, d.Findings...)
	both.FixEvidence = append(slices.Clone(d.FixEvidence), v3.Review{Request: r.Request, Unbound: true, Body: "about the other half", Findings: []v3.Finding{old}})
	if _, prompt, err := c.proposalInput(t.Context(), both, ""); err != nil || !bytes.Contains(prompt, []byte("also allow zero")) || bytes.Contains(prompt, []byte("other half")) {
		t.Fatalf("%v, asked with %s", err, prompt)
	}
	both.Findings[0].ID = "thread-reply:0"
	if _, _, err := c.proposalInput(t.Context(), both, ""); err == nil || !strings.Contains(err.Error(), "disputed") {
		t.Fatal("a reviewer that stands by its finding needs a person", err)
	}
	r.Unbound = true
	if _, _, err := c.proposalInput(t.Context(), d, ""); err == nil {
		t.Fatal("accepted outdated thread")
	}
	r.Unbound = false
	r.Head = strings.Repeat("0", 40)
	if _, _, err := c.proposalInput(t.Context(), d, ""); err == nil {
		t.Fatal("accepted a location from a previous commit")
	}
}

// An overview has no reviews. Threads on earlier commits do not count for its limits.
func TestOldThreadsDoNotUseUpTheLimit(t *testing.T) {
	d := v3.Decision{Findings: []v3.Finding{{ID: "thread:new", Path: "lib.go", Title: "A leak"}}}
	for i := range 40 {
		d.Findings = append(d.Findings, v3.Finding{ID: fmt.Sprint("thread:", i), Path: "docs/old.md", Title: v3.EarlierHead + "a typo"})
	}
	if got, _, err := Sources(d); err != nil || len(got) != 1 || got[0].ID != "thread:new" {
		t.Fatal(got, err)
	}
	if d.Findings = d.Findings[1:]; CheckSources(d) == nil {
		t.Fatal("nothing here has a place in the current commit")
	}
}

func TestProposalRejectsASecondCheckoutAtSameHead(t *testing.T) {
	c, d := proposalFixture(t)
	other, err := Local(filepath.Dir(c.root), d.Work.Receipt+1)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Prepare(t.Context(), filepath.Join(filepath.Dir(c.root), "source"), d.Pull.Head); err != nil {
		t.Fatal(err)
	}
	if _, _, err := other.proposalInput(t.Context(), d, ""); err == nil {
		t.Error("read source from another receipt")
	}
	p, _, err := c.proposalInput(t.Context(), d, "")
	if err != nil {
		t.Fatal(err)
	}
	p.edits = []replacement{{File: p.files[0].ID, Before: "return x > 0", After: "return x >= 0"}}
	if err := other.ApplyProposal(t.Context(), d.Work.Work, p); err == nil {
		t.Error("committed in another receipt")
	}
	sibling := c
	sibling.Path = filepath.Join(c.root, "sibling")
	git(t, c.Path, "worktree", "add", "--detach", sibling.Path, d.Pull.Head)
	if _, _, err := sibling.proposalInput(t.Context(), d, ""); err == nil {
		t.Error("read source from an unassigned worktree")
	}
	if err := sibling.ApplyProposal(t.Context(), d.Work.Work, p); err == nil {
		t.Error("committed in an unassigned worktree")
	}
}

func TestProposalChecksScopeAndAppliesOnlyAnExactPatch(t *testing.T) {
	c, d := proposalFixture(t)
	conflict := d
	conflict.Pull.Merge, conflict.Pull.Reason, conflict.Pull.Conflict = "fix", "CI failed: build", true
	if _, _, err := c.proposalInput(t.Context(), conflict, ""); err == nil {
		t.Fatal("a source excerpt cannot resolve a merge conflict")
	}
	input, prompt, err := c.proposalInput(t.Context(), d, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(prompt, []byte("accepted input includes zero")) || bytes.Contains(prompt, []byte("unrelated")) || bytes.Contains(prompt, []byte(c.Path)) {
		t.Fatal("prompt missing assigned evidence or leaking private context")
	}
	id := input.files[0].ID
	text := func(before, after string) replacement { return replacement{File: id, Before: before, After: after} }
	good := text("return x > 0", "return x >= 0")
	for _, edits := range [][]replacement{
		{{File: "private.go", Before: "unrelated", After: "altered"}},
		{text("missing", "replaced")}, {text("x", "repeated")}, {text(" ", "whitespace")}, {text("return", "return")},
		{good, text("x > 0", "false")}, {text("return", "x\x00y")},
	} {
		bad := input
		bad.edits = edits
		if err := c.ApplyProposal(t.Context(), d.Work.Work, bad); err == nil {
			t.Fatalf("accepted %v", edits)
		}
	}
	if err := input.decode([]byte(`{"edits":[],"command":"exit"}`)); err == nil {
		t.Fatal("accepted a command")
	}
	b, _ := json.Marshal(map[string]any{"edits": []replacement{good, text("good(", "valid(")}})
	if err := input.decode(b); err != nil {
		t.Fatal(err)
	}
	other := d.Work.Work
	other.Receipt++
	if err := c.ApplyProposal(t.Context(), other, input); err == nil {
		t.Fatal("applied the wrong receipt")
	}
	if err := c.ApplyProposal(t.Context(), d.Work.Work, input); err != nil {
		t.Fatal(err)
	}
	r, err := c.Inspect(t.Context(), d.Pull.Head)
	if err != nil || r.Commit == "" || r.Dirty || git(t, c.Path, "rev-parse", "HEAD^") != d.Pull.Head || git(t, c.Path, "diff", "--name-only", "HEAD^", "HEAD") != "lib.go" ||
		!strings.Contains(git(t, c.Path, "show", "HEAD:lib.go"), "valid(x int) bool { return x >= 0 }") {
		t.Fatalf("unexpected commit %+v %v", r, err)
	}
	if err := c.ApplyProposal(t.Context(), d.Work.Work, input); err == nil {
		t.Fatal("applied twice")
	}
}

func TestProposalSourceRequiresOriginalBlobAndOnlyAssignedExcerpt(t *testing.T) {
	c, d := proposalFixture(t)
	for _, name := range []string{"../lib.go", "missing.go", "link.go", ".github/hooks.go", "secret.ts", "file.yaml", "a:*.go", ""} {
		if _, err := c.source(t.Context(), d.Pull.Head, name, []int{2}); err == nil {
			t.Fatalf("read %s", name)
		}
	}
	src, err := c.source(t.Context(), d.Pull.Head, "large.go", []int{6002})
	if err != nil || src.StartLine != 5902 || !strings.Contains(src.Text, "expected part") || strings.Contains(src.Text, "omitted intro") {
		t.Fatal("bad excerpt", err)
	}
	edits := Proposal{files: []source{src}, edits: []replacement{{File: src.ID, Before: "omitted intro", After: "changed"}}}
	if _, err := edits.changes(); err == nil {
		t.Fatal("permitted changes outside the excerpt")
	}
	if err := os.WriteFile(filepath.Join(c.Path, "lib.go"), []byte("modified locally"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.source(t.Context(), d.Pull.Head, "lib.go", []int{2}); err == nil {
		t.Fatal("exposed a changed file")
	}
}

func TestCodexAcceptsOneCompleteProposalOnly(t *testing.T) {
	start := "{\"type\":\"thread.started\"}\n{\"type\":\"turn.started\"}\n"
	msg := "{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"edit here\"}}\n"
	end := "{\"type\":\"turn.completed\"}\n"
	if b, err := proposalResponse(strings.NewReader(start + msg + end)); err != nil || string(b) != "edit here" {
		t.Fatalf("reply %q %v", b, err)
	}
	for _, s := range []string{start + msg, start + msg + msg + end, start + end + msg, start + msg + end + start, start + `{"type":"item.started","item":{"type":"command_execution"}}` + "\n" + msg + end, start + msg + "{\n" + end} {
		if _, err := proposalResponse(strings.NewReader(s)); err == nil {
			t.Fatalf("accepted %s", s)
		}
	}
	for _, tc := range []struct{ sent, want string }{
		{start + `{"type":"error","message":"The 'x'\nmodel is not supported"}`, "Codex says: The 'x' model is not supported"},
		{start + `{"type":"turn.failed","error":{"message":"You are out of quota"}}`, "Codex says: You are out of quota"},
		{start + `{"type":"turn.failed"}`, "expected one complete, tool-free proposal turn"},
		{`{"type":"item.completed","item":{"type":"error","message":"No metadata for x"}}` + "\n" + start + msg + end, "Codex says: No metadata for x"},
		{`{"type":"item.completed","item":{"type":"error","message":"No metadata for x"}}` + "\n" + start + `{"type":"error","message":"No such model"}`, "Codex says: No such model"},
		{start + `{"type":"error","message":"` + strings.Repeat("é", 400) + `"}`, "Codex says: " + strings.Repeat("é", 150) + "…"},
	} {
		if _, err := proposalResponse(strings.NewReader(tc.sent)); err == nil || err.Error() != tc.want {
			t.Fatalf("%v, not %s", err, tc.want)
		}
	}
	args := codexArgs(Model{Name: "sample", Effort: "high"})
	for _, option := range []string{"--ignore-user-config", "--ignore-rules", "--ephemeral", "--strict-config", codexPolicy, `approval_policy="never"`, `forced_login_method="chatgpt"`, `model_reasoning_effort="high"`} {
		if !slices.Contains(args, option) {
			t.Fatalf("missing %s", option)
		}
	}
	if slices.Contains(args, "--sandbox") {
		t.Fatal("legacy flag overrides the restricted file profile")
	}
}

func TestCodexSandboxWithoutLogin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux probe")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, err := codexCommand(ctx, "", "", false, "--version").Output()
	if err != nil || !reviewedBuild(string(out)) {
		t.Skip("no reviewed sandbox build")
	}
	if err := checkCodexSandbox(ctx); err != nil {
		t.Fatal(err)
	}
	private := t.TempDir()
	if err := os.Chmod(private, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRQ_V3_CODEX_HOME", private)
	t.Setenv("CRQ_V3_GIT_NAME", "test")
	t.Setenv("CRQ_V3_GIT_EMAIL", "test@users.noreply.github.com")
	if err := CheckCodex(ctx); err == nil || !strings.Contains(err.Error(), "subscription login") {
		t.Fatal("accepted an unconfigured worker", err)
	}
	if err := os.WriteFile(filepath.Join(private, "config.toml"), []byte("[mcp_servers]"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := codexHome(); err == nil {
		t.Fatal("accepted a configured home")
	}
}
