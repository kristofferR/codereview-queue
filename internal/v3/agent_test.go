package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestManualFindingAssignmentReplay(t *testing.T) {
	p := agentPull("ready")
	review := Review{Request: Request{p.Target, "bot"}, Result: "findings", Observed: base, Body: "Initial feedback",
		Findings: []Finding{{ID: "one", Title: "Check this", Head: p.Head}}}
	old, fix := strings.Repeat("c", 40), strings.Repeat("d", 40)
	clean := false
	events := []Event{
		{Policy: fixPolicy()},
		{Pull: &p, Snapshot: true, Reviews: []Review{review}},
		{Work: &WorkEvent{Target: p.Target, Action: "claim", Runner: "manual", Host: "mine"}},
		{Work: &WorkEvent{Target: p.Target, Action: "checkpoint", Receipt: 3, Host: "mine", Commit: old, Dirty: &clean}},
		{Version: JournalVersion, Work: &WorkEvent{Target: p.Target, Action: "heartbeat", Receipt: 3, Host: "mine", FixBase: old}},
		{Version: JournalVersion, Work: &WorkEvent{Target: p.Target, Action: "checkpoint", Receipt: 3, Host: "mine", Commit: fix, Dirty: &clean}},
	}
	var log bytes.Buffer
	for i, e := range events {
		e.At = base.Add(time.Duration(i) * time.Second)
		if err := json.NewEncoder(&log).Encode(e); err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			continue
		}
		s, err := Replay(bytes.NewReader(log.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		d, err := s.ManualDecision(p.Repo, p.PR, s.Now, "mine", 3)
		if err != nil || d.Work == nil || d.Work.Assigned != (i >= 4) || d.Work.CoversFindings != (i == 5) || len(d.Findings) != 1 {
			t.Fatalf("replay through record %d: work=%+v err=%v", i+1, d.Work, err)
		}
	}
}

func TestManualDecisionOnlyIgnoresExactActiveOwner(t *testing.T) {
	s := New()
	p := agentPull("fix")
	apply(t, s, Event{At: base, Policy: fixPolicy()})
	review := Review{Request: Request{p.Target, "bot"}, Result: "clean", Observed: s.Now}
	apply(t, s, Event{Pull: &p, Reviews: []Review{review}, Snapshot: true})
	receipt := apply(t, s, Event{Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "mine", Runner: "manual"}})
	check := func(host string, id uint64, at time.Time, want string) {
		t.Helper()
		d, err := s.ManualDecision(p.Repo, p.PR, at, host, id)
		if err != nil || d.Action != want || d.Work == nil || d.Work.Receipt != receipt {
			t.Fatalf("manual decision %q %d: want %s, got %s (%s), err %v", host, id, want, d.Action, d.Reason, err)
		}
	}
	check("mine", receipt, s.Now, "fix")
	check("mine", receipt+1, s.Now, "wait")
	check("other", receipt, s.Now, "wait")
	check("mine", receipt, s.Now.Add(WorkLease), "blocked")
	p.Merge = "ready"
	apply(t, s, Event{Pull: &p, Reviews: []Review{review}, Snapshot: true})
	check("mine", receipt, s.Now, "done")
	p.Branch = "renamed"
	apply(t, s, Event{Pull: &p, Reviews: []Review{review}, Snapshot: true})
	check("mine", receipt, s.Now, "blocked")
}

func TestAgentNeverPushesPastOutstandingHandoff(t *testing.T) {
	s := New()
	p := agentPull("ready")
	apply(t, s, Event{At: base, Policy: fixPolicy()})
	apply(t, s, Event{Pull: &p, Snapshot: true})
	if d, err := s.ManualDecision(p.Repo, p.PR, s.Now.Add(time.Hour), "", 0); err != nil || d.Action != "advance" {
		t.Fatalf("deadline without any local handoff: %s (%v)", d.Action, err)
	}
	req := Request{p.Target, "bot"}
	id := apply(t, s, Event{Request: &req})
	apply(t, s, Event{Review: &Review{Request: req, Handoff: id, Result: "running"}})
	if d, err := s.ManualDecision(p.Repo, p.PR, s.Now.Add(time.Hour), "", 0); err != nil || d.Action != "wait" {
		t.Fatalf("deadline hid a running worker: %s (%v)", d.Action, err)
	}
	review := Review{Request: req, Result: "clean", Observed: s.Now}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{review}})
	for _, at := range []time.Time{s.Now, s.Now.Add(time.Hour)} {
		d, err := s.ManualDecision(p.Repo, p.PR, at, "", 0)
		if err != nil || d.Action != "wait" {
			t.Fatalf("active review authorized manual work at %v: %q, %q, err %v", at, d.Action, d.Reason, err)
		}
	}
}

func agentPull(merge string) Pull {
	return Pull{Target: Target{"o/r", 1, strings.Repeat("a", 40)}, ManagedHead: true, Merge: merge, Branch: "topic",
		HeadRepo: "o/r", BaseHead: strings.Repeat("b", 40), BaseBranch: "main", DefaultBranch: "main"}
}
