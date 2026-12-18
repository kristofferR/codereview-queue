package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Preparation and launch are two different operations. The source checkout
// may take a while to materialize. Revalidate after it is ready, through the
// same serialized and budgeted observer that serves signed hints.
func (c *control) work(ctx context.Context, e v3.WorkEvent) (v3.Decision, error) {
	if e.Action == "claim" || e.Action == "auto_claim" || e.Action == "start" || e.Action == "auto_start" {
		var fenced bool
		c.store.Read(func(s *v3.State) { fenced = s.Imported != nil && s.Imported.FenceID != "" })
		if fenced && (!c.agentEnabled(e.Repo) || e.Runner == "manual") {
			return v3.Decision{}, errors.New("a fenced journal needs an active writer, use next for manual claims")
		}
	}
	if e.Action == "auto_claim" || e.Action == "auto_start" {
		if !c.agentEnabled(e.Repo) || e.Action == "auto_claim" && e.Runner != "t3" {
			return v3.Decision{}, errors.New("automatic fixes need an active writer")
		}
		e.Action = strings.TrimPrefix(e.Action, "auto_")
	}
	if e.Action == "verify_publish" || e.Action == "begin_publish" {
		if !c.agentEnabled(e.Repo) || e.Host == "" || c.fixHosts[e.Repo] != e.Host {
			return v3.Decision{}, errors.New("publishing needs an active writer and an enabled fix host")
		}
		verified, err := c.verifyStack(ctx, e.Target, true, nil)
		if err != nil {
			return v3.Decision{}, err
		}
		if e.Action == "begin_publish" {
			verified, err = c.commit(func(s *v3.State, _ time.Time) (v3.Event, error) {
				if err := ctx.Err(); err != nil {
					return v3.Event{}, err
				}
				if verified != s.Seq {
					return v3.Event{}, errors.New("writer changed while verifying publication")
				}
				return v3.Event{Work: &e}, nil
			})
			if err != nil {
				return v3.Decision{}, err
			}
		}
		var d v3.Decision
		c.store.Read(func(s *v3.State) {
			if verified != s.Seq {
				err = errors.New("writer changed during publication, verify the receipt before continuing")
				return
			}
			d, err = s.VerifyPublish(e, time.Now().UTC())
			c.dispatchStatus(&d)
		})
		return d, err
	}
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
	var verified uint64
	if launch {
		var err error
		c.store.Read(func(s *v3.State) {
			err = s.Check(v3.Event{At: time.Now().UTC(), Version: v3.JournalVersion, Work: &e})
		})
		if err != nil {
			return v3.Decision{}, err
		}
		verified, err = c.verifyStack(ctx, e.Target, true, nil)
		if err != nil {
			return v3.Decision{}, err
		}
	} else if e.Action == "claim" && c.active != nil {
		if err := c.active.check(ctx, e.Target, e.Runner == "t3"); err != nil {
			return v3.Decision{}, fmt.Errorf("check writer ownership: %w", err)
		}
	}
	var d v3.Decision
	var readErr error
	seq, err := c.commitAndRead(func(s *v3.State, _ time.Time) (v3.Event, error) {
		if err := ctx.Err(); err != nil {
			return v3.Event{}, err
		}
		if launch && verified != s.Seq {
			return v3.Event{}, errors.New("stack or policy changed during verification")
		}
		return v3.Event{Work: &e}, nil
	}, func(s *v3.State) {
		// The prompt and the publication assignment must describe the
		// same observation, even if another refresh is already waiting.
		d, readErr = s.Why(e.Repo, e.PR, s.Now)
		c.dispatchStatus(&d)
		if launch && d.Work != nil && d.Work.MayStart {
			d.FixEvidence = s.Jobs[d.Pull.Key()].FixEvidence()
		}
	})
	if err != nil {
		return v3.Decision{}, err
	}
	if readErr != nil {
		return v3.Decision{}, readErr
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
