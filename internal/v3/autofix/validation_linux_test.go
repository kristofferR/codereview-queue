//go:build linux

package autofix

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireSandbox(t *testing.T) {
	t.Helper()
	for _, tool := range []string{bubblewrap, prlimit, "/usr/bin/python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable: %v", tool, err)
		}
	}
	cmd := exec.CommandContext(t.Context(), bubblewrap, "--unshare-all", "--unshare-user", "--disable-userns", "--ro-bind", "/usr", "/usr", "--ro-bind", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64", "--", "/usr/bin/true")
	cmd.Dir, cmd.Env = "/", []string{}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("isolated user namespaces unavailable: %v: %s", err, b)
	}
}

func TestIsolatedPublication(t *testing.T) {
	requireSandbox(t)
	c, p, w, remote := localPublication(t)
	w.Runner = "codex"
	dir := filepath.Dir(remote)
	hostFile := filepath.Join(dir, "private-fixture")
	if err := os.WriteFile(hostFile, []byte("host only"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostFile, filepath.Join(c.Path, "alias")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYTHONPATH", dir)
	t.Setenv("T3CODE_HOME", dir)
	// This is the only repository program run by the test. Both invocations
	// must see the same clean, non-writable source and an empty private home.
	test := fmt.Sprintf(`import os, resource, socket, unittest
from pathlib import Path

class Checks(unittest.TestCase):
    def test_fail(self):
        self.fail("reject this commit")
    def test_isolated(self):
        import calendar
        import sys
        self.assertNotIn("/work/src", sys.path)
        self.assertNotIn("/site-packages", sys.path)
        self.assertEqual(calendar.source, "candidate")
        self.assertEqual(Path.cwd(), Path("/work"))
        self.assertFalse(Path(".git").exists())
        self.assertFalse(Path(%q).exists())
        self.assertFalse(Path("alias").exists())
        self.assertFalse(Path("/run").exists())
        self.assertFalse(Path("/home").exists())
        self.assertTrue(Path("test_gate.py").exists())
        self.assertEqual(Path.home(), Path("/tmp/home"))
        for key in ("PYTHONPATH","T3CODE_HOME","GH_TOKEN","GH_CONFIG_DIR","CRQ_V3_WEBHOOK_SECRET"):
            self.assertNotIn(key, os.environ)
        self.assertFalse(Path.home().joinpath("previous").exists())
        Path.home().joinpath("previous").write_text("scratch")
        with self.assertRaises(OSError):
            Path("unexpected").write_text("edit")
        self.assertTrue(all(name == "lo" for _,name in socket.if_nameindex()))
        status = Path("/proc/self/status").read_text().splitlines()
        self.assertEqual(int(next(line for line in status if line.startswith("CapEff:")).split()[1],16),0)
        self.assertEqual(int(next(line for line in status if line.startswith("NoNewPrivs:")).split()[1]),1)
        self.assertTrue(os.statvfs("/dev").f_flag & os.ST_RDONLY)
        self.assertLessEqual(os.statvfs("/dev/shm").f_blocks * os.statvfs("/dev/shm").f_frsize, 67108864)
        self.assertEqual(resource.getrlimit(resource.RLIMIT_CORE),(0,0))
        self.assertLessEqual(resource.getrlimit(resource.RLIMIT_AS)[1],4294967296)
`, hostFile)
	if err := os.WriteFile(filepath.Join(c.Path, "test_gate.py"), []byte(test), 0600); err != nil {
		t.Fatal(err)
	}
	// A candidate's module cannot stand in for the trusted test runner.
	if err := os.WriteFile(filepath.Join(c.Path, "unittest.py"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.Path, "calendar.py"), []byte("source = 'candidate'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, c.Path, "add", ".")
	commit(t, c.Path)
	w.Commit = git(t, c.Path, "rev-parse", "HEAD")
	profile := filepath.Join(dir, "validation.json")
	write := func(target string) Validator {
		t.Helper()
		command := fmt.Sprintf(`["python3","-m","unittest","test_gate.Checks.%s"]`, target)
		body := fmt.Sprintf(`{"version":1,"repo":"o/r","timeout_seconds":20,"commands":[%s,%s]}`, command, command)
		if err := os.WriteFile(profile, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		id, err := ValidateForRepo(profile, p.Repo)
		if err != nil {
			t.Fatal(err)
		}
		if also, err := ValidatorID(profile); err != nil || also != id {
			t.Fatal("profile ID drift", err)
		}
		return Validator{Path: profile, ID: id}
	}
	noGrant := func(context.Context) (time.Time, error) {
		t.Fatal("unvalidated commit reached the writer")
		return time.Time{}, nil
	}
	bad := write("test_fail")
	if _, err := ValidateCommit(t.Context(), p.Repo, c.Path, w.Commit, profile); err == nil || !strings.Contains(err.Error(), "command 1 (python3) failed") {
		t.Fatal("failed offline check did not stop validation", err)
	}
	if err := c.Publish(t.Context(), p, w, bad, noGrant); err == nil || !strings.Contains(err.Error(), "command 1 (python3) failed") {
		t.Fatal("failed test did not stop publication", err)
	}
	good := write("test_isolated")
	if id, err := ValidateCommit(t.Context(), p.Repo, c.Path, w.Commit, profile); err != nil || id != good.ID {
		t.Fatal("offline validation disagreed with publication", err)
	}
	if err := c.Publish(t.Context(), p, w, bad, noGrant); err == nil || !strings.Contains(err.Error(), "profile bytes") {
		t.Fatal("swapped validation profile accepted", err)
	}
	if got := git(t, remote, "rev-parse", "refs/heads/"+p.Branch); got != p.Head {
		t.Fatal("unexpected early publication", got)
	}
	if err := c.Publish(t.Context(), p, w, good, func(context.Context) (time.Time, error) { return time.Now().Add(time.Minute), nil }); err != nil {
		t.Fatal(err)
	}
	if got := git(t, remote, "rev-parse", "refs/heads/"+p.Branch); got != w.Commit {
		t.Fatal("expected exact validated commit", got)
	}
}

// JavaScriptCore reserves address space it never touches. Bun has to start
// under its cap, as a 4 GiB limit made Bun 1.2 abort before any test ran.
func TestBunAddressSpace(t *testing.T) {
	requireSandbox(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	reserve := "#!/usr/bin/python3\nimport mmap\nmmap.mmap(-1, 8 << 30, flags=mmap.MAP_PRIVATE | mmap.MAP_ANONYMOUS, prot=0)\n"
	if err := os.WriteFile(filepath.Join(root, "bin", "bun"), []byte(reserve), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "check.json")
	body := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["bun","test"]],"toolchains":{"bun":%q}}`, root)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	p, _, err := readProfile(path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.run(t.Context(), nil, t.TempDir(), p.commands[0]); err != nil {
		t.Fatal(err)
	}
}

// A type check of a large project needs more than the 4 GiB that are enough
// for most tests.
func TestMemoryLimit(t *testing.T) {
	requireSandbox(t)
	root, tree := t.TempDir(), t.TempDir()
	const reserve = `import mmap, unittest

class Reserve(unittest.TestCase):
    def test_reserve(self):
        mmap.mmap(-1, 8 << 30, flags=mmap.MAP_PRIVATE | mmap.MAP_ANONYMOUS, prot=0)
`
	if err := os.WriteFile(filepath.Join(tree, "test_reserve.py"), []byte(reserve), 0600); err != nil {
		t.Fatal(err)
	}
	for field, fits := range map[string]bool{"": false, `"memory_gib":7,`: false, `"memory_gib":12,`: true} {
		path := filepath.Join(root, "check.json")
		body := `{"version":1,"repo":"o/r",` + field + `"commands":[["python3","-m","unittest"]]}`
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		p, _, err := readProfile(path, "o/r")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.run(t.Context(), nil, tree, p.commands[0]); (err == nil) != fits {
			t.Errorf("%q: %v", field, err)
		}
	}
}

func TestOffscreenQtRunner(t *testing.T) {
	requireSandbox(t)
	root, tree := t.TempDir(), t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	const runner = `#!/bin/sh
set -eu
test "$*" = "-input tests -o -,junitxml"
test "$QT_QPA_PLATFORM" = offscreen
test "$QT_QUICK_BACKEND" = software
if printenv DISPLAY || printenv WAYLAND_DISPLAY; then exit 1; fi
if test -f results.xml; then cat results.xml; fi
`
	if err := os.WriteFile(filepath.Join(bin, "qmltestrunner"), []byte(runner), 0700); err != nil {
		t.Fatal(err)
	}
	argv := []string{"qmltestrunner", "-input", "tests"}
	p := validationProfile{commands: [][]string{argv}, timeout: 10, memory: 4}
	if !testCommand(argv) || testCommand(append(argv, "-platform", "xcb")) || p.checkHost() == nil {
		t.Fatal("expected the fixed offscreen command and an explicit Qt toolchain")
	}
	p.tools = map[string]string{"qmltestrunner": root}
	t.Setenv("DISPLAY", "host")
	t.Setenv("WAYLAND_DISPLAY", "host")
	if p.run(t.Context(), nil, tree, argv) == nil {
		t.Fatal("accepted an empty directory of test cases")
	}
	for _, tc := range []struct {
		test string
		ok   bool
	}{
		{"", false},
		{`<testcase name="Layout::test_blur"><skipped/></testcase>`, false},
		{`<testcase name="test_ok"/><testcase name="test_size"><failure/></testcase>`, false},
		{`<testcase name="Layout::test_size(row)"/>`, true},
		{`<testcase name="Layout (compact)::test_size"/>`, true},
		{`<testcase name="test_Layout (compact)::initTestCase"/><testcase name="test_Layout (compact)::cleanupTestCase"/>`, false},
		{`<testcase name="Layout (compact)::test_size(a::b)"/>`, true},
		{`<testcase name="benchmark_once_render"/>`, true},
	} {
		result := `<testsuite><testcase name="Layout::initTestCase"/>` + tc.test + `<testcase name="Layout::cleanupTestCase"/></testsuite>`
		if err := os.WriteFile(filepath.Join(tree, "results.xml"), []byte(result), 0600); err != nil {
			t.Fatal(err)
		}
		if err := p.run(t.Context(), nil, tree, argv); (err == nil) != tc.ok {
			t.Fatalf("test %q: %v", tc.test, err)
		}
	}
}

func TestExplicitToolchainAndTimeout(t *testing.T) {
	requireSandbox(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(root, "bin", "bun")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nset -eu\ntest \"$1\" = test\ntest \"$2\" = 'one argument'\ntest ! -e /sdk/private\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "private"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	tree := t.TempDir()
	path := filepath.Join(root, "check.json")
	body := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["bun","test","one argument"]],"toolchains":{"bun":%q}}`, root)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	p, _, err := readProfile(path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.run(t.Context(), nil, tree, p.commands[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexec /usr/bin/sleep 15\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := p.run(ctx, nil, tree, p.commands[0]); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("timeout", err)
	}
	if err := os.Chmod(tool, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateForRepo(path, "o/r"); err == nil {
		t.Fatal("writable tool accepted")
	}
}
