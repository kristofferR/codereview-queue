package v3

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestManualDeadlineFallback(t *testing.T) {
	m, p := dispatchFixture()
	hour, temporary, proposed := Duration(time.Hour), Duration(15*time.Minute), Duration(20*time.Minute)
	expires := base.Add(10 * time.Minute)
	m.Policy.Rules[0].Deadline = &hour
	m.Policy.Rules = append(m.Policy.Rules, Rule{ID: "quick", Scope: Scope{Repo: p.Repo}, Deadline: &temporary, Expires: &expires})
	next := &Rule{ID: "slower", Scope: Scope{Repo: p.Repo}, Deadline: &proposed}
	if m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("permanent edit shortened the deadline after the temporary rule expired")
	}
	next.Deadline = &hour
	if !m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("extension covering both windows rejected")
	}
	off := Duration(0)
	m.Policy.Rules = append(m.Policy.Rules, Rule{ID: "release", Scope: Scope{Repo: p.Repo, Label: "release"}, Deadline: &off})
	if m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("adding a label could now shorten an unlimited deadline")
	}
	m.Policy.Rules[2].Scope.PRs = []int{p.PR + 1}
	if !m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("a rule for a different PR blocked the extension")
	}
	// Both rules match exactly the same label. The unlimited one
	// cannot take effect until the later one expires.
	m.Policy.Rules[2].Scope.PRs = nil
	m.Policy.Rules = append(m.Policy.Rules, Rule{ID: "override", Scope: Scope{Repo: p.Repo, Label: "Release"}, Deadline: &temporary})
	if !m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("a permanently shadowed deadline blocked the extension")
	}
	m.Policy.Rules[3].Expires = &expires
	if m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("unlimited fallback after a temporary label rule was ignored")
	}
	p.Author = "first"
	m.Policy.Rules = append(m.Policy.Rules, Rule{ID: "author", Scope: Scope{Repo: p.Repo, Author: p.Author}, Deadline: &temporary})
	next.Deadline = &proposed
	if m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("a login change could shorten the default window")
	}
	next.Deadline = &hour
	m.Policy.Rules[2].Scope.Author = "second"
	if m.Policy.preservesManualDeadline(next, p, base) {
		t.Fatal("a login and label change could shorten an unlimited window")
	}
}

func TestExtendDeadlineDuringManualFix(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: true}
	queued, fixing := p, p
	queued.PR, fixing.PR = 2, 3
	req := Request{p.Target, "bot"}
	review := Review{Request: Request{fixing.Target, "bot"}, Result: "findings", Observed: base,
		Findings: []Finding{{ID: "one", Title: "Check this", Head: fixing.Head}}}
	s := New()
	var log bytes.Buffer
	record := func(e Event) {
		t.Helper()
		if err := json.NewEncoder(&log).Encode(e); err != nil {
			t.Fatal(err)
		}
		apply(t, s, e)
	}
	clean := false
	for i, e := range []Event{
		{Import: &m}, {Pull: &p, Snapshot: true}, {Pull: &queued, Snapshot: true},
		{Reserve: &req},
		{Delivery: &Delivery{Status: "posted", Handoff: 4, CommentID: 17, CreatedAt: base.Add(4 * time.Second), Actor: "operator"}},
		{Pull: &p, Snapshot: true, Reviews: []Review{{Request: req, Result: "running", Observed: base.Add(5 * time.Second)}}},
		{Pull: &fixing, Snapshot: true, Reviews: []Review{review}},
		{Work: &WorkEvent{Target: fixing.Target, Action: "claim", Runner: "manual", Host: "mine", FixBase: fixing.Head, Lease: Duration(ManualLease)}},
		{Work: &WorkEvent{Target: fixing.Target, Action: "checkpoint", Host: "mine", Receipt: 8, Commit: strings.Repeat("c", 40), Dirty: &clean}},
	} {
		e.At, e.Version = base.Add(time.Duration(i)*time.Second), 6
		record(e)
	}
	now := base.Add(31 * time.Minute)
	why(t, s, p.Target, now, "blocked")
	why(t, s, queued.Target, now, "blocked")
	before := *s.Jobs[fixing.Key()].Work
	shorter, longer, off := Duration(time.Minute), Duration(time.Hour), Duration(0)
	r := Rule{ID: "slower", Scope: Scope{Repo: p.Repo}, Deadline: &longer}
	edit := func(r Rule) Event {
		return Event{At: now, Version: JournalVersion, RuleEdit: &RuleEdit{ID: r.ID, Set: &r}}
	}
	old := edit(r)
	old.Version = 14
	tight, mixed, cleared, scoped := r, r, r, r
	tight.Deadline, mixed.Reviewers, cleared.Deadline = &shorter, m.Policy.Rules[0].Reviewers, &off
	scoped.Scope.PRs = []int{p.PR, queued.PR}
	preUnlimited := edit(cleared)
	preUnlimited.Version = 15
	preFleet := edit(mixed)
	preFleet.Version = 18
	for _, e := range []Event{old, edit(tight), preFleet, preUnlimited} {
		if err := s.Check(e); err == nil || !strings.Contains(err.Error(), "settle work receipt") {
			t.Fatalf("expected active receipt to prevent edit, got %v", err)
		}
	}
	if err := s.Check(edit(mixed)); err == nil || !strings.Contains(err.Error(), "fleet record") {
		t.Fatalf("expected the fleet record to own requirements, got %v", err)
	}
	if err := s.Check(edit(cleared)); err != nil {
		t.Fatal("disabling the deadline shortened an active owner's window", err)
	}
	if err := s.Check(edit(scoped)); err != nil {
		t.Fatal("unrelated manual claim blocked scoped extension", err)
	}
	claim := s.Jobs[fixing.Key()].Work
	claim.Runner = "codex"
	if err := s.Check(edit(scoped)); err == nil {
		t.Fatal("automated work must still block policy changes")
	}
	claim.Runner = "manual"
	record(edit(r))
	replayed, err := Replay(&log)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []*State{s, replayed} {
		before.PolicyRevision = state.PolicyRevision
		if !reflect.DeepEqual(&before, state.Jobs[fixing.Key()].Work) {
			t.Fatal("manual checkpoint, lease or assignment changed")
		}
		d, err := state.ManualDecision(fixing.Repo, fixing.PR, now, "mine", 8)
		if err != nil || d.Action != "fix" || d.Work == nil || !d.Work.CoversFindings {
			t.Fatalf("lost manual ownership: %+v, %v", d, err)
		}
		wait := why(t, state, p.Target, now, "wait")
		if wait.Reviewers[0].Status != "running" || wait.Deadline == nil || !wait.Deadline.Equal(base.Add(time.Hour+time.Second)) || len(state.PendingReviews()) != 1 {
			t.Fatal("lost original review or reset its start time")
		}
		if c := state.NextCommand("bot", now); c == nil || c.PR != queued.PR {
			t.Fatal("expected only the unsent request to be eligible", c)
		}
	}
}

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

// Journals before version 19 kept the transfer as a floor that a live rule
// could raise but not lower. Replay must still enforce it.
func TestTransferredRulePermissions(t *testing.T) {
	const JournalVersion = 18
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
	const JournalVersion = 18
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
	m.Policy.Rules[0].RetryChecks = []CheckRef{{AppSlug: "github-actions", Name: "build"}}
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
	p.Merge, p.Checks = "fix", []Check{{AppSlug: "github-actions", Name: "build", State: "fail", ID: "CR_1"}}
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
	grant := approvedReport(s, ReportGrant{Target: p.Target, Kind: "rerun", Actor: "owner", Rule: "gate", CheckName: "build", CheckID: "CR_1", RunID: 8, JobID: 13, Attempt: 2})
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
