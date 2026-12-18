package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTransferredRuleCostAndExpiry(t *testing.T) {
	m, p := dispatchFixture()
	other := p
	other.PR = 2
	expires := base.Add(2 * time.Minute)
	limit := int64(0)
	s := New()
	var buf bytes.Buffer
	record := func(e Event) {
		t.Helper()
		e.At, e.Version = base.Add(time.Duration(s.Seq)*time.Second), JournalVersion
		if s.Seq < 3 {
			e.Version = 8
		}
		if err := json.NewEncoder(&buf).Encode(e); err != nil {
			t.Fatal(err)
		}
		apply(t, s, e)
	}
	record(Event{Import: &m})
	record(Event{Pull: &p, Snapshot: true})
	record(Event{Pull: &other, Snapshot: true})
	r := Rule{ID: "pause-paid", Scope: Scope{Repo: p.Repo, PRs: []int{1}}, BudgetCents: &limit, Expires: &expires}
	edit := &RuleEdit{ID: r.ID, Set: &r}
	if s.Check(Event{At: s.Now, Version: 8, RuleEdit: edit}) == nil {
		t.Fatal("accepted an edit under a previous journal version")
	}
	record(Event{RuleEdit: edit})
	restarted, err := Replay(&buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []*State{s, restarted} {
		d := why(t, v, p.Target, v.Now, "blocked")
		if v.PolicyRevision != 4 || len(v.Imported.Policy.Rules) != 1 || len(d.Budgets) != 2 || d.Reviewers[0].Status != "budget" || d.RecheckAt == nil || !expires.Equal(*d.RecheckAt) {
			t.Fatal("lost immutable baseline or budget", d)
		}
		if c := v.NextCommand("bot", v.Now); c == nil || c.PR != 2 {
			t.Fatal("held another PR", c)
		}
		if c := v.NextCommand("bot", expires); c == nil || c.PR != 1 {
			t.Fatal("expired rule still applied", c)
		}
		apply(t, v, Event{Version: JournalVersion, RuleEdit: &RuleEdit{ID: r.ID}})
		if c := v.NextCommand("bot", v.Now); c == nil || c.PR != 1 {
			t.Fatal("removal did not restore queue order", c)
		}
	}
}

func TestTransferredRulePermissions(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Reviewers["second"] = Reviewer{Login: "second[bot]", Command: "other"}
	m.Policy.Reviewers["disabled"] = Reviewer{Login: "third[bot]", Command: "third"}
	m.Policy.Reviewers["passive"] = Reviewer{Login: "observer[bot]"}
	m.Policy.Rules[0].Reviewers = map[string]Selection{"bot": {Mode: "required", MustAnswer: true}, "second": {Mode: "optional", Once: true}}
	s := New()
	apply(t, s, Event{At: base, Version: JournalVersion, Import: &m})
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
	edit := func(r Rule) Event {
		return Event{Version: JournalVersion, At: s.Now, RuleEdit: &RuleEdit{ID: r.ID, Set: &r}}
	}
	rule := func(name string, sel Selection) Rule {
		return Rule{ID: "team", Scope: Scope{Repo: p.Repo, Label: "backend"}, Reviewers: map[string]Selection{name: sel}}
	}
	check := func(e Event, reason string) {
		t.Helper()
		if err := s.Check(e); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %q, got %v", reason, err)
		}
	}
	check(Event{Version: JournalVersion, At: s.Now, Policy: &m.Policy}, "bound")
	check(Event{Version: JournalVersion, At: s.Now, RuleEdit: &RuleEdit{ID: "gate"}}, "imported")
	check(edit(m.Policy.Rules[0]), "imported")
	check(edit(rule("bot", Selection{Mode: "off"})), "required")
	check(edit(rule("bot", Selection{Mode: "required"})), "must-answer")
	check(edit(rule("second", Selection{Mode: "required"})), "frequency")
	check(edit(rule("disabled", Selection{Mode: "required"})), "dispatch permissions")
	check(edit(Rule{ID: "rerun", Scope: Scope{Repo: p.Repo}, RetryChecks: []CheckRef{{AppSlug: "github-actions", Name: "Lint"}}}), "rerun")
	r := rule("second", Selection{Mode: "off"})
	r.Scope.Repo = "o/other"
	check(edit(r), "one repository")
	r.Scope.Repo = ""
	check(edit(r), "one repository")
	one, unlimited := true, 0
	check(edit(Rule{ID: "limit", Scope: Scope{Repo: p.Repo}, MaxReviewRounds: &unlimited}), "limit")
	check(edit(Rule{ID: "waive", Scope: Scope{Repo: p.Repo}, OnePass: &one}), "confirmation")
	r = rule("second", Selection{Mode: "required", Once: true, MustAnswer: true, Stage: 1})
	r.Reviewers["passive"] = Selection{Mode: "required"}
	apply(t, s, edit(r))
	p.Labels = []string{"backend"}
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
	d := why(t, s, p.Target, s.Now, "review")
	if len(d.Reviewers) != 3 || d.Reviewers[2].Name != "second" || d.Reviewers[2].Status != "waiting" || !d.Reviewers[2].Once {
		t.Fatal("lost stage or frequency", d.Reviewers)
	}
	apply(t, s, edit(rule("second", Selection{Mode: "off"})))
	if d := why(t, s, p.Target, s.Now, "review"); len(d.Reviewers) != 1 || d.Disabled["second"] != "team" || len(s.Policy.Rules) != 2 {
		t.Fatal("rule replacement changed baseline", d)
	}
}

func TestTransferredRuleCannotCreateSummaryWaiver(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: true}
	m.Policy.Reviewers["passive"] = Reviewer{Login: "observer[bot]"}
	r := Rule{ID: "extra", Scope: Scope{Repo: p.Repo}, Reviewers: map[string]Selection{"passive": {Mode: "required", MustAnswer: true}}}
	var history bytes.Buffer
	s := New()
	for _, e := range []Event{
		{Import: &m},
		{RuleEdit: &RuleEdit{ID: r.ID, Set: &r}},
		{Pull: &p, Snapshot: true, Reviews: []Review{
			{Request: Request{p.Target, "bot"}, Result: "notice", Observed: base, Unbound: true, Notice: "summary plan", CommentID: 12, SummaryOnly: true},
			{Request: Request{p.Target, "passive"}, Result: "clean", Observed: base},
		}},
	} {
		e.At, e.Version = base.Add(time.Duration(s.Seq)*time.Second), JournalVersion
		if err := json.NewEncoder(&history).Encode(e); err != nil {
			t.Fatal(err)
		}
		apply(t, s, e)
	}
	replayed, err := Replay(&history)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []*State{s, replayed} {
		d := why(t, v, p.Target, v.Now, "review")
		if d.Reviewers[0].Mode != "required" || d.Reviewers[1].Status != "clean" {
			t.Fatal(d.Reviewers)
		}
	}
}

func TestTransferredRuleBusyWriter(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{At: base, Version: JournalVersion, Import: &m})
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
	edit := func(v *State) Event {
		d := Duration(time.Hour)
		return Event{Version: JournalVersion, At: v.Now, RuleEdit: &RuleEdit{ID: "slow", Set: &Rule{ID: "slow", Scope: Scope{Repo: p.Repo, PRs: []int{9}}, Deadline: &d}}}
	}
	req := Request{p.Target, "bot"}
	id := apply(t, s, Event{Version: JournalVersion, Reserve: &req})
	if s.Check(edit(s)) == nil {
		t.Fatal("edit raced a reserved delivery")
	}
	until := s.Now.Add(time.Minute)
	apply(t, s, Event{Version: JournalVersion, Delivery: &Delivery{Handoff: id, Status: "blocked", Reason: "try later", RetryAt: &until}})
	apply(t, s, edit(s))
	if s.NextCommand("bot", s.Now) != nil || s.NextCommand("bot", until) == nil {
		t.Fatal("unrelated edit changed retry timing")
	}
	grant := approvedReport(s, ReportGrant{Target: p.Target, Kind: "create", Actor: "owner", BodyDigest: reportHash("report")})
	apply(t, s, Event{Version: JournalVersion, Report: &grant})
	if s.Check(edit(s)) == nil {
		t.Fatal("orphaned a report")
	}
	stack, _, _, _, publication := propagationFixture(t)
	apply(t, stack, Event{Version: JournalVersion, Propagation: &publication})
	if stack.Check(edit(stack)) == nil {
		t.Fatal("orphaned a publication")
	}
}
