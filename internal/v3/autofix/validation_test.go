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
