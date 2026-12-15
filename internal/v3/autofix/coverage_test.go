//go:build linux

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

func TestScopedPublication(t *testing.T) {
	requireSandbox(t)
	c, p, w, remote := localPublication(t)
	w.Runner = "codex"
	for _, dir := range []string{"nested", "src"} {
		if err := os.Mkdir(filepath.Join(c.Path, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const test = `import unittest
from pathlib import Path
class Checks(unittest.TestCase):
    def test_rename(self):
        self.assertTrue(Path("src/check.py").is_file())
        self.assertFalse(Path("nested/check.py").exists())
`
	if err := os.WriteFile(filepath.Join(c.Path, "nested", "check.py"), []byte(test), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, c.Path, "add", "nested/check.py")
	commit(t, c.Path)
	git(t, c.Path, "mv", "nested/check.py", "src/check.py")
	commit(t, c.Path)
	w.Commit = git(t, c.Path, "rev-parse", "HEAD")

	profile := filepath.Join(t.TempDir(), "profile.json")
	write := func(allowed string) Validator {
		t.Helper()
		data := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["python3","-m","unittest","src.check"]],"allowed_paths":%s}`, allowed)
		if err := os.WriteFile(profile, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		id, coverage, err := ValidateForRepoWithCoverage(profile, p.Repo)
		if err != nil || !coverage.Scoped() || !coverage.Allows("src/check.py") || coverage.Allows("fixtures/input") {
			t.Fatal("preflight scope", coverage, err)
		}
		return Validator{Path: profile, ID: id}
	}
	noGrant := func(context.Context) (time.Time, error) {
		t.Fatal("unauthorized publication request")
		return time.Time{}, nil
	}
	limited := write(`["src/"]`)
	if err := c.Publish(t.Context(), p, w, limited, noGrant); err == nil || !strings.Contains(err.Error(), "outside allowed_paths") {
		t.Fatal("missed a transient edit outside src/", err)
	}
	expanded := write(`["src/","nested/check.py"]`)
	if err := c.Publish(t.Context(), p, w, limited, noGrant); err == nil || !strings.Contains(err.Error(), "profile bytes") {
		t.Fatal("accepted a changed scope for the existing receipt", err)
	}
	if git(t, remote, "rev-parse", "refs/heads/"+p.Branch) != p.Head || git(t, c.Path, "rev-parse", "HEAD") != w.Commit {
		t.Fatal("failed publication must leave the branch and worker commit intact")
	}
	if err := c.Publish(t.Context(), p, w, expanded, func(context.Context) (time.Time, error) {
		return time.Now().Add(time.Minute), nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := git(t, remote, "rev-parse", "refs/heads/"+p.Branch); got != w.Commit {
		t.Fatal("scoped validator did not publish the exact candidate", got)
	}
}
