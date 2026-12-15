//go:build linux

package autofix

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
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
		"pyproject.toml": manifest, "uv.lock": lock,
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
	body := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["python3","-m","pytest"]],"dependencies":{"archive":%q,"sha256":"%x"}}`, archive, sha256.Sum256(buf.Bytes()))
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
	write("uv.lock", "changed\n")
	git(t, c.Path, "add", "uv.lock")
	commit(t, c.Path)
	check(git(t, c.Path, "rev-parse", "HEAD"), "uv.lock")
	if err := os.WriteFile(archive, append(buf.Bytes(), 0), 0600); err != nil {
		t.Fatal(err)
	}
	check(w.Commit, "SHA-256")
}

func TestPinnedFrontendChecks(t *testing.T) {
	requireSandbox(t)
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
			if err := tw.WriteHeader(&tar.Header{Name: file, Mode: mode, Size: 6}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte("pinned")); err != nil {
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
	write(filepath.Join(tree, "package.json"), "pinned")
	write(filepath.Join(tree, "bun.lock"), "pinned")
	write(filepath.Join(tree, "vitest.mjs"), "candidate")
	if err := p.preparePackages(t.Context(), tree, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, argv := range p.commands {
		if err := p.run(t.Context(), tree, argv); err != nil {
			t.Fatal(argv[0], err)
		}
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
