package writer

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Only sendCommands touches this bookkeeping. The authority for a send
// lives in the shared CAS record and the writer's journal, never here.
type sharedAccount struct {
	fleet    *fleet
	grant    *v3.Import
	check    func(crq.State, v3.Target) error
	handoff  uint64
	missing  uint64
	ack      time.Time
	synced   time.Time
	reload   bool
	nextRead time.Time
	// A timed-out ref update can still win after the first recovery read.
	// Only a later revision excludes that possibility.
	afterRev int64
	recheck  time.Time
}

func (a *sharedAccount) loan(c v3.Command) crq.V3Borrow {
	return crq.V3Borrow{ID: a.grant.FenceID, Repos: a.grant.Repos, Repo: c.Repo, PR: c.PR, Head: c.Head, Handoff: c.Handoff}
}

func (a *sharedAccount) recover(st crq.State) {
	a.reload = false
	a.handoff = 0
	a.missing = st.V3PrimaryShares[a.grant.FenceID]
	a.ack = time.Time{}
	if st.V3PrimaryOwner == a.grant.FenceID {
		a.handoff = st.V3PrimaryHandoff
	}
	if st.Rev >= a.afterRev || a.handoff != 0 {
		a.afterRev = 0
	}
	if st.V3PrimaryHold != "" && st.LastFired != nil {
		a.ack = *st.LastFired
	}
}

// Avoid recording a reservation for every busy poll. The CAS below
// repeats these checks, including the current account interval.
func (a *sharedAccount) ready(ctx context.Context) (bool, error) {
	now := time.Now().UTC()
	if a.handoff != 0 || a.missing != 0 || a.reload || now.Before(a.nextRead) {
		return false, nil
	}
	a.nextRead = now.Add(15 * time.Second)
	st, err := a.fleet.load(ctx)
	if err != nil {
		return false, err
	}
	if st.V3PrimaryOwner == a.grant.FenceID {
		a.recover(st)
		return false, nil
	}
	if st.SlotHeld(now) || st.ActivePrimary() != "" {
		return false, nil
	}
	interval := time.Duration(a.grant.Policy.Reviewers[a.grant.Primary].Interval)
	if st.Account.BlockedUntil != nil && st.Account.BlockedUntil.After(now) ||
		st.LastFired != nil && st.LastFired.Add(interval).After(now) {
		return false, nil
	}
	for _, w := range st.V2PendingWrites {
		if w.Metered() {
			return false, nil
		}
	}
	return true, nil
}

func (a *sharedAccount) borrow(ctx context.Context, c v3.Command) error {
	if a.handoff != 0 || a.reload {
		return errors.New("a metered receipt still needs reconciliation")
	}
	err := a.fleet.service.BorrowV3Primary(ctx, a.loan(c), func(st crq.State) error {
		if err := a.check(st, c.Target); err != nil {
			return err
		}
		a.afterRev = st.Rev + 1
		return nil
	})
	if err != nil {
		// The state transaction itself may have committed before its reply was lost.
		a.reload = true
		return err
	}
	a.handoff = c.Handoff
	a.afterRev = 0
	return nil
}

// Finish interrupted transactions before making another reservation.
// A terminal answer may release the remaining slot early. The review
// deadline alone is never proof of an answer.
func (c *control) syncAccount(parent context.Context) error {
	a := c.active.shared
	if a == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	if a.reload || a.afterRev != 0 && !time.Now().Before(a.recheck) {
		a.recheck = time.Now().Add(30 * time.Second)
		st, err := a.fleet.load(ctx)
		if err != nil {
			return err
		}
		a.recover(st)
	}
	var until time.Time
	var held, answer, recovered *v3.Command
	var done bool
	c.store.Read(func(s *v3.State) {
		until = s.Until[a.grant.Primary]
		if a.handoff == 0 && a.ack.IsZero() && a.missing == 0 {
			return
		}
		for _, cmd := range s.Commands() {
			if cmd.Reviewer != a.grant.Primary {
				continue
			}
			if cmd.Handoff == a.handoff {
				held = &cmd
			}
			if cmd.Handoff == a.missing && !cmd.Unconfirmed() {
				recovered = &cmd
			}
			if !cmd.ChargedAt.IsZero() && cmd.ChargedAt.Equal(a.ack) {
				answer = &cmd
			}
		}
		if answer != nil && !answer.Unconfirmed() {
			done = !slices.ContainsFunc(s.PendingReviews(), func(p v3.PendingReview) bool { return p.Handoff == answer.Handoff })
		}
	})
	if a.handoff != 0 {
		if held == nil {
			return errors.New("shared account refers to a missing journal receipt")
		}
		if held.Outcome != nil {
			if err := a.fleet.service.SettleV3Primary(ctx, a.loan(*held), held.Outcome.CommentID, held.ChargedAt, until); err != nil {
				a.reload = true
				return err
			}
			a.handoff = 0
			if held.Unconfirmed() {
				a.missing = held.Handoff
			}
			a.ack = held.ChargedAt
			a.synced = until
			return nil
		}
	}
	if until.After(a.synced) && until.After(time.Now()) {
		if err := a.fleet.service.SyncV3Cooldown(ctx, a.grant.FenceID, a.grant.Repos, until); err != nil {
			return err
		}
		a.synced = until
	}
	if recovered != nil {
		if err := a.fleet.service.ConfirmV3Charge(ctx, a.loan(*recovered), recovered.Outcome.CommentID); err != nil {
			a.reload = true
			return err
		}
		a.missing = 0
	}
	if !a.ack.IsZero() {
		if done {
			if err := a.fleet.service.AcknowledgeV3Primary(ctx, a.loan(*answer), a.ack); err != nil {
				return err
			}
		}
		if answer == nil || done || !a.ack.Add(time.Duration(a.grant.InflightTimeout)).After(time.Now()) {
			a.ack = time.Time{}
		}
	}
	return nil
}
