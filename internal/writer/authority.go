package writer

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
)

// authority is what lets a writer act on GitHub. Everything in it is asked
// again right before each action.
type authority struct {
	client dispatch.Client
	owned  func(repo string) bool
	check  func(ctx context.Context, target v3.Target, autofix bool) error
	// reviewer refuses a command whose reviewer changed since it was chosen.
	reviewer func(context.Context, v3.Command) error
	skip     func(author, body string, labels []string) string
}

func (c *control) agentEnabled(repo string) bool {
	return c.active != nil && c.active.owned(repo) && c.intake != nil && c.intake.Watches(repo)
}

// Refresh each witnessed ancestor first, then the target itself.
// A caller committing a dependent action must still see the returned revision
// under the journal lock. That binds the action to the chain we verified.
func (c *control) verifyStack(ctx context.Context, t v3.Target, autofix bool) (uint64, error) {
	return c.verifyChain(ctx, t, autofix, nil)
}

var errOvertaken = errors.New("stack, verification or policy changed during verification")

// Unrelated jobs can advance while the caller is preparing an action.
// Every verified layer and the policy must still be current at admission.
func verifiedChain(s *v3.State, target v3.Target, revision uint64) bool {
	j := s.Jobs[target.Key()]
	if j == nil || !j.VerifiedHead() || j.Pull.Target != target || j.Revision > revision || s.PolicyRevision > revision {
		return false
	}
	parents, stale := s.StackParents(j.Pull)
	if stale {
		return false
	}
	for _, parent := range parents {
		if a := s.Jobs[parent.Key()]; a == nil || !a.VerifiedHead() || a.Revision > revision {
			return false
		}
	}
	return true
}

func (c *control) verifyChain(ctx context.Context, t v3.Target, autofix bool, confirming *v3.StackGrant) (uint64, error) {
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
		recovering := confirming != nil && !autofix && j.Work != nil && !j.Work.Acknowledged &&
			j.Work.Propagation != nil && *j.Work.Propagation == *confirming
		if stale && len(parents) != 0 && recovering {
			// A child can arrive first, or a restart can invalidate the
			// chain. Refresh it before enforcing the post-push checks.
			stale = false
		}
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
		if j == nil { // the repository was renamed in the meantime
			stale = true
			return
		}
		current, changed := s.StackParents(j.Pull)
		stale = changed || j.Unverified || revision != s.PolicyRevision || !slices.Equal(current, parents)
		revision = s.Seq
	})
	if stale {
		return 0, errOvertaken
	}
	return revision, ctx.Err()
}
