package autofix

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type dependencyPin struct {
	archive, digest, lockDigest string
}

func validDigest(digest string) bool {
	h, err := hex.DecodeString(digest)
	return err == nil && len(h) == sha256.Size && digest == strings.ToLower(digest)
}

// Only the pinned packages vary by lock. All branches use the same commands,
// path policy and list of executable helpers.
type testDependencies struct {
	pins        []dependencyPin
	manifest    string
	lock        string
	lockSource  string
	folder      string
	inputs      []string
	executables map[string]bool
}

func parseDependencies(raw json.RawMessage, commands [][]string) (testDependencies, error) {
	var d testDependencies
	if raw == nil {
		return d, nil
	}
	d.lockSource = "project"
	var helpers []string
	var single dependencyPin
	var archives []json.RawMessage
	if err := strictFields(raw, map[string]any{
		"archive": &single.archive, "sha256": &single.digest, "archives": &archives,
		"lock_source": &d.lockSource, "executables": &helpers, "inputs": &d.inputs,
	}); err != nil {
		return d, err
	}
	if d.lockSource != "project" && d.lockSource != "operator" {
		return d, errors.New("dependency lock_source must be project or operator")
	}
	if archives == nil {
		d.pins = []dependencyPin{single}
	} else {
		if single != (dependencyPin{}) || d.lockSource != "project" || len(archives) < 2 || len(archives) > 4 {
			return d, errors.New("use archives instead of archive and sha256 for 2 to 4 distinct project locks")
		}
		seen := make(map[string]bool)
		for _, entry := range archives {
			var pin dependencyPin
			if err := strictFields(entry, map[string]any{
				"archive": &pin.archive, "sha256": &pin.digest, "lock_sha256": &pin.lockDigest,
			}); err != nil {
				return d, fmt.Errorf("dependency archive: %w", err)
			}
			if !validDigest(pin.lockDigest) || seen[pin.lockDigest] {
				return d, errors.New("dependency archives need distinct lowercase lock_sha256 values")
			}
			seen[pin.lockDigest] = true
			d.pins = append(d.pins, pin)
		}
	}
	for _, pin := range d.pins {
		if !filepath.IsAbs(pin.archive) || !validDigest(pin.digest) {
			return d, errors.New("dependencies require an absolute archive path and lowercase SHA-256")
		}
	}
	for _, cmd := range commands {
		switch {
		case cmd[0] == "python3" && d.folder != "node_modules":
			d.manifest, d.lock, d.folder = "pyproject.toml", "uv.lock", "site-packages"
		case (cmd[0] == "bun" || cmd[0] == "node" || cmd[0] == "tsc" || cmd[0] == "biome") && d.folder != "site-packages":
			d.manifest, d.lock, d.folder = "package.json", "bun.lock", "node_modules"
		default:
			return d, errors.New("one dependency archive supports Python or JavaScript tests only")
		}
	}
	slices.Sort(d.inputs)
	for i, name := range d.inputs {
		if !validCoveragePath(name) || strings.ContainsAny(name, "*?[]") || i > 0 && d.inputs[i-1] == name ||
			name == d.manifest || name == d.lock || slices.Contains(strings.Split(name, "/"), d.folder) {
			return d, fmt.Errorf("inputs must name distinct extra dependency files outside %s", d.folder)
		}
	}
	d.executables = make(map[string]bool, len(helpers))
	for _, name := range helpers {
		if !strings.HasPrefix(name, d.folder+"/") || !validCoveragePath(name) || strings.ContainsAny(name, "*?[]") || d.executables[name] {
			return d, fmt.Errorf("executables must name distinct literal files under %s", d.folder)
		}
		d.executables[name] = true
	}
	return d, nil
}

const maxDependencyBytes = 512 << 20

// ErrDependencyInputs is a property of the commit and the pinned bundle.
// The fixer can skip the same head without retrying a network fetch.
var ErrDependencyInputs = errors.New("dependency inputs differ from the profile")

// Host checks exercise extraction. Claim and publication also compare the
// project's inputs against the bundle, each on its own verified commit.
func (p *validationProfile) preparePackages(ctx context.Context, candidate, temp string) error {
	d := p.dependencies
	if len(d.pins) == 0 {
		return nil
	}
	pin := d.pins[0]
	if len(d.pins) > 1 {
		if candidate == "" {
			return errors.New("selecting a dependency archive requires a candidate tree")
		}
		lock, err := dependencyInput(candidate, d.lock)
		if err != nil {
			return err
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(lock))
		i := slices.IndexFunc(d.pins, func(p dependencyPin) bool { return p.lockDigest == digest })
		if i < 0 {
			return fmt.Errorf("%w: no approved archive for %s", ErrDependencyInputs, d.lock)
		}
		pin = d.pins[i]
	}
	st, err := os.Lstat(pin.archive)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() > maxDependencyBytes {
		return errors.New("expected a regular dependency archive up to 512 MiB writable only by its owner")
	}
	f, err := os.Open(pin.archive)
	if err != nil {
		return err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(st, opened) || opened.Mode().Perm()&0022 != 0 {
		return errors.New("dependency archive changed while opening")
	}
	if candidate != "" {
		if err := noLocalPackages(candidate, d.folder); err != nil {
			return err
		}
	}
	dest := filepath.Join(temp, "packages")
	if err := os.Mkdir(dest, 0700); err != nil {
		return err
	}
	output, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer output.Close()
	h := sha256.New()
	source := &io.LimitedReader{R: f, N: maxDependencyBytes + 1}
	reader := io.TeeReader(source, h)
	members := make(map[string]bool)
	if err := d.unpack(ctx, tar.NewReader(reader), output, members); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return err
	}
	if source.N == 0 || hex.EncodeToString(h.Sum(nil)) != pin.digest {
		return errors.New("dependency archive SHA-256 does not match the profile")
	}
	if pin.lockDigest != "" {
		lock, err := os.ReadFile(filepath.Join(dest, d.lock))
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(lock)) != pin.lockDigest {
			return errors.New("dependency archive lock does not match lock_sha256")
		}
	}
	if d.folder == "node_modules" {
		if err := d.checkWorkspaces(output, members, candidate); err != nil {
			return err
		}
	}
	// Strip the archive's permissions at extraction. Only the verified
	// helpers selected in the operator's profile regain owner execute.
	for name := range d.executables {
		if err := output.Chmod(name, 0700); err != nil {
			return fmt.Errorf("prepare dependency executable: %w", err)
		}
	}
	for _, cmd := range p.commands {
		if runsVitest(cmd) {
			if st, err := os.Stat(filepath.Join(dest, vitestRunner)); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
				return errors.New("dependency archive is missing the Vitest runner")
			}
		}
	}
	if candidate != "" {
		if err := d.checkInputs(candidate, dest); err != nil {
			return err
		}
	}
	p.installed = filepath.Join(dest, d.folder)
	return nil
}

func (d testDependencies) checkInputs(candidate, dest string) error {
	if err := matchInput(candidate, dest, d.manifest); err != nil {
		return err
	}
	for _, name := range d.inputs {
		if err := matchInput(candidate, dest, name); err != nil {
			return err
		}
	}
	if d.lockSource != "operator" {
		return matchInput(candidate, dest, d.lock)
	}
	return checkNoLock(candidate, d.folder)
}

func noLocalPackages(candidate, folder string) error {
	_, err := os.Lstat(filepath.Join(candidate, folder))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	default:
		return fmt.Errorf("%w: candidate must not provide %s alongside pinned dependencies", ErrDependencyInputs, folder)
	}
}

// Stop even on a dangling symlink or a switch to another package manager.
func checkNoLock(candidate, folder string) error {
	names := []string{"uv.lock", "poetry.lock", "pdm.lock", "Pipfile.lock", "pylock.toml", "requirements.lock"}
	if folder == "node_modules" {
		names = []string{"bun.lock", "bun.lockb", "pnpm-lock.yaml", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "deno.lock"}
	}
	entries, err := os.ReadDir(candidate)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		namedLock := folder == "site-packages" && strings.HasPrefix(name, "pylock.") && strings.HasSuffix(name, ".toml")
		if namedLock || slices.Contains(names, name) {
			return fmt.Errorf("%w: unexpected candidate lockfile %s", ErrDependencyInputs, name)
		}
	}
	return nil
}

func packageWorkspaces(bundle *os.Root, path string) ([]string, error) {
	data, err := bundle.ReadFile(path)
	invalid := fmt.Errorf("expected a JSON object in %s with optional literal workspace directories", path)
	if err != nil || !json.Valid(data) {
		return nil, invalid
	}
	// Struct decoding folds case and the last duplicate key wins. The
	// package manager reads the literal "workspaces" field.
	dec := json.NewDecoder(bytes.NewReader(data))
	if open, _ := dec.Token(); open != json.Delim('{') {
		return nil, invalid
	}
	var dirs []string
	for dec.More() {
		key, _ := dec.Token()
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return nil, invalid
		}
		if key != "workspaces" {
			continue
		}
		if dirs != nil || json.Unmarshal(raw, &dirs) != nil {
			return nil, invalid
		}
		// Bun treats null as an empty list. Reserve nil for an absent
		// field so a member declaration or repeated key is still visible.
		if dirs == nil {
			dirs = []string{}
		}
	}
	return dirs, nil
}

// A hoisted Bun install has one project lock, but each member manifest
// is also an input. Only literal paths let us prove the full set offline.
func (d testDependencies) checkWorkspaces(bundle *os.Root, members map[string]bool, candidate string) error {
	dirs, err := packageWorkspaces(bundle, d.manifest)
	if err != nil {
		return err
	}
	if len(dirs) > 0 && d.lockSource != "project" {
		return errors.New("workspaces require a committed bun.lock")
	}
	for _, dir := range dirs {
		manifest := dir + "/package.json"
		if !validCoveragePath(dir) || strings.ContainsAny(dir, "*?[]{}!()") || !members[manifest] {
			return fmt.Errorf("expected one bundled manifest for each distinct literal workspace, check %q", dir)
		}
		delete(members, manifest)
		if nested, err := packageWorkspaces(bundle, manifest); err != nil {
			return err
		} else if nested != nil {
			return fmt.Errorf("nested workspace declarations in %s are unsupported", manifest)
		}
		parent := candidate
		for part := range strings.SplitSeq(dir, "/") {
			if part == d.folder {
				return errors.New("workspace cannot be under node_modules")
			}
			if candidate == "" {
				continue
			}
			parent = filepath.Join(parent, part)
			if err := checkInputDirectory(parent, "workspace"); err != nil {
				return fmt.Errorf("workspace %s: %w", dir, err)
			}
			if err := noLocalPackages(parent, d.folder); err != nil {
				return fmt.Errorf("workspace %s: %w", dir, err)
			}
			if err := checkNoLock(parent, d.folder); err != nil {
				return fmt.Errorf("workspace %s: %w", dir, err)
			}
		}
		if candidate != "" {
			if err := matchInput(candidate, bundle.Name(), manifest); err != nil {
				return err
			}
		}
	}
	if len(members) != 0 {
		return errors.New("dependency archive contains an undeclared workspace manifest")
	}
	return nil
}

func (d testDependencies) unpack(ctx context.Context, tr *tar.Reader, output *os.Root, members map[string]bool) error {
	var total int64
	seen := make(map[string]bool)
	installed := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read dependency archive: %w", err)
		}
		name := entry.Name
		isDir := entry.Typeflag == tar.TypeDir
		if isDir {
			name = strings.TrimSuffix(name, "/")
		}
		inPackages := strings.HasPrefix(name, d.folder+"/")
		_, input := slices.BinarySearch(d.inputs, name)
		allowed := inPackages || name == d.folder && isDir || !isDir && (name == d.lock || name == d.manifest || input)
		if !input && !inPackages && !isDir && d.folder == "node_modules" && strings.HasSuffix(name, "/package.json") {
			members[name] = true
			allowed = true
		}
		if !allowed || !fs.ValidPath(name) || strings.Contains(name, `\`) || seen[name] || len(seen) >= 65536 || (!isDir && entry.Typeflag != tar.TypeReg) {
			return errors.New("unexpected or repeated dependency archive member")
		}
		seen[name] = true
		if d.executables[name] && (isDir || entry.Size == 0 || entry.Mode&0100 == 0) {
			return fmt.Errorf("expected a nonempty executable file at %q in dependency archive", name)
		}
		if isDir {
			if err := output.MkdirAll(name, 0700); err != nil {
				return err
			}
			continue
		}
		if !inPackages && entry.Size > 8<<20 {
			return errors.New("dependency manifest or lock exceeds 8 MiB")
		}
		if name == d.lock && d.lockSource == "operator" && entry.Size == 0 {
			return errors.New("operator lockfile is empty")
		}
		if entry.Size > maxDependencyBytes-total {
			return errors.New("dependency contents exceed 512 MiB")
		}
		total += entry.Size
		if inPackages {
			installed = true
		}
		if err := output.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		file, err := output.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(file, tr)
		if err := errors.Join(copyErr, file.Close()); err != nil {
			return err
		}
	}
	// A workspace-only install may leave just the root directory
	// after removing Bun's links. checkWorkspaces verifies every member.
	linksOnly := len(members) > 0 && seen[d.folder]
	if !seen[d.manifest] || !seen[d.lock] || !installed && !linksOnly {
		return fmt.Errorf("archive needs %s, %s and %s", d.manifest, d.lock, d.folder)
	}
	for _, name := range d.inputs {
		if !seen[name] {
			return fmt.Errorf("dependency archive is missing input %q", name)
		}
	}
	for name := range d.executables {
		if !seen[name] {
			return fmt.Errorf("dependency archive is missing executable %q", name)
		}
	}
	return nil
}

// Never follow candidate directory links during host-side checks.
func checkInputDirectory(path, kind string) error {
	if info, err := os.Lstat(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err != nil || !info.IsDir() {
		return fmt.Errorf("%w: missing or linked %s directory", ErrDependencyInputs, kind)
	}
	return nil
}

func dependencyInput(candidate, name string) ([]byte, error) {
	for i := range name {
		if name[i] == '/' {
			if err := checkInputDirectory(filepath.Join(candidate, name[:i]), "input"); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	path := filepath.Join(candidate, name)
	st, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() > 8<<20 {
		return nil, fmt.Errorf("%w: expected a regular candidate %s up to 8 MiB", ErrDependencyInputs, name)
	}
	return os.ReadFile(path)
}

func matchInput(candidate, dest, name string) error {
	want, err := dependencyInput(candidate, name)
	if err != nil {
		return err
	}
	// unpack has already bounded the size and rejected non-regular files.
	got, err := os.ReadFile(filepath.Join(dest, name))
	if err == nil && !bytes.Equal(want, got) {
		return fmt.Errorf("%w: candidate %s does not match the validated dependency archive", ErrDependencyInputs, name)
	}
	return err
}
