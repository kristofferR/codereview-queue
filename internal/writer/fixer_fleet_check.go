package writer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type fixerReadiness struct {
	Ready       bool                 `json:"ready"`
	Host        string               `json:"host"`
	Concurrency int                  `json:"concurrency"`
	Repos       []fixerRepoReadiness `json:"repos"`
}

type fixerRepoReadiness struct {
	fixerHostRepo
	Eligible  int `json:"eligible"`
	Resumable int `json:"resumable"`
	Occupied  int `json:"occupied"`
}

type fixerHostRepo struct {
	Repo            string            `json:"repo"`
	PRs             []int             `json:"prs,omitempty"`
	Runner          string            `json:"runner"`
	Publish         bool              `json:"publish"`
	Propagate       bool              `json:"propagate,omitempty"`
	ValidatorSHA256 string            `json:"validator_sha256,omitempty"`
	Coverage        *autofix.Coverage `json:"allowed_paths,omitempty"`
	Problems        []string          `json:"problems,omitempty"`
}

type fixerHostReport struct {
	Passed      bool            `json:"host_checks_passed"`
	Host        string          `json:"host"`
	Concurrency int             `json:"concurrency"`
	Repos       []fixerHostRepo `json:"repos"`
}

// Host checks deliberately have no ready flag or queue counts. There may
// be no writer, journal or transfer yet.
func (fleet *fixerFleet) checkHost(ctx context.Context, out io.Writer) error {
	status := fixerHostReport{true, fleet.host, fleet.concurrency, fleet.hostChecks(ctx)}
	for _, repo := range status.Repos {
		if len(repo.Problems) != 0 {
			status.Passed = false
		}
	}
	if err := printJSON(out, status); err != nil {
		return err
	}
	if !status.Passed {
		return errors.New("fixer host checks failed, see problems in the report")
	}
	return nil
}

func (fleet *fixerFleet) hostChecks(ctx context.Context) []fixerHostRepo {
	probe := sync.OnceValue(func() error { return autofix.CheckCodex(ctx) })
	entries := make([]fixerHostRepo, len(fleet.repos)+len(fleet.wide))
	for i, f := range fleet.entries() {
		entry := fixerHostRepo{
			Repo: f.repo, PRs: slices.Sorted(maps.Keys(f.prs)), Runner: f.Runner(), Publish: f.validator != "",
			Propagate: f.propagate,
		}
		entry.ValidatorSHA256, _ = strings.CutPrefix(f.validatorID, f.validator+":")
		if f.coverage.Scoped() {
			entry.Coverage = &f.coverage
		}
		for _, name := range []string{"git", f.Runner()} {
			if name == "codex" {
				if err := probe(); err != nil {
					entry.Problems = append(entry.Problems, err.Error())
				}
			} else if _, err := exec.LookPath(name); err != nil {
				entry.Problems = append(entry.Problems, fmt.Sprintf("%s unavailable on PATH: %v", name, err))
			}
		}
		entries[i] = entry
	}
	return entries
}

func (fleet *fixerFleet) check(ctx context.Context, out io.Writer) error {
	if _, err := autofix.Local(fleet.dir, 1); err != nil {
		return err
	}
	view, err := fleet.overview(ctx)
	if err != nil {
		return fmt.Errorf("read fixer overview: %w", err)
	}
	fleet.repos = append(fleet.repos, fleet.covered(view)...)
	status := fixerReadiness{Ready: true, Host: fleet.host, Concurrency: fleet.concurrency}
	host := fleet.hostChecks(ctx)
	for i, q := range fleet.candidates(view, nil) {
		f := fleet.repos[i]
		entry := fixerRepoReadiness{
			fixerHostRepo: host[i], Eligible: len(q.launch), Resumable: len(q.resume), Occupied: q.occupied,
		}
		if err := checkFixerLock(f.lockPath()); err != nil {
			entry.Problems = append(entry.Problems, err.Error())
		}
		if view.Intake != nil {
			coverage, watched := view.Intake.Repositories[f.repo]
			switch {
			case !watched || coverage.Archived:
				entry.Problems = append(entry.Problems, "repository is absent from the active watch list or archived")
			case coverage.Issue != "":
				entry.Problems = append(entry.Problems, "check repository discovery: "+coverage.Issue)
			}
		}
		for _, p := range q.problems {
			reason := p.Problem
			if p.Receipt > 0 {
				reason = fmt.Sprintf("PR %d receipt %d: %s", p.PR, p.Receipt, reason)
			} else if p.PR > 0 {
				reason = fmt.Sprintf("PR %d: %s", p.PR, reason)
			}
			entry.Problems = append(entry.Problems, reason)
		}
		status.Repos = append(status.Repos, entry)
	}
	for _, wide := range host[len(fleet.repos):] {
		status.Repos = append(status.Repos, fixerRepoReadiness{fixerHostRepo: wide})
	}
	for _, repo := range status.Repos {
		status.Ready = status.Ready && len(repo.Problems) == 0
	}
	if err := printJSON(out, status); err != nil {
		return err
	}
	if !status.Ready {
		return errors.New("fixer fleet is not ready, see problems in the readiness report")
	}
	return nil
}
