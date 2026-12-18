package crq

import (
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/engine"
)

// Test the metered slot independently of enrollment. Production moves both
// into and out of v3 in the same transfer transaction.
func (f *replayFixture) reserveAccount(id, repo string) (State, error) {
	return f.svc.store.Update(f.ctx, func(st *State) error {
		return reservePrimary(st, id, []string{repo}, f.clk.now())
	})
}

func (f *replayFixture) releaseAccount(id string, epoch int64, usage V3PrimaryUsage) (State, error) {
	return f.svc.store.Update(f.ctx, func(st *State) error {
		return releasePrimary(st, id, epoch, usage, f.clk.now())
	})
}

func TestV3PrimaryCompetesWithV2FireAtCommit(t *testing.T) {
	const repo, other, id = "o/pilot", "o/other", "wave-1"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, winner := range []string{"grant", "fire", "handback"} {
		t.Run(winner, func(t *testing.T) {
			f := newReplayFixture(t, now)
			f.openPull(other, 4, "abcdef123")
			f.enqueue(other, 4) // manual v2 request outside the transfer
			if _, err := f.takePilot(repo, id); err != nil {
				t.Fatal(err)
			}
			old, _, err := f.store.Load(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			hook := &hookedStore{StateStore: f.store}
			f.svc.store = hook
			var grant State
			var grantErr error
			reserve := func() {
				grant, grantErr = f.reserveAccount(id, repo)
			}
			fire := func() {
				_, err := f.svc.fireRound(f.ctx, f.svc.cfgFor(old, other), *old.Round(other, 4),
					engine.Observation{}, true, 0, time.Time{}, "review", nil, now)
				if err != nil {
					t.Fatal(err)
				}
			}
			switch winner {
			case "grant":
				hook.hook = reserve
				fire()
				if grantErr != nil || len(f.gh.posted) != 0 || grant.V3PrimaryEpoch < 1 {
					t.Fatalf("v2 posted after grant: grant error %v, posts %v", grantErr, f.gh.posted)
				}
				got, _, err := f.store.Load(f.ctx)
				if err != nil || !got.SlotHeld(now) || got.FireSlot != nil || got.LastFired != nil {
					t.Fatalf("primary reservation changed pricing or slot: %v", err)
				}
				if err := CheckV3Primary(got, repo, id, grant.V3PrimaryEpoch, now); err != nil {
					t.Fatal(err)
				}
				if err := CheckV3Primary(got, other, id, grant.V3PrimaryEpoch, now); err == nil {
					t.Fatal("grant extended beyond its scope")
				}
				got.V3PrimaryOwner = "" // what an older v2 reader sees
				if !got.SlotHeld(now) {
					t.Fatal("legacy v2 would ignore the account reservation")
				}
				if _, err := f.svc.SetEnrollment(f.ctx, repo, false, "crq-v2:"+id); err == nil {
					t.Fatal("handed back a repository before the account")
				}
				if _, err := f.reserveAccount(id, repo); err == nil {
					t.Fatal("issued a duplicate grant")
				}
				report, err := f.svc.SkipBlockedPreflight(f.ctx, PreflightOptions{}, nil)
				if err != nil || report == nil || report.Status != "skipped" {
					t.Fatalf("local account preflight was not fenced: %+v %v", report, err)
				}
			case "fire":
				hook.hook = fire
				reserve()
				got, _, err := f.store.Load(f.ctx)
				if err != nil || grantErr == nil || got.FireSlot == nil || len(f.gh.posted) != 1 || got.V3PrimaryOwner != "" {
					t.Fatalf("grant stole the v2 slot: %v %v, slot %+v, posts %v", err, grantErr, got.FireSlot, f.gh.posted)
				}
			case "handback":
				hook.hook = func() {
					reserve()
					if grantErr != nil {
						t.Fatal(grantErr)
					}
					f.clk.advance(time.Second)
					usage := V3PrimaryUsage{Fires: []time.Time{f.clk.now()}}
					if _, err := f.releaseAccount(id, grant.V3PrimaryEpoch, usage); err != nil {
						t.Fatal(err)
					}
				}
				fire()
				if len(f.gh.posted) != 0 {
					t.Fatal("stale v2 decision ignored pacing acquired during the grant")
				}
			}
		})
	}
}

func TestV3PrimaryRejectsAcknowledgedReviewAndForeignHold(t *testing.T) {
	const repo, id = "o/pilot", "wave-1"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	if _, err := f.takePilot(repo, id); err != nil {
		t.Fatal(err)
	}
	r := Round{Repo: "o/another", PR: 1, Phase: PhaseReviewing, FiredAt: &now, CommandID: 7}
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.PutRound(r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reserveAccount(id, repo); err == nil {
		t.Fatal("granted ownership while an acknowledged metered review was running")
	}
	r.CoOnly = true
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.PutRound(r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	grant, err := f.reserveAccount(id, repo)
	if err != nil {
		t.Fatal(err)
	}
	realHold := now.Add(time.Hour)
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.FireSlotHoldUntil = &realHold
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.releaseAccount(id, grant.V3PrimaryEpoch, V3PrimaryUsage{}); err == nil {
		t.Fatal("released a different hold")
	}
	got, _, err := f.store.Load(f.ctx)
	if err != nil || got.FireSlotHoldUntil == nil || !got.FireSlotHoldUntil.Equal(realHold) ||
		CheckV3Primary(got, repo, id, grant.V3PrimaryEpoch, now) == nil {
		t.Fatalf("overwrote a changed hold or retained authority: %v", err)
	}
}

func TestV3PrimaryRollbackPreservesPacingAndEpoch(t *testing.T) {
	const repo, id = "o/pilot", "wave-1"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	before, until := now.Add(-time.Hour), now.Add(20*time.Minute)
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.LastFired = &before
		st.NoteFire(before)
		st.FireSlotHoldUntil = &until
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.takePilot(repo, id); err != nil {
		t.Fatal(err)
	}
	reserve := func() (State, error) {
		return f.reserveAccount(id, repo)
	}
	if _, err := reserve(); err == nil {
		t.Fatal("overwrote an unacknowledged command's pacing hold")
	}
	got, _, err := f.store.Load(f.ctx)
	if err != nil || got.FireSlotHoldUntil == nil || !got.FireSlotHoldUntil.Equal(until) {
		t.Fatalf("lost original pacing hold: %v %v", got.FireSlotHoldUntil, err)
	}
	f.clk.advance(21 * time.Minute)
	got, err = reserve()
	if err != nil {
		t.Fatal(err)
	}
	epoch := got.V3PrimaryEpoch
	now = f.clk.now()
	last := now.Add(time.Minute)
	f.clk.advance(2 * time.Minute)
	block := now.Add(time.Hour)
	usage := V3PrimaryUsage{LastFired: last, Fires: []time.Time{last, now}, BlockedUntil: block}
	if _, err := f.releaseAccount(id, epoch, V3PrimaryUsage{LastFired: last}); err == nil {
		t.Fatal("released without a matching spend record")
	}
	got, err = f.releaseAccount(id, epoch, usage)
	if err != nil {
		t.Fatal(err)
	}
	if got.SlotHeld(f.clk.now()) || got.LastFired == nil || !got.LastFired.Equal(last) ||
		got.Account.BlockedUntil == nil || !got.Account.BlockedUntil.Equal(block) || got.WeeklyFires(f.clk.now()) != 3 {
		t.Fatalf("lost pacing or weekly spend: last=%v, quota=%+v", got.LastFired, got.Account)
	}
	next, err := reserve()
	if err != nil || next.V3PrimaryEpoch <= epoch {
		t.Fatalf("new grant did not advance epoch: %d %v", next.V3PrimaryEpoch, err)
	}
	if _, err := f.releaseAccount(id, epoch, usage); err == nil {
		t.Fatal("a replayed release revoked a newer grant")
	}
	got, err = f.releaseAccount(id, next.V3PrimaryEpoch, V3PrimaryUsage{BlockedUntil: now})
	if err != nil || got.Account.BlockedUntil == nil || !got.Account.BlockedUntil.Equal(block) ||
		got.WeeklyFires(f.clk.now()) != 3 || got.LastFired == nil || !got.LastFired.Equal(last) {
		t.Fatalf("shortened the existing account block or counted spend twice: %v %+v", err, got.Account)
	}
}
