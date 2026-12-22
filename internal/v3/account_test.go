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
	at  time.Duration // added to every later record
}

func (j *journal) record(events ...Event) {
	j.t.Helper()
	for _, e := range events {
		e.At, e.Version = base.Add(j.at+time.Duration(j.s.Seq+1)*time.Second), JournalVersion
		if err := json.NewEncoder(&j.log).Encode(e); err != nil {
			j.t.Fatal(err)
		}
		apply(j.t, j.s, e)
	}
}

// both returns the live state, the replayed one, and one trimmed on the way.
func (j *journal) both() []*State {
	j.t.Helper()
	replayed, err := Replay(bytes.NewReader(j.log.Bytes()))
	if err != nil {
		j.t.Fatal(err)
	}
	return []*State{j.s, replayed, trimmed(j.t, j.s)}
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
	j.record(Event{Outage: &Outage{Reviewer: "greptile", Owner: "o", Back: base.Add(time.Second)}})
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

func back(at time.Time) Event {
	return Event{Outage: &Outage{Reviewer: "greptile", Owner: "o", Back: at}}
}

// The SelfHQ pull requests that stayed stuck: a request the reviewer could
// not serve, a round that ran out in the meantime, and an account that works
// again. The writer never journaled the outage itself.
func TestReturnedAccountIsAskedAgain(t *testing.T) {
	m, p := accountFixture(Selection{Mode: "optional"}, gate)
	req := Request{p.Target, "greptile"}
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true}, Event{Reserve: &req},
		Event{Delivery: &Delivery{Status: "posted", Handoff: 3, CommentID: 17, CreatedAt: base.Add(4 * time.Second), Actor: "operator"}})
	j.at = 24 * time.Hour
	j.record(Event{Tick: true})
	if d := why(t, j.s, p.Target, j.s.Now, "blocked"); reviewer(d, "greptile").Status != "timed_out" {
		t.Fatal("the fixture did not run out", d.Reviewers)
	}
	j.record(back(base.Add(time.Hour)))
	for _, s := range j.both() {
		d := why(t, s, p.Target, s.Now, "review")
		g := reviewer(d, "greptile")
		if g.Status != "ready" || g.Deadline == nil || !g.Deadline.Equal(s.Now.Add(30*time.Minute)) {
			t.Fatalf("not asked again with a whole window: %+v", g)
		}
		if len(s.PendingReviews()) != 0 || s.NextCommand("greptile", s.Now) == nil {
			t.Fatal("the unanswered request was not retired", s.PendingReviews())
		}
		if usage := s.Commands(); len(usage) != 1 || usage[0].ChargedAt.IsZero() {
			t.Fatal("retiring a request refunded it", usage)
		}
	}
	// The new request is an ordinary one: it can run out as well.
	j.record(Event{Reserve: &req}, Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq + 1, CommentID: 18, CreatedAt: j.s.Now.Add(2 * time.Second), Actor: "operator"}})
	why(t, j.s, p.Target, j.s.Now, "wait")
	why(t, j.s, p.Target, j.s.Now.Add(time.Hour), "blocked")
}

func TestReturnRetiresOnlyWhatItMust(t *testing.T) {
	seed, p := accountFixture(Selection{Mode: "optional"}, gate)
	req := Request{p.Target, "greptile"}
	posted := Event{Delivery: &Delivery{Status: "posted", Handoff: 3, CommentID: 17, CreatedAt: base.Add(4 * time.Second), Actor: "operator"}}
	seen := func(result string) Event {
		return Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: req, Result: result, Observed: base.Add(5 * time.Second)}}}
	}
	closed := p
	closed.Closed = true
	hour := base.Add(time.Hour)
	for _, tc := range []struct {
		name   string
		events []Event
		status string
		asked  int // requests still outstanding
	}{
		{"asked after the return", []Event{posted, back(base.Add(2 * time.Second))}, "requested", 1},
		{"already reviewing", []Event{posted, seen("running"), back(hour)}, "running", 1},
		{"already answered", []Event{posted, seen("clean"), back(hour)}, "clean", 0},
		{"closed", []Event{posted, {Pull: &closed, Snapshot: true}, back(hour)}, "timed_out", 1},
		{"reply lost until later", []Event{{Delivery: &Delivery{Status: "uncertain", Handoff: 3, Reason: "lost reply"}}, back(hour),
			{Delivery: &Delivery{Status: "adopted", Handoff: 3, CommentID: 17, CreatedAt: base.Add(4 * time.Second), Actor: "operator"}}}, "ready", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := &journal{t: t, s: New()}
			j.record(Event{Import: &seed}, Event{Pull: &p, Snapshot: true}, Event{Reserve: &req})
			for _, e := range tc.events {
				if e.Outage != nil && e.Outage.Back.Equal(hour) {
					j.at = 2 * time.Hour
				}
				j.record(e)
			}
			for _, s := range j.both() {
				d, err := s.Why(p.Repo, p.PR, s.Now)
				if g := reviewer(d, "greptile"); err != nil || g.Status != tc.status || len(s.PendingReviews()) != tc.asked {
					t.Fatalf("got %s with %d outstanding: %s %v", g.Status, len(s.PendingReviews()), d.Reason, err)
				}
			}
		})
	}
}

// A silent request may have had a second comment. It counts by its own time,
// even if GitHub's reply was lost until after the return.
func TestReturnAndASilentRetry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after time.Duration // the return, relative to the second comment
		sent  []string      // what the writer learned about it, before and after the return
		asked int
	}{
		{"newer than the return", -time.Minute, []string{"posted", ""}, 1},
		{"older than the return", time.Minute, []string{"posted", ""}, 0},
		{"older, reply lost", time.Minute, []string{"uncertain", "adopted"}, 0},
		{"never sent", time.Minute, []string{"", "blocked"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, p, req := silentCommand()
			j := &journal{t: t, s: New()}
			j.record(events...)
			j.at = 20 * time.Minute
			j.record(Event{Reserve: &req})
			id, second := j.s.Seq, j.s.Now
			learn := func(status string) {
				d := Delivery{Status: status, Handoff: id, Reason: "not sent"}
				switch status {
				case "":
					return
				case "posted", "adopted":
					d = Delivery{Status: status, Handoff: id, CommentID: 900, CreatedAt: second, Actor: "operator"}
				}
				j.record(Event{Delivery: &d})
			}
			learn(tc.sent[0])
			j.at = 30 * time.Minute
			j.record(Event{Outage: &Outage{Reviewer: req.Reviewer, Owner: "o", Back: second.Add(tc.after)}})
			learn(tc.sent[1])
			for _, s := range j.both() {
				if got := len(s.PendingReviews()); got != tc.asked || (s.NextCommand(req.Reviewer, s.Now) == nil) != (tc.asked == 1) {
					d, _ := s.Why(p.Repo, p.PR, s.Now)
					t.Fatalf("%d requests outstanding: %+v", got, d.Reviewers)
				}
			}
		})
	}
}

// A request v2 made is known by its comment, not by a v3 receipt.
func TestReturnRetiresAnImportedRequest(t *testing.T) {
	m, p := accountFixture(Selection{Mode: "optional"}, gate)
	m.Jobs[p.Key()] = ImportedJob{Commands: []ImportedCommand{{Reviewer: "greptile", Head: p.Head, ID: 9, At: base.Add(-time.Hour)}}}
	seen, returned := Event{Pull: &p, Snapshot: true}, back(base.Add(time.Second))
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, seen)
	if d := why(t, j.s, p.Target, j.s.Now, "review"); reviewer(d, "greptile").Status != "requested" {
		t.Fatal("the fixture has no imported request", d.Reviewers)
	}
	j.record(returned)
	// A new writer can learn of the return before its first look at a PR.
	early := &journal{t: t, s: New()}
	early.record(Event{Import: &m}, returned, seen)
	for _, s := range append(j.both(), early.both()...) {
		if s.NextCommand("greptile", s.Now) == nil {
			t.Fatal("a request imported from v2 was never asked again")
		}
	}
}

// Macroscope reports a billing failure as a check run on the commit, so it
// stays in every later observation of that commit.
func TestAccountFailureStopsCountingOnceItIsBack(t *testing.T) {
	m, p := accountFixture(Selection{Mode: "optional"}, gate)
	billing := func(at time.Time) Event {
		return Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "greptile"}, Result: "unavailable",
			AccountOut: true, CheckID: "9", CheckStartedAt: at, Observed: at}}}
	}
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, billing(base.Add(time.Second)))
	why(t, j.s, p.Target, j.s.Now, "blocked")
	j.record(back(base.Add(2*time.Second)), billing(base.Add(time.Second)))
	for _, s := range j.both() {
		if d := why(t, s, p.Target, s.Now, "review"); reviewer(d, "greptile").Status != "ready" {
			t.Fatal("an old billing check still blocks", d.Reviewers)
		}
		if _, changed := s.Observation(p, billing(base.Add(time.Second)).Reviews); changed {
			t.Fatal("the same billing check is journaled again on every refresh")
		}
	}
	j.record(billing(base.Add(4 * time.Second)))
	if d := why(t, j.s, p.Target, j.s.Now, "blocked"); reviewer(d, "greptile").Status != "unavailable" {
		t.Fatal("a newer billing check was ignored", d.Reviewers)
	}
}

func TestReturnNeedsANewTime(t *testing.T) {
	m, _ := accountFixture(gate, gate)
	j := &journal{t: t, s: New()}
	out := creditsOut
	out.Since = base.Add(2 * time.Second)
	j.record(Event{Import: &m}, back(base.Add(time.Second)), Event{Outage: &out})
	check := func(e Event, version uint8) error {
		e.At, e.Version = j.s.Now.Add(time.Second), version
		return j.s.Check(e)
	}
	for name, e := range map[string]Event{
		"no time":            {Outage: &Outage{Reviewer: "greptile", Owner: "o"}},
		"before the outage":  back(base.Add(1500 * time.Millisecond)),
		"in the future":      back(j.s.Now.Add(time.Hour)),
		"with outage fields": {Outage: &Outage{Reviewer: "greptile", Owner: "o", Back: base.Add(3 * time.Second), Means: "x"}},
	} {
		if check(e, JournalVersion) == nil {
			t.Fatal("accepted a return", name)
		}
	}
	if check(back(base.Add(3*time.Second)), 19) == nil || check(back(base.Add(3*time.Second)), JournalVersion) != nil {
		t.Fatal("a return belongs to journal version 20")
	}
	if err := check(Event{Outage: &Outage{Reviewer: "greptile", Owner: "o"}}, 19); err != nil {
		t.Fatal("an older journal no longer replays:", err)
	}
}
