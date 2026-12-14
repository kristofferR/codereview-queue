package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Preparation and launch are two different operations. The source checkout
// may take a while to materialize. Revalidate after it is ready, through the
// same serialized and budgeted observer that serves signed hints.
func (c *control) work(ctx context.Context, e v3.WorkEvent) (v3.Decision, error) {
	if e.Action == "verify_cleanup" {
		if c.intake == nil || !c.intake.Watches(e.Repo) {
			return v3.Decision{}, errors.New("need a live GitHub read before removing a committed checkout")
		}
		if err := c.intake.Refresh(ctx, e.Repo, e.PR); err != nil {
			return v3.Decision{}, err
		}
		d, err := c.decision(ctx, e.Repo, e.PR, false)
		if err != nil {
			return v3.Decision{}, err
		}
		if d.Unverified || d.Work == nil || d.Work.Receipt != e.Receipt || d.Work.Target != e.Target || d.Work.Host != e.Host ||
			!d.Work.Acknowledged || !d.Work.Pushed || d.Work.Commit != d.Pull.Head {
			return v3.Decision{}, errors.New("saved commit is not the verified GitHub head, keeping checkout")
		}
		return d, nil
	}
	launch := e.Action == "start"
	if launch || e.Action == "claim" && e.Runner == "t3" {
		if c.intake == nil || !c.intake.Watches(e.Repo) || c.fixHosts[e.Repo] == "" || c.fixHosts[e.Repo] != e.Host {
			return v3.Decision{}, errors.New("T3 autofix is not enabled for this watched repository and host")
		}
	}
	var parents []v3.Target
	var revision uint64
	if launch {
		var err error
		c.store.Read(func(s *v3.State) {
			if err = s.Check(v3.Event{At: time.Now().UTC(), Work: &e}); err != nil {
				return
			}
			parents, _ = s.StackParents(s.Jobs[e.Key()].Pull)
			revision = s.PolicyRevision
		})
		if err != nil {
			return v3.Decision{}, err
		}
		for i := len(parents) - 1; i >= 0; i-- {
			if err := c.intake.Refresh(ctx, e.Repo, parents[i].PR); err != nil {
				return v3.Decision{}, fmt.Errorf("recheck stack parent: %w", err)
			}
		}
		if err := c.intake.Refresh(ctx, e.Repo, e.PR); err != nil {
			return v3.Decision{}, fmt.Errorf("recheck pull request: %w", err)
		}
	}
	seq, err := c.commit(func(s *v3.State, _ time.Time) (v3.Event, error) {
		if err := ctx.Err(); err != nil {
			return v3.Event{}, err
		}
		if launch {
			current, stale := s.StackParents(s.Jobs[e.Key()].Pull)
			if stale || !slices.Equal(current, parents) || revision != s.PolicyRevision {
				return v3.Event{}, errors.New("stack or policy changed during verification")
			}
		}
		return v3.Event{Work: &e}, nil
	})
	if err != nil {
		return v3.Decision{}, err
	}
	d, err := c.current(e.Repo, e.PR, launch)
	if err != nil {
		return v3.Decision{}, err
	}
	want := e.Receipt
	if e.Action == "claim" {
		want = seq
	}
	if d.Work == nil || d.Work.Receipt != want {
		return v3.Decision{}, errors.New("owner changed after the event was recorded, check status")
	}
	return d, nil
}

// Send each source body once, only for open findings. The worker should
// not need a GitHub token to understand an inline or outside-diff review.
func fixEvidence(history []v3.Review, open []v3.Finding) []v3.Review {
	need := make(map[v3.Finding]bool, len(open))
	for _, f := range open {
		need[f] = true
	}
	var sources []v3.Review
	for i := len(history) - 1; i >= 0 && len(need) != 0; i-- {
		r := history[i]
		if r.Body == "" {
			continue
		}
		r.Findings = nil
		for _, f := range history[i].Findings {
			if need[f] {
				r.Findings = append(r.Findings, f)
				delete(need, f)
			}
		}
		if len(r.Findings) > 0 {
			sources = append(sources, r)
		}
	}
	return sources
}
