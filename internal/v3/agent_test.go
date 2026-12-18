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

func TestUpgradeCarriedConfirmation(t *testing.T) {
	for _, tc := range []string{"carried", "separate reads", "missing proof", "mixed", "pending dismissal"} {
		t.Run(tc, func(t *testing.T) {
			p := agentPull("fix")
			req := Request{p.Target, "bot"}
			p.Prior = map[string]Witness{"bot": {Head: strings.Repeat("c", 40), Observed: base}}
			p.Threads = map[string]bool{"thread:a": false, "thread:b": false}
			carried := Review{Request: req, Result: "findings", Observed: base, Unbound: true,
				Findings: []Finding{{ID: "thread:a", Title: "carried"}, {ID: "thread:b", Title: "also carried"}}}
			observed := []Review{carried}
			if tc == "mixed" {
				observed[0].Findings = carried.Findings[:1]
				observed = append(observed, Review{Request: req, Result: "findings", Observed: base, Findings: carried.Findings[1:]})
			}
			if tc == "pending dismissal" {
				observed[0].Findings = append(observed[0].Findings, Finding{ID: "manual", Title: "dismissed"})
			}
			var log bytes.Buffer
			record := func(v uint8, n int, e Event) {
				e.Version, e.At = v, base.Add(time.Duration(n)*time.Minute)
				if err := json.NewEncoder(&log).Encode(e); err != nil {
					t.Fatal(err)
				}
			}
			replay := func() *State {
				s, err := Replay(bytes.NewReader(log.Bytes()))
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			record(2, 0, Event{Policy: fixPolicy()})
			record(2, 1, Event{Pull: &p, Snapshot: true, Reviews: observed})
			if tc == "pending dismissal" {
				record(2, 2, Event{Resolve: &Resolution{Target: p.Target, ID: "manual", Reason: "not applicable"}})
			}
			if tc == "separate reads" || tc == "missing proof" {
				p.Threads = map[string]bool{"thread:a": true, "thread:b": false}
				remaining := carried
				remaining.Findings = remaining.Findings[1:]
				record(2, 2, Event{Pull: &p, Snapshot: true, Reviews: []Review{remaining}})
			}
			p.Threads = map[string]bool{"thread:a": true, "thread:b": true}
			record(2, 3, Event{Pull: &p, Snapshot: true})
			p.PriorResolutions = map[string]string{"thread:a": "bot", "thread:b": "bot"}
			if tc == "missing proof" {
				delete(p.PriorResolutions, "thread:a")
			}
			reviews := []Review{
				{Request: req, CommentID: 44, CommentCreatedAt: base, DatedSummary: true, Result: "clean", Observed: base.Add(4 * time.Minute)},
				{Request: req, Unbound: true, Result: "findings", Observed: base.Add(5 * time.Minute), Findings: []Finding{{ID: "another", Title: "new feedback"}}},
			}
			record(3, 35, Event{Pull: &p, Snapshot: true, Reviews: reviews})
			record(3, 36, Event{Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "owner", Runner: "manual", FixBase: p.Head, Lease: Duration(ManualLease)}})
			receipt := replay().Seq
			dirty := false
			record(3, 37, Event{Work: &WorkEvent{Target: p.Target, Action: "checkpoint", Host: "owner", Receipt: receipt, Dirty: &dirty, Commit: strings.Repeat("d", 40)}})
			s := replay()
			check := func(want bool) {
				d, err := s.ManualDecision(p.Repo, p.PR, s.Now, "owner", receipt)
				if err != nil || d.Work == nil || !d.Work.CoversFindings || d.Work.Receipt != receipt || (d.Reviewers[0].AnsweredHead == p.Head) != want || d.ConfirmationAfter.IsZero() != want {
					t.Fatalf("unexpected receipt or review after replay: %+v err=%v", d, err)
				}
			}
			check(false) // Preserve old admissions through the last v3 record.
			event, changed := s.Observation(p, reviews)
			if tc != "carried" && tc != "separate reads" {
				record(JournalVersion, 38, Event{Pull: &p, Snapshot: true, Reviews: reviews})
				s = replay()
				check(false)
				return
			}
			if !changed || !event.Snapshot {
				t.Fatal("matching fresh proof was discarded")
			}
			record(JournalVersion, 38, event)
			s = replay()
			check(true)
			if s.Jobs[p.Key()].Rounds[p.Head].Started != base.Add(time.Minute) {
				t.Fatal("changed the original deadline")
			}
			if _, changed = s.Observation(p, reviews); changed {
				t.Fatal("repair must be idempotent")
			}
			record(JournalVersion, 39, Event{Pull: &p, Snapshot: true})
			s = replay()
			d, _ := s.ManualDecision(p.Repo, p.PR, s.Now, "owner", receipt)
			if d.Reviewers[0].AnsweredHead != "" {
				t.Fatal("withdrawing the review kept the verdict")
			}
		})
	}
}

func TestCarriedRepairPreservesReviewWork(t *testing.T) {
	for _, tc := range []string{
		"imported", "worker", "late worker", "replacement", "new dismissal", "intervening dismissal",
		"untimed dismissal", "untimed late dismissal", "untimed prior dismissal", "untimed cutoff dismissal",
	} {
		t.Run(tc, func(t *testing.T) {
			s := New()
			version := uint8(2)
			if strings.HasPrefix(tc, "untimed") {
				version = 1
			}
			p := agentPull("ready")
			req := Request{p.Target, "bot"}
			if tc == "imported" {
				m, _ := dispatchFixture()
				m.Jobs[p.Key()] = ImportedJob{Head: p.Head, Commands: []ImportedCommand{{ID: 7, Reviewer: "bot", Head: p.Head, At: base}}}
				apply(t, s, Event{Version: version, At: base, Import: &m})
			} else {
				apply(t, s, Event{Version: version, At: base, Policy: fixPolicy()})
			}
			apply(t, s, Event{Version: version, Pull: &p, Snapshot: true})
			var reply *Review
			if tc != "imported" && !strings.HasSuffix(tc, "dismissal") {
				id := apply(t, s, Event{Version: version, Request: &req})
				reply = &Review{Request: req, Handoff: id, Result: "clean"}
				if tc != "late worker" {
					apply(t, s, Event{Version: version, Review: reply})
				}
			}
			p.Threads = map[string]bool{"thread:old": false}
			old := Review{Request: req, Result: "findings", Observed: base, Unbound: true, Findings: []Finding{{ID: "thread:old", Title: "older issue"}}}
			apply(t, s, Event{Version: version, Pull: &p, Snapshot: true, Reviews: []Review{old}})
			p.Threads = map[string]bool{"thread:old": true}
			start := s.Now
			if version == 1 {
				apply(t, s, Event{Version: version, Pull: &p, Snapshot: true, At: start.Add(5250 * time.Millisecond)})
				if tc != "untimed dismissal" {
					start = s.Now.Add(time.Second)
					if tc == "untimed cutoff dismissal" {
						start = s.Now.Truncate(time.Second)
					}
					apply(t, s, Event{Version: version, Pull: &p, Snapshot: true, At: start.Add(3 * time.Second)})
				}
			} else {
				apply(t, s, Event{Version: version, Pull: &p, Snapshot: true, ReadStartedAt: start})
			}
			if tc == "late worker" {
				apply(t, s, Event{Version: version, Review: reply})
			}
			var reviews []Review
			var replacement uint64
			if tc == "replacement" {
				replacement = apply(t, s, Event{Version: 3, Request: &req})
				reviews = []Review{{Request: req, Result: "clean", CommentID: 17, CommentCreatedAt: start, Observed: s.Now.Add(time.Second)}}
			}
			if strings.HasSuffix(tc, "dismissal") {
				p.Threads = map[string]bool{"thread:old": true, "thread:new": true}
				reviews = []Review{{Request: req, Result: "findings", Observed: start, Findings: []Finding{{ID: "thread:new", Title: "fresh dismissal"}}}}
				if tc == "untimed cutoff dismissal" {
					// This answer still predates the newly discovered dismissal.
					reviews = append(reviews, Review{Request: req, Result: "clean", Observed: start.Add(time.Second)})
				}
				if tc == "intervening dismissal" {
					apply(t, s, Event{Version: 3, Pull: &p, Snapshot: true, Reviews: reviews})
				}
				if tc == "untimed prior dismissal" {
					apply(t, s, Event{Version: 1, Pull: &p, Snapshot: true, Reviews: reviews})
				}
			}
			p.Prior = map[string]Witness{"bot": {Head: strings.Repeat("c", 40), Observed: base}}
			p.PriorResolutions = map[string]string{"thread:old": "bot"}
			apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: reviews})
			switch tc {
			case "imported":
				if s.NextCommand("bot", s.Now) != nil || !s.Jobs[p.Key()].Rounds[p.Head].attempts["bot"].requested.Equal(base) {
					t.Fatal("offered duplicate of imported command")
				}
			case "replacement":
				if s.pending[replacement] != req || !s.Jobs[p.Key()].Rounds[p.Head].attempts["bot"].current.answered.IsZero() {
					t.Fatal("old answer settled replacement receipt")
				}
			case "new dismissal", "untimed late dismissal", "untimed prior dismissal", "untimed cutoff dismissal":
				if !why(t, s, p.Target, s.Now, "review").ConfirmationAfter.Equal(s.Now) {
					t.Fatal("missed new dismissal during the last read")
				}
			case "intervening dismissal", "untimed dismissal":
				if why(t, s, p.Target, s.Now, "review").ConfirmationAfter.IsZero() {
					t.Fatal("erased a confirmation after a genuine dismissal")
				}
			default:
				why(t, s, p.Target, s.Now, "done")
			}
		})
	}
}

func TestUpgradeCarriedRebuttal(t *testing.T) {
	for _, tc := range []string{"carried", "same head", "other reviewer"} {
		t.Run(tc, func(t *testing.T) {
			s := New()
			p := agentPull("ready")
			policy := fixPolicy()
			policy.Reviewers["other"] = Reviewer{Model: "another"}
			apply(t, s, Event{Version: 1, At: base, Policy: policy})
			old := p.Head
			p.Threads = map[string]bool{"thread:old": true}
			reply := Review{Request: Request{p.Target, "bot"}, Unbound: true, Result: "findings", Observed: base, Findings: []Finding{{ID: "thread-reply:old", Title: "disputed"}}}
			apply(t, s, Event{Version: 1, Pull: &p, Snapshot: true, Reviews: []Review{reply}})
			if tc != "same head" {
				p.Head = strings.Repeat("c", 40)
				p.Threads = nil
				apply(t, s, Event{Version: 1, Pull: &p, Snapshot: true})
			}
			p.Threads = map[string]bool{"thread:old": true}
			apply(t, s, Event{Version: 1, Pull: &p, Snapshot: true})
			name := "bot"
			if tc == "other reviewer" {
				name = "other"
			}
			if tc == "same head" {
				old = strings.Repeat("d", 40)
			}
			p.Prior = map[string]Witness{name: {Head: old, Observed: base}}
			p.PriorResolutions = map[string]string{"thread:old": name}
			review := Review{Request: Request{p.Target, "bot"}, Result: "clean", Observed: base}
			apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{review}})
			if tc == "carried" {
				why(t, s, p.Target, s.Now, "done")
			} else {
				why(t, s, p.Target, s.Now, "review")
			}
		})
	}
}
