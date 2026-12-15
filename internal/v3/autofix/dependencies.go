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

// The profile pins one operator-built archive. Bind only its packages,
// never a developer's home directory, package cache or virtual environment.
type testDependencies struct {
	archive     string
	digest      string
	manifest    string
	lock        string
	lockSource  string
	folder      string
	executables map[string]bool
}

func parseDependencies(raw json.RawMessage, commands [][]string) (testDependencies, error) {
	var d testDependencies
	if raw == nil {
		return d, nil
	}
	d.lockSource = "project"
	var helpers []string
	if err := strictFields(raw, map[string]any{
		"archive": &d.archive, "sha256": &d.digest, "lock_source": &d.lockSource, "executables": &helpers,
	}); err != nil {
		return d, err
	}
	if d.lockSource != "project" && d.lockSource != "operator" {
		return d, errors.New("dependency lock_source must be project or operator")
	}
	if hash, err := hex.DecodeString(d.digest); !filepath.IsAbs(d.archive) || err != nil || len(hash) != sha256.Size || d.digest != strings.ToLower(d.digest) {
		return d, errors.New("dependencies require an absolute archive path and lowercase SHA-256")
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

// Exercise the same extraction before claiming work and before publication.
// Only the latter has a candidate to compare with the packaged inputs.
func (p *validationProfile) preparePackages(ctx context.Context, candidate, temp string) error {
	d := p.dependencies
	if d.archive == "" {
		return nil
	}
	st, err := os.Lstat(d.archive)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() > maxDependencyBytes {
		return errors.New("expected a regular dependency archive up to 512 MiB writable only by its owner")
	}
	f, err := os.Open(d.archive)
	if err != nil {
		return err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(st, opened) || opened.Mode().Perm()&0022 != 0 {
		return errors.New("dependency archive changed while opening")
	}
	if candidate != "" {
		if _, err := os.Lstat(filepath.Join(candidate, d.folder)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("candidate must not provide %s alongside pinned dependencies", d.folder)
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
	if err := d.unpack(ctx, tar.NewReader(reader), output); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return err
	}
	if source.N == 0 || hex.EncodeToString(h.Sum(nil)) != d.digest {
		return errors.New("dependency archive SHA-256 does not match the profile")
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
	match := func(name string) error {
		if !sameInput(filepath.Join(candidate, name), filepath.Join(dest, name)) {
			return fmt.Errorf("candidate %s does not match the validated dependency archive", name)
		}
		return nil
	}
	if err := match(d.manifest); err != nil {
		return err
	}
	if d.lockSource != "operator" {
		return match(d.lock)
	}
	// An operator lock is only for a project without its own lockfile.
	// Stop even on a dangling symlink or a switch to another package manager.
	names := []string{"uv.lock", "poetry.lock", "pdm.lock", "Pipfile.lock", "pylock.toml", "requirements.lock"}
	if d.folder == "node_modules" {
		names = []string{"bun.lock", "bun.lockb", "pnpm-lock.yaml", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "deno.lock"}
	}
	entries, err := os.ReadDir(candidate)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		namedLock := d.folder == "site-packages" && strings.HasPrefix(name, "pylock.") && strings.HasSuffix(name, ".toml")
		if namedLock || slices.Contains(names, name) {
			return fmt.Errorf("operator lock requires %s to be absent from the candidate", name)
		}
	}
	return nil
}

func (d testDependencies) unpack(ctx context.Context, tr *tar.Reader, output *os.Root) error {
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
		allowed := inPackages || name == d.folder && isDir || !isDir && (name == d.lock || name == d.manifest)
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
	if !seen[d.manifest] || !seen[d.lock] || !installed {
		return fmt.Errorf("archive needs %s, %s and %s", d.manifest, d.lock, d.folder)
	}
	for name := range d.executables {
		if !seen[name] {
			return fmt.Errorf("dependency archive is missing executable %q", name)
		}
	}
	return nil
}

func sameInput(a, b string) bool {
	for _, path := range []string{a, b} {
		if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() || st.Size() > 8<<20 {
			return false
		}
	}
	want, err := os.ReadFile(a)
	if err != nil {
		return false
	}
	got, err := os.ReadFile(b)
	return err == nil && bytes.Equal(want, got)
}
