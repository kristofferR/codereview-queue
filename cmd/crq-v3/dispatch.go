package main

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
	names := slices.Sorted(maps.Keys(c.active.scope.Policy.Reviewers))
	nextRead := map[uint64]time.Time{}
	for ctx.Err() == nil {
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		var old []v3.Command
		c.store.Read(func(s *v3.State) { old = s.Commands() })
		for _, cmd := range old {
			if !cmd.Unconfirmed() {
				delete(nextRead, cmd.Handoff)
				continue
			}
			if time.Now().Before(nextRead[cmd.Handoff]) {
				continue
			}
			nextRead[cmd.Handoff] = time.Now().Add(5 * time.Minute)
			if err := c.executeCommand(ctx, cmd, true); err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "crq-v3: reconciling receipt %d: %v\n", cmd.Handoff, err)
			}
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return
			}
			if err := c.dispatchOne(ctx, name); err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "crq-v3: %s dispatch: %v\n", name, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-change:
		case <-time.After(30 * time.Second):
		}
	}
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
		return err
	}
	var cmd v3.Command
	seq, err := c.commit(func(s *v3.State, now time.Time) (v3.Event, error) {
		if err := ctx.Err(); err != nil {
			return v3.Event{}, err
		}
		next := s.NextCommand(name, now)
		if verified != s.Seq || next == nil || next.Request != candidate.Request {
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
	spent := map[int64]bool{}
	c.store.Read(func(s *v3.State) {
		p = s.Jobs[cmd.Key()].Pull
		for _, old := range s.Commands() {
			if old.Outcome != nil && old.Outcome.CommentID > 0 {
				spent[old.Outcome.CommentID] = true
			}
		}
	})
	a := c.active
	job := dispatch.Job{
		Receipt: cmd.Receipt, ReservedAt: cmd.ReservedAt, Expected: &p, BaseHead: p.BaseHead,
		After: cmd.After, ConfirmationAfter: cmd.ConfirmationAfter, StartedAt: cmd.StartedAt,
		SeenActive: cmd.SeenActive, Once: cmd.Once, Recover: recovering, Skip: a.skip,
		Spent: func(id int64) bool { return spent[id] || a.scope.Jobs[cmd.Key()].HasCommand(id) },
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
	} else {
		reviewer, checkErr := a.reviewer(ctx, cmd)
		if checkErr != nil {
			err = checkErr
			result = dispatch.Result{Status: dispatch.Blocked, Reason: "writer ownership or configured reviewer unavailable"}
		} else {
			job.Mode, job.SelfHealGrace = string(reviewer.Trigger), reviewer.SelfHealGrace
			result, err = dispatch.Execute(ctx, a.client, job, func() error {
				current, err := a.reviewer(ctx, cmd)
				if err != nil {
					return err
				}
				if current != reviewer {
					return errors.New("review configuration changed during dispatch")
				}
				c.store.Read(func(s *v3.State) { err = s.CanDeliver(cmd.Handoff, time.Now().UTC()) })
				return err
			})
		}
	}
	// Persist even if shutdown raced the response. A disk failure leaves
	// the durable reservation for read-only recovery at next startup.
	saveErr := c.write(func(s *v3.State, now time.Time) (v3.Event, error) {
		delivery := v3.Delivery{Handoff: cmd.Handoff, Status: result.Status, CommentID: result.CommentID,
			CreatedAt: result.CreatedAt, Actor: result.Actor, Reason: result.Reason, RetryAt: result.RetryAt, GatewayThrottle: result.GatewayThrottle}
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
