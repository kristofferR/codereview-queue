package autofix

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Coverage limits what a validator can approve. The zero value keeps
// profiles without allowed_paths and trusted executables unscoped.
type Coverage struct {
	paths map[string]bool // literal path -> subtree
}

// Send the profile's literal rules with a local claim and start, without
// exposing the validator's path or commands to the writer.
func (c Coverage) MarshalJSON() ([]byte, error) {
	var paths []string
	for name, tree := range c.paths {
		if tree {
			name += "/"
		}
		paths = append(paths, name)
	}
	slices.Sort(paths)
	return json.Marshal(paths)
}

func (c *Coverage) UnmarshalJSON(data []byte) error {
	var paths []string
	if err := json.Unmarshal(data, &paths); err != nil || paths == nil {
		return errors.New("expected an allowed_paths list")
	}
	next, err := newCoverage(paths)
	if err == nil {
		*c = next
	}
	return err
}

func newCoverage(allowed []string) (Coverage, error) {
	if allowed == nil {
		return Coverage{}, nil
	}
	if len(allowed) == 0 {
		return Coverage{}, errors.New("allowed_paths must contain at least one file or subtree")
	}
	c := Coverage{paths: make(map[string]bool, len(allowed))}
	for i, rule := range allowed {
		name, tree := strings.CutSuffix(rule, "/")
		if !validCoveragePath(name) || strings.ContainsAny(name, "*?[]") {
			return Coverage{}, fmt.Errorf("allowed_paths entry %d needs a literal repository path", i+1)
		}
		if _, duplicate := c.paths[name]; duplicate {
			return Coverage{}, errors.New("duplicate file or subtree in allowed_paths")
		}
		c.paths[name] = tree
	}
	for name := range c.paths {
		if _, found := c.ancestor(name); found {
			return Coverage{}, errors.New("overlapping files or subtrees in allowed_paths")
		}
	}
	return c, nil
}

func validCoveragePath(name string) bool {
	if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\uFFFD") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.TrimSpace(part) != part || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

func (c Coverage) ancestor(name string) (tree, found bool) {
	for i := range name {
		if name[i] == '/' {
			if tree, found := c.paths[name[:i]]; found {
				return tree, true
			}
		}
	}
	return false, false
}

// Scoped reports whether this profile limits publication by file path.
func (c Coverage) Scoped() bool { return len(c.paths) != 0 }

// Allows screens a repository-relative filename, including finding paths
// before claiming work. Publication always checks sensitive paths separately.
func (c Coverage) Allows(name string) bool {
	if !c.Scoped() {
		return true
	}
	if !validCoveragePath(name) {
		return false
	}
	if tree, found := c.paths[name]; found {
		return !tree
	}
	tree, _ := c.ancestor(name)
	return tree
}

// Read Git's NUL-delimited records from the private staged store. Disabling
// rename detection exposes both endpoints. Check worker merges against
// every parent, including edits discarded from a side branch.
func (c Coverage) checkRange(ctx context.Context, staged Checkout, w v3.Work) error {
	if !c.Scoped() {
		return nil
	}
	return checkRange(ctx, staged, w, c.Allows)
}

func checkRange(ctx context.Context, staged Checkout, w v3.Work, allows func(path string) bool) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	mergeDiff := "--diff-merges=separate"
	if w.Runner == "stack" {
		// The coordinator builds this merge on the existing child. Comparing
		// to its second parent would count the child's own files as new.
		// Keep walking the full range, including the incoming commits.
		mergeDiff = "--diff-merges=first-parent"
	}
	cmd := command(ctx, staged.Path, nil, "git", "log", "--format=", "--raw", "-z", "--no-abbrev",
		"--no-renames", "--ignore-submodules=none", "--full-history", mergeDiff, "--root", w.Head+".."+w.Commit, "--")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := checkChanges(out, allows); err != nil {
		cancel()
		_ = cmd.Wait()
		return err
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("check allowed_paths: %w", err)
	}
	return nil
}

// Both old and new modes must be ordinary files or absent. Never follow
// links or traverse submodules, even for files removed from the final tree.
var regularChange = regexp.MustCompile(`^:(000000|100644|100755) (000000|100644|100755) [0-9a-f]{40} [0-9a-f]{40} [ADM]\x00$`)

func checkChanges(out io.Reader, allows func(path string) bool) error {
	r := bufio.NewReader(out)
	for seen := false; ; seen = true {
		header, err := r.ReadSlice(0)
		if err == io.EOF && len(header) == 0 && seen {
			return nil
		}
		if err != nil || !regularChange.Match(header) {
			return errors.New("allowed_paths requires a complete history of regular file changes")
		}
		path, err := r.ReadSlice(0)
		if err != nil || !allows(string(path[:len(path)-1])) {
			return errors.New("change outside allowed_paths, retain this commit for manual review")
		}
	}
}
