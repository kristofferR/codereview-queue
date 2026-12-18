package migrate

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

func baseline() v3.Policy {
	return v3.Policy{
		Reviewers: map[string]v3.Reviewer{
			"metered":   {Login: dialect.CodeRabbitLogin},
			"assistant": {Login: dialect.CodexBotLogin},
			"other":     {Login: dialect.BugbotLogin},
			"external":  {Login: "linter[bot]"},
		},
		Rules: []v3.Rule{{ID: "host", Reviewers: map[string]v3.Selection{
			"metered": {Mode: "required", MustAnswer: true},
			"other":   {Mode: "optional"},
		}}},
	}
}

func TestPreviewReviewerInheritance(t *testing.T) {
	now := time.Unix(200, 0).UTC()
	s := state.New()
	s.Fleet = state.FleetDefaults{
		SetCoBots:   true, // empty, but required still implies enabled
		SetRequired: true, Required: []string{dialect.CodeRabbitLogin, dialect.CodexBotLogin, "linter[bot]"},
		MinInterval: "90s",
	}
	s.SetRepoOverride("o/off", state.RepoReviewers{PrimaryOff: true})
	s.SetRepoOverride("o/other", state.RepoReviewers{SetRequired: true, Required: []string{"cursor"}})
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	base := baseline()
	deadline := v3.Duration(time.Minute)
	base.Rules[0].Deadline = &deadline
	report, err := Preview(data, base, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Blockers) > 0 || report.Policy.Reviewers["metered"].Interval != v3.Duration(90*time.Second) ||
		base.Reviewers["metered"].Interval != 0 || len(base.Rules) != 1 {
		t.Fatalf("conversion = %+v, baseline = %+v", report, base)
	}

	view := v3.New()
	if _, err := view.Apply(v3.Event{At: now, Policy: &report.Policy}); err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]map[string]string{
		"o/default": {"metered": "required", "assistant": "required", "external": "required"},
		"o/off":     {"assistant": "required", "external": "required"},
		"o/other":   {"metered": "optional", "assistant": "optional", "other": "required"},
	} {
		target := v3.Target{Repo: repo, PR: 1, Head: "aabbccdde"}
		if _, err := view.Apply(v3.Event{At: now, Pull: &v3.Pull{Target: target}}); err != nil {
			t.Fatal(err)
		}
		d, err := view.Why(repo, 1, now)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range d.Reviewers {
			got[r.Name] = r.Mode
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", repo, got, want)
		}
		if expired, err := view.Why(repo, 1, now.Add(time.Minute)); err != nil || expired.Action != "blocked" {
			t.Errorf("%s: deadline bypassed a required reviewer: %v, %v", repo, expired, err)
		}
	}
}

func TestPreviewPreservesExplicitOnce(t *testing.T) {
	export := []byte(`{"v":7,"rounds":{},"account":{},"repos":{"o/r":{"set_once":true,"once":["coderabbitai[bot]"]}}}`)
	r, err := Preview(export, baseline(), "", time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	choices := r.Policy.Rules[len(r.Policy.Rules)-1].Reviewers
	if !choices["metered"].Once || choices["other"].Once || choices["metered"].Mode != "required" {
		t.Fatal(choices)
	}
}

func TestPreviewPreservesReviewRoundLimits(t *testing.T) {
	data := []byte(`{"v":7,"rounds":{},"account":{},"fleet":{"solver":{"max_review_rounds":4}},"repo_solver":{"o/r":{"max_review_rounds":0}}}`)
	now := time.Unix(1, 0)
	r, err := Preview(data, baseline(), "", now)
	if err != nil {
		t.Fatal(err)
	}
	s := v3.New()
	if _, err := s.Apply(v3.Event{At: now, Policy: &r.Policy}); err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]int{"o/r": 0, "o/other": 4} {
		p := v3.Pull{Target: v3.Target{Repo: repo, PR: 1, Head: "a"}}
		if _, err := s.Apply(v3.Event{At: now, Pull: &p}); err != nil {
			t.Fatal(err)
		}
		if d, err := s.Why(repo, 1, now); err != nil || d.MaxReviewRounds != want {
			t.Fatalf("limit on %s = %d, want %d, %v", repo, d.MaxReviewRounds, want, err)
		}
	}
}

func TestPreviewPrimaryOffWithoutAnotherGate(t *testing.T) {
	data := []byte(`{"v":7,"rounds":{},"account":{},"repos":{"o/r":{"primary_off":true}}}`)
	r, err := Preview(data, baseline(), "", time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if r.Policy.Rules[1].Reviewers["metered"].Mode != "off" || !strings.Contains(strings.Join(r.Blockers, " "), "no required") {
		t.Fatalf("unsafe primary fallback: %+v", r)
	}
}

func TestPreviewIdentifiesCutoverBlockersWithoutExportingPrivateText(t *testing.T) {
	const secret = "private-value-in-v2-only"
	now := time.Unix(3600, 0).UTC()
	until := now.Add(time.Hour)
	s := state.New()
	s.Account.BlockedUntil = &until
	s.LastFired = &now
	s.Fleet.MinInterval = "2m"
	s.Fleet.Env = map[string]string{"CRQ_REVIEW_CMD": secret}
	s.Hold("o/r", 1, secret, secret, now)
	s.PutRound(state.Round{Repo: "o/r", PR: 2, Head: "aabbccdde", Phase: state.PhaseAwaitingRetry, Title: secret})
	s.Archive = []state.Round{{Repo: "o/r", PR: 3, Dispatch: &state.DispatchClaim{Token: secret, Heartbeat: now}}}
	s.SetWorkClaim("o/r", 4, state.WorkClaim{Owner: secret, ExpiresAt: until})
	s.SetWorkClaim("o/r", 5, state.WorkClaim{Owner: secret, ExpiresAt: now})
	s.FireSlot = &state.FireSlot{Token: secret}
	s.HoldSlotUntil(until)
	s.SetRepoOverride("o/r", state.RepoReviewers{SetOnce: true})
	s.SetRepoOverride("o/another", state.RepoReviewers{SetCoBots: true, CoBots: []string{dialect.GreptileLogin}})
	base := baseline()
	base.Reviewers["once"] = v3.Reviewer{Login: dialect.GreptileLogin}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Preview(data, base, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Held, []string{"o/r#1"}) || !slices.Equal(r.Claimed, []string{"o/r#3", "o/r#4"}) ||
		r.Active["o/r#2"] != state.PhaseAwaitingRetry || r.BlockedUntil == nil || !r.BlockedUntil.Equal(until) ||
		r.PacedUntil == nil || !r.PacedUntil.Equal(now.Add(2*time.Minute)) {
		t.Fatalf("unexpected in-flight details %+v", r)
	}
	for _, need := range []string{"environment", "slot", "review-once override", "review-once defaults", "quota", "claims", "held", "rounds"} {
		if !strings.Contains(strings.Join(r.Blockers, " "), need) {
			t.Errorf("missing %q in %v", need, r.Blockers)
		}
	}
	output, err := json.Marshal(r)
	if err != nil || strings.Contains(string(output), secret) {
		t.Fatal("private v2 state in preview or unencodable report")
	}
	after, err := Preview(data, base, "", until)
	if err != nil || after.BlockedUntil != nil || after.PacedUntil != nil || len(after.Claimed) != 0 {
		t.Fatalf("elapsed waits remained active: %+v, %v", after, err)
	}
}

func TestPreviewRejectsUnknownStateAndReviewer(t *testing.T) {
	for _, raw := range []string{
		`{"v":6,"rounds":{},"account":{}}`,
		`{"v":8,"rounds":{},"account":{}}`,
		`{"v":7,"rounds":null,"account":{}}`,
		`{"v":7,"rounds":{}}`,
		`{"v":7,"rounds":{},"account":{},"fleet":{"new_setting":true}}`,
		`{"v":7,"rounds":{},"account":{},"repos":{"o/r":{"new_setting":true}}}`,
		`{"v":7,"rounds":{},"account":{},"repos":{"o/r":{"set_required":true,"required":["missing[bot]"]}}}`,
		`{"v":7,"rounds":{},"account":{},"repos":{"o/r":{"set_cobots":true,"cobots":["linter[bot]"]}}}`,
		`{"v":7,"rounds":{},"account":{},"repos":{"":{"primary_off":true}}}`,
	} {
		if _, err := Preview([]byte(raw), baseline(), "", time.Unix(1, 0)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestPreviewPrimaryPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, fleet, host, primary string
	}{
		{"default", "", "", dialect.CodeRabbitLogin},
		{"host", "", " cursor[bot] ", dialect.BugbotLogin},
		{"fleet", " coderabbitai[bot] ", dialect.BugbotLogin, dialect.CodeRabbitLogin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := state.New()
			s.Fleet.Env = map[string]string{"CRQ_BOT": tc.fleet}
			s.Fleet.MinInterval = "90s"
			s.SetRepoOverride("o/r", state.RepoReviewers{PrimaryOff: true})
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			base := v3.Policy{
				Reviewers: map[string]v3.Reviewer{"primary": {Login: tc.primary}},
				Rules: []v3.Rule{{ID: "host", Reviewers: map[string]v3.Selection{
					"primary": {Mode: "required", MustAnswer: true},
				}}},
			}
			r, err := Preview(data, base, tc.host, time.Unix(1, 0))
			if err != nil {
				t.Fatal(err)
			}
			if r.Policy.Reviewers["primary"].Interval != v3.Duration(90*time.Second) ||
				r.Policy.Rules[1].Reviewers["primary"].Mode != "off" {
				t.Fatalf("incorrect primary conversion: %+v", r.Policy)
			}
		})
	}
}

func TestPreviewExamples(t *testing.T) {
	data, err := os.ReadFile("../../../examples/v3/export.json")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := os.ReadFile("../../../examples/v3/baseline.json")
	if err != nil {
		t.Fatal(err)
	}
	var base v3.Policy
	if err := v3.Decode(policy, &base); err != nil {
		t.Fatal(err)
	}
	r, err := Preview(data, base, "", time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if r.Revision != 42 || !slices.Equal(r.Held, []string{"example/app#12"}) ||
		r.Policy.Rules[1].Reviewers["codex"].Mode != "required" {
		t.Fatalf("unexpected example report: %+v", r)
	}
}
