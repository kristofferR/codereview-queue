package autofix

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type stackFixture struct {
	t                        *testing.T
	dir, base, parent, child string
	original, fixed, added   string
}

func (s stackFixture) git(input string, args ...string) string {
	s.t.Helper()
	cmd := command(s.t.Context(), s.dir, strings.NewReader(input), "git", args...)
	for _, role := range []string{"GIT_AUTHOR_", "GIT_COMMITTER_"} {
		cmd.Env = append(cmd.Env, role+"NAME=Untrusted", role+"EMAIL=fixture@example.invalid",
			role+"DATE=@1700000000 +0000")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %v: %s (%v)", args, out, err)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func (s stackFixture) file(mode, name, data string) string {
	s.t.Helper()
	return mode + " blob " + s.git(data, "hash-object", "-w", "--stdin") + "\t" + name + "\x00"
}

func (s stackFixture) commit(files string, parents ...string) string {
	s.t.Helper()
	args := []string{"commit-tree", s.git(files, "mktree", "--missing", "-z")}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return s.git("untrusted subject and body\n", args...)
}

func newStackFixture(t *testing.T) stackFixture {
	t.Helper()
	t.Setenv("CRQ_V3_GIT_NAME", "Operator")
	t.Setenv("CRQ_V3_GIT_EMAIL", "123+operator@users.noreply.github.com")
	s := stackFixture{t: t, dir: filepath.Join(t.TempDir(), "private objects.git")}
	if err := os.Mkdir(s.dir, 0700); err != nil {
		t.Fatal(err)
	}
	s.git("", "init", "--bare", "--template=", "--quiet", ".")
	s.original = s.file("100644", "parent.go", "before\n2\n3\n4\n5\n")
	s.fixed = s.file("100644", "parent.go", "after\n2\n3\n4\n5\n")
	s.added = s.file("100755", "child script", "child\n")
	s.base = s.commit(s.original)
	s.parent = s.commit(s.fixed, s.base)
	s.child = s.commit(s.original+s.added, s.base)
	return s
}

func directMerge(ctx context.Context, dir, base, parent, child string) (string, error) {
	return (stackPatch{base: base, tip: parent}).build(ctx, dir, child)
}

func TestStackMergeRequiresPriorGrantForNextLayer(t *testing.T) {
	s := newStackFixture(t)
	first, err := directMerge(t.Context(), s.dir, s.base, s.parent, s.child)
	if err != nil {
		t.Fatal(err)
	}
	last := s.file("100644", "leaf.go", "leaf")
	leaf := s.commit(s.original+s.added+last, s.child)
	step := stackPatch{base: s.child, tip: first}
	for _, unverified := range []string{"", s.base, leaf} {
		step.merged = unverified
		if _, err := step.build(t.Context(), s.dir, leaf); err == nil {
			t.Fatal("propagated an unverified parent merge")
		}
	}
	step.merged = s.parent
	second, err := step.build(t.Context(), s.dir, leaf)
	if err != nil {
		t.Fatal(err)
	}
	if s.git("", "rev-parse", second+"^{tree}") != s.git(s.fixed+s.added+last, "mktree", "-z") ||
		s.git("", "rev-parse", second+"^1") != leaf || s.git("", "rev-parse", second+"^2") != first {
		t.Fatal("second propagation lost one of the three layers")
	}
}

func TestStackMergeDeterministicBareCandidate(t *testing.T) {
	s := newStackFixture(t)
	s.git("", "update-ref", "refs/heads/child", s.child)
	s.git("", "config", "commit.gpgsign", "true")
	s.git("", "config", "gpg.program", "/nonexistent")
	refs := s.git("", "for-each-ref")
	head := s.git("", "symbolic-ref", "HEAD")
	if err := os.WriteFile(filepath.Join(s.dir, "shallow"), []byte(s.base+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tree := s.git(s.fixed+s.added, "mktree", "-z")
	identity := "Operator <123+operator@users.noreply.github.com> 1700000001 +0000"
	want := fmt.Sprintf("tree %s\nparent %s\nparent %s\nauthor %s\ncommitter %s\n\nMerge reviewed parent fix into stacked branch",
		tree, s.child, s.parent, identity, identity)
	var preview string
	for range 2 {
		candidate, err := directMerge(t.Context(), s.dir, s.base, s.parent, s.child)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.git("", "cat-file", "commit", candidate); got != want || preview != "" && candidate != preview {
			t.Fatalf("unexpected candidate %s\n%s", candidate, got)
		}
		preview = candidate
	}
	if s.git("", "for-each-ref") != refs || s.git("", "symbolic-ref", "HEAD") != head {
		t.Fatal("candidate construction changed a ref")
	}
	if _, err := os.Lstat(filepath.Join(s.dir, "index")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("candidate construction created an index")
	}
}

func TestStackMergeRequiresExactCompleteAncestry(t *testing.T) {
	s := newStackFixture(t)
	deeper := s.commit(s.original+s.added+s.file("100644", "extra", "more"), s.child)
	if _, err := directMerge(t.Context(), s.dir, s.base, s.parent, deeper); err != nil {
		t.Fatal(err)
	}
	tag := s.git("object "+s.parent+"\ntype commit\ntag tag\ntagger Test <test@example.invalid> 1700000000 +0000\n\ntest\n", "mktag")
	for _, tc := range []struct{ name, parent, child string }{
		{"abbreviation", s.parent[:10], s.child},
		{"tag", tag, s.child},
		{"missing", strings.Repeat("a", 40), s.child},
		{"parent merge", s.commit(s.fixed, s.base, s.child), s.child},
		{"second fix", s.commit(s.fixed, s.parent), s.child},
		{"already contains fix", s.parent, s.commit(s.fixed+s.added, s.parent)},
		{"unrelated", s.parent, s.commit(s.added)},
		{"empty parent", s.commit(s.original, s.base), s.child},
		{"empty child", s.parent, s.commit(s.original, s.base)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := directMerge(t.Context(), s.dir, s.base, tc.parent, tc.child); err == nil || got != "" {
				t.Fatalf("accepted %s", got)
			}
		})
	}
	if err := os.WriteFile(filepath.Join(s.dir, "shallow"), []byte(s.child+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := directMerge(t.Context(), s.dir, s.base, s.parent, deeper); err == nil {
		t.Fatal("accepted a truncated child history")
	}
}

func TestStackMergeCanPropagateAnotherReviewedFix(t *testing.T) {
	s := newStackFixture(t)
	first, err := directMerge(t.Context(), s.dir, s.base, s.parent, s.child)
	if err != nil {
		t.Fatal(err)
	}
	revised := s.file("100644", "parent.go", "second fix\n")
	next := s.commit(revised, s.parent)
	second, err := directMerge(t.Context(), s.dir, s.parent, next, first)
	if err != nil {
		t.Fatal(err)
	}
	if s.git("", "rev-parse", second+"^{tree}") != s.git(revised+s.added, "mktree", "-z") {
		t.Fatal("second propagation lost the child changes")
	}
	// The child still has a direct edge to the expected base, but now
	// the other side of its previous merge has incomplete ancestry.
	if err := os.WriteFile(filepath.Join(s.dir, "shallow"), []byte(s.child+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := directMerge(t.Context(), s.dir, s.parent, next, first); err == nil {
		t.Fatal("accepted an unverified side of the previous merge")
	}
}

func TestStackMergeRejectsUnsafeOrOverlappingChanges(t *testing.T) {
	s := newStackFixture(t)
	for _, tc := range []struct{ name, files string }{
		{"conflict", s.file("100644", "parent.go", "other\n2\n3\n4\n5\n")},
		{"clean text merge", s.file("100644", "parent.go", "before\n2\n3\n4\nother\n")},
		{"same patch", s.fixed + s.added},
		{"case alias", s.original + s.file("100644", "PARENT.go", "case")},
		{"symlink", s.original + s.file("120000", "link", "file")},
		{"attributes", s.original + s.file("100644", ".gitattributes", "*.go merge=ours")},
		{"control character", s.original + s.file("100644", "name\n.go", "code")},
		{"missing blob", s.original + "100644 blob " + strings.Repeat("a", 40) + "\tmissing\x00"},
		{"large blob", s.original + s.file("100644", "large", strings.Repeat("x", 8<<20+1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := s.commit(tc.files, s.base)
			if got, err := directMerge(t.Context(), s.dir, s.base, s.parent, child); err == nil || got != "" {
				t.Fatalf("accepted %s", got)
			}
		})
	}
}

func TestStackMergeRejectsFileDirectoryConflicts(t *testing.T) {
	s := newStackFixture(t)
	subtree := s.git(s.added, "mktree", "-z")
	child := s.commit(s.original+"040000 tree "+subtree+"\tnew\x00", s.base)
	for _, name := range []string{"new", "New"} {
		parent := s.commit(s.original+s.file("100644", name, "file"), s.base)
		for _, pair := range [][2]string{{parent, child}, {child, parent}} {
			if id, err := directMerge(t.Context(), s.dir, s.base, pair[0], pair[1]); err == nil || id != "" {
				t.Fatalf("accepted %s and new/child script in the same tree", name)
			}
		}
	}
}

func TestStackMergeChecksInheritedAttributes(t *testing.T) {
	s := newStackFixture(t)
	for _, rule := range []string{"parent.go merge=custom", "child* filter=lfs", "parent.go working-tree-encoding=UTF-16", "* text=auto"} {
		attrs := s.file("100644", ".gitattributes", rule+"\n")
		base := s.commit(attrs + s.original)
		parent := s.commit(attrs+s.fixed, base)
		child := s.commit(attrs+s.original+s.added, base)
		_, err := directMerge(t.Context(), s.dir, base, parent, child)
		if (err == nil) != (rule == "* text=auto") {
			t.Fatalf("unexpected result for %q: %v", rule, err)
		}
	}
}

func TestStackMergeRejectsInvalidStoreAndCancellation(t *testing.T) {
	s := newStackFixture(t)
	t.Run("private email", func(t *testing.T) {
		t.Setenv("CRQ_V3_GIT_EMAIL", "operator@example.invalid")
		if _, err := directMerge(t.Context(), s.dir, s.base, s.parent, s.child); err == nil {
			t.Fatal("accepted a personal address")
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := directMerge(ctx, s.dir, s.base, s.parent, s.child); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled build: %v", err)
	}
	s.git("", "config", "core.bare", "false")
	if _, err := directMerge(t.Context(), s.dir, s.base, s.parent, s.child); err == nil {
		t.Fatal("accepted a worktree repository")
	}
	s.git("", "config", "core.bare", "true")
	if err := os.WriteFile(filepath.Join(s.dir, "objects", "info", "alternates"), []byte(s.dir+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := directMerge(t.Context(), s.dir, s.base, s.parent, s.child); err == nil {
		t.Fatal("accepted external objects")
	}
}
