package autofix

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidationProfileRejectsInvalidInput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checks.json")
	const base = `"version":1,"repo":"o/r","commands":[["python3","-m","unittest"]]`
	testCases := []struct{ body, want string }{
		{base + `,"repo":"o/r"`, "repeated"},
		{base + `,"Repo":"o/r"`, "unknown"},
		{base + `,"timeout_seconds":0`, "timeout"},
		{base + `,"timeout_seconds":1801`, "timeout"},
		{base + `,"timeout_seconds":null`, "invalid field"},
		{base + `,"memory_gib":3`, "memory_gib"},
		{base + `,"memory_gib":65`, "memory_gib"},
		{base + `,"allowed_paths":null`, "invalid field"},
		{base + `,"allowed_paths":"src/"`, "invalid field"},
		{base + `,"allowed_paths":[]`, "allowed_paths"},
		{base + `,"allowed_paths":[null]`, "allowed_paths"},
		{base + `,"allowed_paths":["src/"],"allowed_paths":["tests/"]`, "repeated"},
		{base + `,"allowed_paths":["src/","src/"]`, "duplicate"},
		{base + `,"allowed_paths":["src","src/"]`, "duplicate"},
		{base + `,"allowed_paths":["src/bin/job","src/"]`, "overlapping"},
		{base + `,"allowed_paths":["src","src/code"]`, "overlapping"},
		{base + `,"allowed_paths":["\ud800"]`, "allowed_paths"},
		{base + `,"toolchains":{"go":"/opt/go"}`, "unknown"},
		{base + `,"env":{"GH_TOKEN":"bad"}`, "unknown"},
		{strings.Replace(base, `"o/r"`, `"other/repo"`, 1), "exact repository"},
		{strings.Replace(base, `"o/r"`, `"o/*"`, 1), "exact repository"},
		{strings.Replace(base, `"version":1`, `"version":2`, 1), "version 1"},
		{strings.Replace(base, `"python3","-m","unittest"`, `"sh","-c","true"`, 1), "unsupported"},
		{strings.Replace(base, `"python3","-m","unittest"`, `"/work/check","test"`, 1), "unsupported"},
		{strings.Replace(base, `"python3","-m","unittest"`, `"node","--eval","true"`, 1), "unsupported"},
		{strings.Replace(base, `"unittest"`, `"unittest","--help"`, 1), "unsupported"},
		{strings.Replace(base, `"unittest"`, `"unittest","bad\u0000name"`, 1), "unsupported"},
		{base + `} {}`, "one JSON"},
	}
	for _, tc := range testCases {
		if err := os.WriteFile(path, []byte("{"+tc.body+"}"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ValidateForRepo(path, "o/r"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected %q, got %v", tc.body, tc.want, err)
		}
	}
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidatorID(path); err == nil || !strings.Contains(err.Error(), "writable only") {
		t.Fatal("unsafe profile mode", err)
	}
	for _, cmd := range [][]string{{"go", "test", "./..."}, {"go", "vet", "./..."}, {"bun", "test"}, {"node", "--test"}, {"python3", "-m", "pytest"}} {
		if !testCommand(cmd) {
			t.Fatal("rejected supported command", cmd)
		}
	}
}

func TestOperatorLockInputs(t *testing.T) {
	for _, tc := range []struct{ tool, manifest, lock, alternative string }{
		{"node", "package.json", "bun.lock", "package-lock.json"},
		{"python3", "pyproject.toml", "uv.lock", "pylock.test.toml"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			tree, bundle := t.TempDir(), t.TempDir()
			write := func(dir, name, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			input := fmt.Sprintf(`{"archive":%q,"sha256":%q`, filepath.Join(bundle, "packages.tar"), strings.Repeat("a", 64))
			parse := func(source string) (testDependencies, error) {
				return parseDependencies([]byte(input+source+"}"), [][]string{{tc.tool}})
			}
			if _, err := parse(`,"lock_source":"auto"`); err == nil {
				t.Fatal("accepted unknown source")
			}
			write(bundle, tc.manifest, "exact")
			write(bundle, tc.lock, "pinned")
			write(tree, tc.manifest, "exact")
			original, err := parse("")
			if err != nil || original.checkInputs(tree, bundle) == nil {
				t.Fatal("missing project lock must require opt-in", err)
			}
			d, err := parse(`,"lock_source":"operator"`)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.checkInputs(tree, bundle); err != nil {
				t.Fatal(err)
			}
			for _, bad := range []string{`"../outside"`, `"*.txt"`, `"extra","extra"`, fmt.Sprintf("%q", tc.lock), fmt.Sprintf("%q", d.folder+"/lib")} {
				if _, err := parse(`,"inputs":[` + bad + `]`); err == nil {
					t.Errorf("accepted invalid extra input %s", bad)
				}
			}
			scoped, err := parse(`,"lock_source":"operator","inputs":["app/manifest.json"]`)
			if err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{tree, bundle} {
				if err := os.Mkdir(filepath.Join(dir, "app"), 0700); err != nil {
					t.Fatal(err)
				}
				write(dir, "app/manifest.json", "exact")
			}
			if err := scoped.checkInputs(tree, bundle); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(tree, "app"), filepath.Join(tree, "saved")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("saved", filepath.Join(tree, "app")); err != nil {
				t.Fatal(err)
			}
			if err := scoped.checkInputs(tree, bundle); err == nil || !strings.Contains(err.Error(), "linked input") {
				t.Fatal("followed a directory link to a matching dependency input", err)
			}
			write(tree, tc.manifest, "changed")
			if err := d.checkInputs(tree, bundle); err == nil || !strings.Contains(err.Error(), tc.manifest) {
				t.Fatal("accepted changed manifest", err)
			}
			write(tree, tc.manifest, "exact")
			write(tree, tc.lock, "pinned")
			if d.checkInputs(tree, bundle) == nil || original.checkInputs(tree, bundle) != nil {
				t.Fatal("new project lock must replace operator lock")
			}
			if err := os.Rename(filepath.Join(tree, tc.lock), filepath.Join(tree, tc.alternative)); err != nil {
				t.Fatal(err)
			}
			if err := d.checkInputs(tree, bundle); err == nil || !strings.Contains(err.Error(), tc.alternative) {
				t.Fatal("missed package manager change", err)
			}
		})
	}
}

func TestFrontendChecks(t *testing.T) {
	for _, cmd := range [][]string{{"vitest", "run"}, {"tsc", "--noEmit"}, {"tsc", "--noEmit", "-p", "tsconfig.app.json"}, {"biome", "check", "."}} {
		if !testCommand(cmd) {
			t.Fatal("rejected", cmd)
		}
	}
	for _, cmd := range [][]string{
		{"vitest", "run", "--passWithNoTests"}, {"vitest", "watch"}, {"node", "./vitest.mjs", "run"},
		{"tsc", "--noEmit", "--project", "../unrelated"}, {"tsc", "--noEmit", "--showConfig"}, {"tsc", "--build"},
		{"biome", "check", "--write"}, {"biome", "format"},
	} {
		if testCommand(cmd) {
			t.Fatal("accepted", cmd)
		}
	}
}

func TestCoverageRequiresLiteralFilesOrSubtrees(t *testing.T) {
	for _, name := range []string{"", ".", "/", "./", "./src", "../src", "/src/", "C:/src", "a/../b", "a/./b",
		"src//", "a//b", "a/.GiT/file", "a/ b", "b /c", "src/**", "a?", "[a]", ":(exclude)src", "a\\b", "a\nb"} {
		if _, err := newCoverage([]string{name}); err == nil {
			t.Errorf("accepted ambiguous rule %q", name)
		}
	}
	c, err := newCoverage([]string{"src/", "root file.py", "lib/one.py"})
	if err != nil || !c.Scoped() {
		t.Fatal(c, err)
	}
	for _, name := range []string{"src/name.py", "src/[user]/file.py", "root file.py", "lib/one.py"} {
		if !c.Allows(name) {
			t.Errorf("did not match %q", name)
		}
	}
	for _, name := range []string{"", "src", "src/", "src-peer/name", "Src/name", "src/./file", "src/../test",
		"src/a\nb", "src/.git/config", "root file.py/another", "lib/one.pyc", "lib/two.py"} {
		if c.Allows(name) {
			t.Errorf("matched %q", name)
		}
	}
}

func TestCodexRequiresValidationProfile(t *testing.T) {
	c, p, w, _ := localPublication(t)
	w.Runner, w.Commit = "codex", strings.Repeat("a", 40)
	path := filepath.Join(t.TempDir(), "check")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	id, err := ValidatorID(path)
	if err != nil {
		t.Fatal(err)
	}
	if also, coverage, err := ValidateForRepoWithCoverage(path, p.Repo); err != nil || id != also || coverage.Scoped() || !coverage.Allows("") {
		t.Fatal("existing executable identity or scope changed", err)
	}
	if err := c.Publish(t.Context(), p, w, Validator{Path: path, ID: id}, func(context.Context) (time.Time, error) {
		return time.Time{}, fmt.Errorf("unexpected authorization")
	}); err == nil || !strings.Contains(err.Error(), "requires an isolated validation profile") {
		t.Fatal("Codex accepted a host executable", err)
	}
}
