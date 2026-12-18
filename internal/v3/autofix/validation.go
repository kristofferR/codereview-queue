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

// ValidateCommit exercises the publication checks on a pinned local commit
// without claiming work, starting a provider or contacting the writer.
func ValidateCommit(ctx context.Context, repo, source, head, profile string) (string, error) {
	if !v3.ValidRepo(repo) || !fullSHA.MatchString(head) || !IsValidationProfile(profile) {
		return "", errors.New("validation requires an exact owner/repo, full commit SHA and JSON profile")
	}
	id, err := ValidateForRepo(profile, repo)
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
	v := Validator{Path: profile, ID: id}
	if err := v.runIsolated(ctx, staged, repo, temp); err != nil {
		return "", err
	}
	return id, nil
}

// ValidateForRepo checks an operator-selected validator before spending a
// worker attempt. Publish repeats the check on the exact bytes it will use.
func ValidateForRepo(path, repo string) (string, error) {
	if !IsValidationProfile(path) {
		return ValidatorID(path)
	}
	if !v3.ValidRepo(repo) {
		return "", errors.New("validation needs an exact owner/repo")
	}
	p, id, err := readProfile(path, repo)
	if err != nil {
		return "", err
	}
	// A host may have Bubblewrap installed while user namespaces are
	// disabled. Check an empty sandbox before claiming billable work.
	temp, err := os.MkdirTemp("", "crq-probe-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	tree := filepath.Join(temp, "candidate")
	if err := os.Mkdir(tree, 0700); err != nil {
		return "", err
	}
	if err := p.preparePackages(context.Background(), "", temp); err != nil {
		return "", err
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := p.run(ctx, tree, []string{"true"}); err != nil {
		return "", fmt.Errorf("isolated validation unavailable: %w", err)
	}
	return id, nil
}

type validationProfile struct {
	repo         string
	timeout      int
	commands     [][]string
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
	var tools, dependencies json.RawMessage
	p.timeout = 300
	if err := strictFields(data, map[string]any{
		"version": &version, "repo": &p.repo, "commands": &p.commands,
		"timeout_seconds": &p.timeout, "toolchains": &tools, "dependencies": &dependencies,
	}); err != nil {
		return p, "", err
	}
	if version != 1 || !v3.ValidRepo(p.repo) || repo != "" && p.repo != repo {
		return p, "", errors.New("expected a version 1 profile for this exact repository")
	}
	if p.timeout < 1 || p.timeout > 1800 || len(p.commands) == 0 || len(p.commands) > 8 {
		return p, "", errors.New("validation needs 1 to 8 commands and a timeout of 1 to 1800 seconds")
	}
	for i, argv := range p.commands {
		if !testCommand(argv) {
			return p, "", fmt.Errorf("unsupported validation command %d", i+1)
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
	case "python3":
		return len(argv) >= 3 && argv[1] == "-m" && (argv[2] == "unittest" || argv[2] == "pytest")
	default:
		return false
	}
}

func (v Validator) runIsolated(ctx context.Context, staged Checkout, repo, temp string) error {
	p, id, err := readProfile(v.Path, repo)
	if err != nil {
		return err
	}
	if id != v.ID {
		return errors.New("validation profile bytes do not match the receipt")
	}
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
		if err := p.run(ctx, tree, argv); err != nil {
			return fmt.Errorf("isolated validation command %d (%s) failed, retaining commit: %w", i+1, argv[0], err)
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
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("validation failed, keeping the local commit: %w", err)
	}
	return nil
}
