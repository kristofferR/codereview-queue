//go:build linux

package autofix

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestStackPublication(t *testing.T) {
	requireSandbox(t)
	ctx := t.Context()
	_, p, _, remote := localPublication(t)
	t.Setenv("CRQ_V3_GIT_NAME", "Operator")
	t.Setenv("CRQ_V3_GIT_EMAIL", "123+operator@users.noreply.github.com")
	s := stackFixture{t: t, dir: remote}
	parent := s.commit(s.file("100644", "answer", "42"), p.Head)
	const test = `import unittest
from pathlib import Path
class Check(unittest.TestCase):
    def test_change(self):
        self.assertEqual(Path("answer").read_text(), "42")
`
	child := s.commit(s.file("100644", "test_child.py", test), p.Head)
	ref := "refs/heads/" + p.Branch
	s.git("", "update-ref", ref, child)
	s.git("", "update-ref", "refs/heads/parent", parent)
	plan := v3.StackPlan{
		Target: v3.Target{Repo: p.Repo, PR: 2, Head: child}, Branch: p.Branch, ParentBranch: "parent", DefaultBranch: "main",
		Stack: "9", StackBase: "main", Parent: v3.Target{Repo: p.Repo, PR: 1, Head: parent}, Base: p.Head, ParentReceipt: 3, Host: "fixture", Runner: "codex",
	}
	makeProfile := func(paths string) Validator {
		t.Helper()
		filename := filepath.Join(t.TempDir(), "stack.json")
		data := fmt.Sprintf(`{"version":1,"repo":"o/r","commands":[["python3","-m","unittest","test_child"]],"allowed_paths":%s}`, paths)
		if err := os.WriteFile(filename, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		id, err := ValidateForRepo(filename, p.Repo)
		if err != nil {
			t.Fatal(err)
		}
		return Validator{Path: filename, ID: id}
	}
	noGrant := func(context.Context, v3.StackGrant) (time.Time, error) {
		t.Fatal("requested a grant for an ineligible candidate")
		return time.Time{}, nil
	}
	narrow := makeProfile(`["test_child.py"]`)
	if err := Propagate(ctx, plan, narrow, noGrant); err == nil || !strings.Contains(err.Error(), "outside allowed_paths") {
		t.Fatalf("failed to screen the parent fix: %v", err)
	}
	v := makeProfile(`["answer"]`)
	stale := plan
	stale.Parent.Head = plan.Base
	if err := Propagate(ctx, stale, v, noGrant); err == nil || !strings.Contains(err.Error(), "tips have moved") {
		t.Fatal("missed changed parent", err)
	}
	var candidate v3.StackGrant
	denied := errors.New("parent moved during validation")
	err := Propagate(ctx, plan, v, func(_ context.Context, g v3.StackGrant) (time.Time, error) {
		candidate = g
		return time.Time{}, denied
	})
	if !errors.Is(err, denied) || s.git("", "rev-parse", ref) != child || candidate.StackPlan != plan || candidate.Validator != strings.TrimPrefix(v.ID, v.Path+":") {
		t.Fatal("unexpected result for denied grant", candidate, err)
	}
	// Rewinding after authorization would still permit a fast-forward
	// from the advertised branch. The sender must require the exact tip.
	err = Propagate(ctx, plan, v, func(_ context.Context, g v3.StackGrant) (time.Time, error) {
		s.git("", "update-ref", ref, p.Head)
		return time.Now().Add(v3.PublishLease), nil
	})
	if err == nil || s.git("", "rev-parse", ref) != p.Head {
		t.Fatal("overwrote a branch rewind", err)
	}
	s.git("", "update-ref", ref, child)
	calls := 0
	err = Propagate(ctx, plan, v, func(_ context.Context, g v3.StackGrant) (time.Time, error) {
		calls++
		if g != candidate {
			t.Fatal("different merge candidate", g)
		}
		return time.Now().Add(v3.PublishLease), nil
	})
	if err != nil || calls != 1 || s.git("", "rev-parse", ref) != candidate.Commit ||
		s.git("", "rev-parse", ref+"^1") != child || s.git("", "rev-parse", ref+"^2") != parent || s.git("", "rev-parse", "refs/heads/parent") != parent {
		t.Fatalf("expected one fast-forward of the child: calls=%d err=%v", calls, err)
	}
	if err := Propagate(ctx, plan, v, noGrant); err == nil {
		t.Fatal("repeated a stack update")
	}
}
