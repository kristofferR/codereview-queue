package autofix

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestValidatorExecutesOnlyPinnedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "check")
	write := func(result string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho "+result+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("approved")
	id, err := ValidatorID(path)
	if err != nil {
		t.Fatal(err)
	}
	v := Validator{Path: path, ID: id}
	private, err := v.prepare(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write("changed")
	if _, err := v.prepare(t.TempDir()); err == nil {
		t.Fatal("copied changed validator for execution")
	}
	cmd := exec.CommandContext(t.Context(), private)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	b, err := cmd.Output()
	if err != nil || string(b) != "approved\n" {
		t.Fatal("executed a swapped program", string(b), err)
	}
}

// The wrapper permits only the file protocol, even on test failure. Exercise
// the actual Git upload and receive packs and their advertised remote tips.
func localPublication(t *testing.T) (Checkout, v3.Pull, v3.Work, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GH_CONFIG_DIR", dir)
	t.Setenv("GH_TOKEN", "fixture-token")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("CRQ_V3_WEBHOOK_SECRET", "fixture-secret")
	remote, src := filepath.Join(dir, "remote.git"), filepath.Join(dir, "source")
	const ref = "refs/heads/fix/example"
	wrapper := fmt.Sprintf(`#!/bin/sh
set -e
real=%q
protocol="$GIT_ALLOW_PROTOCOL"
export GIT_ALLOW_PROTOCOL=file
if test "$protocol" = https; then
    test "$GH_TOKEN" = fixture-token
    test -z "$CRQ_V3_WEBHOOK_SECRET"
    test "$CRQ_EXPECT_REF" = %q
    case " $* " in *" --force"*|*" -f "*|*" +"*) exit 31 ;; esac
    exec "$real" -c %q "$@"
fi
test -z "$GH_TOKEN$GITHUB_TOKEN$CRQ_V3_WEBHOOK_SECRET"
exec "$real" "$@"
`, realGit, ref, "url.file://"+remote+".insteadOf=https://github.com/o/r.git")
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	git(t, dir, "init", "-q", "--bare", remote)
	git(t, dir, "init", "-q", src)
	commit(t, src)
	base := git(t, src, "rev-parse", "HEAD")
	commit(t, src)
	head := git(t, src, "rev-parse", "HEAD")
	git(t, remote, "fetch", "-q", src, "HEAD:"+ref)
	p := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: head}, ManagedHead: true, HeadRepo: "o/r", Branch: "fix/example", BaseBranch: "main", DefaultBranch: "main", BaseHead: base, Merge: "fix"}
	w := v3.Work{Target: p.Target, Host: "test", Receipt: 42, Runner: "t3", Phase: "finished", Branch: p.Branch, BaseHead: p.BaseHead, BaseBranch: p.BaseBranch}
	ctx := t.Context()
	c, err := Local(dir, w.Receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.PrepareRemote(ctx, p); err != nil {
		t.Fatal(err)
	}
	return c, p, w, remote
}

func TestPublishAgainstLocalRemote(t *testing.T) {
	c, p, w, remote := localPublication(t)
	head, base, ref, dir, ctx := p.Head, p.BaseHead, "refs/heads/"+p.Branch, filepath.Dir(remote), t.Context()
	if err := os.WriteFile(filepath.Join(c.Path, "change"), []byte("tested"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, c.Path, "add", "change")
	commit(t, c.Path)
	w.Commit = git(t, c.Path, "rev-parse", "HEAD")
	// Neither the validator nor credentialed push can inherit this config.
	git(t, c.Path, "config", "url.file:///forbidden.insteadOf", "https://github.com/")
	git(t, c.Path, "config", "test.worker", "private")
	validate := Validator{Path: filepath.Join(dir, "check candidate")}
	check := fmt.Sprintf(`#!/bin/sh
set -e
test -z "$GH_TOKEN$GITHUB_TOKEN$CRQ_V3_WEBHOOK_SECRET"
test "$PWD" != %q
test "$HOME" != %q
test -z "$XDG_CONFIG_HOME$GH_CONFIG_DIR$T3CODE_HOME"
test "$CRQ_BASE $CRQ_COMMIT $CRQ_REPO $CRQ_PR" = %q
test "$(git rev-parse HEAD)" = "$CRQ_COMMIT"
test "$(cat change)" = tested
test -z "$(git config test.worker)"
`, c.Path, dir, head+" "+w.Commit+" o/r 1")
	writeCheck := func(text string) {
		t.Helper()
		if err := os.WriteFile(validate.Path, []byte(text), 0700); err != nil {
			t.Fatal(err)
		}
		id, err := ValidatorID(validate.Path)
		if err != nil {
			t.Fatal(err)
		}
		validate.ID = id
	}
	writeCheck(check + "exit 7\n")
	authorize := func(context.Context) (time.Time, error) {
		t.Fatal("authorized an unvalidated commit")
		return time.Time{}, nil
	}
	if err := c.Publish(ctx, p, w, validate, authorize); err == nil || !strings.Contains(err.Error(), "validation failed") {
		t.Fatal("failed validation did not retain the checkout", err)
	}
	writeCheck(check + "echo touched >>change\n")
	if err := c.Publish(ctx, p, w, validate, authorize); err == nil || !strings.Contains(err.Error(), "modified") {
		t.Fatal("validator changed the candidate", err)
	}
	writeCheck(check)
	allow := func(context.Context) (time.Time, error) { return time.Now().Add(time.Minute), nil }
	blocked := errors.New("policy changed")
	if err := c.Publish(ctx, p, w, validate, func(context.Context) (time.Time, error) { return time.Time{}, blocked }); !errors.Is(err, blocked) {
		t.Fatal("missed final writer check", err)
	}
	if got := git(t, remote, "rev-parse", ref); got != head {
		t.Fatal("unexpected write", got)
	}
	if err := c.Publish(ctx, p, w, validate, func(context.Context) (time.Time, error) { return time.Now().Add(-time.Second), nil }); err == nil || !strings.Contains(err.Error(), "grant missing or expired") {
		t.Fatal("expired grant reached Git", err)
	}
	// Deepen the actual send history. Prove a regular push can update the
	// rewound tip before checking our stricter expected-tip hook.
	git(t, c.Path, "fetch", "-q", "--unshallow", "file://"+remote, ref)
	git(t, remote, "update-ref", "refs/heads/probe", base)
	git(t, c.Path, "push", "-q", remote, w.Commit+":refs/heads/probe")
	if got := git(t, remote, "rev-parse", "refs/heads/probe"); got != w.Commit {
		t.Fatal("rewind probe did not fast-forward", got)
	}
	for _, mode := range []string{"rewind", "delete"} {
		err := c.Publish(ctx, p, w, validate, func(context.Context) (time.Time, error) {
			switch mode {
			case "rewind":
				git(t, remote, "update-ref", ref, base, head)
			case "delete":
				git(t, remote, "update-ref", "-d", ref, head)
			}
			return allow(ctx)
		})
		if err == nil || !strings.Contains(err.Error(), "push was not confirmed") {
			t.Fatalf("accepted %s race: %v", mode, err)
		}
		want := base
		if mode == "delete" {
			want = ""
		}
		if got := git(t, remote, "for-each-ref", "--format=%(objectname)", ref); got != want {
			t.Fatal("overwrote a changed remote ref", got)
		}
		git(t, remote, "update-ref", ref, head)
	}
	if err := c.Publish(ctx, p, w, validate, allow); err != nil {
		t.Fatal(err)
	}
	if got := git(t, remote, "rev-parse", ref); got != w.Commit {
		t.Fatal("remote did not receive the validated commit", got)
	}
	stale, err := Local(dir, w.Receipt+1)
	if err != nil {
		t.Fatal(err)
	}
	if err := stale.PrepareRemote(ctx, p); err == nil || !strings.Contains(err.Error(), "no longer matches") {
		t.Fatal("prepared a stale branch", err)
	}
}

func TestCoverageChecksEveryCommitAndBothFileModes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	git(t, dir, "init", "-q", "--template=")
	// An existing ignore rule would hide the gitlink from a default git log.
	const modules = "[submodule \"fixture\"]\n path = src/subproject\n ignore = all\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitmodules"), []byte(modules), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".gitmodules")
	commit(t, dir)
	base := git(t, dir, "rev-parse", "HEAD")
	blob := git(t, dir, "hash-object", "-w", "--stdin")
	// Build small trees, including histories no longer visible
	// in the final diff. No submodule checkout or link traversal is needed.
	revision := func(mode, name string, parents ...string) string {
		t.Helper()
		git(t, dir, "read-tree", base)
		id := blob
		if mode == "160000" {
			id = base
			git(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+blob+",src/code")
		}
		git(t, dir, "update-index", "--add", "--cacheinfo", mode+","+id+","+name)
		tree := git(t, dir, "write-tree")
		args := []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", tree, "-m", "fixture"}
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return git(t, dir, args...)
	}
	code := revision("100644", "src/code", base)
	tool := revision("100755", "tool", base)
	foreign := revision("100644", "nested/file", base)
	merged := revision("100644", "nested/file", code, tool)
	link := revision("120000", "src/alias", base)
	module := revision("160000", "src/subproject", base)
	c, err := newCoverage([]string{"src/", "tool"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, from, to string
		allow          bool
	}{
		{"covered merge", base, revision("100755", "src/test", code, tool), true},
		{"deletion in rename", foreign, revision("100644", "src/file", foreign), false},
		{"discarded side branch", base, revision("100644", "src/code", code, foreign), false},
		{"merge-only change reverted", base, revision("100644", "src/code", merged), false},
		{"symlink removed", link, revision("100644", "src/code", link), false},
		{"ignored gitlink alongside code", base, module, false},
		{"symlink replaced", base, revision("100644", "src/alias", link), false},
	} {
		err := c.checkRange(t.Context(), Checkout{Path: dir}, v3.Work{Target: v3.Target{Head: tc.from}, Commit: tc.to})
		if (err == nil) != tc.allow {
			t.Errorf("%s: got %v, want allowed=%v", tc.name, err, tc.allow)
		}
	}
}

func TestSensitivePublicationRetainsCommit(t *testing.T) {
	c, p, w, remote := localPublication(t)
	workflow := filepath.Join(c.Path, ".github", "workflows", "check.yml")
	if err := os.MkdirAll(filepath.Dir(workflow), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workflow, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, c.Path, "add", ".")
	commit(t, c.Path)
	if err := os.Rename(workflow, filepath.Join(c.Path, "notes")); err != nil {
		t.Fatal(err)
	}
	git(t, c.Path, "add", "-A")
	commit(t, c.Path)
	w.Commit = git(t, c.Path, "rev-parse", "HEAD")
	approve := func(context.Context) (time.Time, error) {
		t.Fatal("sensitive history reached grant")
		return time.Time{}, nil
	}
	profile := filepath.Join(t.TempDir(), "validation.json")
	data := []byte(`{"version":1,"repo":"o/r","commands":[["python3","-m","unittest"]],"allowed_paths":[".github/","notes"]}`)
	if err := os.WriteFile(profile, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, validator := range []Validator{
		{Path: "/bin/false", ID: "unused"},
		{Path: profile, ID: fmt.Sprintf("%s:%x", profile, sha256.Sum256(data))},
	} {
		if err := c.Publish(t.Context(), p, w, validator, approve); err == nil || !strings.Contains(err.Error(), "sensitive files") {
			t.Fatal("published a transient workflow", err)
		}
	}
	if git(t, remote, "rev-parse", "refs/heads/"+p.Branch) != p.Head {
		t.Fatal("remote changed")
	}
	if git(t, c.Path, "rev-parse", "HEAD") != w.Commit {
		t.Fatal("local commit lost")
	}
}

// Where the pull request's own checks decide, nothing runs here. So it has to
// have some, and a commit may not touch what decides which ones run.
func TestPublishForTheChecksOnGitHub(t *testing.T) {
	c, p, w, remote := localPublication(t)
	ref, onGitHub := "refs/heads/"+p.Branch, Validator{Path: OnGitHub, ID: OnGitHub}
	allow := func(context.Context) (time.Time, error) { return time.Now().Add(time.Minute), nil }
	refuse := func(context.Context) (time.Time, error) {
		t.Fatal("asked for a push that must not happen")
		return time.Time{}, nil
	}
	change := func(add func()) {
		t.Helper()
		git(t, c.Path, "checkout", "-q", "--detach", w.Head)
		add()
		commit(t, c.Path)
		w.Commit = git(t, c.Path, "rev-parse", "HEAD")
	}
	file := func(name string) func() {
		return func() {
			if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(c.Path, name)), 0700), os.WriteFile(filepath.Join(c.Path, name), []byte("a fix"), 0600)); err != nil {
				t.Fatal(err)
			}
			git(t, c.Path, "add", name)
		}
	}
	p.Checks = []v3.Check{{Name: "test", State: "pass"}}
	for _, add := range []func(){
		file(".github/actions/setup/action.yml"), file("sub/.gitlab-ci.yml"), file("Jenkinsfile"), file(".gitmodules"),
		func() { git(t, c.Path, "update-index", "--add", "--cacheinfo", "160000,"+w.Head+",vendored") },
		func() {
			if err := os.Symlink("/etc/passwd", filepath.Join(c.Path, "link")); err != nil {
				t.Fatal(err)
			}
			git(t, c.Path, "add", "link")
		},
	} {
		change(add)
		git(t, c.Path, "reset", "-q", "--hard")
		if err := c.Publish(t.Context(), p, w, onGitHub, refuse); !errors.Is(err, ErrSensitive) {
			t.Fatal(err)
		}
	}
	change(file("main.go"))
	p.Checks = nil
	if err := c.Publish(t.Context(), p, w, onGitHub, refuse); err == nil || !strings.Contains(err.Error(), "no checks on GitHub") {
		t.Fatal(err)
	}
	p.Checks = []v3.Check{{Name: "test", State: "fail"}}
	if err := c.Publish(t.Context(), p, w, onGitHub, allow); err != nil {
		t.Fatal(err)
	}
	if got := git(t, remote, "rev-parse", ref); got != w.Commit {
		t.Fatal("not pushed", got)
	}
}
