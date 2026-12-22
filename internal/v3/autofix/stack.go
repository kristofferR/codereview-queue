package autofix

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Normally the fix has a single parent. At the next layer, require the
// previous grant's exact second parent as well. Never take a merge on trust.
type stackPatch struct {
	base, tip string
	merged    string
}

// build writes only an unreferenced candidate into the coordinator's store.
func (fix stackPatch) build(ctx context.Context, bare, child string) (string, error) {
	base, parent := fix.base, fix.tip
	if !filepath.IsAbs(bare) || !fullSHA.MatchString(base) || !fullSHA.MatchString(parent) ||
		!fullSHA.MatchString(child) || base == parent || base == child || parent == child {
		return "", errors.New("stack merge requires an absolute bare repository and three distinct commit IDs")
	}
	parents := []string{base}
	if fix.merged != "" {
		if !fullSHA.MatchString(fix.merged) || fix.merged == base || fix.merged == parent || fix.merged == child {
			return "", errors.New("invalid second parent for a propagated fix")
		}
		parents = append(parents, fix.merged)
	}
	name, email, err := CommitAuthor()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "crq-stack-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	g := objectGit{dir: dir, env: []string{"GIT_OBJECT_DIRECTORY=" + filepath.Join(bare, "objects"),
		"GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_ATTR_NOSYSTEM=1"}}
	if err := g.prepare(ctx, bare); err != nil {
		return "", err
	}
	if err := g.checkObjects(ctx, base+"\n"+parent+"\n"+child+"\n", "commit", 1<<20, 3<<20); err != nil {
		return "", err
	}
	pt, err := g.history(ctx, base, parent, parents...)
	if err != nil {
		return "", err
	}
	ct, err := g.history(ctx, base, child)
	if err != nil {
		return "", err
	}
	if common, err := g.git(ctx, "", "merge-base", "--all", parent, child); err != nil || common != base+"\n" {
		return "", errors.New("stack heads must have exactly the expected merge base")
	}
	patch, err := g.delta(ctx, base, parent)
	if err != nil {
		return "", err
	}
	layer, err := g.delta(ctx, base, child)
	if err != nil {
		return "", err
	}
	if err := g.checkChanges(ctx, base, patch, layer); err != nil {
		return "", err
	}
	tree, err := g.object(ctx, "", "merge-tree", "--write-tree", "--no-messages", child, parent)
	if err != nil {
		return "", errors.New("stack merge conflicted or failed, manual review required")
	}
	// Prove both patches survived byte-for-byte, including modes and blob IDs.
	if got, err := g.delta(ctx, child, tree); err != nil || got != patch {
		return "", errors.New("stack merge changed the reviewed fix")
	}
	if got, err := g.delta(ctx, parent, tree); err != nil || got != layer {
		return "", errors.New("stack merge changed the child layer")
	}
	date := fmt.Sprintf("@%d +0000", max(pt, ct)+1)
	for _, role := range []string{"GIT_AUTHOR_", "GIT_COMMITTER_"} {
		g.env = append(g.env, role+"NAME="+name, role+"EMAIL="+email, role+"DATE="+date)
	}
	return g.object(ctx, "Merge reviewed parent fix into stacked branch\n", "commit-tree", tree, "-p", child, "-p", parent)
}

type objectGit struct {
	dir       string
	env       []string
	maxOutput int // of one command, 256 KiB unless set
}

// Use only the fetched objects. The scratch Git directory has no inherited
// refs, hooks, grafts, attributes, merge drivers or repository configuration.
func (g objectGit) init(ctx context.Context, common string) error {
	for _, dir := range []string{common, filepath.Join(common, "objects"), filepath.Join(common, "objects", "info")} {
		if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
			return errors.New("expected a local Git object store")
		}
	}
	for _, file := range []string{"alternates", "http-alternates"} {
		if _, err := os.Lstat(filepath.Join(common, "objects", "info", file)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("external Git object stores are not supported")
		}
	}
	_, err := run(ctx, g.dir, nil, "git", "init", "--bare", "--template=", "--quiet", "--object-format=sha1", ".")
	return err
}

func (g objectGit) prepare(ctx context.Context, bare string) error {
	if err := g.init(ctx, bare); err != nil {
		return err
	}
	config := filepath.Join(bare, "config")
	if st, err := os.Lstat(config); err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return errors.New("expected a private bare repository configuration")
	}
	if ok, err := g.git(ctx, "", "config", "--no-includes", "--file", config, "--type=bool", "--get", "core.bare"); err != nil || ok != "true\n" {
		return errors.New("stack merge requires a bare repository")
	}
	// Preserve the fetch boundaries so a truncated second parent cannot
	// become evidence of complete ancestry.
	shallow := filepath.Join(bare, "shallow")
	st, err := os.Lstat(shallow)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return errors.New("invalid shallow history")
	}
	data, err := os.ReadFile(shallow)
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(data)) {
		if !fullSHA.MatchString(strings.TrimSuffix(line, "\n")) {
			return errors.New("invalid shallow boundary")
		}
	}
	return os.WriteFile(filepath.Join(g.dir, "shallow"), data, 0600)
}

func (g objectGit) history(ctx context.Context, base, head string, parents ...string) (int64, error) {
	const limit = 128
	bad := errors.New("stack needs the exact parent fix and complete ancestry within 128 commits of the base")
	out, err := g.git(ctx, "", "rev-list", "--timestamp", "--parents", "--max-count="+strconv.Itoa(limit+1), base+".."+head, "--")
	if err != nil {
		return 0, err
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) > limit {
		return 0, bad
	}
	tip := strings.Fields(lines[0])
	if len(tip) < 3 || tip[1] != head || len(parents) != 0 && !slices.Equal(tip[2:], parents) {
		return 0, bad
	}
	stamp, err := strconv.ParseInt(tip[0], 10, 64)
	if err != nil || stamp <= 0 || stamp >= 253402300799 {
		return 0, bad
	}
	// A previous propagation can reach the base's older ancestors through
	// the child's original work. Only a root outside the base's ancestry
	// indicates a disconnected history or an unverified shallow boundary.
	for _, line := range lines {
		if len(strings.Fields(line)) < 3 {
			return 0, bad
		}
	}
	return stamp, nil
}

func (g objectGit) delta(ctx context.Context, from, to string) (string, error) {
	return g.git(ctx, "", "diff-tree", "--no-commit-id", "--raw", "-r", "-z", "--no-renames",
		"--no-abbrev", "--no-ext-diff", "--no-textconv", from, to, "--")
}

func (g objectGit) checkChanges(ctx context.Context, base string, deltas ...string) error {
	seen := make(map[string]bool) // folded path -> still a file after the change
	var blobs, names strings.Builder
	for _, delta := range deltas {
		parts := strings.Split(delta, "\x00")
		if len(parts) < 3 || len(parts) > 2*512+1 || len(parts)%2 != 1 || parts[len(parts)-1] != "" {
			return errors.New("each stack layer must change 1 to 512 files")
		}
		for i := 0; i < len(parts)-1; i += 2 {
			header, name := parts[i], parts[i+1]
			key := strings.ToLower(name)
			if _, duplicate := seen[key]; !regularChange.MatchString(header+"\x00") || len(name) > 1024 || !validCoveragePath(name) ||
				path.Base(key) == ".gitattributes" || path.Base(key) == ".gitmodules" || duplicate {
				return errors.New("stack changes must be disjoint regular files without attribute or submodule edits")
			}
			seen[key] = !strings.HasSuffix(header, " D")
			names.WriteString(name + "\x00")
			for _, id := range strings.Fields(header)[2:4] {
				if id != strings.Repeat("0", 40) {
					blobs.WriteString(id + "\n")
				}
			}
		}
	}
	for name, survives := range seen {
		if !survives {
			continue
		}
		for i := range name {
			if name[i] == '/' && seen[name[:i]] {
				return errors.New("stack changes use the same path as a file and a directory")
			}
		}
	}
	if err := g.checkObjects(ctx, blobs.String(), "blob", 8<<20, 32<<20); err != nil {
		return err
	}
	// Both deltas forbid .gitattributes edits, so the base rules apply to
	// every changed path, including additions on either side.
	out, err := g.git(ctx, names.String(), "check-attr", "--source="+base, "--stdin", "-z", "--all")
	attrs := strings.Split(out, "\x00")
	if err != nil || len(attrs)%3 != 1 || attrs[len(attrs)-1] != "" {
		return errors.New("cannot verify stack attributes")
	}
	for i := 1; i < len(attrs); i += 3 {
		switch attrs[i] {
		case "merge", "filter", "working-tree-encoding":
			return errors.New("stack path has a merge, filter or encoding attribute")
		}
	}
	return nil
}

func (g objectGit) checkObjects(ctx context.Context, ids, kind string, each, combined int64) error {
	out, err := g.git(ctx, ids, "cat-file", "--batch-check")
	if err != nil || strings.Count(out, "\n") != strings.Count(ids, "\n") {
		return fmt.Errorf("incomplete %s inventory", kind)
	}
	var total int64
	for line := range strings.Lines(out) {
		var id string
		id, ids, _ = strings.Cut(ids, "\n")
		text, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), id+" "+kind+" ")
		size, err := strconv.ParseInt(text, 10, 64)
		if !ok || err != nil || size < 0 || size > each || total+size > combined {
			return fmt.Errorf("invalid or oversized %s (limit %d bytes each, %d bytes combined)", kind, each, combined)
		}
		total += size
	}
	return nil
}

func (g objectGit) object(ctx context.Context, input string, args ...string) (string, error) {
	out, err := g.git(ctx, input, args...)
	id, ok := strings.CutSuffix(out, "\n")
	if err != nil || !ok || !fullSHA.MatchString(id) {
		return "", fmt.Errorf("git %s did not produce a single verified object", args[0])
	}
	return id, nil
}

type objectOutput struct {
	buf   strings.Builder
	limit int
	full  bool
}

var errOutputLimit = errors.New("Git output exceeds its limit")

func (b *objectOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.full = true
		return 0, errOutputLimit
	}
	return b.buf.Write(p)
}

func (g objectGit) git(ctx context.Context, input string, args ...string) (string, error) {
	flags := []string{"--git-dir=.", "-c", "core.hooksPath=/dev/null", "-c", "core.attributesFile=/dev/null",
		"-c", "core.commitGraph=false", "-c", "merge.renames=false", "-c", "pack.threads=1"}
	cmd := command(ctx, g.dir, strings.NewReader(input), "git", append(flags, args...)...)
	cmd.Env = append(cmd.Env, g.env...)
	out := objectOutput{limit: cmp.Or(g.maxOutput, 256<<10)}
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if out.full {
			return out.buf.String(), errOutputLimit // the start is enough to recognize a binary file
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return out.buf.String(), nil
}
