package crq

import (
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/engine"
)

func borrowFixture(t *testing.T) (*replayFixture, V3Borrow) {
	t.Helper()
	f := newReplayFixture(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	f.svc.cfg.MinInterval, f.svc.cfg.InflightTimeout = 90*time.Second, 15*time.Minute
	f.svc.cfg.Reviewers = buildReviewers(f.bot, f.cfg.ReviewCommand, f.cfg.RequiredBots, nil, false)
	b := V3Borrow{ID: "pair", Repos: []string{"o/app", "o/device"}, Repo: "o/app",
		PR: 7, Head: strings.Repeat("a", 40), Handoff: 12}
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.V3PrimaryShares = map[string]uint64{b.ID: 0}
		for _, repo := range b.Repos {
			st.SetEnrollment(repo, RepoEnrollment{Reason: v3FencePrefix + b.ID})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return f, b
}

func borrowState(t *testing.T, f *replayFixture) State {
	t.Helper()
	st, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestBorrowV3PrimaryCompetesWithV2AndPinsOneCommand(t *testing.T) {
	f, b := borrowFixture(t)
	const other = "o/v2"
	now := f.clk.now()
	f.openPull(other, 4, "abcdef123")
	f.enqueue(other, 4)
	old := borrowState(t, f)
	check := func(State) error { return nil }
	if err := f.svc.BorrowV3Primary(f.ctx, b, func(State) error { return ErrNoChange }); err == nil {
		t.Fatal("a rejected policy check appeared to reserve a slot")
	}
	incomplete := b
	incomplete.Repos = b.Repos[:1]
	if f.svc.BorrowV3Primary(f.ctx, incomplete, check) == nil {
		t.Fatal("borrowed for only part of the writer's scope")
	}
	f.svc.store = &hookedStore{StateStore: f.store, hook: func() {
		if err := f.svc.BorrowV3Primary(f.ctx, b, check); err != nil {
			t.Fatal(err)
		}
	}}
	if _, err := f.svc.fireRound(f.ctx, f.svc.cfgFor(old, other), *old.Round(other, 4),
		engine.Observation{}, true, 0, time.Time{}, "review", nil, now); err != nil || len(f.gh.posted) != 0 {
		t.Fatalf("v2 posted after a v3 borrow: %v %v", err, f.gh.posted)
	}
	st := borrowState(t, f)
	if err := CheckV3Borrow(st, b, now); err != nil {
		t.Fatal(err)
	}
	if CheckV3Primary(st, b.Repo, b.ID, st.V3PrimaryEpoch, now) == nil || f.svc.BorrowV3Primary(f.ctx, b, check) == nil {
		t.Fatal("used a one-command reservation twice")
	}
	if _, err := f.releaseAccount(b.ID, st.V3PrimaryEpoch, V3PrimaryUsage{}); err == nil {
		t.Fatal("exclusive handback released a temporary grant")
	}
	for _, change := range []func(*V3Borrow){
		func(c *V3Borrow) { c.Repos = c.Repos[:1] },
		func(c *V3Borrow) { c.Repo = "o/device" },
		func(c *V3Borrow) { c.PR++ },
		func(c *V3Borrow) { c.Head = strings.Repeat("b", 40) },
		func(c *V3Borrow) { c.Handoff++ },
	} {
		wrong := b
		change(&wrong)
		if CheckV3Borrow(st, wrong, now) == nil || f.svc.SettleV3Primary(f.ctx, wrong, 15, now, time.Time{}) == nil {
			t.Fatalf("wrong command used the reservation: %+v", wrong)
		}
	}
	st.LastFired = &now
	if CheckV3Borrow(st, b, now) == nil {
		t.Fatal("changed pacing permitted a late send")
	}
	block := now.Add(time.Hour)
	if err := f.svc.SyncV3Cooldown(f.ctx, b.ID, b.Repos, block); err != nil {
		t.Fatal(err)
	}
	if CheckV3Borrow(borrowState(t, f), b, now) == nil {
		t.Fatal("new account cooldown did not revoke permission to send")
	}
	if err := f.svc.SettleV3Primary(f.ctx, b, 0, time.Time{}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	st = borrowState(t, f)
	if st.SlotHeld(now) || len(st.Account.Fires) != 0 || st.Account.BlockedUntil == nil ||
		!st.Account.BlockedUntil.Equal(block) || f.svc.BorrowV3Primary(f.ctx, b, check) == nil {
		t.Fatalf("refusal charged the account or lost the cooldown: %+v", st.Account)
	}
}

func TestBorrowV3PrimaryRecoveryAndAcknowledgement(t *testing.T) {
	f, b := borrowFixture(t)
	borrow := func() error { return f.svc.BorrowV3Primary(f.ctx, b, func(State) error { return nil }) }
	if err := borrow(); err != nil {
		t.Fatal(err)
	}
	charged := f.clk.now()
	f.clk.advance(time.Second)
	for range 2 {
		if err := f.svc.SettleV3Primary(f.ctx, b, 17, charged, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	st := borrowState(t, f)
	if st.V3PrimaryOwner != "" || st.V3PrimaryHandoff != 0 || !st.SlotHeld(f.clk.now()) ||
		!st.FireSlotHoldUntil.Equal(charged.Add(f.svc.cfg.InflightTimeout)) || st.WeeklyFires(f.clk.now()) != 1 || st.RecordPrimaryCharge(17) {
		t.Fatalf("replayed settlement lost hold or double-counted: %+v %v", st.Account, st.FireSlotHoldUntil)
	}
	wrong := b
	wrong.Handoff++
	if err := f.svc.AcknowledgeV3Primary(f.ctx, wrong, charged); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.AcknowledgeV3Primary(f.ctx, b, f.clk.now()); err != nil || borrowState(t, f).Rev != st.Rev {
		t.Fatalf("another receipt or charge released the hold: %v", err)
	}
	if err := f.svc.AcknowledgeV3Primary(f.ctx, b, charged); err != nil {
		t.Fatal(err)
	}
	st = borrowState(t, f)
	if st.SlotHeld(f.clk.now()) || st.LastFired == nil || !st.LastFired.Equal(charged) || borrow() == nil {
		t.Fatal("acknowledgement failed to release hold or discarded min interval")
	}
	previous := b
	b.Handoff++
	f.clk.advance(f.svc.cfg.MinInterval)
	if err := borrow(); err != nil {
		t.Fatal(err)
	}
	st = borrowState(t, f)
	st.Fleet.MinInterval = "3m"
	if CheckV3Borrow(st, b, f.clk.now()) == nil {
		t.Fatal("an increased shared interval did not prevent the next send")
	}
	if err := f.svc.SettleV3Primary(f.ctx, previous, 17, charged, time.Time{}); err == nil {
		t.Fatal("delayed settlement released a different receipt")
	}
	second := f.clk.now()
	for range 2 {
		if err := f.svc.SettleV3Primary(f.ctx, b, 0, second, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.svc.AcknowledgeV3Primary(f.ctx, previous, charged); err != nil {
		t.Fatal(err)
	}
	st = borrowState(t, f)
	if !st.SlotHeld(f.clk.now()) || st.WeeklyFires(f.clk.now()) != 2 {
		t.Fatalf("uncertain command lost protection or miscounted: %+v", st.Account)
	}
	f.clk.advance(f.svc.cfg.InflightTimeout)
	st = borrowState(t, f)
	if st.SlotHeld(f.clk.now()) || st.V3PrimaryHold != "" || !st.LastFired.Equal(second) {
		t.Fatal("expired shared hold persisted or changed spend")
	}
	if borrow() == nil || f.svc.ConfirmV3Charge(f.ctx, previous, 18) == nil {
		t.Fatal("unknown delivery was superseded or confirmed from a different receipt")
	}
	for range 2 {
		if err := f.svc.ConfirmV3Charge(f.ctx, b, 18); err != nil {
			t.Fatal(err)
		}
	}
	b.Handoff++
	if err := borrow(); err != nil {
		t.Fatalf("expired hold blocked a fresh borrow: %v", err)
	}
	if err := f.svc.SettleV3Primary(f.ctx, b, 17, f.clk.now(), time.Time{}); err != nil {
		t.Fatal(err)
	}
	st = borrowState(t, f)
	if st.SlotHeld(f.clk.now()) || st.WeeklyFires(f.clk.now()) != 2 || !st.LastFired.Equal(second) {
		t.Fatal("adopting an already charged comment spent or reserved another slot")
	}
}
