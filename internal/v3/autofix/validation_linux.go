//go:build linux

package autofix

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

const (
	bubblewrap = "/usr/bin/bwrap"
	prlimit    = "/usr/bin/prlimit"
)

func (p validationProfile) checkHost() error {
	for _, path := range []string{bubblewrap, prlimit} {
		if _, err := exec.LookPath(path); err != nil {
			return fmt.Errorf("isolated validation requires %s", path)
		}
	}
	for _, argv := range p.commands {
		file, _, err := p.tool(argv[0])
		if err != nil {
			return err
		}
		if file != nil {
			file.Close()
		}
	}
	return nil
}

// Bind a single executable where possible. Go needs its SDK and the native
// TypeScript compiler loads declarations next to the executable.
// Pass an open descriptor to bwrap so it cannot resolve a different path.
func (p validationProfile) tool(name string) (*os.File, string, error) {
	root := p.tools[name]
	if root == "" {
		if name == "biome" || name == "tsc" || name == "qmltestrunner" {
			return nil, "", fmt.Errorf("%s needs a dedicated toolchain", name)
		}
		_, err := exec.LookPath("/usr/bin/" + name)
		if err != nil {
			return nil, "", fmt.Errorf("missing system test tool %s", name)
		}
		return nil, "", nil
	}
	invalid := fmt.Errorf("expected a dedicated, trusted %s toolchain root containing bin/%s", name, name)
	real, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(root) || real != root || root == "/" || root == os.Getenv("HOME") {
		return nil, "", invalid
	}
	program := filepath.Join(root, "bin", name)
	resolved, err := filepath.EvalSymlinks(program)
	if err != nil || resolved != program {
		return nil, "", invalid
	}
	for _, dir := range []string{root, filepath.Dir(program)} {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() || st.Mode().Perm()&0022 != 0 {
			return nil, "", invalid
		}
	}
	if st, err := os.Stat(program); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 || st.Mode().Perm()&0022 != 0 {
		return nil, "", invalid
	}
	path, mount := program, "/sdk/bin/"+name
	switch name {
	case "tsc":
		path, mount = filepath.Dir(program), "/sdk/bin"
		if st, err := os.Lstat(filepath.Join(path, "lib.d.ts")); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 {
			return nil, "", fmt.Errorf("expected lib.d.ts beside the native bin/tsc")
		}
	case "go":
		for _, folder := range []string{"pkg/tool", "src/runtime"} {
			if st, err := os.Lstat(filepath.Join(root, folder)); err != nil || !st.IsDir() {
				return nil, "", invalid
			}
		}
		path, mount = root, "/sdk"
	}
	checked, err := os.Lstat(path)
	if err != nil || checked.Mode()&os.ModeSymlink != 0 {
		return nil, "", invalid
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", invalid
	}
	if opened, err := file.Stat(); err != nil || !os.SameFile(checked, opened) || opened.Mode().Perm()&0022 != 0 {
		file.Close()
		return nil, "", invalid
	}
	return file, mount, nil
}

// addressSpace caps the virtual memory of each process. JavaScriptCore reserves
// address space it never touches, and Bun 1.2 aborts at startup below about
// 7 GiB, so Bun gets more room. The cap still bounds a runaway test.
func (p validationProfile) addressSpace(tool string) string {
	gib := p.memory
	if tool == "bun" {
		gib = max(gib, 16)
	}
	return strconv.FormatInt(int64(gib)<<30, 10)
}

func (p validationProfile) run(ctx context.Context, log *Log, tree string, argv []string) error {
	file, mount, err := p.tool(argv[0])
	if err != nil {
		return err
	}
	args := []string{
		"--unshare-all", "--unshare-user", "--disable-userns", "--cap-drop", "ALL",
		"--die-with-parent", "--new-session", "--hostname", "crq-check", "--clearenv",
		"--ro-bind", "/usr/bin", "/usr/bin", "--ro-bind", "/usr/lib", "/usr/lib",
		"--ro-bind-try", "/usr/lib64", "/usr/lib64", "--ro-bind-try", "/usr/include", "/usr/include",
		"--ro-bind", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64", "--ro-bind", "/bin", "/bin",
		"--proc", "/proc", "--dev", "/dev", "--size", "67108864", "--tmpfs", "/dev/shm",
		"--remount-ro", "/dev", "--remount-ro", "/proc",
		"--size", "536870912", "--tmpfs", "/tmp", "--dir", "/tmp/home",
		"--ro-bind", tree, "/work", "--chdir", "/work",
		"--setenv", "HOME", "/tmp/home", "--setenv", "TMPDIR", "/tmp", "--setenv", "PATH", "/sdk/bin:/usr/bin:/bin",
		"--setenv", "PYTHONDONTWRITEBYTECODE", "1", "--setenv", "GOMAXPROCS", "2", "--setenv", "RAYON_NUM_THREADS", "2",
		"--setenv", "GOTOOLCHAIN", "local", "--setenv", "GOENV", "off", "--setenv", "GOPROXY", "off",
		"--setenv", "GOSUMDB", "off", "--setenv", "GOFLAGS", "-buildvcs=false -p=2",
	}
	bin := "/usr/bin/" + argv[0]
	if file != nil {
		defer file.Close()
		args = append(args, "--ro-bind-fd", "3", mount)
		bin = "/sdk/bin/" + argv[0]
		if argv[0] == "go" {
			args = append(args, "--setenv", "GOROOT", "/sdk")
		}
	}
	if p.installed != "" {
		args = append(args, "--ro-bind", p.installed, "/"+p.dependencies.folder)
	}
	qt := argv[0] == "qmltestrunner"
	if qt {
		args = append(args, "--setenv", "QT_QPA_PLATFORM", "offscreen", "--setenv", "QT_QUICK_BACKEND", "software",
			"--setenv", "QML_DISABLE_DISK_CACHE", "1")
	}
	if runsVitest(argv) {
		// Inline Wasm bounds checks avoid a large virtual address reservation
		// in Node and its test workers under the address-space limit.
		args = append(args, "--setenv", "NODE_OPTIONS", "--disable-wasm-trap-handler")
	}
	args = append(args, "--remount-ro", "/", "--", prlimit,
		"--as="+p.addressSpace(argv[0]), "--core=0", "--nproc=128", "--nofile=256", "--fsize=134217728",
		"--cpu="+strconv.Itoa(p.timeout), "--", bin)
	if argv[0] == "python3" {
		// Resolve the test runner before the candidate is on sys.path.
		// Keep module-style test names and unittest discovery working.
		const run = `import importlib, os, runpy, site, sys
runner = sys.argv.pop(1)
root = "/site-packages"
bundled = os.path.isdir(root)
if bundled:
    # A .pth line may replace sys.path or import from an earlier entry.
    # Register each path ahead of the remaining system paths as we go.
    system = set(sys.path)
    sys.path.insert(0, root)
    for name in sorted(os.listdir(root)):
        if name.startswith(".") or not name.endswith(".pth"):
            continue
        fullname = os.path.join(root, name)
        with open(fullname, encoding="utf-8-sig") as entries:
            for line in entries:
                if line.startswith("#") or not line.strip():
                    continue
                if line.startswith(("import ", "import\t")):
                    exec(line, vars(site), {"sitedir": root, "fullname": fullname})
                    continue
                path = os.path.abspath(os.path.join(root, line.rstrip()))
                if os.path.commonpath((root, path)) != root:
                    raise ValueError("package path outside bundle")
                first = next((i for i, p in enumerate(sys.path) if p in system), len(sys.path))
                if path not in sys.path[:first] and os.path.exists(path):
                    sys.path[first:] = [path] + [p for p in sys.path[first:] if p != path]
importlib.import_module(runner)
sys.path.insert(0, "/work")
if bundled:
    sys.path.insert(1, "/work/src")
runpy.run_module(runner, run_name="__main__", alter_sys=True)`
		args = append(args, "-I", "-B", "-c", run)
		args = append(args, argv[2:]...)
	} else {
		args = append(args, argv[1:]...)
	}
	if qt {
		args = append(args, "-o", "-,junitxml")
	}
	cmd := exec.CommandContext(ctx, bubblewrap, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = "/", []string{}, 2*time.Second
	var results qtResults
	if qt {
		cmd.Stdout = &results
	}
	if file != nil {
		cmd.ExtraFiles = []*os.File{file}
	}
	if err := log.run(cmd); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("sandbox or test program: %w", err)
	}
	if qt {
		return results.check()
	}
	return nil
}

// Qt can exit successfully without running tests, even for a suite
// containing just initTestCase and cleanupTestCase.
type qtResults []byte

func (q *qtResults) Write(p []byte) (int, error) {
	if len(*q)+len(p) > 4<<20 {
		return 0, errors.New("Qt test report exceeds 4 MiB")
	}
	*q = append(*q, p...)
	return len(p), nil
}

// The suite may contain parentheses and the data tag may contain "::".
// Require a test or benchmark function at the end, never a lifecycle hook.
var qtTestName = regexp.MustCompile(`(?s)(?:^|::)(?:test|benchmark)_[^:()]*(?:\(.*\))?$`)

func (q qtResults) check() error {
	var suite struct {
		XMLName  xml.Name `xml:"testsuite"`
		Failures int      `xml:"failures,attr"`
		Errors   int      `xml:"errors,attr"`
		Cases    []struct {
			Name    string    `xml:"name,attr"`
			Skipped *struct{} `xml:"skipped"`
			Failure *struct{} `xml:"failure"`
			Error   *struct{} `xml:"error"`
		} `xml:"testcase"`
	}
	if xml.Unmarshal(q, &suite) != nil || suite.Failures != 0 || suite.Errors != 0 {
		return errors.New("missing, invalid or failing Qt test report")
	}
	ran := false
	for _, c := range suite.Cases {
		if c.Failure != nil || c.Error != nil {
			return errors.New("Qt reported a failing test")
		}
		if c.Skipped == nil && qtTestName.MatchString(c.Name) {
			ran = true
		}
	}
	if !ran {
		return errors.New("Qt did not run any tests or benchmarks")
	}
	return nil
}
