package v3

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

var base = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

func TestReviewerActivityWindowReplay(t *testing.T) {
	prefix := `{"version":10,"at":"2026-12-11T00:00:00Z","policy":{"reviewers":{},"rules":[]}}` + "\n"
	entry := `{"version":11,"at":"2026-12-11T00:00:01Z","policy":{"reviewers":{"audit":{"login":"audit[bot]","oss":{"pushed_within":"720h"}}},"rules":[]}}`
	s, err := Replay(strings.NewReader(prefix + entry))
	if err != nil || s.Policy.Reviewers["audit"].OSS.PushedWithin != Duration(720*time.Hour) {
		t.Fatal("upgrade did not retain activity rule", err)
	}
	if _, err := Replay(strings.NewReader(strings.Replace(entry, `"version":11`, `"version":10`, 1))); err == nil {
		t.Fatal("accepted activity rule under older journal format")
	}
}

// apply records an event in its written form, as the journal does, and checks
// that a snapshot of the result loses nothing.
func apply(t *testing.T, s *State, e Event) uint64 {
	t.Helper()
	if e.At.IsZero() {
		e.At = s.Now.Add(time.Second)
	}
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var record Event
	if err := Decode(data, &record); err != nil {
		t.Fatal(err)
	}
	seq, err := s.Apply(record)
	if err != nil {
		t.Fatal(err)
	}
	restored(t, s)
	return seq
}

func example(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../examples/v3/" + file)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func why(t *testing.T, s *State, p Target, now time.Time, want string) Decision {
	t.Helper()
	d, err := s.Why(p.Repo, p.PR, now)
	if err != nil || d.Action != want {
		t.Fatalf("want %s, got %+v (%v)", want, d, err)
	}
	return d
}

func TestQuotaReplayRetainsPriorityAndBlocksOnlyOneReviewer(t *testing.T) {
	s, err := Replay(bytes.NewReader(example(t, "quota.jsonl")))
	if err != nil {
		t.Fatal(err)
	}
	p := s.Jobs["example/app#12"].Pull.Target
	d := why(t, s, p, s.Now, "wait")
	resumed := Review{Request: Request{p, "metered"}, Handoff: 5, Result: "running"}
	if _, err := s.Apply(Event{At: s.Now, Review: &resumed}); err == nil {
		t.Fatal("a retrying worker reclaimed a released slot")
	}
	until := s.Now.Add(30 * time.Second)
	if d.RecheckAt == nil || !d.RecheckAt.Equal(until) ||
		s.Next("metered", until.Add(-time.Nanosecond)) != nil || s.Next("parallel", s.Now) == nil {
		t.Fatalf("lost account window or gated a free reviewer: %+v", d)
	}
	work := s.Next("metered", until)
	if work == nil || work.Target != p {
		t.Fatalf("lost priority over earlier queue entry: %+v", work)
	}
	apply(t, s, Event{At: until, Request: &work.Request})
	retry := s.Jobs[p.Key()].History[0]
	retry.Observed = time.Time{}
	apply(t, s, Event{At: until, Review: &retry})
	if len(s.Jobs[p.Key()].History) != 1 {
		t.Fatal("redelivery after replacement duplicated an earlier retry")
	}
	if s.Next("metered", until.Add(time.Minute)) != nil {
		t.Fatal("grant ignored the live slot")
	}
	// A redelivered response from the earlier attempt cannot authorize another fire.
	stale := Review{Request: work.Request, Handoff: 5, Result: "clean"}
	if _, err := s.Apply(Event{At: until, Review: &stale}); err == nil {
		t.Fatal("accepted an old worker's response")
	}
	stale.Handoff = 0
	if _, err := s.Apply(Event{At: until, Review: &stale}); err == nil {
		t.Fatal("missing receipt bypassed stale worker check")
	}
	stale.Result, stale.Observed, stale.RetryAt = "retry", until.Add(-time.Minute), &until
	pull := s.Jobs[p.Key()].Pull
	apply(t, s, Event{Pull: &pull, Snapshot: true, Reviews: []Review{stale}})
	if s.Next("metered", until.Add(time.Minute)) != nil {
		t.Fatal("an outdated retry released the current request")
	}
}

func TestReplayWaiterExitAndLateFindings(t *testing.T) {
	lines := bytes.SplitAfter(example(t, "late.jsonl"), []byte("\n"))
	p := Target{"example/app", 14, "ac2019a"}
	for n, want := range map[int]string{2: "review", 3: "wait", 4: "review", 5: "wait", 6: "advance", 7: "review", 8: "fix"} {
		s, err := Replay(bytes.NewReader(bytes.Join(lines[:n], nil)))
		if err != nil {
			t.Fatal(err)
		}
		d := why(t, s, p, s.Now, want)
		if n == 3 && (s.Next("first", s.Now) != nil || s.Next("second", s.Now) != nil) {
			t.Fatal("restart duplicated a handoff or skipped the first stage")
		}
		if n == 6 && d.Reviewers[1].Status != "timed_out" {
			t.Fatal("timeout was presented as an answer")
		}
		if n == 8 && (d.Pull.Head == p.Head || len(d.Findings) != 1 || s.Next("first", s.Now) != nil) {
			t.Fatal("late finding did not block the new head")
		}
	}
}

func TestDecisionAdviceFollowsTheCurrentGate(t *testing.T) {
	for _, mandatory := range []bool{false, true} {
		s, p := New(), Pull{Target: Target{"example/app", 1, "abc1234"}, Merge: "ready"}
		policy := fixPolicy()
		policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: mandatory}
		policy.Reviewers["extra"] = Reviewer{Model: "other"}
		policy.Rules[0].Reviewers["extra"] = Selection{Mode: "optional"}
		apply(t, s, Event{At: base, Policy: policy})
		apply(t, s, Event{Pull: &p, Snapshot: true})
		d := why(t, s, p.Target, s.Now, "review")
		if d.DecisionPacket != nil || len(d.AdvisoryLabels) > 0 {
			t.Fatal("routine review requested a ruling", d)
		}
		now := *d.Deadline
		action, kind := "advance", "incomplete_round"
		if mandatory {
			action, kind = "blocked", "mandatory_timeout"
		}
		d = why(t, s, p.Target, now, action)
		if q := d.DecisionPacket; q == nil || q.Kind != kind || !slices.Equal(q.Reviewers, []string{"bot"}) ||
			len(q.Options) < 2 || !slices.Equal(d.AdvisoryLabels, []string{"crq:decision-needed"}) {
			t.Fatal(d)
		}
		// A recovered answer keeps its completion time. An agent with
		// local work must never treat a suggested label as a push grant.
		apply(t, s, Event{At: now, Pull: &p, Snapshot: true, Reviews: []Review{{
			Request: Request{p.Target, "bot"}, Result: "clean", Observed: now.Add(-time.Second),
		}}})
		d = s.Decisions(now)[0]
		if d.Action != "done" || d.DecisionPacket != nil || !slices.Equal(d.AdvisoryLabels, []string{"crq:ready"}) {
			t.Fatal(d)
		}
		local, err := s.ManualDecision(p.Repo, p.PR, now, "host", 0)
		if err != nil || len(local.AdvisoryLabels) > 0 || local.DecisionPacket != nil {
			t.Fatal(local, err)
		}
	}
}

func TestScopesExpirationAndBudgets(t *testing.T) {
	var policy Policy
	if err := Decode(example(t, "policy.json"), &policy); err != nil {
		t.Fatal(err)
	}
	deadline := Duration(0)
	cost := int64(10)
	expires := base.Add(2 * time.Hour)
	policy.Rules = append(policy.Rules, Rule{
		ID: "docs", Expires: &expires, Deadline: &deadline, BudgetCents: &cost,
		Scope:     Scope{Repo: "example/app", PRs: []int{12, 14}, Author: "Sam", Label: "DOCS", Stack: "24"},
		Reviewers: map[string]Selection{"local": {Mode: "off"}, "specialist": {Mode: "required"}},
	})
	s := New()
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 12, "head1"}, Author: "sam", Labels: []string{"docs"}, Stack: "24", Branch: "release/v3", BaseBranch: "main", DefaultBranch: "main", BaseHead: "base"}
	apply(t, s, Event{Pull: &p})
	d := why(t, s, p.Target, s.Now, "review")
	if !slices.Equal(d.MatchedRules, []string{"default", "release", "stack-cap", "docs"}) ||
		d.Deadline != nil || len(d.Reviewers) != 1 || d.Reviewers[0].Name != "specialist" || d.Reviewers[0].Stage != 0 {
		t.Fatalf("overrides: %+v", d)
	}
	req := s.Next("specialist", s.Now)
	receipt := apply(t, s, Event{Request: &req.Request})
	apply(t, s, Event{Review: &Review{Request: req.Request, Handoff: receipt, Result: "clean"}})
	p.PR = 14
	apply(t, s, Event{Pull: &p})
	d = why(t, s, p.Target, s.Now, "blocked")
	if d.Reviewers[0].Status != "budget" || s.Usage["docs"] != 10 || s.Usage["stack-cap"] != 10 {
		t.Fatalf("spent a shared budget twice: %+v", d)
	}
	p.PR = 13
	apply(t, s, Event{Pull: &p})
	if d = why(t, s, p.Target, s.Now, "review"); len(d.Reviewers) != 2 || d.Reviewers[1].Status != "waiting" {
		t.Fatal("PR scope leaked")
	}
	p.PR = 14
	if d = why(t, s, p.Target, expires, "blocked"); d.Reviewers[1].Status != "timed_out" || d.Reviewers[1].Rule != "release" {
		t.Fatal("expired exemption still applies")
	}
}

func TestAtomicObservationAndGate(t *testing.T) {
	p := Pull{Target: Target{"example/repo", 1, "abc"}, Public: true, Stars: 250, License: "MIT"}
	policy := Policy{Reviewers: map[string]Reviewer{
		"required": {Model: "m"},
		"bonus":    {Login: "bonus[bot]", OSS: &Eligibility{Stars: 200, Licenses: []string{"MIT"}}},
	}, Rules: []Rule{{ID: "r", Reviewers: map[string]Selection{"required": {Mode: "required"}}}}}
	s := New()
	apply(t, s, Event{At: base, Policy: &policy})
	obs := Event{At: base.Add(time.Second), Pull: &p, Reviews: []Review{{Request: Request{Target: p.Target, Reviewer: "required"}, Result: "clean"}}}
	obs.Reviews[0].Head = "old"
	if _, err := s.Apply(obs); err == nil || len(s.Jobs) != 0 || s.Seq != 1 {
		t.Fatal("invalid batch partly applied")
	}
	obs.Reviews[0].Head = p.Head
	apply(t, s, obs)
	if s.Next("required", s.Now) != nil {
		t.Fatal("clean head was offered")
	}
	d := why(t, s, p.Target, s.Now, "wait")
	if !slices.Equal(d.Suggestions, []string{"bonus"}) || len(d.Reviewers) != 1 {
		t.Fatal("suggestion changed selection")
	}
	for _, gate := range []struct{ merge, want string }{{"fix", "fix"}, {"blocked", "blocked"}, {"ready", "done"}} {
		p.Merge = gate.merge
		apply(t, s, Event{Pull: &p})
		why(t, s, p.Target, s.Now, gate.want)
	}
}

func TestInvalidInputFailsClosed(t *testing.T) {
	for _, in := range []string{
		`{"tick":true,"pull":{} }`,
		`{"tick":true,"typo":1}`,
		`{"tick":true}{}`,
		`{"policy":{"rules":[{"id":"all","scope":{"pr":[12]},"deadline":"1s"}]}}`,
		`{"policy":{"rules":[{"id":"all","scope":{"prs":[12]},"deadline":"1s"}]}}`,
		`{"policy":{"rules":[{"id":"all","scope":{"branch":"["},"deadline":"1s"}]}}`,
		`{"policy":{"rules":[{"id":"all","deadline":"-1s"}]}}`,
		`{"policy":{"rules":[{"id":"all","reviewers":{"missing":{"mode":"required"}}}]}}`,
		`{"policy":{"reviewers":{"a":{"login":"test"},"b":{"login":"TEST"}}}}`,
	} {
		var e Event
		if err := Decode([]byte(in), &e); err == nil {
			e.At = base
			if _, err := New().Apply(e); err == nil {
				t.Errorf("accepted %s", in)
			}
		}
	}
	at, _ := json.Marshal(Event{At: base, Tick: true})
	if _, err := Replay(strings.NewReader(string(at) + "\n{}")); err == nil || !strings.Contains(err.Error(), "record 2") {
		t.Fatalf("unhelpful replay error: %v", err)
	}
}

func TestStaleAndWithdrawnEvidenceReplay(t *testing.T) {
	lines := bytes.SplitAfter(example(t, "stale.jsonl"), []byte("\n"))
	for i, want := range []string{"fix", "review", "review", "wait", "fix", "review", "wait", "review", "fix"} {
		s, err := Replay(bytes.NewReader(bytes.Join(lines[:i+2], nil)))
		if err != nil {
			t.Fatal(err)
		}
		p := s.Jobs["example/app#12"]
		d := why(t, s, p.Pull.Target, s.Now, want)
		if (s.Next("first", s.Now) != nil) != (want == "review") {
			t.Fatalf("incorrect admission after record %d", i+2)
		}
		if i == 8 && (len(d.Findings) != 1 || d.Findings[0].ID != "thread:12" || len(p.History) != 4) {
			t.Fatalf("reopened thread lost or archive duplicated: %v, %d", d.Findings, len(p.History))
		}
	}
}

func TestClockStartsOnEnrollmentAndKeepsTimelyAnswer(t *testing.T) {
	s := New()
	p := Pull{Target: Target{"example/app", 1, "aa"}, Draft: true, Merge: "ready"}
	apply(t, s, Event{At: base, Pull: &p})
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m", Slots: 1}}, Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base.Add(time.Hour), Policy: &policy})
	p.Draft = false
	start := base.Add(24 * time.Hour)
	apply(t, s, Event{At: start, Pull: &p})
	d := why(t, s, p.Target, start, "review")
	if d.Deadline == nil || !d.Deadline.Equal(start.Add(30*time.Minute)) {
		t.Fatalf("bad deadline %v", d.Deadline)
	}
	req := s.Next("bot", start)
	receipt := apply(t, s, Event{Request: &req.Request})
	apply(t, s, Event{Review: &Review{Request: req.Request, Result: "clean", Handoff: receipt}})
	apply(t, s, Event{At: d.Deadline.Add(time.Minute), Review: &Review{Request: req.Request, Handoff: receipt, Result: "clean", Body: "Updated summary"}})
	why(t, s, p.Target, s.Now, "done")
	// A new external observation can supersede the worker. The released
	// receipt itself cannot restart a review.
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: req.Request, Observed: s.Now.Add(time.Second), Result: "running"}}})
	why(t, s, p.Target, s.Now, "advance")
}

func TestReceiptReplay(t *testing.T) {
	start := base.Add(2 * time.Hour)
	end := start.Add(30 * time.Minute)
	want := []string{"", "", "blocked", "blocked", "review", "wait", "fix", "fix", "review", "review", "fix"}
	s, err := ReplayEach(bytes.NewReader(example(t, "receipts.jsonl")), func(s *State) error {
		if s.Seq < 2 {
			return nil
		}
		j := s.Jobs["example/app#1"]
		d := why(t, s, j.Pull.Target, s.Now, want[s.Seq])
		switch s.Seq {
		case 2:
			if d.Deadline != nil || d.RecheckAt == nil || !d.RecheckAt.Equal(start) {
				t.Fatalf("inactive deadline: %+v", d)
			}
		case 4, 5:
			if !d.StartedAt.Equal(start) || d.Deadline == nil || !d.Deadline.Equal(end) {
				t.Fatalf("wrong deadline after skip expired: %+v", d)
			}
			if s.Seq == 5 && !s.inFlight[Request{j.Pull.Target, "bot"}].Equal(end) {
				t.Fatal("slot expiration disagrees with the decision")
			}
		case 7:
			if len(d.Findings) != 1 || d.Findings[0].Head != "new" {
				t.Fatal("old evidence displaced the live finding")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Seq != 10 || len(s.Jobs["example/app#1"].History) != 2 {
		t.Fatal("missing record or duplicate worker receipt")
	}
}

func TestSnapshotWithdrawalKeepsOnlyWorkerTiming(t *testing.T) {
	for _, timelyWorker := range []bool{false, true} {
		s := New()
		policy := Policy{Reviewers: map[string]Reviewer{"bot": {Login: "one[bot]", Command: "review"}},
			Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
		apply(t, s, Event{At: base, Policy: &policy})
		p := Pull{Target: Target{"example/app", 1, "head"}, Merge: "ready"}
		apply(t, s, Event{Pull: &p})
		req := s.Next("bot", s.Now)
		receipt := apply(t, s, Event{Request: &req.Request})
		early, late := base.Add(10*time.Minute), base.Add(40*time.Minute)
		worker := Review{Request: req.Request, Handoff: receipt, Observed: late, Result: "clean"}
		external := Review{Request: req.Request, Observed: early, Result: "clean"}
		want := "advance"
		if timelyWorker {
			worker.Observed, external.Observed, want = early, late, "done"
		}
		apply(t, s, Event{At: late, Pull: &p, Snapshot: true, Reviews: []Review{external}})
		apply(t, s, Event{Review: &worker})
		why(t, s, p.Target, s.Now, "done")
		apply(t, s, Event{Pull: &p, Snapshot: true})
		why(t, s, p.Target, s.Now, want)
	}
}

func TestReplacementOrdersWorkerAndGitHubEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, worker, want string
	}{
		{"run between answers", "clean", "advance"},
		{"earlier approval predates worker", "running", "wait"},
		{"retry survives dismissal", "retry", "review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			policy := Policy{Reviewers: map[string]Reviewer{"bot": {Login: "one[bot]", Command: "review"}},
				Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
			apply(t, s, Event{At: base, Policy: &policy})
			p := Pull{Target: Target{"example/app", 1, "head"}, Merge: "ready"}
			apply(t, s, Event{Pull: &p})
			req := s.Next("bot", s.Now)
			receipt := apply(t, s, Event{Request: &req.Request})
			at := func(minute int) time.Time { return base.Add(time.Duration(minute) * time.Minute) }
			first := Review{Request: req.Request, Observed: at(15), Result: "clean"}
			report := Review{Request: req.Request, Handoff: receipt, Result: tc.worker}
			reset := at(22)
			if tc.worker == "retry" {
				report.RetryAt = &reset
			}
			apply(t, s, Event{At: at(20), Review: &report})
			var replacement []Review
			if tc.worker == "clean" {
				first.Result, first.Observed = "running", at(29)
				replacement = []Review{first}
				apply(t, s, Event{At: at(29), Pull: &p, Snapshot: true, Reviews: replacement})
				report.Body = "edited"
				apply(t, s, Event{At: at(40), Review: &report})
				why(t, s, p.Target, s.Now, "advance")
			} else {
				late := Review{Request: req.Request, Observed: at(26), Result: "clean"}
				if tc.worker == "running" {
					replacement = []Review{first}
				}
				apply(t, s, Event{At: at(26), Pull: &p, Snapshot: true, Reviews: append(replacement, late)})
				why(t, s, p.Target, s.Now, "done")
			}
			apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: replacement})
			why(t, s, p.Target, s.Now, tc.want)
			if _, held := s.inFlight[req.Request]; held != (tc.worker == "running") {
				t.Fatalf("unexpected slot after replacement: %t", held)
			}
		})
	}
}

func TestSupersededHandoffKeepsSlotUntilReplyOrDeadline(t *testing.T) {
	s := New()
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m", Slots: 1}}, Rules: []Rule{{ID: "rule", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 1, "old"}}
	apply(t, s, Event{Pull: &p})
	req := s.Next("bot", s.Now)
	receipt := apply(t, s, Event{Request: &req.Request})
	p.Head = "new"
	apply(t, s, Event{Pull: &p})
	d := why(t, s, p.Target, s.Now, "wait")
	if d.RecheckAt == nil || s.Next("bot", s.Now) != nil || s.Next("bot", *d.RecheckAt) == nil {
		t.Fatal("slot did not survive push or did not expire")
	}
	apply(t, s, Event{Review: &Review{Request: req.Request, Handoff: receipt, Result: "clean"}})
	if got := s.Next("bot", s.Now); got == nil || got.Head != "new" {
		t.Fatal("late answer credited to wrong head or slot still held")
	}
}

func TestExternalRetryCannotReplaceRunningWorker(t *testing.T) {
	s := New()
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Login: "one[bot]", Command: "review", Slots: 2}},
		Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 1, "head"}, Merge: "ready"}
	apply(t, s, Event{Pull: &p})
	offer := s.Next("bot", s.Now)
	receipt := apply(t, s, Event{Request: &offer.Request})
	report := Review{Request: offer.Request, Handoff: receipt, Result: "running"}
	apply(t, s, Event{Review: &report})
	reset := base.Add(time.Minute)
	retry := Review{Request: offer.Request, Result: "retry", Observed: s.Now.Add(time.Second), RetryAt: &reset}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{retry}})
	apply(t, s, Event{Pull: &Pull{Target: Target{"example/app", 2, "other"}}})
	why(t, s, p.Target, reset, "wait")
	if next := s.Next("bot", reset); next == nil || next.PR != 2 {
		t.Fatalf("spare slot should serve a different job: %+v", next)
	}
	report.Result = "clean"
	apply(t, s, Event{At: reset, Review: &report})
	why(t, s, p.Target, s.Now, "done")
}

func TestHandoffReceiptAfterInterveningEvent(t *testing.T) {
	s := New()
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m", Slots: 1}},
		Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 1, "head"}, Merge: "ready"}
	apply(t, s, Event{Pull: &p})
	offer := s.Next("bot", s.Now)
	if offer == nil {
		t.Fatal("missing offer")
	}
	apply(t, s, Event{Tick: true})
	receipt := apply(t, s, Event{Request: &offer.Request})
	apply(t, s, Event{Tick: true})
	report := Review{Request: offer.Request, Handoff: receipt, Result: "findings",
		Findings: []Finding{{ID: "1", Head: p.Head, Title: "Worker finding"}}}
	apply(t, s, Event{Review: &report})
	d := why(t, s, p.Target, s.Now, "fix")
	if len(d.Findings) != 1 || d.Findings[0].ID != "1" || d.Reviewers[0].Handoff != report.Handoff {
		t.Fatalf("worker receipt or findings lost: %+v", d)
	}
}

func TestOmittedThreadsRemainManagedByGitHub(t *testing.T) {
	s := New()
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m"}},
		Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 1, "head"}, Merge: "ready", Threads: map[string]bool{"thread:1": false}}
	review := Review{Request: Request{p.Target, "bot"}, Observed: base, Result: "findings",
		Findings: []Finding{{ID: "thread:1", Title: "GitHub thread"}, {ID: "manual", Title: "Manual finding"}}}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{review}})
	p.Threads = nil
	apply(t, s, Event{Pull: &p, Snapshot: true})
	resolution := Resolution{Target: p.Target, ID: "manual", Reason: "Addressed"}
	apply(t, s, Event{Resolve: &resolution})
	resolution.ID = "thread:1"
	if _, err := s.Apply(Event{At: s.Now, Resolve: &resolution}); err == nil {
		t.Fatal("omitted GitHub thread became manually resolvable")
	}
	d := why(t, s, p.Target, s.Now, "fix")
	if len(d.Findings) != 1 || d.Findings[0].ID != "thread:1" {
		t.Fatalf("lost thread: %+v", d.Findings)
	}
	p.Threads = map[string]bool{"thread:1": true}
	apply(t, s, Event{Pull: &p, Snapshot: true})
	if d, _ := s.Why(p.Repo, p.PR, s.Now); len(d.Findings) != 0 {
		t.Fatal("explicit GitHub resolution did not clear thread")
	}
}

func TestInvalidationRequiresCompleteObservation(t *testing.T) {
	s := New()
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m"}},
		Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 1, "head"}, Merge: "ready"}
	reviews := []Review{{Request: Request{p.Target, "bot"}, Observed: base, Result: "clean"}}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: reviews})
	why(t, s, p.Target, s.Now, "done")
	apply(t, s, Event{Invalidate: []Target{p.Target}})
	p.Title = "Updated title"
	apply(t, s, Event{Pull: &p})
	d := why(t, s, p.Target, s.Now, "wait")
	if !d.Unverified || s.Next("bot", s.Now) != nil {
		t.Fatal("partial observation cleared invalidation")
	}
	e, changed := s.Observation(p, reviews)
	if !changed || !e.Snapshot {
		t.Fatal("identical evidence did not confirm a fresh complete observation")
	}
	apply(t, s, e)
	why(t, s, p.Target, s.Now, "done")
	if _, changed := s.Observation(p, reviews); changed {
		t.Fatal("identical verified observation was not skipped")
	}
	p.Size = &Size{Additions: 3} // tells nobody to do anything else
	if _, changed := s.Observation(p, reviews); changed {
		t.Fatal("recorded a pull request that only grew")
	}
	if s.Check(Event{At: s.Now, Version: 22, Pull: &p, Snapshot: true, Reviews: reviews}) == nil {
		t.Fatal("an older record has a size")
	}
}

func TestSlotExpiresAfterDeadlineExemption(t *testing.T) {
	for _, expiresAfter := range []time.Duration{10 * time.Minute, time.Hour, 0} {
		t.Run(expiresAfter.String(), func(t *testing.T) {
			s := New()
			zero := Duration(0)
			rule := Rule{ID: "exemption", Scope: Scope{PRs: []int{1}, Repo: "example/app"}, Deadline: &zero}
			if expiresAfter > 0 {
				expires := base.Add(expiresAfter)
				rule.Expires = &expires
			}
			policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m", Slots: 1}},
				Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}, rule}}
			apply(t, s, Event{At: base, Policy: &policy})
			p := Pull{Target: Target{"example/app", 1, "head"}}
			apply(t, s, Event{At: base, Pull: &p})
			offer := s.Next("bot", s.Now)
			apply(t, s, Event{At: base, Request: &offer.Request})
			// A later job must be able to use the released capacity.
			p.PR = 2
			end := base.Add(max(30*time.Minute, expiresAfter))
			apply(t, s, Event{At: end.Add(-time.Minute), Pull: &p})
			if next := s.Next("bot", s.Now); next != nil {
				t.Fatal("released the exempt slot too early")
			}
			if expiresAfter == 0 {
				if next := s.Next("bot", end); next != nil {
					t.Fatal("released a permanently unbounded slot")
				}
				return
			}
			if until := s.inFlight[offer.Request]; !until.Equal(end) {
				t.Fatalf("want slot end %s, got %s", end, until)
			}
			why(t, s, offer.Target, end, "advance")
			if next := s.Next("bot", end); next == nil || next.PR != 2 {
				t.Fatalf("expired exemption stranded capacity: %+v", next)
			}
		})
	}
}

func TestSlotFollowsDeadlineRuleExpirations(t *testing.T) {
	for _, short := range []Duration{Duration(15 * time.Minute), Duration(20 * time.Minute)} {
		t.Run(time.Duration(short).String(), func(t *testing.T) {
			s := New()
			zero := Duration(0)
			ten, fifteen := base.Add(10*time.Minute), base.Add(15*time.Minute)
			policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m", Slots: 1}}, Rules: []Rule{
				{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}},
				{ID: "short", Scope: Scope{Repo: "example/app", PRs: []int{1}}, Deadline: &short, Expires: &fifteen},
				{ID: "exempt", Scope: Scope{Repo: "example/app", PRs: []int{1}}, Deadline: &zero, Expires: &ten},
			}}
			apply(t, s, Event{At: base, Policy: &policy})
			p := Pull{Target: Target{"example/app", 1, "head"}}
			apply(t, s, Event{At: base, Pull: &p})
			offer := s.Next("bot", base)
			apply(t, s, Event{At: base, Request: &offer.Request})
			p.PR = 2
			apply(t, s, Event{At: base.Add(19 * time.Minute), Pull: &p})
			end := base.Add(30 * time.Minute)
			if until := s.inFlight[offer.Request]; !until.Equal(end) {
				t.Fatalf("want slot end %s, got %s", end, until)
			}
			why(t, s, offer.Target, base.Add(20*time.Minute), "wait")
			if next := s.Next("bot", base.Add(20*time.Minute)); next != nil {
				t.Fatal("intermediate deadline released the running worker's slot")
			}
			if next := s.Next("bot", end); next == nil || next.PR != 2 {
				t.Fatalf("final deadline did not release capacity: %+v", next)
			}
		})
	}
}

func TestFiniteSlotKeepsOriginalDeadline(t *testing.T) {
	s := New()
	zero, hour := Duration(0), Duration(time.Hour)
	expires := base.Add(15 * time.Minute)
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m", Slots: 1}}, Rules: []Rule{
		{ID: "gate", Deadline: &zero, Reviewers: map[string]Selection{"bot": {Mode: "required"}}},
		{ID: "finite", Scope: Scope{Repo: "example/app", PRs: []int{1}}, Deadline: &hour, Expires: &expires},
	}}
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 1, "head"}}
	apply(t, s, Event{At: base, Pull: &p})
	offer := s.Next("bot", base)
	apply(t, s, Event{At: base, Request: &offer.Request})
	p.PR = 2
	apply(t, s, Event{At: expires, Pull: &p})
	end := base.Add(time.Hour)
	if until := s.inFlight[offer.Request]; !until.Equal(end) || s.Next("bot", expires) != nil {
		t.Fatal("rule expiry changed a finite handoff's lease")
	}
	if next := s.Next("bot", end); next == nil || next.PR != 2 {
		t.Fatalf("finite handoff became unbounded: %+v", next)
	}
}

func TestReviewerOverridesStayInScope(t *testing.T) {
	pr := Scope{Repo: "o/r", PRs: []int{1}}
	p := Policy{Rules: []Rule{
		{ID: "all", Reviewers: map[string]Selection{"a": {Mode: "required"}, "b": {Mode: "optional"}}},
		{ID: "skip", Scope: pr, Reviewers: map[string]Selection{"a": {Mode: "off"}}},
		{ID: "extra", Scope: pr, Reviewers: map[string]Selection{"c": {Mode: "required"}}},
	}}
	resolve := func(n int) effective { return p.resolve(Pull{Target: Target{Repo: "o/r", PR: n}}, base) }
	before := resolve(2)
	one := resolve(1)
	if one.reviewers["a"].Mode != "off" || one.reviewerRule("a") != "skip" ||
		one.reviewerRule("b") != "all" || one.reviewers["c"].Mode != "required" || one.reviewerRule("c") != "extra" {
		t.Fatal("wrong reviewer selection or attribution", one)
	}
	for _, other := range []effective{before, resolve(2)} {
		if len(other.reviewers) != 2 || other.reviewers["a"].Mode != "required" || other.reviewerRule("a") != "all" {
			t.Fatal("scoped selection changed another PR", other)
		}
	}
}

func TestRuleScopeMustBeUnique(t *testing.T) {
	for _, scope := range []string{
		`"scope":{"repo":"example/app"},"scope":{}`,
		`"scope":{"repo":"example/app"},"Scope":{}`,
		`"scope":{"repo":"example/app"},"\u017fcope":{}`,
	} {
		var rule Rule
		if err := Decode([]byte(`{"id":"rule",`+scope+`}`), &rule); err == nil {
			t.Fatalf("accepted repeated scope: %s", scope)
		}
	}
	var rule Rule
	if err := Decode([]byte(`{"id":"fleet","scope":{}}`), &rule); err != nil || rule.Scope.Repo != "" {
		t.Fatalf("rejected intentional fleet scope: %+v, %v", rule, err)
	}
	if err := Decode([]byte(`{"id":"rule","scope":{},"typo":1}`), &rule); err == nil {
		t.Fatal("custom rule decoding accepted an unknown field")
	}
}

func TestRunningRedeliveryAfterSlotExpiry(t *testing.T) {
	s := New()
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "m", Slots: 1}},
		Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base, Policy: &policy})
	p := Pull{Target: Target{"example/app", 1, "head"}}
	apply(t, s, Event{Pull: &p})
	offer := s.Next("bot", s.Now)
	receipt := apply(t, s, Event{Request: &offer.Request})
	report := Review{Request: offer.Request, Handoff: receipt, Result: "running"}
	apply(t, s, Event{Review: &report})
	j := s.Jobs[p.Key()]
	count := len(j.History)
	end := s.inFlight[offer.Request]
	apply(t, s, Event{At: end, Review: &report})
	if len(j.History) != count {
		t.Fatal("running redelivery duplicated history")
	}
	report.Body = "New running report"
	if _, err := s.Apply(Event{At: s.Now, Review: &report}); err == nil {
		t.Fatal("accepted a new running report after slot expiry")
	}
	report.Body, report.Handoff = "", receipt+1
	if _, err := s.Apply(Event{At: s.Now, Review: &report}); err == nil {
		t.Fatal("duplicate payload bypassed receipt validation")
	}
}
