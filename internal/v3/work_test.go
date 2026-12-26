package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func fixPolicy() *Policy {
	return &Policy{Reviewers: map[string]Reviewer{"bot": {Model: "test"}}, Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
}

func TestReviewActivityOutlivesDeadline(t *testing.T) {
	for _, source := range []string{"github", "worker", "silent"} {
		t.Run(source, func(t *testing.T) {
			s := New()
			p := Pull{Target: Target{"example/app", 1, strings.Repeat("a", 40)}, ManagedHead: true, Merge: "ready"}
			apply(t, s, Event{At: base, Policy: fixPolicy()})
			apply(t, s, Event{Pull: &p, Snapshot: true})
			req := Request{p.Target, "bot"}
			running := Review{Request: req, Result: "running", Observed: s.Now}
			reviews := []Review{{Request: req, Unbound: true, Result: "findings", Observed: s.Now, Findings: []Finding{{ID: "f", Title: "other feedback"}}}}
			if source == "github" {
				reviews = append(reviews, running)
			} else {
				running.Handoff = apply(t, s, Event{Request: &req})
				if source == "worker" {
					running.Observed = s.Now
					apply(t, s, Event{Review: &running})
				}
			}
			apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: reviews})
			later := base.Add(time.Hour)
			d := why(t, s, p.Target, later, "fix")
			claim := Event{At: later, Work: &WorkEvent{Target: p.Target, Action: "claim", Runner: "t3", Host: "test"}}
			if d.Reviewers[0].Status != "timed_out" || d.AutofixBlocked == "" || s.Check(claim) == nil {
				t.Fatal("deadline authorized work despite an outstanding review", d)
			}
			if err := s.checkRecord(claim); err != nil {
				t.Fatal("cannot recover a previously issued claim", err)
			}
			if source == "github" {
				apply(t, s, Event{Resolve: &Resolution{p.Target, "f", "intentional"}})
				if err := s.checkRecord(Event{At: s.Now, Request: &req}); err != nil {
					t.Fatal("cannot recover a previously issued confirmation", err)
				}
				for i := 0; i < 2; i++ {
					d := why(t, s, p.Target, s.Now, "wait")
					if d.Reviewers[0].Status != "running" || len(s.PendingReviews()) != 1 || s.Next("bot", s.Now) != nil {
						t.Fatal("confirmation lost active review", d)
					}
					apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{running}})
				}
				answer := Review{Request: req, Result: "clean", Observed: s.Now}
				apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{running, answer}})
				why(t, s, p.Target, s.Now, "done")
			}
		})
	}
}

func TestFixOwnershipSurvivesLostHandoffs(t *testing.T) {
	s := New()
	var log bytes.Buffer
	add := func(e Event) uint64 {
		t.Helper()
		if e.At.IsZero() {
			e.At = s.Now.Add(time.Second)
		}
		if err := json.NewEncoder(&log).Encode(e); err != nil {
			t.Fatal(err)
		}
		return apply(t, s, e)
	}
	restart := func() {
		t.Helper()
		var err error
		if s, err = Replay(bytes.NewReader(log.Bytes())); err != nil {
			t.Fatal(err)
		}
	}
	p := Pull{Target: Target{"example/app", 2, strings.Repeat("a", 40)}, Stack: "3", Branch: "two", BaseHead: "one", BaseBranch: "main", DefaultBranch: "main", Merge: "fix", ManagedHead: true}
	q := p
	q.PR, q.Branch = 3, "three"
	add(Event{At: base, Policy: fixPolicy()})
	add(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: base}}})
	add(Event{Pull: &q, Snapshot: true})
	claim := WorkEvent{Target: p.Target, Action: "claim", Runner: "t3", Host: "linux"}
	send := func(e WorkEvent) uint64 { t.Helper(); return add(Event{Work: &e}) }
	reject := func(e WorkEvent) {
		t.Helper()
		if _, err := s.Apply(Event{At: s.Now, Work: &e}); err == nil {
			t.Fatalf("accepted %+v", e)
		}
	}
	reject(WorkEvent{Target: p.Target, Action: "claim", Host: claim.Host, Runner: "t3", Lease: Duration(ManualLease)})
	w := WorkEvent{Target: p.Target, Host: claim.Host, Receipt: send(claim)}
	reject(WorkEvent{Target: q.Target, Action: "claim", Host: "other", Runner: "manual"})
	reject(WorkEvent{Target: p.Target, Action: "heartbeat", Receipt: w.Receipt, Host: "other"})
	w.Action, w.ProjectID = "start", "p1"
	send(w)
	restart()
	reject(w)
	add(Event{At: s.Now.Add(WorkLease), Tick: true})
	if d := why(t, s, p.Target, s.Now, "blocked"); !d.Work.Expired || d.Work.Attempts != 0 {
		t.Fatal(d.Work)
	}
	reject(claim)
	w.Action, w.ProjectID, w.ThreadID = "bind", "", "mcp:fd44709f-ebb5"
	if old, now := s.Check(Event{At: s.Now, Version: 31, Work: &w}), s.Check(Event{At: s.Now, Version: JournalVersion, Work: &w}); old == nil || now != nil {
		t.Fatal("T3's own thread id: ", old, now)
	}
	for _, id := range []string{"", "-x", "mcp:a b", "a/b"} {
		bad := w
		if bad.ThreadID = id; s.Check(Event{At: s.Now, Version: JournalVersion, Work: &bad}) == nil {
			t.Fatalf("bound the thread %q", id)
		}
	}
	w.ThreadID = "thread-1"
	send(w)
	reject(w)
	w.Action, w.ThreadID = "question", ""
	send(w)
	restart()
	d := why(t, s, p.Target, s.Now, "blocked")
	if d.Work.ThreadID != "thread-1" || d.Work.Phase != "question" || d.Work.Attempts != 1 ||
		d.DecisionPacket == nil || d.DecisionPacket.Kind != "worker_question" {
		t.Fatal(d.Work)
	}
	if overdue := why(t, s, p.Target, s.Now.Add(WorkLease), "blocked"); !strings.Contains(overdue.Work.Next, "recover") ||
		overdue.DecisionPacket == nil || overdue.DecisionPacket.Kind != "reconcile_work" {
		t.Fatal(overdue.Work)
	}
	w.Action = "heartbeat"
	send(w)
	w.Action, w.Commit = "checkpoint", strings.Repeat("b", 40)
	send(w)
	p.Head = w.Commit
	add(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: s.Now}}})
	restart()
	if d := why(t, s, p.Target, s.Now, "blocked"); !d.Work.Pushed {
		t.Fatal("worker crashed after push", d.Work)
	}
	w.Action, w.Commit = "finished", ""
	send(w)
	reject(claim)
	p.Head = strings.Repeat("c", 40)
	add(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: s.Now}}})
	current := claim
	current.Target = p.Target
	reject(current)
	w.Action = "ack"
	send(w)
	if d := why(t, s, p.Target, s.Now, "fix"); !d.Work.Acknowledged || !d.Work.Pushed {
		t.Fatal(d.Work)
	}
	reject(claim)
	send(current)
}

func TestFixCancellationAndRetry(t *testing.T) {
	s := New()
	p := Pull{Target: Target{"example/app", 1, strings.Repeat("a", 40)}, ManagedHead: true, Merge: "fix"}
	apply(t, s, Event{At: base, Policy: fixPolicy()})
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: base}}})
	claim := WorkEvent{Target: p.Target, Action: "claim", Runner: "t3", Host: "machine"}
	send := func(e WorkEvent) uint64 { t.Helper(); return apply(t, s, Event{Work: &e}) }
	reject := func(e WorkEvent) {
		t.Helper()
		if s.Check(Event{At: s.Now, Work: &e}) == nil {
			t.Fatal("accepted", e)
		}
	}
	w := WorkEvent{Target: p.Target, Host: "machine", Receipt: send(claim), Action: "start", ProjectID: "project"}
	send(w)
	w.Action, w.ProjectID, w.ThreadID = "bind", "", "thread"
	send(w)
	w.Action, w.ThreadID = "cancel", ""
	heartbeat := s.Now
	send(w)
	if d := why(t, s, p.Target, heartbeat.Add(WorkLease), "blocked"); !d.Work.Expired || !d.Work.Updated.Equal(heartbeat) {
		t.Fatal("cancel renewed lease", d.Work)
	}
	w.Action = "ack"
	reject(w)
	reject(claim)
	if d := why(t, s, p.Target, s.Now, "blocked"); !d.Work.CancelRequested || d.Work.Phase != "running" {
		t.Fatal(d.Work)
	}
	dirty := true
	w.Action, w.Dirty, w.Commit = "checkpoint", &dirty, strings.Repeat("b", 40)
	send(w)
	p.Head = w.Commit
	apply(t, s, Event{Pull: &p, Snapshot: true})
	w.Action, w.Dirty, w.Commit = "canceled", nil, ""
	send(w)
	w.Action = "ack"
	reject(w)
	p.Head = claim.Head
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: s.Now}}})
	w.Reason = "saved the patch separately"
	send(w)
	reject(claim)
	claim.Retry = true
	send(claim)
	reject(w)
}

func TestRecheckBeforeFixLaunch(t *testing.T) {
	for _, change := range []string{"base", "closed", "draft", "behind", "permission", "pending", "unverified", "hold", "review"} {
		t.Run(change, func(t *testing.T) {
			s := New()
			p := Pull{Target: Target{"example/app", 1, strings.Repeat("a", 40)}, ManagedHead: true, Merge: "fix", BaseHead: "old"}
			apply(t, s, Event{At: base, Policy: fixPolicy()})
			apply(t, s, Event{Pull: &p, Snapshot: true})
			apply(t, s, Event{Review: &Review{Request: Request{p.Target, "bot"}, Result: "findings", Findings: []Finding{{ID: "f", Title: "issue"}}}})
			id := apply(t, s, Event{Work: &WorkEvent{Target: p.Target, Host: "worker", Action: "claim", Runner: "t3"}})
			e := Event{Pull: &p, Snapshot: true}
			switch change {
			case "base":
				p.BaseHead = "new"
			case "closed":
				p.Closed = true
			case "draft":
				p.Draft = true
			case "behind":
				p.Behind = true
			case "permission":
				p.ManagedHead = false
			case "pending":
				p.Checks = []Check{{Name: "test", State: "pending"}}
			case "unverified":
				e = Event{Invalidate: []Target{p.Target}}
			case "hold":
				e = Event{Hold: &Hold{Target: p.Target, Reason: "checking manually"}}
			case "review":
				e = Event{Review: &Review{Request: Request{p.Target, "bot"}, Result: "running"}}
			}
			apply(t, s, e)
			if _, err := s.Apply(Event{At: s.Now, Work: &WorkEvent{Target: p.Target, Host: "worker", Receipt: id, Action: "start", ProjectID: "project"}}); err == nil {
				t.Fatal("launched from stale claim")
			}
		})
	}
}

// Nobody can be asked about a pull request while somebody has it claimed. A
// session that pushed and came back hours later must not find its new commit
// blocked by a reviewer that was never asked.
func TestClaimDoesNotUseUpAReviewersTime(t *testing.T) {
	hour := Duration(time.Hour)
	for _, tc := range []struct {
		name    string
		version uint8
		action  TimeoutAction
		after   time.Duration
		want    string
	}{
		{"it ran out during the claim", 33, "", 5 * time.Hour, "review"},
		{"it has not run out", 33, "", 30 * time.Minute, "review"},
		{"an old journal", 32, "", 5 * time.Hour, "blocked"},
		{"a rule means the whole wait", 33, TimeoutHalt, 5 * time.Hour, "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			add := func(at time.Time, e Event) uint64 {
				t.Helper()
				e.At, e.Version = at, tc.version
				return apply(t, s, e)
			}
			policy := fixPolicy()
			policy.Rules[0].Deadline, policy.Rules[0].OnTimeout = &hour, tc.action
			policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: true}
			add(base, Event{Policy: policy})
			pushed := map[string]Pull{}
			for _, repo := range []string{"example/app", "example/other"} {
				p := Pull{Target: Target{repo, 1, strings.Repeat("a", 40)}, ManagedHead: true, Merge: "ready"}
				add(base, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "findings", Observed: base,
					Findings: []Finding{{ID: "f", Title: "check this", Head: p.Head}}}}})
				p.Head = strings.Repeat("c", 40)
				pushed[repo] = p
			}
			p := pushed["example/app"]
			old := p.Target
			old.Head = strings.Repeat("a", 40)
			receipt := add(base, Event{Work: &WorkEvent{Target: old, Action: "claim", Runner: "manual", Host: "test", Lease: Duration(ManualLease)}})
			for _, next := range pushed {
				add(base.Add(time.Minute), Event{Pull: &next, Snapshot: true})
			}
			back := base.Add(tc.after)
			clean := false
			add(back, Event{Work: &WorkEvent{Target: old, Action: "finished", Host: "test", Receipt: receipt, Commit: p.Head, Dirty: &clean}})
			add(back, Event{Work: &WorkEvent{Target: old, Action: "ack", Host: "test", Receipt: receipt}})
			d := why(t, s, p.Target, back, tc.want)
			if tc.want == "review" && tc.after > time.Duration(hour) && !d.Reviewers[0].Due(d.Deadline).Equal(back.Add(time.Duration(hour))) {
				t.Fatal("not a whole window", d.Reviewers[0])
			}
			if tc.after > time.Duration(hour) { // it was free to be asked all along
				why(t, s, pushed["example/other"].Target, back, "blocked")
			}
		})
	}
}
