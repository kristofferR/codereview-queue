package writer

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type fixerFile struct {
	Concurrency int               `json:"concurrency"`
	Interval    string            `json:"interval"`
	Repos       []json.RawMessage `json:"repos"`
	// Models are what may be chosen for a repository, from any machine and
	// from the dashboard. Without them every fix uses its entry's model.
	Models      []json.RawMessage `json:"models"`
	MaxAttempts int               `json:"max_attempts"`
	Logs        bool              `json:"logs"`
}

type fixerRepo struct {
	Repo      string `json:"repo"`
	PRs       []int  `json:"prs"`
	Runner    string `json:"runner"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
	Publish   bool   `json:"publish"`
	Propagate bool   `json:"propagate"`
	// Validate is a profile, a program, or "checks" for those of the pull
	// request on GitHub.
	Validate string `json:"validate"`
	// Instructions are what every fix has to know, such as how a repository
	// is built. Only the owner of the machine can write them.
	Instructions string `json:"instructions"`
}

const maxInstructions = 8 << 10

func fixerFleetCommand(ctx context.Context, dir, host string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("fixer --fleet", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var path string
	fs.Func("fleet", "absolute path to a fixer allowlist", func(value string) error {
		if path != "" || !filepath.IsAbs(value) {
			return errors.New("supply exactly one absolute fleet file path")
		}
		path = value
		return nil
	})
	once := fs.Bool("once", false, "run one bounded batch")
	check := fs.Bool("check", false, "inspect readiness without starting workers")
	hostOnly := fs.Bool("check-host", false, "inspect local prerequisites before transfer without a writer")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || path == "" || *hostOnly && (*check || *once) {
		return errors.New("usage: crq fixer --fleet /absolute/file.json [--once | --check | --check-host]")
	}
	if !*hostOnly && dir == "" {
		return errWriterDir
	}
	fleet, err := readFixerFleet(path, dir, host)
	if err != nil {
		return err
	}
	fleet.once = *once
	if *hostOnly {
		return fleet.checkHost(ctx, out)
	}
	if *check {
		return fleet.check(ctx, out)
	}
	return fleet.run(ctx, out)
}

func readFixerFleet(path, dir, host string) (*fixerFleet, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return nil, errors.New("fixer fleet configuration must be a regular file not writable by group or others")
	}
	data, err := readInput(path, nil)
	if err != nil {
		return nil, err
	}
	fleet, err := parseFixerFleet(data, dir, host)
	if err != nil {
		return nil, fmt.Errorf("fixer fleet %s: %w", path, err)
	}
	fleet.status.File = path
	return fleet, nil
}

// FixerPrograms are the programs that a fixer with this file runs, by name.
func FixerPrograms(path, dir string) ([]string, error) {
	fleet, err := readFixerFleet(path, dir, "")
	if err != nil {
		return nil, err
	}
	programs := []string{"git"}
	if slices.ContainsFunc(fleet.entries(), func(f fixer) bool { return f.Runner() == "t3" }) {
		programs = append(programs, "t3")
	}
	return programs, nil
}

// encoding/json normally merges duplicate keys and treats null like an
// omitted field. Neither is safe for a PR allowlist or a publication grant.
func fixerObject(data []byte, dst any) error {
	if err := v3.Decode(data, dst); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return errors.New("expected a JSON object")
	}
	seen := map[string]bool{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		name := key.(string)
		if seen[name] || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz_") != "" {
			return fmt.Errorf("expected a unique lowercase field, got %q", name)
		}
		seen[name] = true
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
		if bytes.Equal(value, []byte("null")) {
			return fmt.Errorf("omit %q instead of setting it to null", name)
		}
	}
	return nil
}

func parseFixerFleet(data []byte, dir, host string) (*fixerFleet, error) {
	cfg := fixerFile{Concurrency: 1, Interval: "1m", MaxAttempts: v3.MaxFixAttempts, Logs: true}
	if err := fixerObject(data, &cfg); err != nil {
		return nil, err
	}
	interval, err := time.ParseDuration(cfg.Interval)
	if err != nil || interval < time.Second || cfg.Concurrency < 1 || cfg.Concurrency > 4 || len(cfg.Repos) == 0 {
		return nil, errors.New("expected nonempty repos, concurrency 1 to 4 and an interval of at least a second")
	}
	if cfg.MaxAttempts < 1 || cfg.MaxAttempts > v3.MaxFixAttempts {
		return nil, fmt.Errorf("max_attempts is 1 to %d", v3.MaxFixAttempts)
	}
	fleet := &fixerFleet{dir: dir, host: host, interval: interval, concurrency: cfg.Concurrency,
		status: fixerStatus{Machine: host, MaxAttempts: cfg.MaxAttempts, Logs: cfg.Logs, Models: []fixerModel{}}}
	for i, raw := range cfg.Models {
		m, err := parseFixerModel(raw)
		if err == nil && slices.ContainsFunc(fleet.status.Models, func(have fixerModel) bool { return have.Name == m.Name && have.Provider == m.Provider }) {
			err = fmt.Errorf("%s is there twice", m.Name)
		}
		if err != nil {
			return nil, fmt.Errorf("models[%d]: %w", i, err)
		}
		fleet.status.Models = append(fleet.status.Models, m)
	}
	seen := map[string]bool{}
	for i, raw := range cfg.Repos {
		var entry fixerRepo
		if err := fixerObject(raw, &entry); err != nil {
			return nil, fmt.Errorf("repos[%d]: %w", i, err)
		}
		repo := strings.ToLower(entry.Repo)
		owner, wide := strings.CutSuffix(repo, "/*")
		if wide = repo == v3.Everywhere || wide && v3.ValidRepo(owner+"/x"); !wide && !v3.ValidRepo(repo) || seen[repo] {
			return nil, fmt.Errorf("repos[%d]: expected a unique owner/repo, owner/* or *, got %q", i, entry.Repo)
		}
		if wide && (entry.PRs != nil || entry.Propagate || autofix.IsValidationProfile(entry.Validate)) {
			return nil, fmt.Errorf("%s: prs, propagate and a validation profile belong to one repository", repo)
		}
		if len(entry.Instructions) > maxInstructions {
			return nil, fmt.Errorf("%s: instructions can have at most %d bytes", repo, maxInstructions)
		}
		seen[repo] = true
		f := fixer{instructions: strings.TrimSpace(entry.Instructions), dir: dir, host: host, repo: repo, wide: wide, allowed: &fleet.status, runner: entry.Runner, validator: entry.Validate, propagate: entry.Propagate,
			model: autofix.Model{Provider: entry.Provider, Name: entry.Model, Effort: entry.Effort}}
		if entry.PRs != nil {
			if len(entry.PRs) == 0 {
				return nil, fmt.Errorf("%s: prs must contain at least one PR number", repo)
			}
			f.prs = make(map[int]bool, len(entry.PRs))
			for _, pr := range entry.PRs {
				if pr <= 0 || f.prs[pr] {
					return nil, fmt.Errorf("%s: expected unique positive PR numbers, got %d", repo, pr)
				}
				f.prs[pr] = true
			}
		}
		if err := f.validate(entry.Publish); err != nil {
			return nil, fmt.Errorf("%s: %w", repo, err)
		}
		if wide {
			fleet.wide = append(fleet.wide, f)
		} else {
			fleet.repos = append(fleet.repos, f)
		}
		fleet.status.Entries = append(fleet.status.Entries, fixerEntry{Repo: repo, Provider: entry.Provider, Model: entry.Model, Effort: entry.Effort,
			Publish: entry.Publish, Checks: entry.Validate == autofix.OnGitHub})
	}
	return fleet, nil
}

func parseFixerModel(raw json.RawMessage) (fixerModel, error) {
	var m fixerModel
	if err := fixerObject(raw, &m); err != nil {
		return m, err
	}
	model := autofix.Model{Provider: m.Provider, Name: m.Name}
	if err := model.Validate(); err != nil {
		return m, err
	}
	if !v3.ValidModel(m.Name) {
		return m, fmt.Errorf("%q cannot be chosen as a model", m.Name)
	}
	for _, effort := range m.Efforts {
		if !slices.Contains(v3.FixEfforts, effort) {
			return m, fmt.Errorf("an effort is one of %s", strings.Join(v3.FixEfforts, ", "))
		}
	}
	m.Title, m.Efforts = cmp.Or(m.Title, model.DisplayName()), append([]string{}, m.Efforts...)
	return m, nil
}
