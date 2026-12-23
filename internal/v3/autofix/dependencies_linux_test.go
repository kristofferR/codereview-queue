//go:build linux

package autofix

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPinnedPackages(t *testing.T) {
	requireSandbox(t)
	c, p, w, remote := localPublication(t)
	dir := filepath.Dir(remote)
	profile := filepath.Join(dir, "checks.json")
	archive := filepath.Join(dir, "python.tar")
	const manifest = "[project]\nname='demo'\n"
	const lock = "version = 1\n"
	write := func(repoFile, source string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(c.Path, repoFile), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("pyproject.toml", manifest)
	write("uv.lock", lock)
	write("requirements.txt", "demo==1\n")
	write("pytest.py", "raise RuntimeError('wrong runner')")
	write("app.py", "answer = 42\n")
	git(t, c.Path, "add", ".")
	commit(t, c.Path)
	w.Commit = git(t, c.Path, "rev-parse", "HEAD")
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "site-packages/empty/", Typeflag: tar.TypeDir, Mode: 0700}); err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]string{
		"pyproject.toml": manifest, "uv.lock": lock, "requirements.txt": "demo==1\n",
		"site-packages/vendor.pth": `import sys; sys.path = [p for p in sys.path if not p.endswith(".zip")]
import sys; sys.path.append("/site-packages/vendor")
vendor
import colorsys
empty
`,
		// This name also exists in the system interpreter's module search path.
		"site-packages/vendor/colorsys.py": "value = 21\n",
		"site-packages/pytest/__init__.py": "",
		"site-packages/pytest/__main__.py": `import app, os, colorsys, sys
assert app.answer == colorsys.value * 2
assert sys.path[:5] == ["/work", "/work/src", "/site-packages", "/site-packages/vendor", "/site-packages/empty"]
assert sys.path.count("/site-packages/vendor") == 1
assert not any(p.endswith(".zip") for p in sys.path)
assert not os.access(__file__, os.W_OK)
assert os.path.isdir('/site-packages/empty')
assert not os.path.exists('/site-packages/uv.lock')
`,
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(source))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(source)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["python3","-m","pytest"]],"dependencies":{"archive":%q,"sha256":"%x","inputs":["requirements.txt"]}}`, archive, sha256.Sum256(buf.Bytes()))
	missing := strings.Replace(body, `"requirements.txt"`, `"requirements.txt","app/manifest.json"`, 1)
	if err := os.WriteFile(profile, []byte(missing), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateForRepo(profile, p.Repo); err == nil || !strings.Contains(err.Error(), "app/manifest.json") {
		t.Fatalf("missing bundled input passed preflight: %v", err)
	}
	if err := os.WriteFile(profile, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(commit, problem string) {
		t.Helper()
		_, err := ValidateCommit(t.Context(), p.Repo, c.Path, commit, profile)
		if problem == "" && err != nil || problem != "" && (err == nil || !strings.Contains(err.Error(), problem)) {
			t.Fatalf("expected %q, got %v", problem, err)
		}
	}
	check(w.Commit, "")
	v := Validator{Path: profile}
	var err error
	if v.ID, err = ValidateForRepo(profile, p.Repo); err != nil {
		t.Fatal(err)
	}
	if _, err := v.CheckSource(t.Context(), dir, p); !errors.Is(err, ErrDependencyInputs) {
		t.Fatal("original PR without the bundle's manifests must not be claimed", err)
	}
	git(t, remote, "fetch", "-q", c.Path, "HEAD:refs/heads/"+p.Branch)
	p.Head = w.Commit
	source, err := v.CheckSource(t.Context(), dir, p)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	assigned, err := Local(dir, 43)
	if err != nil {
		t.Fatal(err)
	}
	other := p
	other.Branch = "other"
	if err := source.Prepare(t.Context(), assigned, other); err == nil {
		t.Fatal("reused inputs for another branch")
	}
	write("uv.lock", "changed\n")
	git(t, c.Path, "add", "uv.lock")
	commit(t, c.Path)
	check(git(t, c.Path, "rev-parse", "HEAD"), "uv.lock")
	git(t, remote, "fetch", "-q", c.Path, "HEAD:refs/heads/"+p.Branch)
	next := p
	next.Head = git(t, c.Path, "rev-parse", "HEAD")
	if _, err := v.CheckSource(t.Context(), dir, next); !errors.Is(err, ErrDependencyInputs) || !strings.Contains(err.Error(), "uv.lock") {
		t.Fatal("changed lock must fail before claiming", err)
	}
	write("uv.lock", lock)
	write("requirements.txt", "demo==2\n")
	git(t, c.Path, "add", "uv.lock", "requirements.txt")
	commit(t, c.Path)
	next.Head = git(t, c.Path, "rev-parse", "HEAD")
	git(t, remote, "fetch", "-q", c.Path, "HEAD:refs/heads/"+p.Branch)
	if _, err := v.CheckSource(t.Context(), dir, next); !errors.Is(err, ErrDependencyInputs) || !strings.Contains(err.Error(), "requirements.txt") {
		t.Fatal("changed dependency input must fail before claiming", err)
	}
	check(next.Head, "requirements.txt")
	if err := source.Prepare(t.Context(), assigned, p); err != nil {
		t.Fatal("receipt checkout must use the inspected object without another remote fetch", err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	if matches, err := filepath.Glob(filepath.Join(dir, ".crq-inputs-*")); err != nil || len(matches) > 0 {
		t.Fatal("left temporary source after preflight", matches, err)
	}
	if err := assigned.Ready(t.Context(), p.Head); err != nil {
		t.Fatal("assigned checkout depended on removed preflight directory", err)
	}
	if err := os.WriteFile(archive, append(buf.Bytes(), 0), 0600); err != nil {
		t.Fatal(err)
	}
	check(w.Commit, "SHA-256")
}

func TestPinnedProjectLocks(t *testing.T) {
	requireSandbox(t)
	c, p, w, remote := localPublication(t)
	dir, ctx := filepath.Dir(remote), t.Context()
	v := Validator{Path: filepath.Join(dir, "checks.json")}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const manifest = "[project]\nname='demo'\n"
	pin := func(lock string) string {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for name, body := range map[string]string{
			"pyproject.toml": manifest, "uv.lock": lock, "site-packages/pin.py": fmt.Sprintf("lock = %q", lock),
		} {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, lock+".tar")
		write(path, buf.String())
		return fmt.Sprintf(`{"archive":%q,"sha256":"%x","lock_sha256":"%x"}`, path, sha256.Sum256(buf.Bytes()), sha256.Sum256([]byte(lock)))
	}
	first, second := pin("first"), pin("second")
	profile := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["python3","-m","unittest","test_pin"]],
		"dependencies":{"archives":[%s,%s]}}`, first, second)
	for _, bad := range []string{
		strings.Replace(profile, second, first, 1),
		strings.Replace(profile, `"archives"`, `"lock_source":"operator","archives"`, 1),
		strings.Replace(profile, `"archives"`, `"archive":"/other.tar","archives"`, 1),
		strings.Replace(profile, fmt.Sprintf("%x", sha256.Sum256([]byte("second"))), strings.Repeat("a", 64), 1),
	} {
		write(v.Path, bad)
		if _, err := ValidateForRepo(v.Path, p.Repo); err == nil {
			t.Fatal("preflight accepted invalid archive selection")
		}
	}
	write(v.Path, profile)
	var err error
	if v.ID, err = ValidateForRepo(v.Path, p.Repo); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(c.Path, "pyproject.toml"), manifest)
	write(filepath.Join(c.Path, "test_pin.py"), `import pathlib, pin, unittest
class TestPin(unittest.TestCase):
    def test_choice(self):
        self.assertEqual(pin.lock, pathlib.Path("uv.lock").read_text())
`)
	for _, lock := range []string{"first", "second", "unknown"} {
		write(filepath.Join(c.Path, "uv.lock"), lock)
		git(t, c.Path, "add", ".")
		commit(t, c.Path)
		p.Head = git(t, c.Path, "rev-parse", "HEAD")
		git(t, remote, "fetch", "-q", c.Path, "HEAD:refs/heads/"+p.Branch)
		source, err := v.CheckSource(ctx, dir, p)
		if lock == "unknown" {
			if !errors.Is(err, ErrDependencyInputs) {
				t.Fatal("unlisted lock must stop claim", err)
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := source.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := ValidateCommit(ctx, p.Repo, c.Path, p.Head, v.Path); err != nil {
			t.Fatal(lock, err)
		}
		if lock == "second" {
			w.Commit = p.Head
			if err := v.runIsolated(ctx, c, t.TempDir(), w); err == nil || !strings.Contains(err.Error(), "unchanged uv.lock") {
				t.Fatal("worker switched between approved locks", err)
			}
		}
		w.Head = p.Head
	}
}

func TestPinnedFrontendChecks(t *testing.T) {
	requireSandbox(t)
	const manifest = `{"workspaces":null}` // Bun treats this as a single package.
	dir, tree := t.TempDir(), t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "private"), "outside bin")
	tool := func(name, tests string) {
		t.Helper()
		write(filepath.Join(bin, name), "#!/bin/sh\nset -eu\ntest ! -e /sdk/private\n"+tests+"\n")
	}
	tool("tsc", `test -f /sdk/bin/lib.d.ts
test "$*" = "--noEmit -p app.json"`)
	tool("biome", `test ! -e /sdk/bin/lib.d.ts
test "$*" = "check ."`)
	tool("node", `test "$1" = "/node_modules/vitest/vitest.mjs"
test "$(cat "$1")" = pinned
test "$2" = run
test ! -w /work && test ! -w /node_modules
test -x /node_modules/tools/pack
test ! -x /node_modules/tools/other
case " $* " in *" --passWithNoTests=false "*) ;; *) exit 1 ;; esac
test "$NODE_OPTIONS" = --disable-wasm-trap-handler`)
	profile := filepath.Join(dir, "checks.json")
	archive := filepath.Join(dir, "js.tar")
	pack := func(entry string) {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, file := range []string{"package.json", "bun.lock", entry, "node_modules/tools/pack", "node_modules/tools/other"} {
			mode := int64(0600)
			if strings.HasPrefix(file, "node_modules/tools/") {
				mode = 0755
			}
			body := "pinned"
			if file == "package.json" {
				body = manifest
			}
			if err := tw.WriteHeader(&tar.Header{Name: file, Mode: mode, Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		write(archive, buf.String())
		write(profile, fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["vitest","run"],["tsc","--noEmit","-p","app.json"],["biome","check","."]],
			"toolchains":{"node":%q,"tsc":%q,"biome":%q},"dependencies":{"archive":%q,"sha256":"%x","executables":["node_modules/tools/pack"]}}`, dir, dir, dir, archive, sha256.Sum256(buf.Bytes())))
	}
	pack("node_modules/other/package.json")
	if _, err := ValidateForRepo(profile, "o/r"); err == nil || !strings.Contains(err.Error(), "lib.d.ts") {
		t.Fatal("accepted compiler without its declarations", err)
	}
	write(filepath.Join(bin, "lib.d.ts"), "declarations")
	if _, err := ValidateForRepo(profile, "o/r"); err == nil || !strings.Contains(err.Error(), "Vitest runner") {
		t.Fatal("accepted package archive without runner", err)
	}
	pack("node_modules/vitest/vitest.mjs")
	valid, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bun.lock", "node_modules/../bun.lock", "node_modules/tools/*", "node_modules/tools",
		"node_modules/tools/unknown", "node_modules/vitest/vitest.mjs", `node_modules/tools/pack","node_modules/tools/pack`} {
		write(profile, strings.Replace(string(valid), "node_modules/tools/pack", name, 1))
		if _, err := ValidateForRepo(profile, "o/r"); err == nil || !strings.Contains(err.Error(), "executable") {
			t.Fatalf("helper %q: %v", name, err)
		}
	}
	write(profile, string(valid))
	p, _, err := readProfile(profile, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(tree, "package.json"), manifest)
	write(filepath.Join(tree, "bun.lock"), "pinned")
	write(filepath.Join(tree, "vitest.mjs"), "candidate")
	if err := p.preparePackages(t.Context(), tree, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, argv := range p.commands {
		if err := p.run(t.Context(), nil, tree, argv); err != nil {
			t.Fatal(argv[0], err)
		}
	}
}

func TestBunWorkspaceInputs(t *testing.T) {
	const root = `{"workspaces":["api","tools/cli"]}`
	const child = "tools/cli/package.json"
	inputs := map[string]string{"package.json": root, "bun.lock": "locked", "api/package.json": "{}", child: `{"name":"cli"}`}
	tree := t.TempDir()
	for name, body := range inputs {
		path := filepath.Join(tree, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pack := func(manifest, member, source string, extra ...string) validationProfile {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		// The manifest can come after the nested inputs.
		if err := tw.WriteHeader(&tar.Header{Name: "node_modules/", Typeflag: tar.TypeDir, Mode: 0700}); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{member, "api/package.json", "bun.lock", "package.json"} {
			body := inputs[name]
			if name == "package.json" {
				body = manifest
			}
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "bun.tar")
		if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		files, err := json.Marshal(append([]string{}, extra...))
		if err != nil {
			t.Fatal(err)
		}
		d, err := parseDependencies([]byte(fmt.Sprintf(`{"archive":%q,"sha256":"%x","lock_source":%q,"inputs":%s}`, path, sha256.Sum256(buf.Bytes()), source, files)), [][]string{{"bun", "test"}})
		if err != nil {
			t.Fatal(err)
		}
		return validationProfile{dependencies: d}
	}
	for _, bad := range []validationProfile{
		pack(root, child, "operator"), pack(root, "wrong/package.json", "project"),
		pack(root, child, "project", child),
		pack(`{"workspaces":["api"]}`, child, "project"),
		pack(`{"workspaces":[],"workspaces":["api","tools/cli"]}`, child, "project"),
		pack(`{"workspaces":["api","tools/*"]}`, "tools/*/package.json", "project"),
	} {
		if err := bad.preparePackages(t.Context(), "", t.TempDir()); err == nil {
			t.Fatal("unsupported workspace passed preflight")
		}
	}
	fixture := pack(`{"workspaces":["api"]}`, child, "project", child)
	if err := fixture.preparePackages(t.Context(), "", t.TempDir()); err != nil {
		t.Fatal("explicit manifest outside the workspace", err)
	}
	p := pack(root, child, "project")
	for _, candidate := range []string{"", tree} {
		if err := p.preparePackages(t.Context(), candidate, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	// A similarly spelled field must never change the exact workspace list.
	ambiguous := pack(`{"workspaces":["api","tools/cli","extra"],"Workspaces":["api","tools/cli"]}`, child, "project")
	if err := ambiguous.preparePackages(t.Context(), "", t.TempDir()); err == nil {
		t.Error("case-insensitive decoding dropped a required workspace")
	}
	original := inputs[child]
	for _, nested := range []string{`{"workspaces":[]}`, `{"workspaces":null}`} {
		inputs[child] = nested
		bad := pack(root, child, "project")
		if err := bad.preparePackages(t.Context(), "", t.TempDir()); err == nil {
			t.Error("accepted nested workspace declaration", nested)
		}
	}
	inputs[child] = original
	for _, name := range []string{"tools/node_modules", "tools/cli/bun.lock", child} {
		path := filepath.Join(tree, name)
		if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := p.preparePackages(t.Context(), tree, t.TempDir()); err == nil || !strings.Contains(err.Error(), filepath.Base(name)) {
			t.Fatalf("workspace change %s: %v", name, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tree, child), []byte(inputs[child]), 0600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(tree, "tools")
	if err := os.Rename(parent, parent+"-other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("tools-other", parent); err != nil {
		t.Fatal(err)
	}
	if err := p.preparePackages(t.Context(), tree, t.TempDir()); err == nil || !strings.Contains(err.Error(), "linked workspace") {
		t.Fatal("accepted a linked workspace parent", err)
	}
}

func TestPackagePreflightRejectsFileAsDirectory(t *testing.T) {
	requireSandbox(t)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range []string{"pyproject.toml", "uv.lock", "site-packages/lib", "site-packages/lib/child.js"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "modules.tar")
	if err := os.WriteFile(f, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["python3","-m","pytest"]],"dependencies":{"archive":%q,"sha256":"%x"}}`, f, sha256.Sum256(buf.Bytes()))
	profile := filepath.Join(dir, "profile.json")
	if err := os.WriteFile(profile, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateForRepo(profile, "o/r"); err == nil || !strings.Contains(err.Error(), "site-packages/lib") {
		t.Fatalf("preflight should reject namespace collision, got %v", err)
	}
}

func TestPackageArchiveScope(t *testing.T) {
	for _, name := range []string{"../hidden", "node_modules/../../hidden", "node_modules/link", "other/something", "uv.lock"} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		h := &tar.Header{Name: name, Mode: 0600}
		if strings.HasSuffix(name, "/link") {
			h.Typeflag, h.Linkname = tar.TypeSymlink, "/etc"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "modules.tar")
		if err := os.WriteFile(f, buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		d, err := parseDependencies([]byte(fmt.Sprintf(`{"archive":%q,"sha256":"%x"}`, f, sha256.Sum256(buf.Bytes()))), [][]string{{"bun", "test"}})
		if err != nil {
			t.Fatal(err)
		}
		p := validationProfile{dependencies: d}
		if err := p.preparePackages(t.Context(), "", t.TempDir()); err == nil || !strings.Contains(err.Error(), "archive member") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
