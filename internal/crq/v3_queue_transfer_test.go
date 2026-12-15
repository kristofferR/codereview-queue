package crq

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTransferTokenSurvivesCompatibleRoundEncoding(t *testing.T) {
	tx := V3Transfer{ID: "trial"}
	token := func(raw string) string {
		var round Round
		if err := json.Unmarshal([]byte(raw), &round); err != nil {
			t.Fatal(err)
		}
		value, err := tx.queueToken(round)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	a := token(`{"repo":"o/r","future":{"x":9007199254740992,"y":true}}`)
	b := token(`{"future":{"y":true,"x":9007199254740992},"repo":"o/r","title":"filled in later"}`)
	c := token(`{"future":{"y":true,"x":9007199254740993},"repo":"o/r"}`)
	if a != b || b == c {
		t.Fatal("token changed across re-encoding or rounded a changed receipt")
	}
}

func TestV3TransferCarriesQueueAndRestoresUnwatchedRepo(t *testing.T) {
	const repo, app, other = "o/bed", "o/app", "o/other"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	f.svc.cfg.Reviewers = buildReviewers(f.cfg.Bot, f.cfg.ReviewCommand, f.cfg.RequiredBots, nil, false)
	f.svc.cfg.AllowRepos = map[string]bool{repo: true, other: true}
	tx := V3Transfer{ID: "trial", Repos: []string{app, repo}, SharedPrimary: true, NewRepos: []string{app}}
	retry := now.Add(time.Hour)
	before, err := f.store.Update(f.ctx, func(st *State) error {
		for i, name := range []string{repo, app, repo, other} {
			r, err := st.NewRound(name, i+1, "123456789", now)
			if err != nil {
				return err
			}
			if name == app {
				if err := r.Reserve("previous", "old", now); err != nil {
					return err
				}
				if err := r.AwaitRetry(retry, "backoff", now); err != nil {
					return err
				}
				st.PutRound(*r)
			}
		}
		st.HoldWithToken(repo, 3, queueHoldReason, "crq-v3", now, "operator")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.TakeV3(f.ctx, tx); err == nil {
		t.Fatal("took queued work without explicit request")
	}
	tx.CarryQueue = true
	frozen, err := f.svc.TakeV3(f.ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Rev != before.Rev+1 || frozen.V3PrimaryOwner != "" || frozen.SlotHeld(now) ||
		!tx.OwnsQueueHold(&frozen, repo, 1) || !tx.OwnsQueueHold(&frozen, app, 2) || tx.OwnsQueueHold(&frozen, repo, 3) {
		t.Fatal("shared transfer changed the account or lost queue ownership")
	}
	if eligible := frozen.QueuedRounds(retry); len(eligible) != 1 || eligible[0].Repo != other {
		t.Fatalf("v2 still scheduled the frozen rounds: %+v", eligible)
	}
	if _, err := f.svc.TakeV3(f.ctx, V3Transfer{ID: "all", Repos: []string{other}, Metered: true, CarryQueue: true}); err == nil {
		t.Fatal("exclusive takeover displaced a registered shared writer")
	}
	check := func(st *State, _ time.Time) error {
		if len(st.Holds) != 1 || st.HoldToken(repo, 3) != "operator" || len(st.HoldTokens) != 1 {
			t.Fatalf("real and transfer holds confused: %+v", st.Holds)
		}
		r := st.Round(app, 2)
		if r.Phase != PhaseAwaitingRetry || !r.RetryAt.Equal(retry) || r.Seq != before.Round(app, 2).Seq {
			t.Fatalf("retry was not preserved: %+v", r)
		}
		return nil
	}
	seed := frozen
	if err := tx.ClearQueueHolds(&seed); err != nil {
		t.Fatal(err)
	}
	_ = check(&seed, now)
	if len(frozen.Holds) != 3 || len(frozen.HoldTokens) != 3 {
		t.Fatal("private snapshot released live queue barriers")
	}
	failure := errors.New("unacknowledged receipt")
	_, err = f.svc.RestoreV2(f.ctx, tx, 0, V3PrimaryUsage{}, false, func(st *State, _ time.Time) error {
		_ = check(st, now)
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatal("lost rollback error")
	}
	after, _, err := f.store.Load(f.ctx)
	if err != nil || after.Rev != frozen.Rev || !tx.OwnsQueueHold(&after, repo, 1) {
		t.Fatal("failed rollback released v2")
	}
	until := now.Add(2 * time.Hour)
	got, err := f.svc.RestoreV2(f.ctx, tx, 0, V3PrimaryUsage{BlockedUntil: until}, false, check)
	if len(got.V3PrimaryShares) != 0 || got.Account.BlockedUntil == nil || !got.Account.BlockedUntil.Equal(until) {
		t.Fatal("stopped writer lost a late account block or did not unregister")
	}
	if err != nil || !f.svc.EnrollmentIn(got, repo).Enabled || f.svc.EnrollmentIn(got, app).Source != "off" ||
		got.NextEligible(now).Repo != repo || len(got.QueuedRounds(now)) != 2 || len(got.QueuedRounds(retry)) != 3 {
		t.Fatalf("original enrollment and queue not restored: %v", err)
	}
}

func TestV3QueueTransferGuards(t *testing.T) {
	const repo = "o/app"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	f.svc.cfg.Reviewers = buildReviewers(f.cfg.Bot, f.cfg.ReviewCommand, f.cfg.RequiredBots, nil, false)
	f.svc.cfg.AllowRepos = map[string]bool{"o/other": true}
	tx := V3Transfer{ID: "test", Repos: []string{repo}, SharedPrimary: true, NewRepos: []string{repo}, CarryQueue: true}
	base, err := f.store.Update(f.ctx, func(st *State) error {
		_, err := st.NewRound(repo, 1, "123456789", now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*State, *V3Transfer){
		"not requested":     func(_ *State, tx *V3Transfer) { tx.NewRepos = nil },
		"extra repo":        func(_ *State, tx *V3Transfer) { tx.NewRepos = append(tx.NewRepos, "o/outside") },
		"explicitly off":    func(st *State, _ *V3Transfer) { st.SetEnrollment(repo, RepoEnrollment{Reason: "disabled"}) },
		"conflicting modes": func(_ *State, tx *V3Transfer) { tx.Metered = true },
		"other account":     func(st *State, _ *V3Transfer) { st.V3PrimaryOwner = "other" },
		"reserved":          func(st *State, _ *V3Transfer) { r := st.Round(repo, 1); r.Token = "other"; st.PutRound(*r) },
		"posting":           func(st *State, _ *V3Transfer) { r := st.Round(repo, 1); r.ClaimCo("bot", now); st.PutRound(*r) },
		"dispatch": func(st *State, _ *V3Transfer) {
			r := st.Round(repo, 1)
			r.ClaimDispatch("host", "worker", now, 1)
			st.PutRound(*r)
		},
		"interactive": func(st *State, _ *V3Transfer) {
			st.SetWorkClaim(repo, 1, WorkClaim{Owner: "worker", ExpiresAt: now.Add(time.Hour)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, trial := cloneState(base), tx
			change(&st, &trial)
			if err := f.svc.PrepareV3(&st, trial, now); err == nil || len(st.Holds) != 0 || v3Fenced(&st, repo) {
				t.Fatalf("unsafe transfer or leaked hold: %v", err)
			}
		})
	}
	f.svc.cfg.ExcludeRepos = map[string]bool{repo: true}
	if _, err := f.svc.TakeV3(f.ctx, tx); err == nil {
		t.Fatal("overrode the host exclusion")
	}
	f.svc.cfg.ExcludeRepos = nil
	st, err := f.svc.TakeV3(f.ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*State){
		"replacement":   func(st *State) { r := st.Round(repo, 1); r.Seq++; st.PutRound(*r) },
		"another token": func(st *State) { st.HoldTokens[QueueKey(repo, 1)] += "extra" },
		"changed hold":  func(st *State) { st.HoldWithToken(repo, 1, "urgent", "operator", now, st.HoldToken(repo, 1)) },
	} {
		t.Run(name, func(t *testing.T) {
			got := cloneState(st)
			edit(&got)
			if CheckV3Fence(got, repo, tx.ID, now) == nil || tx.OwnsQueueHold(&got, repo, 1) ||
				tx.ClearQueueHolds(&got) == nil || len(got.Holds) == 0 {
				t.Fatal("removed a changed hold")
			}
		})
	}
	cmd := V3Borrow{ID: tx.ID, Repos: tx.Repos, Repo: repo, PR: 1, Head: strings.Repeat("a", 40), Handoff: 7}
	if err := f.svc.BorrowV3Primary(f.ctx, cmd, func(State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RestoreV2(f.ctx, tx, 0, V3PrimaryUsage{}, false, func(*State, time.Time) error { return nil }); err == nil {
		t.Fatal("released a live per-command grant")
	}
}
