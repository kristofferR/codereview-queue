package crq

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	ghapi "github.com/kristofferR/codereview-queue/internal/gh"
)

func (f *replayFixture) takePilot(repo, id string) (State, error) {
	pilot := *f.svc
	pilot.cfg = pilot.cfg.ForRepo(RepoReviewers{PrimaryOff: true})
	pilot.cfg.AllowRepos = map[string]bool{repo: true}
	return pilot.TakeV3(f.ctx, V3Transfer{ID: id, Repos: []string{repo}})
}

func TestV3FenceOwnershipAndRollback(t *testing.T) {
	const repo, head = "o/pilot", "123456789"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	f.svc.cfg.AllowRepos = map[string]bool{repo: true, "o/other": true}
	f.openPull(repo, 1, head)
	before, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	feedback := FeedbackReport{Repo: repo, PR: 1, Head: head, config: f.svc.cfgFor(before, repo)}
	if err := CheckV3FenceReady(before, repo, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetEnrollment(f.ctx, "O/Pilot", false, "crq-v3:pilot-1"); err == nil {
		t.Fatal("enrollment created a fence without a rollback record")
	}
	st, err := f.takePilot(repo, "pilot-1")
	view := f.svc.EnrollmentIn(st, repo)
	if err != nil || view.Enabled || !view.EnvConflict {
		t.Fatalf("failed to override env enrollment: %+v %v", view, err)
	}
	if err := CheckV3Fence(st, repo, "pilot-1", now); err != nil {
		t.Fatal(err)
	}
	if CheckV3Fence(st, repo, "other", now) == nil || !f.svc.reviewsRepo(st, "o/other") {
		t.Fatal("fence leaked across rollout IDs or repositories")
	}
	if got, err := f.svc.Enqueue(f.ctx, repo, 1); err != nil || !got.Held {
		t.Fatalf("manual enqueue was not held: %+v %v", got, err)
	}
	if _, err := f.svc.Next(f.ctx, repo, 1); err == nil || !strings.Contains(err.Error(), "crq-v3") {
		t.Fatalf("interactive work was not fenced: %v", err)
	}
	if ok, _, _, _ := f.svc.claimDispatchModels(f.ctx, &NextReport{Repo: repo, PR: 1, Head: head}, "worker", 1); ok {
		t.Fatal("unattended dispatch acquired a claim")
	}
	if queued, err := f.svc.queueConfirmation(f.ctx, feedback); err != nil || queued {
		t.Fatalf("stale feedback queued a confirmation: %v %v", queued, err)
	}
	if _, _, err := f.svc.recordDismissal(f.ctx, repo, 1, head, []string{"id"}, "reason", true, 0); err == nil {
		t.Fatal("manual dismissal created a review round")
	}
	if _, err := f.svc.Feedback(f.ctx, repo, 1); err != nil {
		t.Fatalf("read-only feedback was blocked: %v", err)
	}
	if _, err := f.svc.ClearEnrollment(f.ctx, repo); err == nil {
		t.Fatal("clear bypassed the fence")
	}
	for _, reason := range []string{"", "maintenance", "crq-v3:other", "crq-v2:other", "crq-v2:pilot-1"} {
		if _, err := f.svc.SetEnrollment(f.ctx, repo, reason == "", reason); err == nil {
			t.Errorf("overwrote fence with %q", reason)
		}
	}
	if _, err := f.svc.SetEnrollmentAt(f.ctx, "O/Pilot", false, "crq-v2:pilot-1", &st.Rev); err == nil {
		t.Fatal("dashboard enrollment released the pilot")
	}
	transfer := V3Transfer{ID: "pilot-1", Repos: []string{repo}}
	busy := errors.New("v3 still owns a review")
	if _, err := f.svc.RestoreV2(f.ctx, transfer, 0, V3PrimaryUsage{}, false, func(*State, time.Time) error {
		return busy
	}); !errors.Is(err, busy) {
		t.Fatalf("ignored unsettled journal: %v", err)
	}
	got, _, err := f.store.Load(f.ctx)
	if err != nil || got.Rev != st.Rev || len(f.gh.posted) != 0 {
		t.Fatalf("fenced calls wrote state or posted comments: rev %d -> %d, posts %d, err %v", st.Rev, got.Rev, len(f.gh.posted), err)
	}
	got, err = f.svc.RestoreV2(f.ctx, transfer, 0, V3PrimaryUsage{}, false, func(*State, time.Time) error { return nil })
	if err != nil || CheckV3Fence(got, repo, "pilot-1", now) == nil {
		t.Fatalf("release still authorizes v3: %v", err)
	}
	view = f.svc.EnrollmentIn(got, repo)
	if !view.Enabled || view.Source != "env" {
		t.Fatalf("rollback did not restore env enrollment: %+v", view)
	}
	if queued, err := f.svc.queueConfirmation(f.ctx, feedback); err != nil || !queued {
		t.Fatalf("confirmation did not resume on rollback: %v %v", queued, err)
	}
}

func TestV3FenceKeepsHeldWorkAndRefusesBusyHandoff(t *testing.T) {
	const repo = "o/pilot"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		_, err := st.NewRound(repo, 2, "abcdef123", now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.takePilot(repo, "pilot"); err == nil {
		t.Fatal("fence silently cancelled pending work")
	}
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		st.Hold(repo, 2, "preserve this hold", "operator", now)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.takePilot(repo, "pilot"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Unhold(f.ctx, repo, 2); err == nil {
		t.Fatal("released v2 work during takeover")
	}
	st, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := st.Round(repo, 2); r == nil || r.Phase != PhaseQueued || len(st.Archive) != 0 {
		t.Fatalf("held round changed during takeover: %+v", r)
	}
	if err := CheckV3Fence(st, repo, "pilot", now); err != nil {
		t.Fatal(err)
	}
	for name, overlap := range map[string]func(*State){
		"review in flight": func(st *State) {
			r := st.Round(repo, 2)
			r.Phase = PhaseReviewing
			st.PutRound(*r)
		},
		"interactive": func(st *State) {
			st.SetWorkClaim(repo, 2, WorkClaim{Owner: "other", ExpiresAt: now.Add(time.Minute)})
		},
		"archived worker": func(st *State) {
			r := st.Round(repo, 2)
			r.ClaimDispatch("host", "worker", now, 1)
			st.Archive = append(st.Archive, *r)
		},
		"archived trigger": func(st *State) {
			r := st.Round(repo, 2)
			r.ClaimCo("bot", now)
			st.Archive = append(st.Archive, *r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, _, err := f.store.Load(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			overlap(&got)
			if err := CheckV3Fence(got, repo, "pilot", now); err == nil {
				t.Fatal("v3 would start while v2 can act")
			}
		})
	}
}

func TestV3FenceReportsRolesIndependently(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var st State
	st.SetHostReport(HostReport{Host: "old", Roles: []string{"serve", "autofix"}, Caps: 20}, now)
	st.SetHostReport(HostReport{Host: "old", Roles: []string{"serve"}, Caps: WriterCaps}, now)
	if err := CheckV3FenceReady(st, "o/pilot", now); err == nil || !strings.Contains(err.Error(), "old") {
		t.Fatalf("upgrade of serve vouched for the old watcher: %v", err)
	}
	st.SetHostReport(HostReport{Host: "old", Roles: []string{"autofix"}, Caps: WriterCaps}, now)
	st.SetHostReport(HostReport{Host: "retired", Roles: []string{"autoreview"}, Caps: 20}, now.Add(-HostReportTTL))
	st.Leader = &LeaderLease{Owner: "old", ExpiresAt: now.Add(time.Minute)}
	if err := CheckV3FenceReady(st, "o/pilot", now); err == nil {
		t.Fatal("the live leader has not advertised its own capabilities")
	}
	st.NoteWriter("old", WriterCaps, now)
	if err := CheckV3FenceReady(st, "o/pilot", now); err != nil {
		t.Fatalf("stale role reports blocked upgraded hosts: %v", err)
	}
}

type v3FenceDuringWrite struct {
	GitHubAPI
	check func()
}

func (g v3FenceDuringWrite) MergePull(ctx context.Context, repo string, pr int, sha, method string) (ghapi.MergeResult, error) {
	g.check()
	return g.GitHubAPI.MergePull(ctx, repo, pr, sha, method)
}

func (g v3FenceDuringWrite) DeleteIssueComment(ctx context.Context, repo string, id int64) error {
	g.check()
	return g.GitHubAPI.DeleteIssueComment(ctx, repo, id)
}

func v3TidyFixture(t *testing.T) *replayFixture {
	t.Helper()
	const repo, head = "o/pilot", "bbbbbbbb2"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	at := now.Add(-2 * time.Hour)
	f := newReplayFixture(t, now)
	f.openPull(repo, 1, head)
	f.setCommitDate(head, now.Add(-10*time.Minute))
	f.humanComment(repo, 1, 100, f.cfg.ReviewCommand, at)
	f.botReview(repo, 1, 900, head, at.Add(30*time.Minute))
	f.gh.graphQL = noForcePush
	if _, err := f.store.Update(f.ctx, func(st *State) error {
		return completedRound(st, repo, 1, now, func(r *Round) error {
			r.RecordPosted(f.bot, 100, at)
			return r.Fire(100, at)
		})
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestV3FenceWaitsForDestructiveTidy(t *testing.T) {
	const repo = "o/pilot"
	f := v3TidyFixture(t)
	f.svc.gh = v3FenceDuringWrite{f.gh, func() {
		if _, err := f.takePilot(repo, "pilot"); err == nil {
			t.Fatal("handed over during a destructive cleanup")
		}
	}}
	result, err := f.svc.Tidy(f.ctx, repo, 1, false)
	if err != nil || len(result.Deleted) != 1 {
		t.Fatalf("expected one successful deletion: %+v %v", result, err)
	}
	if _, err := f.takePilot(repo, "pilot"); err != nil {
		t.Fatalf("cleanup claim leaked: %v", err)
	}
}

func TestV3FenceWaitsForRemoteMerge(t *testing.T) {
	const repo = "o/pilot"
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	f := newReplayFixture(t, now)
	st, _, err := f.store.Load(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	reserve := func() error {
		_, err := f.takePilot(repo, "pilot")
		return err
	}
	f.svc.gh = v3FenceDuringWrite{f.gh, func() {
		if err := reserve(); err == nil {
			t.Fatal("took over while GitHub was accepting the v2 merge")
		}
	}}
	result, err := f.svc.mergeWithClaim(f.ctx, st.Rev, repo, 1, "abcdef123", "squash")
	if err != nil || !result.Merged {
		t.Fatalf("merge failed: %v %+v", err, result)
	}
	if err := reserve(); err != nil {
		t.Fatalf("merge claim leaked: %v", err)
	}
	result, err = f.svc.mergeWithClaim(f.ctx, st.Rev, repo, 1, "abcdef123", "squash")
	if err != nil || result.Merged || len(f.gh.merged) != 1 {
		t.Fatalf("stale merge escaped the fence: %v %+v", err, result)
	}
}

// A transferred repository decides from its v3 writer's rules. An override
// accepted here released nothing and stopped the writer's review requests.
func TestV3FenceRefusesReviewerEdits(t *testing.T) {
	const repo = "o/pilot"
	ctx := context.Background()
	cfg := firingConfig()
	store := NewMemoryStore(cfg)
	svc := NewService(cfg, newFakeGitHub(), store, nil)
	if _, err := svc.SetReviewers(ctx, repo, []string{"codex", "greptile"}, []string{"codex", "greptile"}, nil); err != nil {
		t.Fatal(err)
	}
	fenced, err := store.Update(ctx, func(st *State) error {
		st.SetEnrollment(repo, RepoEnrollment{Reason: v3FencePrefix + "pilot"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	_, set := svc.SetReviewers(ctx, repo, nil, []string{"codex"}, nil)
	_, once := svc.SetReviewOnce(ctx, repo, []string{})
	_, clear := svc.ClearReviewers(ctx, repo)
	_, preview := svc.PreviewReviewers(ctx, repo, nil, []string{"codex"}, nil)
	_, previewClear := svc.PreviewClearReviewers(ctx, repo)
	for name, err := range map[string]error{"set": set, "once": once, "clear": clear, "preview": preview, "preview clear": previewClear} {
		if err == nil || !strings.Contains(err.Error(), "crq-v3 rule set") {
			t.Errorf("%s edited a repository v3 owns: %v", name, err)
		}
	}
	view, err := svc.Reviewers(ctx, repo)
	required := 0
	for _, r := range view.Reviewers {
		if r.Required {
			required++
		}
	}
	if st, _, _ := store.Load(ctx); err != nil || !view.V3Owner || required != 2 || st.Rev != fenced.Rev {
		t.Fatalf("refused edits changed state or hid the owner: %+v, rev %d -> %d (%v)", view, fenced.Rev, st.Rev, err)
	}
	if other, err := svc.Reviewers(ctx, "o/other"); err != nil || other.V3Owner {
		t.Fatalf("ownership leaked to another repository: %+v (%v)", other, err)
	}
}
