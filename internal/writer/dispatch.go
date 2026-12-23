package writer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
)

// A single sender owns the interval between reserving and saving an
// outcome. If it crashes, only a matching comment can finish the receipt.
func (c *control) sendCommands(ctx context.Context) {
	nextRead := map[uint64]time.Time{}
	for ctx.Err() == nil {
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		c.tidyRequests(ctx) // before a merge closes the pull request
		c.resolveFixed(ctx)
		c.mergeReady(ctx)
		now := time.Now().UTC()
		var due []v3.Command
		var names []string
		c.store.Read(func(s *v3.State) {
			names = slices.Sorted(maps.Keys(s.Policy.Reviewers))
			for _, cmd := range s.Commands() {
				if now.Before(nextRead[cmd.Handoff]) {
					continue
				}
				delete(nextRead, cmd.Handoff)
				if !cmd.Unconfirmed() {
					if cmd.RetryOf == 0 || cmd.Ack != nil {
						continue
					}
					if retry, ok := s.RetryForCheck(cmd.Request, now); !ok || retry.Handoff != cmd.Handoff {
						continue
					}
				}
				due = append(due, cmd)
			}
		})
		for _, cmd := range due {
			nextRead[cmd.Handoff] = now.Add(5 * time.Minute)
			if !cmd.Unconfirmed() {
				// Check both comments through the normal intake budget.
				c.intake.Hint(cmd.Repo, cmd.PR)
				continue
			}
			if err := c.executeCommand(ctx, cmd, true); err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "crq: reconciling receipt %d: %v\n", cmd.Handoff, err)
			}
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return
			}
			err := c.dispatchOne(ctx, name)
			if ctx.Err() != nil {
				return
			}
			c.noteDispatch(name, err, time.Now())
			if err != nil {
				fmt.Fprintf(os.Stderr, "crq: %s dispatch: %v\n", name, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-change:
		case ask := <-c.merges:
			ask.reply <- c.mergeFor(ctx, ask.merge)
		case <-time.After(c.nextLook(30 * time.Second)):
		}
	}
}

// nextLook is when the first request that was only told to wait may be tried
// again, or GitHub may be done with a merge somebody waits for, or longest from
// now.
func (c *control) nextLook(longest time.Duration) time.Duration {
	now := time.Now()
	c.store.Read(func(s *v3.State) {
		for _, cmd := range s.Commands() {
			if cmd.Outcome != nil && cmd.Outcome.RetryAt != nil {
				if left := cmd.Outcome.RetryAt.Sub(now); left > 0 {
					longest = min(longest, left)
				}
			}
		}
		for _, m := range s.PendingMerges() {
			if m.Status == v3.MergeAccepted && awaited(m, now) {
				longest = min(longest, max(0, c.mergeNext[m.Key()].Sub(now)))
			}
		}
	})
	return longest
}

func (c *control) dispatchOne(parent context.Context, name string) error {
	var candidate *v3.Command
	c.store.Read(func(s *v3.State) { candidate = s.NextCommand(name, time.Now().UTC()) })
	if candidate == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	verified, err := c.verifyStack(ctx, candidate.Target, false, nil)
	if err != nil {
		// The refusal is shown on every PR waiting for this reviewer.
		return fmt.Errorf("%s: %w", candidate.Target.Key(), err)
	}
	var cmd v3.Command
	seq, err := c.commit(func(s *v3.State, now time.Time) (v3.Event, error) {
		if err := ctx.Err(); err != nil {
			return v3.Event{}, err
		}
		next := s.NextCommand(name, now)
		if verified != s.Seq || next == nil || next.Request != candidate.Request || next.RetryOf != candidate.RetryOf {
			return v3.Event{}, errUnchanged
		}
		cmd = *next
		return v3.Event{Reserve: &cmd.Request}, nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	if err != nil {
		return err
	}
	cmd.Handoff = seq
	return c.executeCommand(ctx, cmd, false)
}

func (c *control) executeCommand(parent context.Context, cmd v3.Command, recovering bool) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	var p v3.Pull
	var original *v3.Command
	var back time.Time
	if cmd.RetryOf != 0 {
		original = new(v3.Command) // missing proof must fail closed
	}
	var removed []v3.Command
	c.store.Read(func(s *v3.State) {
		p = s.Jobs[cmd.Key()].Pull
		back = s.AccountBack(cmd.Reviewer, cmd.Repo)
		for _, old := range s.Commands() {
			if original != nil && old.Handoff == cmd.RetryOf {
				*original = old
			}
			if old.Removed() && old.Key() == cmd.Key() && old.Reviewer == cmd.Reviewer {
				removed = append(removed, old)
			}
		}
	})
	a := c.active
	job := dispatch.Job{
		Receipt: cmd.Receipt, RetryOf: original, ReservedAt: cmd.ReservedAt, Expected: &p, BaseHead: p.BaseHead,
		After: cmd.After, ConfirmationAfter: cmd.ConfirmationAfter, StartedAt: cmd.StartedAt,
		AccountBack: back, Once: cmd.Once, Recover: recovering, Skip: a.skip, Removed: removed,
		Spent: func(id int64) (spent bool) {
			c.store.Read(func(s *v3.State) { spent = s.AlreadyPosted(cmd.Key(), id) })
			return spent
		},
		SummaryAllowed: func(summary v3.ReviewSummary, after time.Time) bool {
			var allowed bool
			c.store.Read(func(s *v3.State) { allowed = s.SummaryAllowed(cmd.Key(), summary, after) })
			return allowed
		},
	}
	var result dispatch.Result
	var err error
	if recovering {
		result, err = dispatch.Execute(ctx, a.client, job, nil)
		if result.Status != dispatch.Adopted && cmd.Outcome != nil {
			return err
		}
	} else if err = a.reviewer(ctx, cmd); err != nil {
		result = dispatch.Result{Status: dispatch.Blocked, Reason: "the repository or its reviewer changed"}
	} else {
		result, err = dispatch.Execute(ctx, a.client, job, func() error {
			err := a.reviewer(ctx, cmd)
			if err == nil {
				c.store.Read(func(s *v3.State) { err = s.CanDeliver(cmd.Handoff, time.Now().UTC()) })
			}
			return err
		})
	}
	// Persist even if shutdown raced the response. A disk failure leaves
	// the durable reservation for read-only recovery at next startup.
	saveErr := c.write(func(s *v3.State, now time.Time) (v3.Event, error) {
		delivery := v3.Delivery{Handoff: cmd.Handoff, Status: result.Status, CommentID: result.CommentID,
			CreatedAt: result.CreatedAt, Actor: result.Actor, Reason: result.Reason, RetryAt: result.RetryAt,
			GatewayThrottle: result.GatewayThrottle}
		if result.ReviewerUntil.After(now) {
			delivery.ReviewerUntil = result.ReviewerUntil
		}
		if delivery.Status == dispatch.Blocked && (err != nil && delivery.RetryAt == nil || delivery.RetryAt != nil && !delivery.RetryAt.After(now)) {
			retry := now.Add(2 * time.Minute)
			delivery.RetryAt = &retry
		}
		return v3.Event{Delivery: &delivery}, nil
	})
	if saveErr == nil && (result.Status == dispatch.Posted || result.Status == dispatch.Adopted) {
		c.intake.Hint(cmd.Repo, cmd.PR)
	}
	return errors.Join(saveErr, err)
}
