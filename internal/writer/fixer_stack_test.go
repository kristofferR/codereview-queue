//go:build linux

package writer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFixerFleetPropagation(t *testing.T) {
	for _, bin := range []string{"/usr/bin/bwrap", "/usr/bin/prlimit", "/usr/bin/python3"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(err)
		}
	}
	probe := exec.CommandContext(t.Context(), "/usr/bin/bwrap", "--unshare-all", "--unshare-user", "--disable-userns", "--ro-bind", "/usr", "/usr", "--ro-bind", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64", "--", "/usr/bin/true")
	probe.Dir, probe.Env = "/", []string{}
	if err := probe.Run(); err != nil {
		t.Skip("isolated user namespaces unavailable", err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GH_CONFIG_DIR", dir)
	t.Setenv("GH_TOKEN", "fixture")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("CRQ_V3_GIT_NAME", "Operator")
	t.Setenv("CRQ_V3_GIT_EMAIL", "")
	t.Chdir(t.TempDir())
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	p, c := testStackPair()
	remote := filepath.Join(dir, "remote.git")
	fixtureGit(t, "init", "--bare", "-q", remote)
	fixtureGit(t, "init", "-q", "-b", p.Branch)
	base := agentCommit(t)
	write("answer", "42", 0600)
	fixtureGit(t, "add", "answer")
	p.Head = agentCommit(t)
	fixtureGit(t, "switch", "-q", "-c", c.Branch, base)
	write("test_child.py", `import unittest
from pathlib import Path
class Check(unittest.TestCase):
    def test_change(self):
        self.assertEqual(Path("answer").read_text(), "42")
`, 0600)
	fixtureGit(t, "add", "test_child.py")
	c.Head, c.BaseHead = agentCommit(t), p.Head
	fixtureGit(t, "push", "-q", remote, p.Branch, c.Branch)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	actions := filepath.Join(dir, "actions")
	write(filepath.Join(dir, "t3"), fmt.Sprintf("#!/bin/sh\necho worker >> %q\nexit 1\n", actions), 0700)
	write(filepath.Join(dir, "git"), fmt.Sprintf(`#!/bin/sh
set -e
if test "$GIT_ALLOW_PROTOCOL" = https; then
    export GIT_ALLOW_PROTOCOL=file
    case " $* " in *" push "*) echo push >> %q;; esac
    exec %q -c %q "$@"
fi
exec %q "$@"
`, actions, git, "url.file://"+remote+".insteadOf=https://github.com/o/r.git", git), 0700)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	profile := filepath.Join(dir, "validate.json")
	write(profile, `{"version":1,"repo":"o/r","commands":[["python3","-m","unittest","test_child"]],"allowed_paths":["answer"]}`, 0600)
	config := filepath.Join(dir, "fleet.json")
	data := fmt.Sprintf(`{"repos":[{"repo":"o/r","prs":[1,2],"provider":"fixture","model":"test","publish":true,"propagate":true,"validate":%q}]}`, profile)
	write(config, data, 0600)
	if _, err := parseFixerFleet([]byte(data), dir, host); err == nil || !strings.Contains(err.Error(), "CRQ_V3_GIT_EMAIL") {
		t.Fatal("missing commit author", err)
	}
	t.Setenv("CRQ_V3_GIT_EMAIL", "123+operator@users.noreply.github.com")
	for _, bad := range []string{
		strings.Replace(data, "[1,2]", "[2]", 1),
		strings.Replace(data, "validate.json", "validate", 1),
		strings.Replace(data, `"publish":true`, `"publish":false`, 1),
	} {
		if _, err := parseFixerFleet([]byte(bad), dir, host); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	g := stackServerFixture(t, dir, strings.ToLower(host), p, c, base)
	_, stop := g.start(true)
	defer stop()
	cli(t, dir, "refresh", "o/r", "1")
	cli(t, dir, "refresh", "o/r", "2")
	var ready fixerReadiness
	b := cli(t, dir, "fixer", "--fleet", config, "--check")
	if json.Unmarshal([]byte(b), &ready) != nil || !ready.Ready || len(ready.Repos) != 1 || ready.Repos[0].Eligible != 1 || !ready.Repos[0].Propagate {
		t.Fatal("readiness", b)
	}
	// The push succeeds before the observer can see its result. Do not
	// release the stack or repeat the send when the new head appears.
	var buf bytes.Buffer
	err = run(t.Context(), []string{"--dir", dir, "fixer", "--fleet", config, "--once"}, nil, &buf)
	var pending fixResult
	if err == nil || json.Unmarshal(buf.Bytes(), &pending) != nil || pending.Phase != "needs_recovery" || pending.Receipt == 0 {
		t.Fatal("want a retained publication", buf.String(), err)
	}
	old := c.Head
	tip := func(ref string) string { return fixtureGit(t, "--git-dir="+remote, "rev-parse", ref) }
	c.Head, c.Merge, c.Behind = tip("child"), "wait", false
	if tip("child^1") != old || tip("child^2") != p.Head || tip("parent") != p.Head {
		t.Fatal("unexpected remote tips")
	}
	g.child.Store(&c)
	cli(t, dir, "refresh", "o/r", "2")
	b = cli(t, dir, "fixer", "--fleet", config, "--once")
	var done fixResult
	if json.Unmarshal([]byte(b), &done) != nil || done.Phase != "propagated" || done.Receipt != pending.Receipt || done.PR != 2 {
		t.Fatal("confirmation", b)
	}
	var idle fixResult
	if out := cli(t, dir, "fixer", "--fleet", config, "--once"); json.Unmarshal([]byte(out), &idle) != nil || idle.Phase != "idle" {
		t.Fatal("unexpected follow-up", out)
	}
	if calls, err := os.ReadFile(actions); err != nil || string(calls) != "push\n" {
		t.Fatalf("expected only one child push, got %q: %v", calls, err)
	}
}
