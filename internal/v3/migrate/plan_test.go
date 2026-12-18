package migrate

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestPlanLegacyDrainAndScopedOverrides(t *testing.T) {
	data := []byte(`{
		"v":7,"rev":9,"rounds":{},"account":{},
		"drain":{},"drains":{"worker":{}},"repo_drain":{"o/app":{"enabled":false}},
		"fleet":{"autofix_default":false,"set_required":true,"required":["coderabbitai[bot]","chatgpt-codex-connector[bot]"]},
		"repo_autofix":{"o/app":{"enabled":true}},
		"enrolled":{"o/app":{"enabled":false,"reason":"crq-v3:frozen"}},
		"repos":{
			"o/app":{"primary_off":true,"set_required":true,"required":["greptile-apps[bot]"]},
			"o/web":{"set_once":true,"once":[],"set_cobots":true,"cobots":["greptile"]},
			"o/other":{"primary_off":true}
		}
	}`)
	p := baseline()
	p.Reviewers["once"] = v3.Reviewer{Login: dialect.GreptileLogin}
	now := time.Unix(100, 0)
	m, err := Plan(data, p, "", now, []string{"o/web", "o/app"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Repos, []string{"o/app", "o/web"}) || !slices.Equal(m.AutofixDisabled, []string{"o/web"}) || m.FenceID != "" || m.WriterHost != "" {
		t.Fatalf("wrong scope, stale drain switch, or invented ownership: %+v", m)
	}
	selected := func(repo string) map[string]v3.Selection {
		got := map[string]v3.Selection{}
		for _, r := range m.Policy.Rules {
			if r.Scope.Repo == repo {
				for name, sel := range r.Reviewers {
					got[name] = sel
				}
			}
		}
		return got
	}
	if app := selected("o/app"); app["metered"].Mode != "off" || app["once"].Mode != "required" || !app["once"].Once {
		t.Fatalf("lost per-repo gate or the review-once default: %+v", app)
	}
	if web := selected("o/web"); web["metered"].Mode != "required" || web["once"].Mode != "optional" || web["once"].Once || web["assistant"].Mode != "required" {
		t.Fatalf("review policy leaked to a sibling repo: %+v", web)
	}
	if len(selected("o/other")) != 0 || len(selected("")) != 0 {
		t.Fatal("kept broad or unrelated rules")
	}
	variant := bytes.Replace(data, []byte(`"fleet":{`), []byte(`"fleet":{"env":{"CRQ_REVIEW_ONCE":""},`), 1)
	m, err = Plan(variant, p, "", now, []string{"o/app"})
	if err != nil || selected("o/app")["once"].Once {
		t.Fatal("explicit empty fleet review-once list lost", err)
	}
}

func TestPlanPreservesAccountCooldownWithoutEnforcingWeeklyForecast(t *testing.T) {
	now := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	old := state.New()
	old.Fleet.WeeklyLimit = new(1)
	old.Account.Fires = []time.Time{now.Add(-time.Hour), now.Add(-time.Minute)}
	old.Account.BlockedUntil = &reset
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	policy := baseline()
	policy.Reviewers["metered"] = v3.Reviewer{Login: dialect.CodeRabbitLogin, Command: "review"}
	report, err := Preview(data, policy, "", now)
	if err != nil || report.WeeklyFires != 2 || report.WeeklyLimit == nil || *report.WeeklyLimit != 1 {
		t.Fatalf("lost the v2 weekly forecast: %+v, %v", report, err)
	}
	m, err := Plan(data, policy, "", now, []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	s := v3.New()
	if _, err := s.Apply(v3.Event{At: now, Import: &m}); err != nil {
		t.Fatal(err)
	}
	p := pilotPull(1)
	record(t, s, v3.Event{Snapshot: true, Pull: &p})
	if s.Next("metered", reset.Add(-time.Second)) != nil || s.Next("metered", reset) == nil {
		t.Fatal("only the actual account cooldown should delay this request")
	}
}

func TestPlanReconciliationPreservesDatedRequest(t *testing.T) {
	pilot, _, _ := rollbackPilot(t)
	p := pilotPull(8)
	requested := pilot.Now.Add(-time.Minute)
	// An old journal can contain a real request and an undated comment
	// from the same reviewer, both bound to the same abbreviated head.
	m := *pilot.Imported
	m.Jobs = map[string]v3.ImportedJob{p.Key(): {Uncertain: true, Commands: []v3.ImportedCommand{
		{Reviewer: "assistant", Head: p.Head[:9], ID: 1},
		{Reviewer: "assistant", Head: p.Head[:9], ID: 2, At: requested},
	}}}
	s := v3.New()
	if _, err := s.Apply(v3.Event{At: pilot.Now, Version: v3.JournalVersion, Import: &m}); err != nil {
		t.Fatal(err)
	}
	snapshot := v3.Event{Snapshot: true, Pull: &p, Reviews: []v3.Review{{
		Request: v3.Request{Target: p.Target, Reviewer: "assistant"}, Result: "clean", Observed: requested.Add(-time.Second),
	}}}
	record(t, s, snapshot)
	legacyRelease := v3.Event{At: s.Now, Hold: &v3.Hold{Target: p.Target, Release: true}}
	if err := s.Check(legacyRelease); err != nil {
		t.Fatal("a pre-upgrade unhold became unreplayable", err)
	}
	record(t, s, v3.Event{Hold: &v3.Hold{Target: p.Target, Reason: v3.ImportedCommandHold, ReconciledV2: true}})
	if s.Jobs[p.Key()].VerifiedHead() || s.NeedsV2Refresh(p.Key()) {
		t.Fatal("legacy repair must force another snapshot exactly once")
	}
	record(t, s, snapshot)
	record(t, s, v3.Event{Hold: &v3.Hold{Target: p.Target, Reason: "checked both IDs", ReconciledV2: true}})
	record(t, s, legacyRelease)
	d, err := s.Why(p.Repo, p.PR, s.Now)
	if err != nil || d.Action == "done" || !slices.ContainsFunc(d.Reviewers, func(r v3.ReviewerStatus) bool {
		return r.Name == "assistant" && r.RequestedAt.Equal(requested)
	}) {
		t.Fatalf("accepted an answer before the dated v2 request: %+v %v", d, err)
	}
}

func TestPlanPreservesFrozenLedgerAndRejectsAmbiguousOwnership(t *testing.T) {
	const private = "private-metadata"
	now := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	queued, fired, reset := now.Add(-10*time.Minute), now.Add(-5*time.Minute), now.Add(time.Hour)
	s := state.New()
	s.Rev = 23
	weekly := 2
	s.Fleet.WeeklyLimit = &weekly
	s.LastFired = &fired
	s.Account.Fires = []time.Time{fired, now.Add(-8 * 24 * time.Hour), queued}
	s.Account.BlockedUntil = &reset
	s.FireSlot = &state.FireSlot{Token: private}
	s.HoldSlotUntil(reset.Add(time.Minute))
	s.FireSlot = nil // A superseded reservation leaves the account hold behind.
	sharedData, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := PlanShared(sharedData, baseline(), "", now, []string{"o/app"})
	if err != nil || !shared.Until.Equal(reset) || !shared.Last.Equal(fired) {
		t.Fatalf("ordinary slot changed shared cooldown or pacing: %v %v %v", shared.Until, shared.Last, err)
	}
	s.HoldWithToken("o/app", 7, private, private, now, private)
	s.Hold("o/sibling", 4, private, private, now)
	s.ReviewedHeads = map[string][]string{"o/app#7": {"bbbbbbbb", "aaaaaaaa", "bbbbbbbb"}}
	s.CoAnswers = map[string]map[string]time.Time{"o/app#7": {dialect.CodexBotLogin: queued}}
	r := state.Round{Repo: "o/app", PR: 7, Head: "aaaaaaaa", Seq: -5, Phase: state.PhaseAwaitingRetry, RetryAt: &reset,
		EnqueuedAt: queued, Title: private, FiredAt: &fired, CommandID: 3, ConfirmationAfter: &queued, LastAttemptAt: &now}
	r.RecordPosted(dialect.CodeRabbitLogin, 3, fired)
	r.SetCoCommand(dialect.CodexBotLogin, 4, fired)
	s.PutRound(r)
	s.Archive = []state.Round{{Repo: "o/app", PR: 7, Head: "bbbbbbbb", Phase: state.PhaseCompleted, CommandID: 2, FiredAt: &queued}}
	s.WrittenCommands = map[string][]state.PostedCommand{"o/app#7": {
		{Bot: dialect.CodeRabbitLogin, ID: 1, At: queued.Add(-time.Hour)},
		{Bot: dialect.CodeRabbitLogin, ID: 3, At: fired},
	}}
	s.TidiedCommands = map[string][]state.PostedCommand{"o/app#7": {{Bot: login(dialect.CodeRabbitLogin), ID: 3, At: fired}}}
	s.SetWorkClaim("o/sibling", 8, state.WorkClaim{Owner: private, ExpiresAt: reset})
	plan := func() (v3.Import, error) {
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return Plan(data, baseline(), "", now, []string{"o/app"})
	}
	m, err := plan()
	if err != nil {
		t.Fatal(err)
	}
	j := m.Jobs["o/app#7"]
	if len(m.Jobs) != 1 || m.Revision != s.Rev || !m.Until.Equal(reset.Add(time.Minute)) || !m.Last.Equal(fired) ||
		len(m.Fires) != 2 || !m.Fires[0].Equal(queued) || m.WeeklyLimit != nil {
		t.Fatalf("wrong pacing, spend or scope: %+v", m)
	}
	if !j.Hold || !j.Queued || j.Sequence != -5 || !j.RetryAt.Equal(reset) || !j.ConfirmationAfter.Equal(queued) ||
		!slices.Equal(j.ReviewedHeads, []string{"aaaaaaaa", "bbbbbbbb"}) || j.Uncertain ||
		!slices.Equal(j.KnownActive, []string{"assistant"}) ||
		len(j.Commands) != 4 || j.Commands[0].Head != "" || j.Commands[1].Head != "bbbbbbbb" || j.Commands[2].Reviewer != "metered" || j.Commands[3].Reviewer != "assistant" {
		t.Fatalf("incomplete v2 ledger: %+v", j)
	}
	if !j.HasCommand(1) || j.HasCommand(99) || !j.AfterCommand("metered", queued).Equal(now) ||
		!j.AfterCommand("assistant", reset).Equal(reset) {
		t.Fatal("lost v2 tombstones or trigger adoption floor")
	}
	encoded, err := json.Marshal(m)
	if err != nil || bytes.Contains(encoded, []byte(private)) {
		t.Fatal("private metadata in journal seed", err)
	}
	again, err := plan()
	repeated, _ := json.Marshal(again)
	if err != nil || !bytes.Equal(encoded, repeated) {
		t.Fatal("same export produced different seeds", err)
	}
	s.WrittenCommands["o/app#7"] = append(s.WrittenCommands["o/app#7"], state.PostedCommand{ID: 5, Bot: dialect.CodeRabbitLogin, At: fired})
	if m, err = plan(); err != nil || !m.Jobs["o/app#7"].Uncertain {
		t.Fatal("unmatched current command was eligible for retry", err)
	}
	s.TidiedCommands["o/app#7"][0].Bot = dialect.CodexBotLogin
	if _, err = plan(); err == nil {
		t.Fatal("accepted conflicting ownership of a single comment")
	}
}

func TestPlanFailsClosedOnUnsafeMoves(t *testing.T) {
	now := time.Unix(321, 0)
	for name, edit := range map[string]func(*state.State){
		"trigger": func(s *state.State) {
			s.PutRound(state.Round{Repo: "o/app", PR: 1, Head: "a", Phase: state.PhaseQueued, CodexClaimedAt: &now})
		},
		"reviewing": func(s *state.State) {
			s.PutRound(state.Round{Repo: "o/app", PR: 1, Head: "a", Phase: state.PhaseReviewing})
		},
		"reservation": func(s *state.State) {
			s.PutRound(state.Round{Repo: "o/app", PR: 1, Head: "a", Phase: state.PhaseReserved})
		},
		"claim": func(s *state.State) {
			s.SetWorkClaim("o/app", 1, state.WorkClaim{Owner: "worker", ExpiresAt: now.Add(time.Hour)})
		},
		"archive": func(s *state.State) {
			s.Archive = []state.Round{{Repo: "o/app", PR: 1, Head: "a", Phase: state.PhaseCompleted, Dispatch: &state.DispatchClaim{Token: "active", Heartbeat: now}}}
		},
		"retry": func(s *state.State) {
			s.PutRound(state.Round{Repo: "o/app", PR: 1, Head: "a", Phase: state.PhaseAwaitingRetry})
		},
		"unsupported trigger override": func(s *state.State) { s.Fleet.Env = map[string]string{"CRQ_COBOT_CODEX_TRIGGER": "never"} },
		"disabled":                     func(s *state.State) { s.SetEnrollment("o/app", state.RepoEnrollment{Enabled: false, Reason: "off"}) },
		"unknown gate":                 func(s *state.State) { s.SetRepoOverride("o/app", state.RepoReviewers{PrimaryOff: true}) },
		"campaign":                     func(s *state.State) { s.BeginOnePassCampaign("o/app", "old", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			s := state.New()
			edit(&s)
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Plan(data, baseline(), "", now, []string{"o/app"}); err == nil {
				t.Fatal("unsafe export accepted")
			}
		})
	}
}

func TestPreviewRejectsUnknownNestedPolicyMembers(t *testing.T) {
	for _, field := range []string{
		`"repo_drain":{"o/r":{"future":true}}`,
		`"repo_autofix":{"o/r":{"future":true}}`,
		`"fleet":{"solver":{"future":true}}`,
		`"repo_solver":{"o/r":{"future":true}}`,
		`"enrolled":{"o/r":{"future":true}}`,
		`"fire_slot":{"future":true}`,
		`"work_claims":{"o/r#2":{"future":true}}`,
		`"dispatches":{"o/r#2":{"future":true}}`,
		`"archive":[{"dispatch":{"future":true}}]`,
		`"archive":[{"cobots":{"unknown":{"future":true}}}]`,
	} {
		raw := `{"v":7,"rounds":{},"account":{},` + field + "}"
		if _, err := Preview([]byte(raw), baseline(), "", time.Unix(100, 0)); err == nil || !strings.Contains(err.Error(), `unknown field "future"`) {
			t.Fatalf("lost decoder error for %s: %v", field, err)
		}
	}
}

func TestPlanOnlyCoOnlyRoundsCanMirrorCoCommands(t *testing.T) {
	now := time.Unix(5000, 0)
	st := state.New()
	r := state.Round{Repo: "o/r", PR: 1, Head: "abcdef123", Phase: state.PhaseCompleted, CommandID: 7, FiredAt: &now}
	r.SetCoCommand(dialect.CodexBotLogin, 7, now)
	plan := func() (v3.Import, error) {
		st.PutRound(r)
		b, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		return Plan(b, baseline(), "", now, []string{"o/r"})
	}
	if _, err := plan(); err == nil {
		t.Fatal("accepted the same ID for a metered and a co-reviewer trigger")
	}
	r.CoOnly = true
	m, err := plan()
	if err != nil || len(m.Jobs["o/r#1"].Commands) != 1 || m.Jobs["o/r#1"].Commands[0].Reviewer != "assistant" {
		t.Fatal("lost a co-only mirror", err)
	}
}

func TestPlanDiscountsOnlyTheVerifiedPrimaryReservation(t *testing.T) {
	now := time.Unix(5000, 0)
	since, until, sentinel := now.Add(-time.Minute), now.Add(time.Hour), state.V3PrimaryHoldUntil()
	s := state.New()
	s.V3PrimaryOwner, s.V3PrimaryEpoch, s.V3PrimarySince = "pilot", 9, &since
	s.V3PrimaryRepos = []string{"o/r"}
	s.SetEnrollment("o/r", state.RepoEnrollment{Reason: state.V3FencePrefix + "pilot"})
	s.FireSlotHoldUntil, s.Account.BlockedUntil = &sentinel, &until
	plan := func(old state.State) (v3.Import, error) {
		data, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		return Plan(data, baseline(), "", now, []string{"o/r"})
	}
	m, err := plan(s)
	if err != nil || m.PrimaryEpoch != 9 || !m.Until.Equal(until) || m.FenceID != "" || m.WriterHost != "" {
		t.Fatalf("missing epoch, lost quota or invented authority: %+v, %v", m, err)
	}
	export, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	m.FenceID, m.WriterHost = "pilot", "worker"
	drill := func() (Rehearsal, error) {
		trace, err := json.Marshal(v3.Event{At: now, Version: v3.JournalVersion, Import: &m})
		if err != nil {
			t.Fatal(err)
		}
		return Rehearse(export, baseline(), "", bytes.NewReader(trace))
	}
	if r, err := drill(); err != nil || !r.Rollback.Metered || !r.Rollback.Windows["v2/metered"].Equal(until) {
		t.Fatalf("frozen account cooldown missing from rehearsal: %v", err)
	}
	m.PrimaryEpoch++
	if _, err := drill(); err == nil {
		t.Fatal("rehearsed a different account grant")
	}
	for _, mutate := range []func(*state.State){
		func(old *state.State) { old.V3PrimaryRepos = []string{"o/r", "o/web"} },
		func(old *state.State) { old.V3PrimaryOwner = "someone-else" },
		func(old *state.State) { old.V3PrimaryEpoch = 0 },
		func(old *state.State) { old.FireSlotHoldUntil = &until },
		func(old *state.State) { old.V3PrimarySince = &until },
		func(old *state.State) { stale := now.Add(-time.Hour); old.V3PrimarySince = &stale },
	} {
		candidate := s
		mutate(&candidate)
		if _, err := plan(candidate); err == nil {
			t.Fatal("accepted an inconsistent primary reservation")
		}
	}
}

func TestPlanAllowsDisjointPrimaryOffGrantOnly(t *testing.T) {
	now := time.Unix(500000, 0).UTC()
	since, sentinel := now.Add(-time.Hour), state.V3PrimaryHoldUntil()
	st := state.New()
	st.V3PrimaryOwner, st.V3PrimaryEpoch, st.V3PrimarySince = "metered-writer", 5, &since
	st.V3PrimaryRepos, st.FireSlotHoldUntil = []string{"o/account", "o/also"}, &sentinel
	for _, repo := range st.V3PrimaryRepos {
		st.SetEnrollment(repo, state.RepoEnrollment{Reason: state.V3FencePrefix + st.V3PrimaryOwner})
	}
	for _, repo := range []string{"o/also", "o/free"} {
		st.SetRepoOverride(repo, state.RepoReviewers{PrimaryOff: true, SetRequired: true, Required: []string{dialect.CodexBotLogin}})
	}
	st.SetEnrollment("o/free", state.RepoEnrollment{Reason: state.V3FencePrefix + "free-writer"})
	plan := func(repos ...string) (v3.Import, error) {
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		return Plan(data, baseline(), "", now, repos)
	}
	m, err := plan("o/free")
	if err != nil || m.PrimaryEpoch != 0 || !m.Until.IsZero() {
		t.Fatalf("independent pilot inherited another writer's account grant: %+v %v", m, err)
	}
	if _, err := plan("o/also"); err == nil {
		t.Fatal("accepted a subset of the account owner's repositories")
	}
	if _, err := plan("o/other"); err == nil {
		t.Fatal("accepted another metered writer")
	}
	st.FireSlotHoldUntil = nil
	if _, err := plan("o/free"); err == nil {
		t.Fatal("ignored an inconsistent foreign grant")
	}
}

func TestPlanScopesPendingV2Work(t *testing.T) {
	now := time.Unix(500000, 0).UTC()
	st := state.New()
	st.SetRepoOverride("o/free", state.RepoReviewers{PrimaryOff: true, SetRequired: true, Required: []string{dialect.CodexBotLogin}})
	st.V2PendingWrites = map[string]state.V2PendingWrite{"delivery": {Action: "primary", Repo: "o/elsewhere", PR: 8, At: now.Add(-24 * time.Hour)}}
	plan := func(repo string) error {
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Plan(data, baseline(), "", now, []string{repo})
		return err
	}
	if err := plan("o/free"); err != nil {
		t.Fatal(err)
	}
	if err := plan("o/metered"); err == nil || !strings.Contains(err.Error(), "recover-v2-write delivery") {
		t.Fatalf("unsettled account POST did not block takeover: %v", err)
	}
	st.V2PendingWrites["delivery"] = state.V2PendingWrite{Repo: "o/free", PR: 8, Action: "co-review", At: now.Add(-24 * time.Hour)}
	if err := plan("o/free"); err == nil || !strings.Contains(err.Error(), "recover-v2-write delivery") {
		t.Fatalf("unsettled repository POST did not block takeover: %v", err)
	}
	if err := plan("o/metered"); err != nil {
		t.Fatal(err)
	}
}
