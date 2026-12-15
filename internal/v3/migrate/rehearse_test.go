package migrate

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestFencedRehearsalProjectsOnlyThePilot(t *testing.T) {
	s, st, _ := rollbackPilot(t)
	at := s.Now
	until := at.Add(time.Hour)
	st.Account.BlockedUntil = &until
	st.Hold("o/other", 1, "outside the pilot", "operator", at)
	st.SetWorkClaim("o/other", 2, state.WorkClaim{Owner: "worker", ExpiresAt: until})
	export, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	base := baseline()
	base.Reviewers["assistant"] = s.Policy.Reviewers["assistant"]
	m, err := Plan(export, base, "", at, []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	m.FenceID, m.WriterHost = s.Imported.FenceID, s.Imported.WriterHost
	var trace bytes.Buffer
	record := func(e v3.Event) {
		t.Helper()
		at = at.Add(time.Second)
		e.At, e.Version = at, v3.JournalVersion
		if err := json.NewEncoder(&trace).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	rehearse := func() Rehearsal {
		t.Helper()
		r, err := Rehearse(export, base, "", bytes.NewReader(trace.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	record(v3.Event{Import: &m})
	r := rehearse()
	if len(r.Frozen.Claimed) != 1 || len(r.Frozen.Held) != 3 || r.Frozen.BlockedUntil == nil {
		t.Fatal("lost frozen fleet context")
	}
	g := r.Rollback
	if !slices.Equal(g.Repos, m.Repos) || g.Metered || len(g.Claimed) != 0 ||
		!slices.Equal(g.Held, []string{"o/r#3", "o/r#4"}) || len(g.Windows) != 0 ||
		strings.Contains(strings.Join(g.Blockers, " "), "both writers") {
		t.Fatalf("unrelated fleet work blocks the pilot: %+v", g)
	}
	p := pilotPull(2)
	req := v3.Request{Target: p.Target, Reviewer: "assistant"}
	record(v3.Event{Pull: &p, Snapshot: true})
	record(v3.Event{Reserve: &req})
	g = rehearse().Rollback
	if len(g.Pending) != 1 || !strings.Contains(strings.Join(g.Blockers, " "), "outstanding review") {
		t.Fatal("lost the live handoff")
	}
	if g.HoldsProjected || strings.Contains(strings.Join(g.Blockers, " "), "inspect the projected holds") ||
		!slices.Equal(g.Held, []string{"o/r#3", "o/r#4"}) {
		t.Fatalf("failed rehearsal should only report existing holds: %+v", g)
	}
	reserved := trace.Len()
	record(v3.Event{Delivery: &v3.Delivery{Status: "blocked", Handoff: 3, Reason: "try later", RetryAt: &until}})
	if g := rehearse().Rollback; len(g.Pending) != 0 || !g.Windows["v3/assistant"].Equal(until) {
		t.Fatal("a refused command still needs its retry window")
	}
	trace.Truncate(reserved)
	record(v3.Event{Delivery: &v3.Delivery{Status: "posted", Handoff: 3, CommentID: 42, Actor: "operator", CreatedAt: at}})
	record(v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: req, Result: "clean", Observed: at}}})
	r = rehearse()
	if !r.Rollback.HoldsProjected || len(r.Rollback.Pending) != 0 ||
		!slices.Equal(r.Rollback.Held, []string{"o/r#2", "o/r#3", "o/r#4"}) ||
		slices.Contains(r.Frozen.Held, "o/r#2") {
		t.Fatal("failed to project the new command hold independently of the frozen snapshot")
	}
}

func TestSharedRehearsalRetainsAccountWindowsOnly(t *testing.T) {
	at := time.Unix(7000, 0).UTC()
	reset := at.Add(time.Minute)
	st := state.New()
	st.SetEnrollment("o/r", state.RepoEnrollment{Reason: state.V3FencePrefix + "pilot"})
	st.Account.BlockedUntil = &reset
	st.FireSlot = &state.FireSlot{Token: "v2"}
	st.HoldSlotUntil(reset.Add(time.Hour))
	st.FireSlot = nil
	run := func() (Rehearsal, error) {
		t.Helper()
		export, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		m, err := PlanShared(export, baseline(), "", at, []string{"o/r"})
		if err != nil {
			t.Fatal(err)
		}
		m.FenceID, m.WriterHost = "pilot", "worker"
		m.SharedPrimary, m.InflightTimeout = true, v3.Duration(time.Minute)
		var trace bytes.Buffer
		if err := json.NewEncoder(&trace).Encode(v3.Event{At: at, Version: v3.JournalVersion, Import: &m}); err != nil {
			t.Fatal(err)
		}
		return Rehearse(export, baseline(), "", &trace)
	}
	st.V3PrimaryShares = map[string]uint64{"pilot": 0}
	r, err := run()
	if err != nil {
		t.Fatal(err)
	}
	g := r.Rollback
	if r.Frozen.SlotUntil == nil || g.Metered || !g.SharedPrimary || !g.HoldsProjected ||
		!g.Windows["v2/metered"].Equal(reset) || !g.Windows["v3/metered"].Equal(reset) {
		t.Fatalf("unexpected account handback: %+v", g)
	}
	delete(st.V3PrimaryShares, "pilot")
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "registration") {
		t.Fatalf("missing registration: %v", err)
	}
}

func TestRehearsalCarriesBothWritersObligations(t *testing.T) {
	at := time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)
	reset := at.Add(time.Hour)
	v2 := state.New()
	v2.Rev = 11
	v2.Hold("o/r", 1, "private hold", "private author", at)
	v2.SetWorkClaim("o/r", 2, state.WorkClaim{Owner: "private worker", ExpiresAt: reset})
	v2.PutRound(state.Round{Repo: "o/r", PR: 2, Seq: -1, Head: "aaaaaaa", Phase: state.PhaseAwaitingRetry, RetryAt: &reset})
	v2.Account.BlockedUntil = &reset
	v2.Account.Fires = []time.Time{at}
	limit := 30
	v2.Fleet.WeeklyLimit = &limit
	export, err := json.Marshal(v2)
	if err != nil {
		t.Fatal(err)
	}
	const trace = `{"at":"2026-12-11T01:00:00Z","policy":{"reviewers":{"test":{"model":"local","estimate_cents":5,"interval":"10m"}},"rules":[{"id":"campaign","budget_cents":20,"reviewers":{"test":{"mode":"required"}}}]}}
{"at":"2026-12-11T01:01:00Z","pull":{"repo":"o/r","pr":3,"head":"old"}}
{"at":"2026-12-11T01:02:00Z","request":{"repo":"o/r","pr":3,"head":"old","reviewer":"test"}}
{"at":"2026-12-11T01:03:00Z","pull":{"repo":"o/r","pr":3,"head":"new"}}
{"at":"2026-12-11T01:04:00Z","hold":{"repo":"o/r","pr":3,"head":"new","reason":"private note"}}
{"at":"2026-12-11T01:05:00Z","pull":{"repo":"o/r","pr":4,"head":"fix","merge":"fix"}}
{"at":"2026-12-11T01:06:00Z","review":{"repo":"o/r","pr":4,"head":"fix","reviewer":"test","result":"clean"}}
{"at":"2026-12-11T01:07:00Z","work":{"repo":"o/r","pr":4,"head":"fix","action":"claim","host":"private-host","runner":"manual"}}
{"at":"2026-12-11T01:10:00Z","tick":true}`
	r, err := Rehearse(export, baseline(), "", strings.NewReader(trace))
	if err != nil {
		t.Fatal(err)
	}
	g := r.Rollback
	if r.ExportSHA256 != fmt.Sprintf("%x", sha256.Sum256(export)) || r.JournalSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(trace))) ||
		r.Sequence != 9 || r.Frozen.Revision != 11 || r.Frozen.Queue["o/r#2"].Sequence != -1 || r.Frozen.WeeklyFires != 1 ||
		r.Frozen.WeeklyLimit == nil || *r.Frozen.WeeklyLimit != 30 || len(g.Pending) != 1 || g.Pending[0].Head != "old" ||
		!slices.Equal(g.Held, []string{"o/r#1", "o/r#3"}) || !slices.Equal(g.Claimed, []string{"o/r#2", "o/r#4"}) ||
		g.Fixes["o/r#4"] != 8 || g.Spent["campaign"] != 5 || g.Limits["campaign"] != 20 ||
		!g.Windows["v2/metered"].Equal(reset) || !g.Windows["v3/test"].Equal(at.Add(12*time.Minute)) {
		t.Fatalf("lost a rollback guard: %+v", r)
	}
	if b, err := json.Marshal(r); err != nil || strings.Contains(string(b), "private") {
		t.Fatal("private operator details in report")
	}
	if _, err := Rehearse(export, baseline(), "", strings.NewReader(trace+"\n{")); err == nil {
		t.Fatal("accepted truncated journal")
	}
}
