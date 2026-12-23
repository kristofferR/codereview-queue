package autofix

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// JSON is always a profile. A failed profile check must never fall back
// to running the file as an executable.
func IsValidationProfile(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".json")
}

// ValidateCommit exercises the tests on one pinned local tree. Only
// publication has the assigned base needed to check a worker's changes.
func ValidateCommit(ctx context.Context, repo, source, head, profile string) (string, error) {
	if !v3.ValidRepo(repo) || !fullSHA.MatchString(head) || !IsValidationProfile(profile) {
		return "", errors.New("validation requires an exact owner/repo, full commit SHA and JSON profile")
	}
	p, id, err := readProfile(profile, repo)
	if err != nil {
		return "", err
	}
	temp, err := os.MkdirTemp("", "crq-validation-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	staged, err := Local(temp, 1)
	if err != nil {
		return "", err
	}
	if err := staged.Prepare(ctx, source, head); err != nil {
		return "", err
	}
	if err := p.runTests(ctx, staged, temp); err != nil {
		return "", err
	}
	return id, nil
}

// ValidateForRepo checks an operator-selected validator before spending a
// worker attempt. Publish repeats the check on the exact bytes it will use.
func ValidateForRepo(path, repo string) (string, error) {
	id, _, err := ValidateForRepoWithCoverage(path, repo)
	return id, err
}

// ValidateForRepoWithCoverage also returns the path policy from the exact
// profile bytes approved for the receipt, without a second archive probe.
func ValidateForRepoWithCoverage(path, repo string) (string, Coverage, error) {
	if !IsValidationProfile(path) {
		id, err := ValidatorID(path)
		return id, Coverage{}, err
	}
	if !v3.ValidRepo(repo) {
		return "", Coverage{}, errors.New("validation needs an exact owner/repo")
	}
	p, id, err := readProfile(path, repo)
	if err != nil {
		return "", Coverage{}, err
	}
	if err := p.probe(context.Background(), ""); err != nil {
		return "", Coverage{}, err
	}
	return id, p.coverage, nil
}

func (p validationProfile) probe(ctx context.Context, candidate string) error {
	// Host preflight must validate even an archive that no current PR uses.
	// Extract one at a time so the temporary space bound stays per archive.
	if pins := p.dependencies.pins; candidate == "" && len(pins) > 1 {
		for i, pin := range pins {
			p.dependencies.pins = []dependencyPin{pin}
			if err := p.probeOne(ctx, ""); err != nil {
				return fmt.Errorf("dependency archive %d: %w", i+1, err)
			}
		}
		return nil
	}
	return p.probeOne(ctx, candidate)
}

func (p validationProfile) probeOne(ctx context.Context, candidate string) error {
	// A host may have Bubblewrap installed while user namespaces are
	// disabled. Check an empty sandbox before claiming billable work.
	temp, err := os.MkdirTemp("", "crq-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	tree := filepath.Join(temp, "candidate")
	if err := os.Mkdir(tree, 0700); err != nil {
		return err
	}
	if err := p.preparePackages(ctx, candidate, temp); err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if err := p.run(ctx, nil, tree, []string{"true"}); err != nil {
		return fmt.Errorf("isolated validation unavailable: %w", err)
	}
	return nil
}

type validationProfile struct {
	repo         string
	timeout      int
	memory       int // GiB for each process
	commands     [][]string
	coverage     Coverage
	tools        map[string]string
	dependencies testDependencies
	installed    string
}

func readProfile(path, repo string) (validationProfile, string, error) {
	var p validationProfile
	const maxSize = 64 << 10
	st, err := os.Lstat(path)
	if !filepath.IsAbs(path) || err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() > maxSize {
		return p, "", errors.New("validation profile needs an absolute path to a regular file up to 64 KiB, writable only by its owner")
	}
	f, err := os.Open(path)
	if err != nil {
		return p, "", err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(st, opened) || opened.Mode().Perm()&0022 != 0 {
		return p, "", errors.New("validation profile changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(data) > maxSize || !utf8.Valid(data) {
		return p, "", errors.New("cannot read validation profile as UTF-8 JSON")
	}
	var version int
	var allowed []string
	var tools, dependencies json.RawMessage
	p.timeout, p.memory = 300, 4
	if err := strictFields(data, map[string]any{
		"version": &version, "repo": &p.repo, "commands": &p.commands, "allowed_paths": &allowed,
		"timeout_seconds": &p.timeout, "memory_gib": &p.memory, "toolchains": &tools, "dependencies": &dependencies,
	}); err != nil {
		return p, "", err
	}
	if version != 1 || !v3.ValidRepo(p.repo) || repo != "" && p.repo != repo {
		return p, "", errors.New("expected a version 1 profile for this exact repository")
	}
	if p.coverage, err = newCoverage(allowed); err != nil {
		return p, "", err
	}
	if p.timeout < 1 || p.timeout > 1800 || len(p.commands) == 0 || len(p.commands) > 8 {
		return p, "", errors.New("validation needs 1 to 8 commands and a timeout of 1 to 1800 seconds")
	}
	if p.memory < 4 || p.memory > 64 {
		return p, "", errors.New("memory_gib needs to be 4 to 64")
	}
	for i, argv := range p.commands {
		if !testCommand(argv) {
			return p, "", fmt.Errorf("unsupported validation command %d", i+1)
		}
		if argv[0] == "vitest" {
			if dependencies == nil {
				return p, "", errors.New("vitest needs a pinned JavaScript dependency archive")
			}
			// Use the bundled runner directly. No package scripts, .bin links or
			// cache writes to the read-only candidate and dependency trees.
			p.commands[i] = []string{"node", vitestRunner, "run", "--configLoader", "runner", "--maxWorkers=2",
				"--maxConcurrency=2", "--passWithNoTests=false", "--no-cache", "--fsModuleCachePath=/tmp/vitest"}
		}
	}
	if p.dependencies, err = parseDependencies(dependencies, p.commands); err != nil {
		return p, "", err
	}
	if tools != nil {
		fields := make(map[string]any)
		paths := make([]string, len(p.commands))
		for i, cmd := range p.commands {
			if cmd[0] != "python3" {
				fields[cmd[0]] = &paths[i]
			}
		}
		if err := strictFields(tools, fields); err != nil {
			return p, "", fmt.Errorf("toolchains: %w", err)
		}
		p.tools = make(map[string]string)
		for i, path := range paths {
			if path != "" {
				p.tools[p.commands[i][0]] = path
			}
		}
	}
	if err := p.checkHost(); err != nil {
		return p, "", err
	}
	return p, fmt.Sprintf("%s:%x", path, sha256.Sum256(data)), nil
}

// Decode only exact, unique keys. encoding/json normally folds case and
// allows a later field to overwrite an earlier scope or command list.
func strictFields(data []byte, fields map[string]any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') || !json.Valid(data) {
		return errors.New("expected one JSON object")
	}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return errors.New("expected an object field name")
		}
		dst, ok := fields[name]
		if !ok {
			return errors.New("unknown or repeated object field")
		}
		delete(fields, name)
		var raw json.RawMessage
		if dec.Decode(&raw) != nil || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, dst) != nil || bytes.Equal(raw, []byte(`""`)) {
			return fmt.Errorf("invalid field %q", name)
		}
	}
	return nil
}

const vitestRunner = "/node_modules/vitest/vitest.mjs"

func runsVitest(argv []string) bool {
	return len(argv) > 1 && argv[0] == "node" && argv[1] == vitestRunner
}

func testCommand(argv []string) bool {
	if len(argv) < 2 || len(argv) > 64 {
		return false
	}
	for _, arg := range argv {
		if arg == "" || len(arg) > 4096 || strings.ContainsAny(arg, "\x00\r\n") || arg == "--version" || arg == "--help" || arg == "-h" {
			return false
		}
	}
	switch argv[0] {
	case "go":
		return argv[1] == "test" || argv[1] == "vet"
	case "bun":
		return argv[1] == "test"
	case "node":
		return argv[1] == "--test"
	case "vitest":
		return len(argv) == 2 && argv[1] == "run"
	case "qmltestrunner":
		return len(argv) == 3 && argv[1] == "-input" && argv[2] == "tests"
	case "biome":
		return argv[1] == "check" && (len(argv) == 2 || len(argv) == 3 && argv[2] == ".")
	case "tsc":
		return argv[1] == "--noEmit" && (len(argv) == 2 ||
			len(argv) == 4 && (argv[2] == "-p" || argv[2] == "--project") && filepath.IsLocal(argv[3]) && !strings.HasPrefix(argv[3], "-"))
	case "python3":
		return len(argv) >= 3 && argv[1] == "-m" && (argv[2] == "unittest" || argv[2] == "pytest")
	default:
		return false
	}
}

func (v Validator) runIsolated(ctx context.Context, staged Checkout, temp string, w v3.Work) error {
	p, id, err := readProfile(v.Path, w.Repo)
	if err != nil {
		return err
	}
	if id != v.ID {
		return errors.New("validation profile bytes do not match the receipt")
	}
	if err := p.coverage.checkRange(ctx, staged, w); err != nil {
		return err
	}
	if d := p.dependencies; len(d.pins) > 1 {
		// An approved lock on a different PR cannot authorize a worker to
		// switch this receipt's validation environment.
		if _, err := staged.git(ctx, "diff-tree", "--quiet", "--no-ext-diff", w.Head, w.Commit, "--", d.lock); err != nil {
			return fmt.Errorf("cannot verify unchanged %s for dependency selection, retain this commit for manual review: %w", d.lock, err)
		}
	}
	return p.runTests(ctx, staged, temp)
}

func (p validationProfile) runTests(ctx context.Context, staged Checkout, temp string) error {
	ctx, stop := context.WithTimeout(ctx, time.Duration(p.timeout)*time.Second)
	defer stop()
	// Export the staged index without the worktree's .git pointer. git
	// archive would let export-ignore hide files from the validation.
	tree := filepath.Join(temp, "candidate")
	if err := os.Mkdir(tree, 0700); err != nil {
		return err
	}
	if _, err := staged.git(ctx, "checkout-index", "--all", "--prefix="+tree+string(os.PathSeparator)); err != nil {
		return fmt.Errorf("prepare isolated candidate: %w", err)
	}
	if err := p.preparePackages(ctx, tree, temp); err != nil {
		return err
	}
	for i, argv := range p.commands {
		staged.Log.Say("Running %s", strings.Join(argv, " "))
		if err := p.run(ctx, staged.Log, tree, argv); err != nil {
			name := argv[0]
			if runsVitest(argv) {
				name = "vitest"
			}
			return fmt.Errorf("isolated validation command %d (%s) failed, retaining commit: %w", i+1, name, err)
		}
	}
	return nil
}

// Existing T3 receipts may name a trusted operator program. A private
// home limits inherited configuration, not filesystem access.
func (v Validator) runTrusted(ctx context.Context, staged Checkout, temp string, w v3.Work) error {
	validate, err := v.prepare(temp)
	if err != nil {
		return err
	}
	cmd := command(ctx, staged.Path, nil, validate)
	cmd.Env = []string{"HOME=" + temp, "PATH=" + os.Getenv("PATH"), "PWD=" + staged.Path, "TMPDIR=" + temp,
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ALLOW_PROTOCOL=file",
		"CRQ_BASE=" + w.Head, "CRQ_COMMIT=" + w.Commit, "CRQ_REPO=" + w.Repo, fmt.Sprintf("CRQ_PR=%d", w.PR)}
	staged.Log.Say("Running %s", filepath.Base(v.Path))
	if err := staged.Log.run(cmd); err != nil {
		return fmt.Errorf("validation failed, keeping the local commit: %w", err)
	}
	return nil
}
