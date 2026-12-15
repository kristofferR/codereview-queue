package shadow

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

const repo = "example/app"
const key = repo + "#1"

func pair(t *testing.T) (state.State, Snapshot) {
	t.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	policy := v3.Policy{
		Reviewers: map[string]v3.Reviewer{"checker": {Login: "checker[bot]"}},
		Rules:     []v3.Rule{{ID: "all", Reviewers: map[string]v3.Selection{"checker": {Mode: "required", Stage: 1}}}},
	}
	p := v3.Pull{Target: v3.Target{Repo: repo, PR: 1, Head: strings.Repeat("abc1", 10)}, Merge: "ready"}
	answer := v3.Review{Request: v3.Request{Target: p.Target, Reviewer: "checker"}, Result: "clean", Observed: now}
	s := v3.New()
	for _, e := range []v3.Event{{At: now, Policy: &policy}, {At: now, Pull: &p, Snapshot: true, Reviews: []v3.Review{answer}}} {
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	snap := Snapshot{Now: now, Policy: s.Policy, Sequence: s.Seq, PolicyRevision: s.PolicyRevision, Jobs: s.Decisions(now),
		Intake: &intake.Status{Repositories: map[string]intake.Coverage{repo: {Open: 1, ScannedAt: now, CompleteAt: now, ObservedAt: now}}}}
	old := state.New()
	round := state.Round{Repo: repo, PR: 1, Phase: state.PhaseCompleted, Head: p.Head[:9]}
	round.NoteCoAnswer("checker[bot]", now)
	old.PutRound(round)
	return old, snap
}

func compare(t *testing.T, old state.State, now Snapshot, want string, codes ...string) Report {
	t.Helper()
	report, err := Compare(&old, now, repo)
	if err != nil || len(report.Rows) != 1 || report.Counts[want] != 1 || len(codes) != len(report.Alerts) {
		t.Fatalf("expected %s and alerts %v, got %+v (%v)", want, codes, report, err)
	}
	for i, code := range codes {
		if report.Alerts[i].Code != code {
			t.Fatalf("expected %v, got %+v", codes, report.Alerts)
		}
	}
	return report
}

func TestCompareCompletedStillNeedsEvidenceAndMergeGate(t *testing.T) {
	old, snap := pair(t)
	d := &snap.Jobs[0]
	report := compare(t, old, snap, "reviews_agree")
	if report.Rows[0].HeadMatch != "prefix" || report.Rows[0].Reviewers[0].Stage != 1 {
		t.Fatal(report)
	}
	d.Action, d.Pull.Merge = "wait", "wait"
	compare(t, old, snap, "merge_gate")
	d.Action, d.Pull.Merge = "fix", "ready"
	d.Findings = []v3.Finding{{ID: "id"}}
	compare(t, old, snap, "open_findings")
	d.Action = "done"
	compare(t, old, snap, "open_findings", "inconsistent_done")
	d.Findings = nil
	d.Reviewers[0].AnsweredHead = "previous"
	compare(t, old, snap, "v3_missing_answers", "v2_witness_absent_in_v3", "inconsistent_done")
	d.Action, d.Pull.SkipReason = "blocked", "carries the skip marker"
	compare(t, old, snap, "excluded")
	d.Hold = "paused"
	held := compare(t, old, snap, "held")
	data, err := json.Marshal(held)
	if err != nil {
		t.Fatal(err)
	}
	if stats, err := Summarize(bytes.NewReader(data)); err != nil || stats.ComparableHeads != 0 {
		t.Fatalf("an excluded head with a hold was counted: %+v %v", stats, err)
	}
	d.Hold = ""
	d.Action, d.Pull.SkipReason = "done", ""
	d.Reviewers[0].AnsweredHead = d.Pull.Head
	d.ConfirmationAfter = snap.Now
	report = compare(t, old, snap, "v3_missing_answers", "v2_complete_missing_answer", "inconsistent_done")
	if report.Rows[0].Reviewers[0].V2 != "pre_confirmation" {
		t.Fatal(report)
	}
	snap.Now = snap.Now.Add(time.Minute)
	d.Reviewers[0].ObservedAt = snap.Now
	compare(t, old, snap, "v2_missing_evidence", "done_without_v2_witness")
	d.ConfirmationAfter = time.Time{}
	d.Pull.Head = strings.Repeat("a", 40)
	d.Reviewers[0].AnsweredHead = d.Pull.Head
	compare(t, old, snap, "different_heads", "done_without_matching_round")
}

func TestCompareNeverPromotesActivityOrPRHistoryToCurrent(t *testing.T) {
	old, snap := pair(t)
	round := old.Rounds[key]
	round.CoBots = nil
	round.NoteCoActivity("checker", snap.Now)
	old.CoAnswers = nil
	old.PutRound(round)
	status := &snap.Jobs[0].Reviewers[0]
	report := compare(t, old, snap, "v2_missing_evidence", "done_without_v2_witness")
	if report.Rows[0].Reviewers[0].V2 != "pr_activity" {
		t.Fatal(report)
	}
	old.RememberCoAnswer(repo, 1, "checker", snap.Now)
	report = compare(t, old, snap, "v2_missing_evidence", "done_without_v2_witness")
	if report.Rows[0].Reviewers[0].V2 != "pr_answer" {
		t.Fatal(report)
	}
	status.Once, status.Status, status.AnsweredHead = true, "answered_once", "previous"
	compare(t, old, snap, "reviews_agree")
	old.CoAnswers = nil
	previous := state.Round{Repo: repo, PR: 1, Head: "previous"}
	previous.NotePrimaryAnswer("checker[bot]", snap.Now)
	old.Archive = []state.Round{previous}
	compare(t, old, snap, "reviews_agree")
	round.ConfirmationAfter = &snap.Now
	old.PutRound(round)
	compare(t, old, snap, "v2_confirmation_pending", "v2_confirmation_not_observed", "done_without_v2_witness")
}

func TestCompareOwnershipAndCoverage(t *testing.T) {
	old, snap := pair(t)
	d := &snap.Jobs[0]
	old.Fleet.Env = map[string]string{"CRQ_BOT": "checker[bot]"}
	round := old.Rounds[key]
	round.Phase, round.CoBots, round.CommandID, round.FiredAt = state.PhaseReviewing, nil, 15, &snap.Now
	old.PutRound(round)
	d.Action, d.Reviewers[0].Status = "review", "ready"
	compare(t, old, snap, "both_pending", "possible_duplicate_request")
	d.Action = "fix"
	old.Archive = []state.Round{{Repo: repo, PR: 1, Dispatch: &state.DispatchClaim{Heartbeat: snap.Now}}}
	old.WorkClaims = map[string]state.WorkClaim{key: {Owner: "private", ExpiresAt: snap.Now.Add(time.Minute)}}
	compare(t, old, snap, "both_pending", "overlapping_fixes")
	d.Unverified = true
	compare(t, old, snap, "unverified")
	d.Unverified = false
	old.Rounds[repo+"#2"] = state.Round{Repo: repo, PR: 2, Phase: state.PhaseQueued, Head: "abc012345"}
	old.Rounds["other/repo#1"] = state.Round{Repo: "other/repo", PR: 1, Phase: state.PhaseQueued, Head: "abc012345"}
	snap.Intake.ReadFailures = map[string]string{key: "sensitive", "other/repo#1": "ignore"}
	snap.Intake.Repositories[repo] = intake.Coverage{Open: 2, ScannedAt: snap.Now}
	r, err := Compare(&old, snap, repo)
	if err != nil || len(r.Rows) != 2 || r.Counts["v2_only"] != 1 || r.Counts["read_failed"] != 1 ||
		!slices.Equal(r.Rows[0].V2Work, []string{"review", "autofix", "interactive"}) || r.V2Work["review"] != 2 ||
		len(r.Alerts) != 0 || r.Coverage.ReadFailures != 1 ||
		r.Coverage.Incomplete != 1 || r.Coverage.Unobserved != 1 || r.Coverage.Observed != 0 {
		t.Fatal(r, err)
	}
	snap.Now = snap.Now.Add(state.DispatchTTL + time.Hour)
	r, err = Compare(&old, snap, repo)
	if err != nil || len(r.Alerts) > 0 || !slices.Equal(r.Rows[0].V2Work, []string{"review"}) {
		t.Fatal(r, err)
	}
}

func TestCompareV2EvidenceAtSampleTime(t *testing.T) {
	old, snap := pair(t)
	later := snap.Now.Add(time.Nanosecond)
	old.UpdatedAt = &later
	if r := compare(t, old, snap, "v2_newer"); !r.Coverage.V2Newer {
		t.Fatal(r)
	}
	old.UpdatedAt = nil
	round := old.Rounds[key]
	round.CoBots = nil
	round.NoteCoAnswer("checker", later)
	old.CoActivity, old.CoAnswers = nil, nil
	old.PutRound(round)
	previous := state.Round{Repo: repo, PR: 1, Head: "prior"}
	previous.NotePrimaryAnswer("checker", later)
	old.Archive = []state.Round{previous}
	old.RememberCoAnswer(repo, 1, "checker", later)
	snap.Jobs[0].Reviewers[0].Once = true
	r := compare(t, old, snap, "v2_missing_evidence", "done_without_v2_witness")
	if r.Rows[0].Reviewers[0].V2 != "unknown" {
		t.Fatal(r)
	}
	old.Archive[0].PrimaryAnsweredAt = &snap.Now
	compare(t, old, snap, "reviews_agree")
}

func TestCompareExplicitRequirements(t *testing.T) {
	old, snap := pair(t)
	old.Fleet.SetRequired = true
	old.Fleet.Required = []string{"checker[bot]", "another[bot]"}
	compare(t, old, snap, "policy_difference", "missing_v3_requirement")
	old.Repos = map[string]state.RepoReviewers{repo: {SetRequired: true, Required: []string{"checker"}}}
	compare(t, old, snap, "reviews_agree")
}

func TestCompareExplicitDeadlineSkip(t *testing.T) {
	old, snap := pair(t)
	old.Fleet.SetRequired, old.Fleet.Required = true, []string{"checker"}
	window := v3.Duration(time.Minute)
	snap.Policy.Rules = append(snap.Policy.Rules, v3.Rule{ID: "busy", DeadlineFor: "checker", Deadline: &window, OnTimeout: v3.TimeoutSkip})
	s := v3.New()
	start := snap.Now.Add(-time.Minute)
	for _, e := range []v3.Event{{Version: v3.JournalVersion, At: start, Policy: &snap.Policy}, {At: start, Pull: &snap.Jobs[0].Pull, Snapshot: true}} {
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	snap.Jobs = s.Decisions(snap.Now)
	if snap.Jobs[0].Action != "done" {
		t.Fatal(snap.Jobs[0])
	}
	compare(t, old, snap, "policy_difference")
	snap.Policy.Rules = snap.Policy.Rules[:1]
	compare(t, old, snap, "no_review_gate", "missing_v3_requirement", "inconsistent_done")
}

func TestCompareSummaryOnlyPrimary(t *testing.T) {
	old, snap := pair(t)
	old.Fleet.SetRequired = true
	old.Fleet.Required = []string{"checker", "coderabbitai[bot]"}
	snap.Policy.Reviewers["primary"] = v3.Reviewer{Login: "coderabbitai[bot]"}
	selectors := snap.Policy.Rules[0].Reviewers
	selectors["primary"] = v3.Selection{Mode: "required", MustAnswer: true}
	selectors["checker"] = v3.Selection{Mode: "required", MustAnswer: true}
	d := &snap.Jobs[0]
	d.Reviewers[0].Selection = selectors["checker"]
	d.Reviewers = append(d.Reviewers, v3.ReviewerStatus{Name: "primary", Rule: "all", Selection: v3.Selection{Mode: "optional"}, Status: "summary_only"})
	row := compare(t, old, snap, "reviews_agree").Rows[0]
	if row.Reviewers[1].Required || row.Reviewers[1].V3 != "summary_only" {
		t.Fatal("summary should remain visible without counting as a review", row)
	}

	// The frozen transfer's primary can differ from today's fleet default.
	old.Fleet.Env = map[string]string{"CRQ_BOT": "checker[bot]"}
	compare(t, old, snap, "reviews_agree")
	old.Fleet.Env = nil

	d.Pull.Public = true
	compare(t, old, snap, "policy_difference", "missing_v3_requirement")
	d.Pull.Public = false
	d.Reviewers[0].Once = true
	compare(t, old, snap, "policy_difference", "missing_v3_requirement")
	d.Reviewers[0].Once = false
	snap.Policy.Rules = append(snap.Policy.Rules, v3.Rule{ID: "optional", Reviewers: map[string]v3.Selection{"primary": {Mode: "optional"}}})
	compare(t, old, snap, "policy_difference", "missing_v3_requirement")
}

func TestSummaryTracksSameHeadReversalsAndGaps(t *testing.T) {
	old, snap := pair(t)
	r := compare(t, old, snap, "reviews_agree")
	var stream bytes.Buffer
	appendReport := func() {
		t.Helper()
		if err := json.NewEncoder(&stream).Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	appendReport()
	r.At = r.At.Add(4 * time.Minute)
	r.Rows[0].Comparison, r.Rows[0].Action = "unverified", "wait"
	r.Coverage.Unverified = 1
	appendReport()
	r.At = r.At.Add(time.Minute)
	r.Rows[0].V3Head = "next"
	r.Rows[0].Comparison, r.Rows[0].Action = "excluded", "blocked"
	r.Coverage.Unverified = 0
	appendReport()
	s, err := Summarize(bytes.NewReader(stream.Bytes()))
	if err != nil || s.Samples != 3 || s.PartialSamples != 1 || s.UniqueHeads != 2 || s.ComparableHeads != 1 || s.DoneHeads != 1 || s.MaxGapSeconds != 240 ||
		len(s.Reversals) != 1 || !s.Reversals[0].LostVerification || s.Reversals[0].Head != snap.Jobs[0].Pull.Head || !s.Reversals[0].DoneAt.Equal(snap.Now) {
		t.Fatal(s, err)
	}
	r.Repo = "another/repo"
	appendReport()
	if _, err := Summarize(&stream); err == nil {
		t.Fatal("accepted mixed scopes")
	}
}

func TestSummaryOnlyVerifiedDoneStartsAReversal(t *testing.T) {
	old, snap := pair(t)
	snap.Intake.ReadFailures = map[string]string{key: "read failed"}
	failed := compare(t, old, snap, "read_failed")
	failed.Alerts = []Alert{{Key: key, Code: "done_after_failed_read"}} // from a previous collector
	snap.Intake.ReadFailures = nil
	snap.Jobs[0].Unverified = true
	startup := compare(t, old, snap, "unverified")
	startup.Alerts = []Alert{{Key: key, Code: "inconsistent_done"}}
	snap.Jobs[0].Unverified = false
	done := compare(t, old, snap, "reviews_agree")
	rollup := func(samples ...Report) Summary {
		t.Helper()
		var stream bytes.Buffer
		for i, r := range samples {
			r.At = r.At.Add(time.Duration(i) * time.Minute)
			if err := json.NewEncoder(&stream).Encode(r); err != nil {
				t.Fatal(err)
			}
		}
		s, err := Summarize(&stream)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := rollup(failed, startup); s.Actions["done"] != 2 || s.DoneHeads != 0 || s.ComparableHeads != 0 || s.PartialSamples != 2 || len(s.AlertCounts)+len(s.LatestAlerts)+len(s.Reversals) != 0 {
		t.Fatal(s)
	}
	s := rollup(done, failed, startup)
	if s.DoneHeads != 1 || len(s.Reversals) != 1 || !s.Reversals[0].LostVerification || s.Reversals[0].Comparison != "read_failed" || !s.Reversals[0].DoneAt.Equal(done.At) {
		t.Fatal(s)
	}
}
