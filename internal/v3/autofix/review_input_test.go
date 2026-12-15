package autofix

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReviewReadsOnlyCommittedBranchChanges(t *testing.T) {
	s := newStackFixture(t)
	s.git("", "config", "remote.origin.url", "git@github.com:O/R.git")
	before := s.file("100644", "a.go", "base\n") + s.file("100644", "old.go", "retired\n")
	fork := s.commit(before)
	base := s.commit(before+s.file("100644", "main.go", "unrelated base work\n"), fork)
	head := s.commit(s.file("100755", "a.go", "edited\nline two")+s.file("100644", "new file.go", "new\n"), fork)
	// A worktree can have a different HEAD and uncommitted content.
	dir := filepath.Join(t.TempDir(), "dirty source")
	s.git("", "worktree", "add", "--detach", dir, base)
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("private scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := PrepareReview(t.Context(), dir, "o/r", base, head)
	if err != nil {
		t.Fatal(err)
	}
	scope := input.Scope()
	if scope.Base != base || scope.Head != head || scope.MergeBase != fork || len(scope.Digest) != 64 ||
		!slices.Equal(scope.Files, []string{"a.go", "new file.go", "old.go"}) || !slices.Equal(input.lines, []int{2, 1, 0}) {
		t.Fatalf("wrong branch scope: %+v %v", scope, input.lines)
	}
	scope.Files[0] = "other.go"
	var changes []reviewFile
	if err := json.Unmarshal(bytes.TrimPrefix(input.prompt, []byte(reviewInstructions)), &changes); err != nil ||
		len(changes) != 3 || changes[0].Before != "base\n" || changes[0].After != "edited\nline two" || changes[0].AfterMode != "100755" ||
		changes[1].BeforeMode != "000000" || changes[2].AfterMode != "000000" || input.Scope().Files[0] != "a.go" {
		t.Fatalf("review contents: %+v, %v", changes, err)
	}
	if got := git(t, dir, "status", "--porcelain"); got != "M a.go" {
		t.Fatal("review touched checkout", got)
	}
	if _, err := PrepareReview(t.Context(), dir, "o/other", base, head); err == nil {
		t.Fatal("reviewed another repository")
	}
}

func TestReviewNeverSilentlyOmitsChanges(t *testing.T) {
	s := newStackFixture(t)
	base := s.commit("")
	ok := s.file("100644", "main.go", "data")
	for name, extra := range map[string]string{
		"binary":  s.file("100644", "b.go", "x\x00x"),
		"large":   s.file("100644", "b.go", strings.Repeat("a", maxPrompt)),
		"encoded": s.file("100644", "b.go", strings.Repeat("<", maxPrompt/4)),
		"hidden":  s.file("100644", ".env.go", "example"),
		"link":    s.file("120000", "link.go", "main.go"),
		"unknown": s.file("100644", "data.bin", "example"),
	} {
		head := s.commit(ok+extra, base)
		if input, err := PrepareReview(t.Context(), s.dir, "", base, head); err == nil || len(input.prompt) != 0 {
			t.Errorf("%s: partial review accepted", name)
		}
	}
	head := s.commit(ok, base)
	for _, invalid := range []string{head[:7], base, "HEAD", s.git("", "rev-parse", head+"^{tree}"), s.commit("", base)} {
		if _, err := PrepareReview(t.Context(), s.dir, "", base, invalid); err == nil {
			t.Fatal("accepted invalid or empty comparison", invalid)
		}
	}
}
