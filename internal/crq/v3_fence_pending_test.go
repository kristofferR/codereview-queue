package crq

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/engine"
	ghapi "github.com/kristofferR/codereview-queue/internal/gh"
)

func TestV3FenceRejectsLateFeedback(t *testing.T) {
	const repo = "o/pilot"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newCoReplayFixture(t, now, onlyBugbot)
	before, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.takePilot(repo, "pilot"); err != nil {
		t.Fatal(err)
	}
	fenced, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	obs := observation{repo: repo, eng: engine.Observation{
		Head:   "abc123456",
		Events: []dialect.BotEvent{{Kind: dialect.EvRateLimited, Bot: f.bot, CommentID: 91, UpdatedAt: now}},
		Co:     map[string]engine.CoSeen{dialect.NormalizeBotName(bugbotLogin): {ActiveThisRound: true}},
		Checks: []engine.CheckSeen{{Bot: bugbotLogin, Verdict: dialect.CheckInProgress}},
	}}
	if _, err := f.svc.recordObservedBlock(f.ctx, f.cfg, obs, before, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.noteCoAnswers(f.ctx, f.cfg, Round{Repo: repo, PR: 1, Head: obs.eng.Head}, obs.eng, now); err != nil {
		t.Fatal(err)
	}
	got, _, err := f.store.Load(f.ctx)
	if err != nil || got.Rev != fenced.Rev || got.Account.BlockedUntil != nil || len(got.CoActivity) != 0 {
		t.Fatalf("late feedback wrote after takeover: rev %d -> %d, error %v", fenced.Rev, got.Rev, err)
	}
}

type v2PostProbe struct {
	GitHubAPI
	before func() error
}

func (g v2PostProbe) PostIssueComment(ctx context.Context, repo string, pr int, body string) (ghapi.IssueComment, error) {
	if err := g.before(); err != nil {
		return ghapi.IssueComment{}, err
	}
	return g.GitHubAPI.PostIssueComment(ctx, repo, pr, body)
}

func v2PrimaryFixture(t *testing.T) (*replayFixture, func() error) {
	t.Helper()
	f := newReplayFixture(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	if _, err := f.takePilot("o/pilot", "pilot"); err != nil {
		t.Fatal(err)
	}
	return f, func() error {
		_, err := f.reserveAccount("pilot", "o/pilot")
		return err
	}
}

func TestV3PrimarySerializesCalibration(t *testing.T) {
	for _, first := range []string{"grant", "probe"} {
		t.Run(first, func(t *testing.T) {
			f, grant := v2PrimaryFixture(t)
			f.svc.cfg.GateRepo, f.svc.cfg.CalibrationPR = "o/gate", 1
			f.svc.cfg.RateLimitCommand = "probe"
			if first == "grant" {
				f.svc.store = &hookedStore{StateStore: f.store, hook: func() {
					if err := grant(); err != nil {
						t.Fatal(err)
					}
				}}
				st, err := f.svc.RefreshQuota(f.ctx)
				if err != nil || st.V3PrimaryOwner != "pilot" || len(f.gh.posted) != 0 {
					t.Fatalf("stale probe after account grant: %d posts, %v", len(f.gh.posted), err)
				}
				return
			}
			refusal := &ghapi.APIError{Status: 403}
			f.svc.gh = v2PostProbe{f.gh, func() error {
				if err := grant(); err == nil || !strings.Contains(err.Error(), "calibration") {
					t.Fatalf("account grant during quota probe: %v", err)
				}
				return refusal
			}}
			if _, err := f.svc.RefreshQuota(f.ctx); !errors.Is(err, refusal) {
				t.Fatalf("expected refused calibration, got %v", err)
			}
			if err := grant(); err != nil {
				t.Fatalf("a conclusive refusal leaked its reservation: %v", err)
			}
		})
	}
}

func TestV3PrimaryWaitsForCancelledPostPastExpiry(t *testing.T) {
	const repo, head = "o/other", "abcdef123"
	f, grant := v2PrimaryFixture(t)
	f.openPull(repo, 4, head)
	f.enqueue(repo, 4)
	before, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.gh = v2PostProbe{f.gh, func() error {
		if err := f.svc.Cancel(f.ctx, repo, 4); err != nil {
			t.Fatal(err)
		}
		f.clk.advance(triggerClaimTTL + time.Hour)
		if err := grant(); err == nil || !strings.Contains(err.Error(), "recover-v2-write") {
			t.Fatalf("account grant while original sender is suspended: %v", err)
		}
		return nil
	}}
	if _, err := f.svc.fireRound(f.ctx, f.svc.cfgFor(before, repo), *before.Round(repo, 4), engine.Observation{}, true, 0, time.Time{}, "review", nil, f.clk.now()); err != nil {
		t.Fatal(err)
	}
	if len(f.gh.posted) != 1 {
		t.Fatal("the suspended sender never resumed")
	}
	f.humanComment(repo, 4, f.gh.commentID, f.cfg.ReviewCommand, f.clk.now())
	st, id := pendingV2Write(t, f, "primary")
	evidence, err := f.svc.RecoverV2Write(f.ctx, id, false, "")
	if err != nil || len(evidence.Comments) != 1 || evidence.Recovered {
		t.Fatalf("lost evidence on interrupted post: %+v %v", evidence, err)
	}
	if _, err := f.svc.RecoverV2Write(f.ctx, id, true, ""); err == nil {
		t.Fatal("recovery did not require an explanation")
	}
	if reread, _ := pendingV2Write(t, f, "primary"); reread.Rev != st.Rev {
		t.Fatal("inspection changed shared state")
	}
	if _, err := f.svc.RecoverV2Write(f.ctx, id, true, "sender stopped and remote command reconciled"); err != nil {
		t.Fatal(err)
	}
	if err := grant(); err != nil {
		t.Fatal(err)
	}
	got, _, err := f.store.Load(f.ctx)
	if err != nil || len(got.Account.Fires) != 1 || got.LastFired == nil || !got.LastFired.Equal(f.clk.now()) {
		t.Fatalf("recovery lost the account's pacing or spend: %v", err)
	}
}

func TestV3PrimaryPostReturnsAfterMerge(t *testing.T) {
	const repo, pr = "o/other", 4
	f, grant := v2PrimaryFixture(t)
	f.openPull(repo, pr, "abcdef123")
	f.enqueue(repo, pr)
	round := *f.round(repo, pr)
	var token string
	f.svc.gh = v2PostProbe{f.gh, func() error {
		if err := f.svc.RetireMergedVerified(f.ctx, repo, pr); err != nil {
			t.Fatal(err)
		}
		// An unrelated legacy writer is harmless when no charge was added.
		if _, err := f.store.Update(f.ctx, func(st *State) error {
			st.NoteWriter("older-client", 21, f.clk.now().Add(-time.Minute))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_, token = pendingV2Write(t, f, "primary")
		if err := grant(); err == nil || !strings.Contains(err.Error(), token) {
			t.Fatalf("transfer during POST: %v", err)
		}
		return nil
	}}
	now := f.clk.now()
	res, err := f.svc.fireRound(f.ctx, f.cfg, round, engine.Observation{}, true, 0, time.Time{}, "review", nil, now)
	if err != nil || res.Action != "lost_race" || len(f.gh.posted) != 1 {
		t.Fatalf("fire after merge: %+v %v", res, err)
	}
	// Retrying a lost state-write response must not charge a second time.
	if _, err := f.svc.recordFire(f.ctx, f.cfg, round, token, f.gh.commentID, nil, now, nil); !errors.Is(err, ErrNoChange) {
		t.Fatalf("duplicate receipt: %v", err)
	}
	got, _, err := f.store.Load(f.ctx)
	if err != nil || len(got.V2PendingWrites) != 0 || got.Round(repo, pr) != nil || got.FireSlot != nil || len(got.WrittenCommands[QueueKey(repo, pr)]) != 0 {
		t.Fatalf("merged PR retained a pending operation or live state: %v", err)
	}
	if len(got.Account.Fires) != 1 || got.LastFired == nil || !got.LastFired.Equal(now) {
		t.Fatal("lost or duplicated the confirmed charge")
	}
	if err := grant(); err == nil {
		t.Fatal("retirement bypassed the archived reservation window")
	}
	f.clk.advance(triggerClaimTTL)
	if err := grant(); err != nil {
		t.Fatal(err)
	}
}

func TestV3LateChargeKeepsPacing(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st := State{FireSlot: &FireSlot{}}
	until := now.Add(time.Minute)
	st.HoldSlotUntil(until)
	noteLateFire(&st, now)
	if !st.LastFired.Equal(until) {
		t.Fatal("charge shortened an active slot hold")
	}
	st.ClearSlotHold()
	noteLateFire(&st, now.Add(-time.Minute))
	if st.LastFired == nil || !st.LastFired.Equal(now) || len(st.Account.Fires) != 2 {
		t.Fatal("clearing a hold or recording an older charge lost the newer pacing anchor")
	}
}

func TestV3MergedReceiptSurvivesReplacementAndArchiveEviction(t *testing.T) {
	const repo, pr = "o/other", 4
	f, _ := v2PrimaryFixture(t)
	f.openPull(repo, pr, "abcdef123")
	f.enqueue(repo, pr)
	round := *f.round(repo, pr)
	var replacement Round
	f.svc.gh = v2PostProbe{f.gh, func() error {
		if err := f.svc.RetireMergedVerified(f.ctx, repo, pr); err != nil {
			t.Fatal(err)
		}
		// An enqueue begun before the merge can finish afterwards.
		f.enqueue(repo, pr)
		replacement = *f.round(repo, pr)
		_, err := f.store.Update(f.ctx, func(st *State) error {
			st.Archive = nil
			return nil
		})
		return err
	}}
	if _, err := f.svc.fireRound(f.ctx, f.cfg, round, engine.Observation{}, true, 0, time.Time{}, "review", nil, f.clk.now()); err != nil {
		t.Fatal(err)
	}
	got, _, err := f.store.Load(f.ctx)
	if err != nil || len(got.V2PendingWrites) != 0 || len(got.Account.Fires) != 1 {
		t.Fatalf("forgot confirmed post after eviction: %v", err)
	}
	if r := got.Round(repo, pr); !sameRound(r, replacement) || r.Phase != PhaseQueued || r.CommandID != 0 {
		t.Fatal("late response changed the replacement round")
	}
	// A stale open-PR read can reach the adoption CAS after settlement.
	at := f.clk.now()
	f.clk.advance(f.cfg.MinInterval + time.Second)
	if _, err := f.svc.fireRound(f.ctx, f.cfg, replacement, engine.Observation{}, false, f.gh.commentID, at, "adopt", nil, f.clk.now()); err != nil {
		t.Fatal(err)
	}
	got, _, err = f.store.Load(f.ctx)
	if err != nil || len(got.Account.Fires) != 1 {
		t.Fatalf("adoption after settlement charged %d times: %v", len(got.Account.Fires), err)
	}
}

func TestV3MergedFireWithOlderOneShotWriter(t *testing.T) {
	for _, skew := range []time.Duration{0, -3 * time.Second} {
		t.Run(skew.String(), func(t *testing.T) {
			f, _ := v2PrimaryFixture(t)
			at := f.clk.now()
			round := Round{Repo: "o/other", PR: 4, Head: "abcdef123"}
			st := State{}
			f.svc.rememberWrite(&st, "pending", pendingWrite{Action: "primary", Repo: round.Repo, PR: round.PR, Head: round.Head})
			f.svc.rememberCoWrite(&st, round, "pending", "posted")
			f.svc.rememberCoWrite(&st, round, "pending", "uncertain")
			st.NoteObservedFire(at, at)
			st.NoteWriter("one-shot", 21, at.Add(skew))
			st.RetireMerged(round.Repo, round.PR)
			posted := []coPost{{login: "posted", id: 8, at: at}}
			if err := f.svc.finishMergedFire(&st, round, "pending", 7, posted, at, nil); err != nil {
				t.Errorf("confirmed co-review not committed: %v", err)
			}
			if len(st.Account.Fires) != 1 || st.V2PendingWrites["pending"].Action != "primary" {
				t.Errorf("primary must remain fenced after one charge, got %d charges", len(st.Account.Fires))
			}
			if _, ok := st.V2PendingWrites[coWriteID("pending", "posted")]; ok || st.V2PendingWrites[coWriteID("pending", "uncertain")].Action != "co-review" {
				t.Error("only the confirmed co-review should settle")
			}
		})
	}
}

func TestV3MergedFireMatchesExactAdoption(t *testing.T) {
	for _, tc := range []struct {
		name      string
		idOffset  int64
		adoptions int
		legacy    bool
		charges   int
	}{
		{"same command", 1, 1, false, 1},
		{"different command in same second", 2, 1, false, 2},
		{"adopted twice", 1, 2, false, 1},
		{"capability 21 adoption", 1, 1, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo, pr = "o/other", 4
			f, _ := v2PrimaryFixture(t)
			f.openPull(repo, pr, "abcdef123")
			f.enqueue(repo, pr)
			now := f.clk.now()
			f.svc.gh = v2PostProbe{f.gh, func() error {
				// The new round sees a comment before the original sender
				// gets its response. The fake POST returns commentID + 1.
				id := f.gh.commentID + tc.idOffset
				for range tc.adoptions {
					if err := f.svc.Cancel(f.ctx, repo, pr); err != nil {
						t.Fatal(err)
					}
					f.clk.advance(f.cfg.MinInterval + time.Second)
					f.enqueue(repo, pr)
					adopted, err := f.svc.fireRound(f.ctx, f.cfg, *f.round(repo, pr), engine.Observation{}, false, id, now, "adopt", nil, f.clk.now())
					if err != nil || adopted.Action != "fired" {
						t.Fatalf("adoption: %+v %v", adopted, err)
					}
				}
				if tc.legacy {
					if _, err := f.store.Update(f.ctx, func(st *State) error {
						st.SetHostReport(HostReport{Host: "old", Roles: []string{"autofix"}, Caps: 21}, f.clk.now())
						st.V2PrimaryCharges = nil
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				return f.svc.RetireMergedVerified(f.ctx, repo, pr)
			}}
			if _, err := f.svc.fireRound(f.ctx, f.cfg, *f.round(repo, pr), engine.Observation{}, true, 0, time.Time{}, "review", nil, now); err != nil {
				t.Fatal(err)
			}
			got, _, err := f.store.Load(f.ctx)
			if err != nil || len(f.gh.posted) != 1 || len(got.V2PendingWrites) != 0 || len(got.Account.Fires) != tc.charges {
				t.Fatalf("posts=%d pending=%d charges=%d want %d: %v", len(f.gh.posted), len(got.V2PendingWrites), len(got.Account.Fires), tc.charges, err)
			}
		})
	}
}

type timeoutWriteStore struct {
	StateStore
	timeout bool
}

func (s *timeoutWriteStore) Update(ctx context.Context, mutate func(*State) error) (State, error) {
	if s.timeout {
		s.timeout = false
		return State{}, context.DeadlineExceeded
	}
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	return s.StateStore.Update(ctx, mutate)
}

func TestV3ConfirmedWriteRetriesOnlyRelease(t *testing.T) {
	f, grant := v2PrimaryFixture(t)
	f.svc.cfg.GateRepo, f.svc.cfg.CalibrationPR = "o/gate", 1
	f.svc.cfg.RateLimitCommand = "probe"
	store := &timeoutWriteStore{StateStore: f.store}
	f.svc.store = store
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.svc.gh = v2PostProbe{f.gh, func() error {
		store.timeout = true
		cancel() // The probe lands, but its caller stops waiting for a reply.
		return nil
	}}
	if _, err := f.svc.RefreshQuota(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("probe wait: %v", err)
	}
	if len(f.gh.posted) != 1 {
		t.Fatalf("got %d probe requests, want one", len(f.gh.posted))
	}
	if err := grant(); err != nil {
		t.Fatalf("definitive response still fenced the account: %v", err)
	}
}

func pendingV2Write(t *testing.T, f *replayFixture, action string) (State, string) {
	t.Helper()
	st, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for id, w := range st.V2PendingWrites {
		if len(st.V2PendingWrites) == 1 && w.Action == action && id != "" && w.Writer != "" {
			return st, id
		}
	}
	t.Fatalf("wanted one identified pending %s, got %+v", action, st.V2PendingWrites)
	return State{}, ""
}

func TestV3FenceTidySerializesAdoption(t *testing.T) {
	const repo = "o/pilot"
	f := v3TidyFixture(t)
	f.svc.store = &hookedStore{StateStore: f.store, hook: func() {
		if _, err := f.store.Update(f.ctx, func(st *State) error {
			r := st.Round(repo, 1)
			r.Phase, r.Head, r.CommandID = PhaseFired, "bbbbbbbb2", 100
			st.PutRound(*r)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}}
	got, err := f.svc.Tidy(f.ctx, repo, 1, false)
	if err != nil || len(got.Deleted) != 0 || len(f.gh.deleteCalls) != 0 {
		t.Fatalf("cleanup removed newly adopted comment: %+v %v", got, err)
	}
}

func TestV3FenceTombstonePreventsLateAdoption(t *testing.T) {
	const repo = "o/pilot"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	f.openPull(repo, 1, "abcdef123")
	f.enqueue(repo, 1)
	before, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.RecordTidied(repo, 1, PostedCommand{ID: 100, Bot: f.bot, At: now})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.fireRound(f.ctx, f.svc.cfgFor(before, repo), *before.Round(repo, 1), engine.Observation{}, false, 100, now, "adopt", nil, now)
	if err != nil || got.Action != "lost_race" || f.round(repo, 1).CommandID != 0 {
		t.Fatalf("adopted retired command: %+v %v", got, err)
	}
}

func TestV3FenceWaitsForCancelledCoReview(t *testing.T) {
	const repo = "o/pilot"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newCoReplayFixture(t, now, onlyBugbot)
	f.openPull(repo, 1, "abcdef123")
	f.enqueue(repo, 1)
	f.svc.gh = v2PostProbe{f.gh, func() error {
		if err := f.svc.Cancel(f.ctx, repo, 1); err != nil {
			t.Fatal(err)
		}
		f.clk.advance(triggerClaimTTL + time.Hour)
		st, id := pendingV2Write(t, f, "co-review")
		if err := CheckV3FenceReady(st, repo, f.clk.now()); err == nil || !strings.Contains(err.Error(), id) {
			t.Fatalf("ignored suspended co-review post after cancellation: %v", err)
		}
		if err := pendingWriteBlock(&st, ""); err != nil {
			t.Fatalf("co-reviewer unnecessarily blocked the shared account: %v", err)
		}
		return nil
	}}
	if _, err := f.svc.fireCoOnly(f.ctx, f.cfg, *f.round(repo, 1), []string{bugbotLogin}, "co-review", now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.takePilot(repo, "pilot"); err != nil || len(f.gh.posted) != 1 {
		t.Fatalf("posted command did not settle: %v", err)
	}
}

func TestV3FenceTidyPreservesInteractiveOwner(t *testing.T) {
	const repo = "o/pilot"
	f := v3TidyFixture(t)
	f.svc.cfg.WorkOwner = "session"
	if got, err := f.svc.claimInteractiveWork(f.ctx, repo, 1); err != nil || !got.acquired {
		t.Fatalf("cannot claim interactive work: %+v %v", got, err)
	}
	otherConfig := f.cfg
	otherConfig.WorkOwner = "other"
	other := NewService(otherConfig, f.gh, f.store, nil)
	other.now = f.clk.now
	if got, err := other.Tidy(f.ctx, repo, 1, false); err != nil || len(got.Deleted) != 0 {
		t.Fatalf("foreign session cleaned up live work: %+v %v", got, err)
	}
	if got, err := f.svc.Tidy(f.ctx, repo, 1, false); err != nil || len(got.Deleted) != 1 {
		t.Fatalf("same session could not tidy: %+v %v", got, err)
	}
	st, _, err := f.store.Load(f.ctx)
	claim, ok := st.WorkClaim(repo, 1, f.clk.now())
	owner, _ := f.svc.workClaimOwner(f.ctx)
	if err != nil || !ok || claim.Owner != owner || len(st.V2PendingWrites) != 0 {
		t.Fatalf("cleanup disturbed interactive claim: %+v %v", claim, err)
	}
}

func TestV3FenceAmbiguousWritesRequireReconciliation(t *testing.T) {
	const repo = "o/pilot"
	for _, action := range []string{"merge", "tidy"} {
		t.Run(action, func(t *testing.T) {
			f := v3TidyFixture(t)
			if action == "merge" {
				f.gh.mergeErrs[fakeKey(repo, 1)] = &ghapi.APIError{Status: 502}
				st, _, err := f.store.Load(f.ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.svc.mergeWithClaim(f.ctx, st.Rev, repo, 1, "bbbbbbbb2", "squash"); err == nil {
					t.Fatal("expected ambiguous merge")
				}
			} else {
				f.gh.deleteAfterErrs[100] = errors.New("lost response")
				if _, err := f.svc.Tidy(f.ctx, repo, 1, false); err != nil {
					t.Fatal(err)
				}
			}
			_, id := pendingV2Write(t, f, action)
			if _, err := f.svc.RecoverV2Write(f.ctx, id, true, "too soon"); err == nil {
				t.Fatal("cleared an active sender")
			}
			f.clk.advance(DispatchTTL + time.Hour)
			if _, err := f.takePilot("o/other", "pilot"); err != nil {
				t.Fatalf("uncertain %s affected an unrelated repo: %v", action, err)
			}
			if _, err := f.takePilot(repo, "pilot"); err == nil || !strings.Contains(err.Error(), id) {
				t.Fatalf("lease expiry lost the blocker %s: %v", id, err)
			}
			if _, err := f.svc.RecoverV2Write(f.ctx, id, true, "sender stopped and GitHub checked"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.takePilot(repo, "pilot"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecoverV2WriteRejectsChangedEvidence(t *testing.T) {
	f := v3TidyFixture(t)
	const id = "merge:original"
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		f.svc.rememberWrite(st, id, pendingWrite{Action: "merge", Repo: "o/pilot", PR: 1, Head: "bbbbbbbb2"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.svc.store = &hookedStore{StateStore: f.store, hook: func() {
		if _, err := f.store.Update(f.ctx, func(st *State) error {
			w := st.V2PendingWrites[id]
			w.Writer = "another process"
			st.V2PendingWrites[id] = w
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}}
	if _, err := f.svc.RecoverV2Write(f.ctx, id, true, "original sender stopped"); err == nil {
		t.Fatal("acknowledged a different sender than the one checked")
	}
	pendingV2Write(t, f, "merge")
}
