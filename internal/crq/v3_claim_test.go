package crq

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	ghapi "github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/state"
)

const claimRepo = "o/pilot"

func claimFixture(t *testing.T, archived bool) (*replayFixture, string) {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newCoReplayFixture(t, now, nil)
	f.gh.graphQL = func(_ string, _ map[string]any, out any) error {
		return json.Unmarshal([]byte(`{"viewer":{"login":"kristofferR"},"repository":{"nameWithOwner":"o/Pilot","viewerPermission":"ADMIN"}}`), out)
	}
	f.openPull(claimRepo, 1, "abcdef123")
	f.enqueue(claimRepo, 1)
	if archived {
		// A definitive refusal releases the write ID but retains the retry
		// backoff. Cancellation leaves no round to retry and clear that claim.
		f.svc.gh = v2PostProbe{f.gh, func() error { return &ghapi.APIError{Status: 403} }}
		got, err := f.svc.fireCoOnly(f.ctx, f.cfg, *f.round(claimRepo, 1), []string{bugbotLogin}, "co-review", now)
		if err == nil || got.Action != "post_failed" {
			t.Fatalf("expected a refused POST: %+v %v", got, err)
		}
		if err := f.svc.Cancel(f.ctx, claimRepo, 1); err != nil {
			t.Fatal(err)
		}
	} else {
		_, err := f.store.Update(f.ctx, func(st *State) error {
			r := st.Round(claimRepo, 1)
			if err := r.Dedupe(now); err != nil {
				return err
			}
			r.SetCoCommand(dialect.CodexBotLogin, 42, now)
			r.ClaimCo(dialect.CodexBotLogin, now)
			r.SetCoCommand(bugbotLogin, 41, now)
			st.PutRound(*r)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	st, _, err := f.store.Load(f.ctx)
	if err != nil || len(st.V2PendingWrites) != 0 || expiredV2ClaimBlock(&st, claimRepo, now.Add(triggerClaimTTL)) != nil {
		t.Fatalf("unexpected pending write or recovery before expiry: %v", err)
	}
	f.clk.advance(24 * time.Hour)
	err = CheckV3FenceReady(st, claimRepo, f.clk.now())
	if err == nil || !strings.Contains(err.Error(), "crq debug recover-v2-write claim-") {
		t.Fatalf("no recovery route for orphaned co-review backoff: %v", err)
	}
	_, id, _ := strings.Cut(err.Error(), "crq debug recover-v2-write ")
	return f, id
}

func TestV3ClaimRecoverArchivedFailure(t *testing.T) {
	f, id := claimFixture(t, true)
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.Leader = &state.LeaderLease{Owner: "current", ExpiresAt: f.clk.now().Add(time.Minute)}
		st.NoteWriter("current", state.CapsV3Fence, f.clk.now())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before, _, _ := f.store.Load(f.ctx)
	evidence, err := f.svc.RecoverV2Write(f.ctx, id, false, "")
	if err != nil || evidence.Recovered || evidence.Write.PR != 1 || evidence.Actor != "kristofferR" || evidence.Blocked != "" {
		t.Fatalf("bad read-only inspection: %+v %v", evidence, err)
	}
	if _, err := f.svc.RecoverV2Write(f.ctx, id, true, ""); err == nil {
		t.Fatal("accepted confirmation without evidence")
	}
	if st, _, _ := f.store.Load(f.ctx); st.Rev != before.Rev {
		t.Fatal("inspection mutated state")
	}
	verified, err := f.svc.RecoverV2Write(f.ctx, id, true, "sender stopped and refusal verified")
	if err != nil || !verified.Recovered {
		t.Fatalf("could not acknowledge verified claim: %+v %v", verified, err)
	}
	if _, err := f.svc.RecoverV2Write(f.ctx, id, true, "repeat"); err == nil {
		t.Fatal("reused a claim ID")
	}
	st, err := f.takePilot(claimRepo, "pilot")
	if err != nil || st.Archive[0].Co(bugbotLogin).ClaimedAt != nil || len(f.gh.posted) != 0 {
		t.Fatalf("claim blocked transfer or retried a post: %v", err)
	}
}

func TestV3ClaimRejectsAmbiguousEvidence(t *testing.T) {
	for _, name := range []string{"missing admin", "unknown viewer", "other repository", "unrecorded", "edited", "another actor", "multiple"} {
		t.Run(name, func(t *testing.T) {
			f, id := claimFixture(t, false)
			at := f.clk.now().Add(-24 * time.Hour)
			command := f.cfg.coCommandFor(dialect.CodexBotLogin)
			f.humanComment(claimRepo, 1, 42, command, at)
			key := fakeKey(claimRepo, 1)
			switch name {
			case "missing admin":
				f.gh.foreignRepos = map[string]bool{claimRepo: true}
			case "unknown viewer":
				f.gh.graphQL = noForcePush
			case "other repository":
				f.gh.graphQL = func(_ string, _ map[string]any, out any) error {
					return json.Unmarshal([]byte(`{"viewer":{"login":"kristofferR"},"repository":{"nameWithOwner":"o/renamed","viewerPermission":"ADMIN"}}`), out)
				}
			case "unrecorded":
				f.gh.comments[key][0].ID = 43
			case "edited":
				f.gh.comments[key][0].UpdatedAt = at.Add(time.Second)
			case "another actor":
				f.gh.comments[key][0].User.Login = "other"
			case "multiple":
				f.humanComment(claimRepo, 1, 43, command, at.Add(time.Second))
			}
			out, err := f.svc.RecoverV2Write(f.ctx, id, false, "")
			if err == nil && (len(out.Comments) == 0 || out.Blocked == "") {
				t.Fatalf("inspection omitted a conflicting delivery: %+v", out)
			}
			if _, err := f.svc.RecoverV2Write(f.ctx, id, true, "checked"); err == nil || f.round(claimRepo, 1).CodexClaimedAt == nil {
				t.Fatal("recovery cleared an ambiguous claim")
			}
		})
	}
}

func TestV3ClaimKeepsTriggerReceipts(t *testing.T) {
	f, id := claimFixture(t, false)
	at := f.clk.now().Add(-24 * time.Hour)
	f.humanComment(claimRepo, 1, 42, f.cfg.coCommandFor(dialect.CodexBotLogin), at)
	out, err := f.svc.RecoverV2Write(f.ctx, id, true, "sender stopped, verified recorded command")
	if err != nil || !slices.Equal(out.Comments, []int64{42}) || !out.Recovered {
		t.Fatalf("verified claim refused: %+v %v", out, err)
	}
	r := f.round(claimRepo, 1)
	co := r.Co(dialect.CodexBotLogin)
	if r.CodexClaimedAt != nil || co.ClaimedAt != nil || r.CodexCommandID != 42 || co.CommandID != 42 || r.Co(bugbotLogin).CommandID != 41 {
		t.Fatal("claim recovery lost a receipt or left a stale mirror")
	}
}

func TestV3ClaimAfterReviewerRemoval(t *testing.T) {
	f, id := claimFixture(t, true)
	if _, err := f.svc.SetReviewers(f.ctx, claimRepo, []string{"codex"}, []string{"codex"}, nil); err != nil {
		t.Fatal(err)
	}
	command := f.cfg.coCommandFor(bugbotLogin)
	f.humanComment(claimRepo, 1, 87, command, f.clk.now().Add(-time.Hour))
	out, err := f.svc.RecoverV2Write(f.ctx, id, false, "")
	if err != nil || out.Blocked == "" || !slices.Equal(out.Comments, []int64{87}) {
		t.Fatalf("unrecorded command for a removed reviewer was missed: %+v %v", out, err)
	}
}

func TestV3ClaimWithDisabledTrigger(t *testing.T) {
	f, id := claimFixture(t, false)
	f.svc.cfg.KnownCoBots = parseAllCoBots(map[string]string{"CRQ_COBOT_CODEX_CMD": ""})
	onlyBugbot(&f.svc.cfg)
	f.humanComment(claimRepo, 1, 87, dialect.CodexReviewCommand, f.clk.now().Add(-time.Hour))
	out, err := f.svc.RecoverV2Write(f.ctx, id, false, "")
	if err != nil || out.Blocked == "" || !slices.Equal(out.Comments, []int64{87}) {
		t.Fatalf("unrecorded default command missed after trigger was disabled: %+v %v", out, err)
	}
}

func TestV3ClaimOtherTerminalReceipt(t *testing.T) {
	for _, mode := range []string{"accounted", "duplicate", "earlier post", "retargeted"} {
		t.Run(mode, func(t *testing.T) {
			f, id := claimFixture(t, true)
			at := f.clk.now().Add(-time.Hour)
			f.humanComment(claimRepo, 1, 88, f.cfg.coCommandFor(bugbotLogin), at)
			if _, err := f.store.Update(f.ctx, func(st *State) error {
				later := st.Archive[0]
				later.Head, later.Seq, later.EnqueuedAt = "later", later.Seq+1, at
				later.SetCoCommand(bugbotLogin, 88, at)
				later.RecordPosted(bugbotLogin, 88, at)
				st.PutRound(later)
				if mode == "duplicate" {
					st.Archive = append(st.Archive, later)
				}
				if mode == "earlier post" {
					other := later
					other.Head, other.Seq = "previous", later.Seq+1
					other.SetCoCommand(bugbotLogin, 89, at.Add(time.Minute))
					st.Archive = append(st.Archive, other)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "retargeted" {
				f.svc.store = &hookedStore{StateStore: f.store, hook: func() {
					if _, err := f.store.Update(f.ctx, func(st *State) error {
						r := st.Round(claimRepo, 1)
						r.Head = "different"
						st.PutRound(*r)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}}
			}
			out, err := f.svc.RecoverV2Write(f.ctx, id, true, "original refused, later command verified")
			want := mode == "accounted"
			st, _, _ := f.store.Load(f.ctx)
			if (err == nil) != want || out.Recovered != want || (st.Archive[0].Co(bugbotLogin).ClaimedAt == nil) != want ||
				st.Round(claimRepo, 1).Co(bugbotLogin).CommandID != 88 || !slices.Equal(out.Comments, []int64{88}) {
				t.Fatalf("wrong disposition of claim or receipt: %+v %v", out, err)
			}
		})
	}
}

func TestV3ClaimRejectsConflictsAtCommit(t *testing.T) {
	for name, mutate := range map[string]func(*State, time.Time){
		"replacement": func(st *State, now time.Time) { st.Archive[0].ClaimCo(bugbotLogin, now.Add(-time.Hour)) },
		"other round": func(st *State, _ time.Time) { st.Archive[0].Seq++ },
		"duplicate":   func(st *State, _ time.Time) { st.Archive = append(st.Archive, st.Archive[0]) },
		"live sender": func(st *State, now time.Time) {
			st.Leader = &state.LeaderLease{Owner: "worker", ExpiresAt: now.Add(time.Minute)}
		},
		"active work": func(st *State, now time.Time) {
			st.SetWorkClaim(claimRepo, 1, state.WorkClaim{Owner: "worker", ExpiresAt: now.Add(time.Minute)})
		},
		"pending write": func(st *State, now time.Time) {
			st.V2PendingWrites = map[string]pendingWrite{"live": {Action: "co-review", Repo: claimRepo, PR: 1, At: now}}
		},
		"renamed pending write": func(st *State, now time.Time) {
			st.RepoAliases = map[string]string{"o/before": claimRepo}
			st.V2PendingWrites = map[string]pendingWrite{"live": {Action: "co-review", Repo: "o/before", PR: 1, At: now}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, id := claimFixture(t, true)
			f.svc.store = &hookedStore{StateStore: f.store, hook: func() {
				if _, err := f.store.Update(f.ctx, func(st *State) error { mutate(st, f.clk.now()); return nil }); err != nil {
					t.Fatal(err)
				}
			}}
			if _, err := f.svc.RecoverV2Write(f.ctx, id, true, "original sender stopped"); err == nil {
				t.Fatal("ignored a conflict after inspection")
			}
			st, _, _ := f.store.Load(f.ctx)
			if st.Archive[0].Co(bugbotLogin).ClaimedAt == nil || name == "pending write" && len(st.V2PendingWrites) != 1 {
				t.Fatal("cleared a conflicting claim or pending write")
			}
		})
	}
}
