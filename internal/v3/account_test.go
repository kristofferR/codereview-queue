package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A transferred repository with Codex and Greptile as co-reviewers and the
// metered primary turned off, like SelfHQ.
func accountFixture(codex, greptile Selection) (Import, Pull) {
	m, p := dispatchFixture()
	m.Policy.Reviewers["codex"] = Reviewer{Login: "codex[bot]", Command: "@codex review"}
	m.Policy.Reviewers["greptile"] = Reviewer{Login: "greptile[bot]", Command: "@greptile"}
	m.Policy.Rules[0].BudgetCents = nil
	m.Policy.Rules[0].Reviewers = map[string]Selection{"bot": {Mode: "off"}, "codex": codex, "greptile": greptile}
	return m, p
}

var (
	gate       = Selection{Mode: "required", MustAnswer: true}
	creditsOut = Outage{Reviewer: "greptile", Owner: "o", Since: base, Means: "out of review credits", Evidence: "o/r#7"}
)

type journal struct {
	t   *testing.T
	s   *State
	log bytes.Buffer
}

func (j *journal) record(events ...Event) {
	j.t.Helper()
	for _, e := range events {
		e.At, e.Version = base.Add(time.Duration(j.s.Seq+1)*time.Second), JournalVersion
		if err := json.NewEncoder(&j.log).Encode(e); err != nil {
			j.t.Fatal(err)
		}
		apply(j.t, j.s, e)
	}
}

func (j *journal) both() []*State {
	j.t.Helper()
	replayed, err := Replay(bytes.NewReader(j.log.Bytes()))
	if err != nil {
		j.t.Fatal(err)
	}
	return []*State{j.s, replayed}
}

func reviewer(d Decision, name string) ReviewerStatus {
	for _, r := range d.Reviewers {
		if r.Name == name {
			return r
		}
	}
	return ReviewerStatus{}
}

func TestOutAccountIsWaivedUntilItIsBack(t *testing.T) {
	m, p := accountFixture(gate, Selection{Mode: "required", MustAnswer: true, Once: true})
	codexClean := Review{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base}
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true, Reviews: []Review{codexClean}}, Event{Outage: &creditsOut})
	for _, s := range j.both() {
		d := why(t, s, p.Target, s.Now, "done")
		g := reviewer(d, "greptile")
		if g.Status != "waived" || g.Mode != "optional" || g.Account == nil || g.Account.Key != "greptile/o" ||
			g.Account.Restore != "crq reviewers restore greptile --account o" || g.Account.Evidence != "o/r#7" ||
			!strings.Contains(d.Reason, "without greptile") {
			t.Fatalf("greptile was not waived: %s %+v", d.Reason, g)
		}
		if s.NextCommand("greptile", s.Now) != nil {
			t.Fatal("asked a reviewer whose account is out")
		}
	}
	j.record(Event{Outage: &Outage{Reviewer: "greptile", Owner: "o"}})
	for _, s := range j.both() {
		if d := why(t, s, p.Target, s.Now, "review"); reviewer(d, "greptile").Status != "ready" || s.NextCommand("greptile", s.Now) == nil {
			t.Fatal("a restored account is not required again", d.Reviewers)
		}
	}
}

func TestOutAccountKeepsARealAnswer(t *testing.T) {
	m, p := accountFixture(gate, gate)
	finding := Review{Request: Request{p.Target, "greptile"}, Result: "findings", Observed: base,
		Findings: []Finding{{ID: "thread:g", Title: "Greptile still found this"}}}
	codexClean := Review{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base}
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Outage: &creditsOut}, Event{Pull: &p, Snapshot: true, Reviews: []Review{codexClean, finding}})
	d := why(t, j.s, p.Target, j.s.Now, "fix")
	if g := reviewer(d, "greptile"); g.Status != "findings" || g.Account != nil {
		t.Fatal("an answer from an out account was waived", g)
	}
}

func TestLastRequiredReviewerIsNeverWaived(t *testing.T) {
	m, p := accountFixture(Selection{Mode: "optional"}, gate)
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true}, Event{Outage: &creditsOut})
	d := why(t, j.s, p.Target, j.s.Now, "blocked")
	g := reviewer(d, "greptile")
	if g.Status != "unavailable" || g.Mode != "required" || g.Account == nil ||
		!strings.Contains(d.Reason, "no other required reviewer can review") {
		t.Fatalf("converged on nobody's review: %s %+v", d.Reason, g)
	}
	if j.s.NextCommand("greptile", j.s.Now) != nil {
		t.Fatal("asked a reviewer whose account is out")
	}
}

func TestRepositoryCanBlockWhileAccountIsOut(t *testing.T) {
	m, p := accountFixture(gate, Selection{Mode: "required", MustAnswer: true, IfOut: "block"})
	codexClean := Review{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base}
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true, Reviews: []Review{codexClean}}, Event{Outage: &creditsOut})
	d := why(t, j.s, p.Target, j.s.Now, "blocked")
	if g := reviewer(d, "greptile"); g.Status != "unavailable" || !strings.Contains(d.Reason, "this repository waits for it") {
		t.Fatalf("block when out did not block: %s %+v", d.Reason, g)
	}
	// Another owner's outage is a different account.
	other := creditsOut
	other.Owner = "elsewhere"
	elsewhere := &journal{t: t, s: New()}
	elsewhere.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true, Reviews: []Review{codexClean}}, Event{Outage: &other})
	why(t, elsewhere.s, p.Target, elsewhere.s.Now, "review")
}

func TestFleetRuleOwnsRequirements(t *testing.T) {
	m, p := accountFixture(gate, gate)
	s := New()
	at := func(e Event) Event {
		e.At, e.Version = s.Now.Add(time.Second), JournalVersion
		return e
	}
	apply(t, s, at(Event{Import: &m}))
	apply(t, s, at(Event{Pull: &p, Snapshot: true}))
	set := func(r Rule) Event { return at(Event{RuleEdit: &RuleEdit{ID: r.ID, Set: &r}}) }
	refuse := func(e Event, reason string) {
		t.Helper()
		if err := s.Check(e); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %q, got %v", reason, err)
		}
	}
	id := FleetRuleID(p.Repo)
	fleet := Rule{ID: id, Scope: Scope{Repo: p.Repo}, Reviewers: map[string]Selection{
		"bot": {Mode: "off"}, "codex": gate, "greptile": {Mode: "optional"}}}
	refuse(set(Rule{ID: "team", Scope: Scope{Repo: p.Repo}, Reviewers: map[string]Selection{"greptile": {Mode: "optional"}}}), "fleet record")
	wrong := fleet
	wrong.ID = "fleet-other"
	refuse(set(wrong), "its own id")
	primary := fleet
	primary.Reviewers = map[string]Selection{"bot": {Mode: "required", MustAnswer: true}}
	refuse(set(primary), "did not grant")
	slow := fleet
	slow.Deadline = new(Duration)
	refuse(set(slow), "only selects reviewers")
	outage := at(Event{Outage: &creditsOut})
	outage.Version = 18
	refuse(outage, "version 19")

	apply(t, s, set(fleet))
	if d := why(t, s, p.Target, s.Now, "review"); reviewer(d, "greptile").Mode != "optional" || reviewer(d, "greptile").Rule != id {
		t.Fatal("the fleet rule did not lower the transferred requirement", d.Reviewers)
	}
	refuse(at(Event{RuleEdit: &RuleEdit{ID: id}}), "cannot be removed")
	d := Duration(time.Hour)
	apply(t, s, set(Rule{ID: "slower", Scope: Scope{Repo: p.Repo}, Deadline: &d}))
}

func TestWaiverNeverAddsUpToNobodysReview(t *testing.T) {
	m, p := accountFixture(gate, gate)
	window, skip := Duration(30*time.Minute), TimeoutSkip
	m.Policy.Rules[0].Deadline, m.Policy.Rules[0].OnTimeout = &window, skip
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true}, Event{Outage: &creditsOut})
	d := why(t, j.s, p.Target, base.Add(time.Hour), "blocked")
	if reviewer(d, "codex").Status != "skipped" || !strings.Contains(d.Reason, "no required reviewer answered") {
		t.Fatalf("a waiver and a skip converged on nobody's review: %s %+v", d.Reason, d.Reviewers)
	}
}

func TestOutAccountIsNeverAskedEvenWhereItCannotGate(t *testing.T) {
	m, p := accountFixture(gate, Selection{Mode: "optional", IfOut: "block"})
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true}, Event{Outage: &creditsOut})
	d := why(t, j.s, p.Target, j.s.Now, "review")
	if g := reviewer(d, "greptile"); g.Status != "waived" || j.s.NextCommand("greptile", j.s.Now) != nil {
		t.Fatalf("asked an optional reviewer whose account is out: %+v", g)
	}
}

func TestFleetRuleIsTheCompleteSelection(t *testing.T) {
	m, p := accountFixture(gate, gate)
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true})
	codexOnly := map[string]Selection{"codex": gate}
	rule := j.s.FleetRule(p.Repo, codexOnly)
	if rule == nil || rule.Reviewers["greptile"].Mode != "off" || rule.Reviewers["bot"].Mode != "" {
		t.Fatalf("dropping greptile did not turn it off: %+v", rule)
	}
	j.record(Event{RuleEdit: &RuleEdit{ID: rule.ID, Set: rule}})
	if j.s.FleetRule(p.Repo, codexOnly) != nil {
		t.Fatal("an unchanged fleet record rewrote its rule")
	}
	once := map[string]Selection{"codex": {Mode: "required", MustAnswer: true, Once: true}}
	if next := j.s.FleetRule(p.Repo, once); next == nil || next.Reviewers["greptile"].Mode != "off" {
		t.Fatalf("replacing the fleet rule brought back an imported requirement: %+v", next)
	}
}

func TestAccountSettingsNeedVersion19(t *testing.T) {
	m, _ := accountFixture(gate, Selection{Mode: "required", MustAnswer: true, IfOut: "block"})
	if err := New().Check(Event{At: base, Version: 18, Import: &m}); err == nil || !strings.Contains(err.Error(), "version 19") {
		t.Fatalf("a version 18 import carried a version 19 setting: %v", err)
	}
}

// Before version 19 a person could name a rule anything, fleet- included.
// That rule keeps its name and settings; the fleet rule takes another ID.
func TestOnlyAcceptedFleetRulesCount(t *testing.T) {
	m, p := accountFixture(gate, gate)
	s := New()
	at := func(e Event, version uint8) Event {
		e.At, e.Version = s.Now.Add(time.Second), version
		return e
	}
	apply(t, s, at(Event{Import: &m}, 18))
	d := Duration(time.Hour)
	old := Rule{ID: FleetRuleID(p.Repo), Scope: Scope{Repo: p.Repo}, Deadline: &d}
	apply(t, s, at(Event{RuleEdit: &RuleEdit{ID: old.ID, Set: &old}}, 18))
	if s.fleetRules[old.ID] {
		t.Fatal("a version 18 rule became a fleet rule by its name")
	}
	want := map[string]Selection{"codex": gate, "greptile": {Mode: "optional"}}
	rule := s.FleetRule(p.Repo, want)
	if rule == nil || rule.ID == old.ID {
		t.Fatalf("the fleet rule took the name of a version 18 rule: %+v", rule)
	}
	takeover := *rule
	takeover.ID = old.ID
	if err := s.Check(at(Event{RuleEdit: &RuleEdit{ID: old.ID, Set: &takeover}}, JournalVersion)); err == nil {
		t.Fatal("a fleet rule replaced a version 18 rule")
	}
	apply(t, s, at(Event{RuleEdit: &RuleEdit{ID: rule.ID, Set: rule}}, JournalVersion))
	if !s.fleetRules[rule.ID] || s.FleetRule(p.Repo, want) != nil {
		t.Fatal("the accepted fleet rule is not recognised")
	}
	if kept := s.Policy.Rules[s.Policy.ruleIndex(old.ID)]; kept.Deadline == nil || *kept.Deadline != d {
		t.Fatalf("the version 18 rule lost its deadline: %+v", kept)
	}
}
