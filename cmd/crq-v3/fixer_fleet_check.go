package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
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
	Repo      string   `json:"repo"`
	PRs       []int    `json:"prs,omitempty"`
	Runner    string   `json:"runner"`
	Publish   bool     `json:"publish"`
	Propagate bool     `json:"propagate,omitempty"`
	Eligible  int      `json:"eligible"`
	Resumable int      `json:"resumable"`
	Occupied  int      `json:"occupied"`
	Problems  []string `json:"problems,omitempty"`
}

func (fleet *fixerFleet) check(ctx context.Context, out io.Writer) error {
	first := fleet.repos[0]
	if _, err := autofix.Local(first.dir, 1); err != nil {
		return err
	}
	view, err := fleet.overview(ctx)
	if err != nil {
		return fmt.Errorf("read fixer overview: %w", err)
	}
	status := fixerReadiness{Ready: true, Host: first.host, Concurrency: fleet.concurrency}
	probe := sync.OnceValue(func() error { return autofix.CheckCodex(ctx) })
	for i, q := range fleet.candidates(view, nil) {
		f := fleet.repos[i]
		entry := fixerRepoReadiness{
			Repo: f.repo, PRs: slices.Sorted(maps.Keys(f.prs)), Runner: f.Runner(), Publish: f.validator != "",
			Propagate: f.propagate, Eligible: len(q.launch), Resumable: len(q.resume), Occupied: q.occupied,
		}
		if f.propagate && !view.Propagation[f.repo] {
			entry.Problems = append(entry.Problems, "new stack updates require the writer's --allow-propagation permission for this repository")
		}
		for _, name := range []string{"git", f.Runner()} {
			if name == "codex" {
				if err := probe(); err != nil {
					entry.Problems = append(entry.Problems, err.Error())
				}
				continue
			}
			if _, err := exec.LookPath(name); err != nil {
				entry.Problems = append(entry.Problems, fmt.Sprintf("%s unavailable on PATH: %v", name, err))
			}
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
		status.Ready = status.Ready && len(entry.Problems) == 0
		status.Repos = append(status.Repos, entry)
	}
	if err := printJSON(out, status); err != nil {
		return err
	}
	if !status.Ready {
		return errors.New("fixer fleet is not ready, see problems in the readiness report")
	}
	return nil
}
