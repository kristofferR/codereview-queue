package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A complete automatic fix on an older journal, followed by a clean review
// on the published parent. The child is waiting for that exact change.
func propagationFixture(t *testing.T) (*State, *bytes.Buffer, Pull, Pull, Propagation) {
	t.Helper()
	m, p := dispatchFixture()
	p.Stack, p.StackBase = "7", "main"
	old := p.Target
	fixed := strings.Repeat("c", 40)
	buf := new(bytes.Buffer)
	s := New()
	record := func(e Event) {
		t.Helper()
		e.At, e.Version = base.Add(time.Duration(s.Seq)*time.Second), 7
		if err := json.NewEncoder(buf).Encode(e); err != nil {
			t.Fatal(err)
		}
		apply(t, s, e)
	}
	record(Event{Import: &m})
	record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{old, "bot"}, Observed: base, Result: "findings",
		Findings: []Finding{{ID: "a", Title: "problem", Head: old.Head}}}}})
	record(Event{Work: &WorkEvent{Target: old, Host: "host", Runner: "t3", Action: "claim"}})
	action := func(e WorkEvent) {
		t.Helper()
		e.Target, e.Host, e.Receipt = old, "host", 3
		record(Event{Work: &e})
	}
	action(WorkEvent{Action: "start", ProjectID: "project"})
	action(WorkEvent{Action: "bind", ThreadID: "thread"})
	action(WorkEvent{Action: "finished", Commit: fixed})
	action(WorkEvent{Action: "begin_publish", Commit: fixed})
	p.Head = fixed
	record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Observed: s.Now.Add(time.Second), Result: "clean"}}})
	action(WorkEvent{Action: "ack", Reason: "exact push inspected"})
	child := p
	child.PR, child.Branch, child.Head = 2, "child", strings.Repeat("d", 40)
	child.BaseHead, child.BaseBranch, child.Behind, child.Merge = p.Head, p.Branch, true, "fix"
	record(Event{Pull: &child, Snapshot: true})
	plan, err := s.PlanStack(child.Target, s.Now)
	if err != nil {
		t.Fatal(err)
	}
	grant := StackGrant{StackPlan: plan, Commit: strings.Repeat("e", 40), Validator: strings.Repeat("f", 64)}
	return s, buf, p, child, Propagation{StackGrant: grant}
}

func TestPropagationRequiresExactRecordedBase(t *testing.T) {
	s, _, _, child, g := propagationFixture(t)
	child.RecordedBase = g.Base
	if s.Check(Event{Version: 9, At: s.Now, Pull: &child, Snapshot: true}) == nil {
		t.Error("recorded a new stack field in an older journal version")
	}
	apply(t, s, Event{Version: JournalVersion, At: s.Now, Pull: &child, Snapshot: true})
	if plan, err := s.PlanStack(child.Target, s.Now); err != nil || plan.Base != g.Base {
		t.Fatalf("exact published parent: %+v %v", plan, err)
	}
	s.Jobs[child.Key()].Rounds[child.Head].cancelled = s.Now
	if _, err := s.PlanStack(child.Target, s.Now); err == nil {
		t.Fatal("carries a fix into a round somebody cancelled")
	}
	s.Jobs[child.Key()].Rounds[child.Head].cancelled = time.Time{}
	child.RecordedBase = strings.Repeat("1", 40)
	apply(t, s, Event{Version: JournalVersion, At: s.Now, Pull: &child, Snapshot: true})
	if _, err := s.PlanStack(child.Target, s.Now); err == nil || !strings.Contains(err.Error(), "recorded base") {
		t.Fatalf("unrelated parent change: %v", err)
	}
}

func TestPropagationGrant(t *testing.T) {
	s, buf, parent, child, g := propagationFixture(t)
	record := func(e Event) uint64 {
		t.Helper()
		e.At, e.Version = s.Now.Add(time.Second), JournalVersion
		if err := json.NewEncoder(buf).Encode(e); err != nil {
			t.Fatal(err)
		}
		return apply(t, s, e)
	}
	if s.Check(Event{At: s.Now, Version: 7, Propagation: &g}) == nil {
		t.Fatal("old journal admitted a grant")
	}
	id := record(Event{Propagation: &g})
	g.Receipt = id
	check := func(s *State, e Event, at time.Time) {
		t.Helper()
		e.At, e.Version = at, JournalVersion
		if s.Check(e) == nil {
			t.Fatal("unexpected approval", e)
		}
	}
	expiry := s.Now.Add(PublishLease)
	check(s, Event{Propagation: &g}, s.Now)
	check(s, Event{Work: &WorkEvent{Target: child.Target, Host: "host", Action: "ack", Reason: "manual", Receipt: id}}, expiry)
	manual := g
	manual.Disposition = "inspected both refs, no push"
	check(s, Event{Propagation: &manual}, expiry.Add(-time.Second))
	partial, err := Replay(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if partial.workOwner(parent) == nil || partial.workOwner(child) == nil {
		t.Fatal("restart lost the stack reservation")
	}
	apply(t, partial, Event{Invalidate: []Target{child.Target}})
	check(partial, Event{Propagation: &g}, expiry)
	apply(t, partial, Event{Version: JournalVersion, At: expiry, Propagation: &manual})
	if partial.Jobs[child.Key()].VerifiedHead() || partial.workOwner(parent) != nil {
		t.Fatal("manual release must preserve invalidation and free the parent")
	}
	if _, err := partial.PlanStack(child.Target, expiry); err == nil {
		t.Fatal("manual reconciliation rearmed a spent grant")
	}
	updated := child
	updated.Head, updated.Behind, updated.Merge = g.Commit, false, "wait"
	record(Event{Pull: &updated, Snapshot: true})
	if !s.Jobs[updated.Key()].Work.Pushed || s.NextCommand("bot", expiry) != nil {
		t.Fatal("no review before confirmation, even if the lease expired")
	}
	other := g
	other.Validator = strings.Repeat("b", 64)
	check(s, Event{Propagation: &other}, s.Now)
	record(Event{Propagation: &g})
	if s.workOwner(parent) != nil || s.NextCommand("bot", s.Now) == nil {
		t.Fatal("did not release the exact published fix for review")
	}
	check(s, Event{Propagation: &g}, s.Now)
	record(Event{Pull: &child, Snapshot: true})
	replayed, err := Replay(buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replayed.PlanStack(child.Target, replayed.Now); err == nil {
		t.Fatal("rewind rearmed a spent child after replay")
	}
}

func TestPropagationRequiresCurrentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Pull, *Pull, *Work)
	}{
		{"wrong branch", func(_, c *Pull, _ *Work) { c.BaseBranch = "other" }},
		{"missing native base", func(p, c *Pull, _ *Work) { p.StackBase, c.StackBase = "", "" }},
		{"conflicting", func(_, c *Pull, _ *Work) { c.Conflict = true }},
		{"unresolved", func(_, c *Pull, _ *Work) { c.Threads = map[string]bool{"thread:a": false} }},
		{"unconfirmed", func(_, _ *Pull, w *Work) { w.Acknowledged = false }},
		{"manual", func(_, _ *Pull, w *Work) { w.Runner = "manual" }},
		{"missing publication", func(_, _ *Pull, w *Work) { w.PublishUntil = time.Time{} }},
		{"unverified parent", func(p, _ *Pull, _ *Work) { p.Merge = "wait" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, p, child, _ := propagationFixture(t)
			tc.change(&p, &child, s.Jobs[p.Key()].Work)
			apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Observed: s.Now, Result: "clean"}}})
			apply(t, s, Event{Pull: &child, Snapshot: true})
			if _, err := s.PlanStack(child.Target, s.Now); err == nil {
				t.Fatal("offered a stack update on ineligible evidence")
			}
		})
	}
	s, _, p, child, grant := propagationFixture(t)
	apply(t, s, Event{Hold: &Hold{Target: p.Target, Reason: "stop"}})
	if s.Check(Event{At: s.Now, Version: JournalVersion, Propagation: &grant}) == nil {
		t.Fatal("hold while validating was ignored")
	}
	apply(t, s, Event{Hold: &Hold{Target: p.Target, Release: true}})
	apply(t, s, Event{Pull: &child, Snapshot: true, Reviews: []Review{{Request: Request{child.Target, "bot"}, Observed: s.Now, Result: "running"}}})
	if _, err := s.PlanStack(child.Target, s.Now); err == nil {
		t.Fatal("offered a stack update while a reviewer was running")
	}
}

func TestPropagationLosesStackMembership(t *testing.T) {
	s, _, parent, child, grant := propagationFixture(t)
	grant.Receipt = apply(t, s, Event{Version: JournalVersion, Propagation: &grant})
	parent.Stack, parent.StackBase = "", ""
	apply(t, s, Event{Pull: &parent, Snapshot: true})
	child.Head = grant.Commit
	apply(t, s, Event{Pull: &child, Snapshot: true})
	if s.workOwner(parent) == nil || s.Check(Event{At: s.Now, Version: JournalVersion, Propagation: &grant}) == nil {
		t.Fatal("detaching the parent released the grant or authorized confirmation")
	}
	grant.Disposition = "verified changed stack manually"
	apply(t, s, Event{At: s.Now.Add(PublishLease), Version: JournalVersion, Propagation: &grant})
	if s.workOwner(parent) != nil || s.workOwner(child) != nil {
		t.Fatal("reconciled publication still holds a PR")
	}
	if !s.Jobs[parent.Key()].changed.Equal(s.Now) {
		t.Fatal("settling the grant left the parent looking untouched")
	}
	if w, status := s.Jobs[child.Key()].StackPublication(); status != "disposed" || w.Receipt != grant.Receipt {
		t.Fatal("missing operator disposition", status)
	}
}

func TestPropagationNextLayerNeedsReviewAndVerifiedPublication(t *testing.T) {
	for _, manual := range []bool{true, false} {
		s, _, parent, child, g := propagationFixture(t)
		previous := child
		previous.Head, previous.Behind, previous.Merge = g.Commit, false, "ready"
		early := Review{Request: Request{previous.Target, "bot"}, Result: "clean", Observed: s.Now}
		apply(t, s, Event{Pull: &previous, Snapshot: true, Reviews: []Review{early}})
		apply(t, s, Event{Pull: &child, Snapshot: true})
		plan, err := s.PlanStack(child.Target, s.Now)
		if err != nil {
			t.Fatal(err)
		}
		g.StackPlan = plan
		g.Receipt = apply(t, s, Event{Version: JournalVersion, Propagation: &g})
		grantedAt := s.Now
		old := child.Head
		child.Head, child.Behind, child.Merge = g.Commit, false, "ready"
		apply(t, s, Event{Pull: &child, Snapshot: true})
		if manual {
			g.Disposition = "manual inspection"
		}
		apply(t, s, Event{At: s.Now.Add(PublishLease), Version: JournalVersion, Propagation: &g})
		top := child
		top.PR, top.Head, top.Branch = 3, strings.Repeat("9", 40), "top"
		top.BaseBranch, top.BaseHead, top.Behind, top.Merge = child.Branch, child.Head, true, "fix"
		apply(t, s, Event{Pull: &top, Snapshot: true})
		if _, err := s.PlanStack(top.Target, s.Now); err == nil {
			t.Fatal("offered another publication before a review of the new head")
		}
		for _, at := range []time.Time{early.Observed, grantedAt.Add(500 * time.Millisecond)} {
			early.Observed = at
			apply(t, s, Event{Pull: &child, Snapshot: true, Reviews: []Review{early}})
			if _, err := s.PlanStack(top.Target, s.Now); err == nil {
				t.Fatal("reused a review predating the grant or in its timestamp second")
			}
		}
		apply(t, s, Event{Pull: &child, Snapshot: true, Reviews: []Review{early, {Request: Request{child.Target, "bot"}, Result: "clean", Observed: s.Now}}})
		plan, err = s.PlanStack(top.Target, s.Now)
		if manual {
			if err == nil {
				t.Fatal("treated a manual disposition as proof of a published fix")
			}
		} else if err != nil || plan.Parent != child.Target || plan.Base != old || plan.MergedHead != parent.Head ||
			plan.ParentReceipt != g.Receipt || plan.Runner != "t3" {
			t.Fatalf("wrong provenance for third layer: %+v %v", plan, err)
		}
	}
}

func TestPropagationNeedsFreshSummaryOrCheck(t *testing.T) {
	s, _, p, child, _ := propagationFixture(t)
	grant := s.Jobs[p.Key()].Work.PublishUntil.Add(-PublishLease)
	edited := Review{Request: Request{p.Target, "bot"}, Result: "clean", CommentID: 11,
		CommentCreatedAt: grant.Add(-time.Minute), Observed: s.Now}
	check := Review{Request: edited.Request, Result: "clean", CheckID: "check", Observed: s.Now}
	sameSecond := check
	sameSecond.CheckStartedAt = grant
	for _, old := range []Review{edited, sameSecond, check} {
		apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{old}})
		if _, err := s.PlanStack(child.Target, s.Now); err == nil {
			t.Fatal("evidence without a verified post-grant start enabled another layer", old)
		}
	}
	check.CheckStartedAt = grant.Add(time.Second)
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{check}})
	if _, err := s.PlanStack(child.Target, s.Now); err != nil {
		t.Fatal("lost a fresh completed check", err)
	}
	run := Review{Request: edited.Request, Result: "running", CommentID: edited.CommentID, Observed: s.Now}
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{run}})
	edited.Observed = s.Now
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{edited}})
	if _, err := s.PlanStack(child.Target, s.Now); err != nil {
		t.Fatal("lost the witnessed post-grant run on the same comment", err)
	}
}
