package migrate

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

func rollbackPilot(t *testing.T, queued ...state.Round) (*v3.State, *state.State, []byte) {
	t.Helper()
	now := time.Unix(7000, 0).UTC()
	st := state.New()
	st.SetEnrollment("o/r", state.RepoEnrollment{Reason: state.V3FencePrefix + "pilot"})
	st.SetRepoOverride("o/r", state.RepoReviewers{PrimaryOff: true, SetRequired: true, Required: []string{dialect.CodexBotLogin}})
	st.HoldWithToken("o/r", 3, "review paused", "operator", now, "initial")
	st.HoldWithToken("o/r", 4, "review paused", "operator", now, "initial")
	st.NoteReviewedHead("o/r", 1, "oldabcdef")
	st.NoteFire(now.Add(-time.Minute))
	for _, r := range queued {
		st.PutRound(r)
		st.Hold(r.Repo, r.PR, "paused", "operator", now)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	policy := baseline()
	policy.Reviewers["assistant"] = v3.Reviewer{Login: dialect.CodexBotLogin, Command: "review"}
	imported, err := Plan(data, policy, "", now, []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	imported.FenceID, imported.WriterHost = "pilot", "worker"
	s := v3.New()
	if _, err = s.Apply(v3.Event{At: now, Version: v3.JournalVersion, Import: &imported}); err != nil {
		t.Fatal(err)
	}
	return s, &st, data
}

func record(t *testing.T, s *v3.State, e v3.Event) uint64 {
	t.Helper()
	e.At, e.Version = s.Now.Add(time.Second), v3.JournalVersion
	n, err := s.Apply(e)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func pilotPull(pr int) v3.Pull {
	return v3.Pull{Target: v3.Target{Repo: "o/r", PR: pr, Head: strings.Repeat("a", 40)}, HeadRepo: "o/r", ManagedHead: true, Merge: "ready"}
}

func TestRollbackReportsCooldownsInReviewerOrder(t *testing.T) {
	s, st, _ := rollbackPilot(t)
	s.Until["other"] = s.Now.Add(time.Hour)
	s.Until["assistant"] = s.Now.Add(2 * time.Hour)
	if err := Rollback(s, st, s.Now); err == nil || !strings.Contains(err.Error(), "assistant cooldown") {
		t.Fatalf("expected the first reviewer by name, got %v", err)
	}
}

func TestRollbackNeedsConclusiveReport(t *testing.T) {
	s, st, before := rollbackPilot(t)
	p := pilotPull(1)
	record(t, s, v3.Event{Pull: &p, Snapshot: true})
	g := v3.ReportGrant{Target: p.Target, Kind: "create", Actor: "operator", BodyDigest: strings.Repeat("a", 64)}
	g.Digest = g.ComputeDigest()
	id := record(t, s, v3.Event{Report: &g})
	assertFenced := func() {
		t.Helper()
		if err := Rollback(s, st, s.Now.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "outstanding report") {
			t.Fatalf("expected unresolved report to prevent rollback, got %v", err)
		}
		if after, err := json.Marshal(st); err != nil || !bytes.Equal(before, after) {
			t.Fatal("pending report changed the v2 state")
		}
	}
	assertFenced()
	record(t, s, v3.Event{Reported: &v3.ReportOutcome{Receipt: id, Digest: g.Digest, Status: "uncertain", Reason: "lost reply"}})
	assertFenced()
	record(t, s, v3.Event{Reported: &v3.ReportOutcome{Receipt: id, Digest: g.Digest, Status: "confirmed", SummaryID: 33}})
	if err := Rollback(s, st, s.Now); err != nil {
		t.Fatal(err)
	}
}

func TestRollbackParksRealCommandsAndRetainsAuthorship(t *testing.T) {
	s, st, _ := rollbackPilot(t)
	for i, status := range []string{"posted", "adopted"} {
		p := pilotPull(i + 1)
		record(t, s, v3.Event{Pull: &p, Snapshot: true})
		req := v3.Request{Target: p.Target, Reviewer: "assistant"}
		id := record(t, s, v3.Event{Reserve: &req})
		if err := Rollback(s, st, s.Now); err == nil {
			t.Fatal("released while a POST was possible")
		}
		record(t, s, v3.Event{Delivery: &v3.Delivery{Status: status, Handoff: id, CommentID: int64(42 + i), Actor: "operator", CreatedAt: s.Now}})
		if err := Rollback(s, st, s.Now.Add(time.Hour)); err == nil {
			t.Fatal("deadline expiry released a live review")
		}
		record(t, s, v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: req, Result: "clean", Observed: s.Now}}})
	}
	prevAccount, _ := json.Marshal(st.Account)
	if err := Rollback(s, st, s.Now); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		r := st.Round("o/r", i)
		_, held := st.HeldPR("o/r", i)
		if !held || r == nil || r.Phase == state.PhaseCompleted || r.Head != "aaaaaaaaa" || r.Co(dialect.CodexBotLogin).CommandID != int64(41+i) {
			t.Fatalf("command missing or converted to a v2 approval: %+v", r)
		}
	}
	if len(st.WrittenCommands["o/r#1"]) != 1 || len(st.WrittenCommands["o/r#2"]) != 0 || st.NextEligible(s.Now) != nil ||
		st.ReviewRoundCount("o/r", 1) != 2 || st.ReviewRoundCount("o/r", 2) != 1 {
		t.Fatal("lost review history, enabled duplicate work or took ownership of an adopted command")
	}
	account, _ := json.Marshal(st.Account)
	if !bytes.Equal(prevAccount, account) || st.Enrolled["o/r"].Reason != state.V3FencePrefix+"pilot" {
		t.Fatal("rollback mutated account or enrollment")
	}
	first, _ := json.Marshal(st)
	if err := Rollback(s, st, s.Now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	retried, _ := json.Marshal(st)
	if !bytes.Equal(first, retried) {
		t.Fatal("repeated transfer modified the rollback")
	}
}

func TestRollbackReleasesOnlyTheExactHoldAndRejectsStaleHeads(t *testing.T) {
	s, st, _ := rollbackPilot(t)
	for _, pr := range []int{3, 4, 5} {
		p := pilotPull(pr)
		record(t, s, v3.Event{Pull: &p, Snapshot: true})
		h := v3.Hold{Target: p.Target, Release: true}
		if pr == 5 {
			h.Release = false
			h.Reason = "private operator reason"
		}
		record(t, s, v3.Event{Hold: &h})
	}
	// The text, actor and timestamp are unchanged. The action is newer.
	st.HoldWithToken("o/r", 4, "review paused", "operator", st.Holds["o/r#4"].At, "replacement")
	stale := pilotPull(5)
	record(t, s, v3.Event{Invalidate: []v3.Target{stale.Target}})
	if err := Rollback(s, st, s.Now); err == nil {
		t.Fatal("released an unverified job")
	}
	if _, held := st.HeldPR("o/r", 3); !held {
		t.Fatal("failed transfer partially released an older hold")
	}
	record(t, s, v3.Event{Pull: &stale, Snapshot: true})
	if err := Rollback(s, st, s.Now); err != nil {
		t.Fatal(err)
	}
	if _, held := st.HeldPR("o/r", 3); held || st.HoldToken("o/r", 4) != "replacement" {
		t.Fatal("lost an explicit release or removed a newer hold")
	}
	if h, held := st.HeldPR("o/r", 5); !held || strings.Contains(h.Reason, "private") {
		t.Fatal("forgot or exposed a v3 hold")
	}
	st.SetEnrollment("o/r", state.RepoEnrollment{Reason: state.V3FencePrefix + "other"})
	if err := Rollback(s, st, s.Now); err == nil {
		t.Fatal("accepted another rollout's fence")
	}
}

func TestRollbackDoesNotMixCommandsAcrossCollidingHeads(t *testing.T) {
	p := pilotPull(7)
	prior := p
	prior.Head = short(p.Head) + strings.Repeat("b", 31)
	at := time.Unix(6000, 0).UTC()
	old := state.Round{Repo: p.Repo, PR: p.PR, Head: short(prior.Head), Phase: state.PhaseQueued, CommandID: 10, FiredAt: &at}
	old.SetCoCommand(dialect.BugbotLogin, 11, at)
	s, st, _ := rollbackPilot(t, old)
	record(t, s, v3.Event{Pull: &prior, Snapshot: true})
	record(t, s, v3.Event{Pull: &p, Snapshot: true})
	record(t, s, v3.Event{Hold: &v3.Hold{Target: p.Target, Release: true}})
	req := v3.Request{Target: p.Target, Reviewer: "assistant"}
	id := record(t, s, v3.Event{Reserve: &req})
	record(t, s, v3.Event{Delivery: &v3.Delivery{Status: "adopted", Handoff: id, CommentID: 12, Actor: "operator", CreatedAt: s.Now}})
	record(t, s, v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: req, Result: "clean", Observed: s.Now}}})
	if err := Rollback(s, st, s.Now); err != nil {
		t.Fatal(err)
	}
	st.Unhold(p.Repo, p.PR)
	r := st.NextEligible(s.Now)
	if r == nil || r.CommandID != 0 || r.Co(dialect.BugbotLogin).CommandID != 0 || r.Co(dialect.CodexBotLogin).CommandID != 12 {
		t.Fatalf("v2 reused another head's trigger after release: %+v", r)
	}
}

func TestRollbackCarriesConfirmationBeforeAnyNewCommand(t *testing.T) {
	s, st, _ := rollbackPilot(t)
	p := pilotPull(7)
	finding := v3.Review{Request: v3.Request{Target: p.Target, Reviewer: "assistant"}, Result: "findings",
		Observed: s.Now, Findings: []v3.Finding{{ID: "issue", Title: "reported"}}}
	record(t, s, v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{finding}})
	record(t, s, v3.Event{Resolve: &v3.Resolution{Target: p.Target, ID: "issue", Reason: "settled"}})
	if err := Rollback(s, st, s.Now); err != nil {
		t.Fatal(err)
	}
	if !st.Unhold(p.Repo, p.PR) {
		t.Fatal("confirmation was not parked")
	}
	r := st.NextEligible(s.Now)
	if r == nil || r.Head != short(p.Head) || !stamp(r.ConfirmationAfter).Equal(s.Now) || !stamp(r.LastAttemptAt).Equal(s.Now) {
		t.Fatalf("v2 lost the confirmation cutoff after release: %+v", r)
	}
}

func TestRehearsalRequiresExactSeed(t *testing.T) {
	s, _, export := rollbackPilot(t)
	imported := *s.Imported
	imported.SHA256 = strings.ToUpper(imported.SHA256)
	trace, err := json.Marshal(v3.Event{At: s.Now, Version: v3.JournalVersion, Import: &imported})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Rehearse(export, baseline(), "", bytes.NewReader(trace)); err != nil {
		t.Fatal(err)
	}
	if _, err := Rehearse(append(export, '\n'), baseline(), "", bytes.NewReader(trace)); err == nil {
		t.Fatal("accepted different export bytes")
	}
}

func TestRollbackRoundTripRetainsDistinctCommitsSharingV2Prefix(t *testing.T) {
	s, st, _ := rollbackPilot(t)
	observe := func(view *v3.State, suffix string) {
		p := pilotPull(6)
		p.Head = "123456789" + strings.Repeat(suffix, 31)
		record(t, view, v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{
			Request: v3.Request{Target: p.Target, Reviewer: "assistant"}, Result: "clean", Observed: view.Now,
		}}})
	}
	observe(s, "a")
	observe(s, "b")
	if err := Rollback(s, st, s.Now); err != nil {
		t.Fatal(err)
	}
	if st.ReviewRoundCount("o/r", 6) != 2 {
		t.Fatal("v2 abbreviation refunded a delivered review")
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Plan(data, baseline(), "", s.Now, []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	restored := v3.New()
	if _, err := restored.Apply(v3.Event{At: s.Now, Import: &m}); err != nil {
		t.Fatal(err)
	}
	observe(restored, "b")
	observe(restored, "a")
	if restored.Jobs["o/r#6"].ReviewedHeads != 2 {
		t.Fatal("re-import charged a previously reviewed commit twice")
	}
}

func TestRestoreChargesKeepsNewestReceipts(t *testing.T) {
	st := state.New()
	var commands []v3.Command
	for id := int64(state.FireLogMax + 1); id > 0; id-- {
		c := v3.Command{ChargedAt: time.Unix(id, 0), Outcome: &v3.Delivery{CommentID: id}}
		c.Reviewer = "bot"
		commands = append(commands, c)
	}
	restoreCharges(&st, "bot", commands)
	if st.RecordPrimaryCharge(state.FireLogMax+1) || !st.RecordPrimaryCharge(1) {
		t.Fatal("out-of-order handback evicted a newer charge")
	}
}

func TestRollbackBlocksActivityMaskedByUndatedImport(t *testing.T) {
	old, st, _ := rollbackPilot(t)
	p := pilotPull(1)
	m := *old.Imported
	m.Jobs[p.Key()] = v3.ImportedJob{Uncertain: true, Commands: []v3.ImportedCommand{{Reviewer: "assistant", Head: p.Head, ID: 17}}}
	s := v3.New()
	if _, err := s.Apply(v3.Event{At: old.Now, Import: &m}); err != nil {
		t.Fatal(err)
	}
	record(t, s, v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: v3.Request{Target: p.Target, Reviewer: "assistant"}, CheckID: "prior", Result: "running", Observed: old.Now}}})
	next := p
	next.Head = strings.Repeat("b", 40)
	record(t, s, v3.Event{Pull: &next, Snapshot: true})
	if err := Rollback(s, st, s.Now); err == nil || !strings.Contains(err.Error(), "outstanding imported") {
		t.Fatalf("released a hidden prior review: %v", err)
	}
	_, digest, err := s.V2Cancellation(next.Key())
	if err != nil || digest == "" {
		t.Fatal("missing cancellation evidence")
	}
	record(t, s, v3.Event{Hold: &v3.Hold{Target: next.Target, Reason: "verified", ReconciledV2: true, CancelPrior: digest}})
	if err := Rollback(s, st, s.Now); err != nil {
		t.Fatal(err)
	}
}
