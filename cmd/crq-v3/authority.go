package main

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
)

// An import alone confers no authority. Only an explicitly activated writer
// may dispatch reviews, authorize an agent or publish a fix.
type authority struct {
	client   dispatch.Client
	scope    *v3.Import
	check    func(context.Context, v3.Target, bool) error
	reviewer func(context.Context, v3.Command) (crq.Reviewer, error)
	skip     func(string, string, []string) string
}

func (c *control) agentEnabled(repo string) bool {
	return c.active != nil && c.active.scope.Contains(repo) && c.intake != nil && c.intake.Watches(repo)
}

// Refresh each witnessed ancestor first. A changed chain invalidates the
// request even if the replacement also looks eligible. Callers check the
// target head itself, which may legitimately be a just-pushed fix.
func (c *control) refreshStackRevision(ctx context.Context, t v3.Target) (uint64, error) {
	return c.verifyStack(ctx, t, false)
}

// A caller committing a dependent action must still see the returned revision
// under the journal lock. That binds the action to the chain we verified.
func (c *control) verifyStack(ctx context.Context, t v3.Target, autofix bool) (uint64, error) {
	if c.intake == nil || !c.intake.Watches(t.Repo) {
		return 0, errors.New("verification needs a watched repository")
	}
	var parents []v3.Target
	var revision uint64
	var stale bool
	c.store.Read(func(s *v3.State) {
		j := s.Jobs[t.Key()]
		if j == nil {
			stale = true
			return
		}
		parents, stale = s.StackParents(j.Pull)
		revision = s.PolicyRevision
	})
	if stale {
		return 0, errors.New("missing or stale stack parent")
	}
	for i := len(parents) - 1; i >= 0; i-- {
		if err := c.intake.Refresh(ctx, t.Repo, parents[i].PR); err != nil {
			return 0, fmt.Errorf("recheck stack parent: %w", err)
		}
	}
	if err := c.intake.Refresh(ctx, t.Repo, t.PR); err != nil {
		return 0, fmt.Errorf("recheck pull request: %w", err)
	}
	if c.active != nil {
		if !c.agentEnabled(t.Repo) {
			return 0, errors.New("repository outside the writer's active scope")
		}
		if err := c.active.check(ctx, t, autofix); err != nil {
			return 0, err
		}
	}
	c.store.Read(func(s *v3.State) {
		j := s.Jobs[t.Key()]
		current, changed := s.StackParents(j.Pull)
		stale = changed || j.Unverified || !slices.Equal(current, parents) || revision != s.PolicyRevision
		revision = s.Seq
	})
	if stale {
		return 0, errors.New("stack, verification or policy changed during verification")
	}
	return revision, ctx.Err()
}
