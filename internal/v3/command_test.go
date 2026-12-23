package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func dispatchFixture() (Import, Pull) {
	m := pilotSeed()
	m.FenceID, m.WriterHost, m.PrimaryEpoch = "pilot", "host", 1
	cost, limit := int64(12), int64(36)
	m.Policy.Reviewers["bot"] = Reviewer{Login: "review[bot]", Command: "review", Slots: 1, EstimateCents: &cost}
	m.Policy.Rules[0].BudgetCents = &limit
	p := Pull{Target: Target{"o/r", 1, strings.Repeat("a", 40)}, Branch: "topic", BaseBranch: "main", DefaultBranch: "main",
		BaseHead: strings.Repeat("b", 40), HeadRepo: "o/r", ManagedHead: true, Merge: "ready"}
	return m, p
}

func TestThreadsResolvedBetweenObservationsNeedOneConfirmation(t *testing.T) {
	m, p := dispatchFixture()
	req := Request{p.Target, "bot"}
	resolved := p
	resolved.Threads = map[string]bool{"thread:one": true, "thread:two": true}
	review := Review{Request: req, Result: "findings", Observed: base.Add(5 * time.Second),
		Findings: []Finding{{ID: "thread:one", Title: "first"}, {ID: "thread:two", Title: "second"}}}
	var prefix bytes.Buffer
	for i, e := range []Event{
		{Import: &m}, {Pull: &p, Snapshot: true}, {Reserve: &req},
		{Delivery: &Delivery{Status: "posted", Handoff: 3, CommentID: 17, CreatedAt: base.Add(3 * time.Second), Actor: "operator"}},
		{Pull: &p, Snapshot: true, Reviews: []Review{{Request: req, Result: "running", Observed: base.Add(4 * time.Second)}}},
	} {
		e.At, e.Version = base.Add(time.Duration(i)*time.Second), 1
		if err := json.NewEncoder(&prefix).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	replay := func(version uint8) *State {
		t.Helper()
		last := Event{At: review.Observed, Version: version, Pull: &resolved, Snapshot: true, Reviews: []Review{review}}
		trace := bytes.NewBuffer(bytes.Clone(prefix.Bytes()))
		if err := json.NewEncoder(trace).Encode(last); err != nil {
			t.Fatal(err)
		}
		s, err := Replay(trace)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	old := replay(1)
	why(t, old, p.Target, old.Now, "done")
	s := replay(JournalVersion)
	d := why(t, s, p.Target, s.Now, "review")
	next := s.NextCommand("bot", s.Now)
	if !d.ConfirmationAfter.Equal(s.Now) || len(s.PendingReviews()) != 0 || next == nil || !next.ConfirmationAfter.Equal(s.Now) {
		t.Fatalf("expected one fresh confirmation after settling the original receipt: %+v", d)
	}
	// A repeated snapshot must not use the same threads as a second dismissal.
	apply(t, s, Event{Version: JournalVersion, Pull: &resolved, Snapshot: true, Reviews: []Review{review}})
	why(t, s, p.Target, s.Now, "review")
	answer := Review{Request: req, Result: "clean", Observed: s.Now.Add(time.Second)}
	apply(t, s, Event{Version: JournalVersion, Pull: &resolved, Snapshot: true, Reviews: []Review{review, answer}})
	why(t, s, p.Target, s.Now, "done")
}

func TestReusedSummaryAfterInterveningConfirmation(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Reviewers["other"] = Reviewer{Login: "other[bot]"}
	req := Request{p.Target, "bot"}
	for _, observedStart := range []bool{false, true} {
		s := New()
		send := func(e Event) uint64 {
			e.Version = JournalVersion
			return apply(t, s, e)
		}
		send(Event{At: base, Import: &m})
		send(Event{Pull: &p, Snapshot: true})
		id := send(Event{Reserve: &req})
		posted := s.Now.Add(time.Second)
		send(Event{Delivery: &Delivery{Handoff: id, Status: "posted", CommentID: 17, CreatedAt: posted, Actor: "operator"}})
		first := posted.Add(time.Second)
		thread := Review{Request: Request{p.Target, "other"}, Result: "findings", Observed: first,
			Findings: []Finding{{ID: "thread:1", Title: "boundary"}}}
		closed := p
		closed.Threads = map[string]bool{"thread:1": true}
		snap := Event{At: first.Add(time.Second), Pull: &closed, Snapshot: true, Reviews: []Review{thread}}
		if observedStart {
			snap.Reviews = append(snap.Reviews, Review{Request: req, Result: "running", CommentID: 31, Observed: first})
		}
		send(snap)
		cutoff := s.Now
		answer := Review{Request: req, Result: "clean", Observed: cutoff.Add(2 * time.Second), CommentID: 31,
			CommentCreatedAt: base.Add(-time.Hour)}
		want, started := posted, first
		if observedStart {
			want, started = cutoff, cutoff.Add(time.Second)
		}
		if after, _ := s.SummaryTiming(answer); !after.Equal(want) {
			t.Fatalf("wrong missing start for observed=%v: %v, want %v", observedStart, after, want)
		}
		answer.SummaryStartedAt = started
		send(Event{At: answer.Observed, Pull: &closed, Snapshot: true, Reviews: []Review{thread, answer}})
		if len(s.PendingReviews()) != 0 || (s.NextCommand("bot", s.Now) == nil) != observedStart {
			t.Fatal("a pre-confirmation run should settle the delivery alone")
		}
		answer.SummaryStartedAt = time.Time{}
		if after, cached := s.SummaryTiming(answer); !after.IsZero() || !cached.Equal(started) {
			t.Fatalf("lost proof on refresh after settlement: %v / %v", after, cached)
		}
	}
}

func TestAdoptingCommandAfterThreadResolution(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		summary, check, adoptFirst bool
	}{
		{name: "own thread"},
		{name: "summary before adoption", summary: true},
		{name: "summary after adoption", summary: true, adoptFirst: true},
		{name: "check before adoption", check: true},
		{name: "check after adoption", check: true, adoptFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, p := dispatchFixture()
			m.Policy.Reviewers["other"] = Reviewer{Login: "other[bot]"}
			s := New()
			req := Request{p.Target, "bot"}
			apply(t, s, Event{Version: JournalVersion, At: base, Import: &m})
			apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
			id := apply(t, s, Event{Version: JournalVersion, Reserve: &req})
			posted := s.Now
			apply(t, s, Event{Version: JournalVersion, Delivery: &Delivery{Handoff: id, Status: "uncertain", Reason: "lost reply"}})
			p.Threads = map[string]bool{"thread:1": true}
			thread := Review{Request: req, Result: "findings", Observed: s.Now, Findings: []Finding{{ID: "thread:1", Title: "boundary"}}}
			snapshot := Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{thread}}
			check := Review{Request: req, Result: "running", Observed: s.Now}
			if tc.summary || tc.check {
				snapshot.Reviews[0].Reviewer = "other"
				snapshot.Reviews = append(snapshot.Reviews, check)
				if tc.summary {
					snapshot.Reviews = append(snapshot.Reviews, Review{Request: req, Result: "running", CommentID: 31, Observed: s.Now})
				}
			}
			apply(t, s, snapshot)
			cutoff := s.Now
			finish := func() {
				answer := Review{Request: req, Result: "clean", Observed: s.Now.Add(time.Second)}
				if tc.summary {
					answer.CommentID, answer.CommentCreatedAt = 31, thread.Observed
					snapshot.Reviews = []Review{snapshot.Reviews[0], check, answer}
				} else {
					answer.CheckStartedAt = check.Observed
					snapshot.Reviews = []Review{snapshot.Reviews[0], answer}
				}
				if tc.adoptFirst {
					for _, start := range []time.Time{cutoff.Add(time.Second), cutoff.Add(-time.Millisecond)} {
						newer := check
						newer.Observed = start
						withNewRun := snapshot
						withNewRun.Reviews = append(snapshot.Reviews, newer)
						apply(t, s, withNewRun)
						if s.pending[id] != req || s.NextCommand("bot", s.Now) != nil {
							t.Fatalf("a late completion erased a newer run at %v", start)
						}
					}
				}
				apply(t, s, snapshot)
			}
			if (tc.summary || tc.check) && !tc.adoptFirst {
				finish()
			}
			if s.pending[id] != req || s.NextCommand("bot", s.Now) != nil {
				t.Fatal("unconfirmed delivery lost its reservation")
			}
			apply(t, s, Event{Version: JournalVersion, Delivery: &Delivery{Handoff: id, Status: "adopted", CommentID: 17, CreatedAt: posted, Actor: "operator"}})
			if tc.adoptFirst {
				if len(s.PendingReviews()) != 1 || s.NextCommand("bot", s.Now) != nil {
					t.Fatal("a running review must keep its reservation")
				}
				finish()
			}
			for range 2 {
				next := s.NextCommand("bot", s.Now)
				if len(s.PendingReviews()) != 0 || next == nil || !next.ConfirmationAfter.Equal(cutoff) || s.Usage["gate"] != 12 {
					t.Fatal("the old answer must settle only the recovered command and preserve the confirmation")
				}
				apply(t, s, snapshot)
			}
		})
	}
}

func TestCommandAmbiguityRestartAndRecovery(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	var log bytes.Buffer
	record := func(e Event) uint64 {
		e.Version = JournalVersion
		e.At = s.Now.Add(time.Second)
		if s.Seq == 0 {
			e.At = base
		}
		if err := json.NewEncoder(&log).Encode(e); err != nil {
			t.Fatal(err)
		}
		return apply(t, s, e)
	}
	record(Event{Import: &m})
	record(Event{Pull: &p, Snapshot: true})
	req := Request{p.Target, "bot"}
	id := record(Event{Reserve: &req})
	second := p
	second.PR++
	record(Event{Pull: &second, Snapshot: true})
	if err := s.CanDeliver(id, s.Now); err != nil {
		t.Fatal(err)
	}
	if s.NextCommand("bot", s.Now) != nil {
		t.Fatal("duplicate reservation admitted")
	}
	record(Event{Delivery: &Delivery{Handoff: id, Status: "uncertain", Reason: "connection lost"}})
	charged := s.Now
	if s.Usage["gate"] != 12 || s.NextCommand("bot", s.Now.Add(24*time.Hour)) != nil {
		t.Fatal("uncertain spend forgotten")
	}
	// Even if an answer is seen, reconcile the possible write before issuing
	// a new command or permitting work. A restart cannot reset this state.
	answer := Review{Request: req, Observed: charged.Add(time.Second), Result: "clean"}
	record(Event{Pull: &p, Snapshot: true, Reviews: []Review{answer}})
	replayed, err := Replay(bytes.NewReader(log.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	s = replayed
	why(t, s, p.Target, s.Now, "wait")
	if s.CanDeliver(id, s.Now) == nil || len(s.PendingReviews()) != 1 {
		t.Fatal("lost reservation became sendable")
	}
	if _, err = s.Apply(Event{At: s.Now, Delivery: &Delivery{Handoff: id, Status: "blocked", Reason: "not found"}}); err == nil {
		t.Fatal("a missing comment cannot disprove a network write")
	}
	found := Delivery{Handoff: id, Status: "adopted", CommentID: 77, Actor: "operator", CreatedAt: charged}
	record(Event{Delivery: &found})
	why(t, s, p.Target, s.Now, "done")
	if len(s.PendingReviews()) != 0 || s.Usage["gate"] != 12 || !s.Last["bot"].Equal(charged) || !s.Commands()[0].ChargedAt.Equal(charged) {
		t.Fatal("recovery double-spent or leaked a receipt")
	}
	next := s.NextCommand("bot", s.Now)
	if next == nil || next.PR != second.PR {
		t.Fatal("unrelated capacity did not recover")
	}
	found.Handoff = record(Event{Reserve: &next.Request})
	if _, err := s.Apply(Event{At: s.Now, Delivery: &found}); err == nil {
		t.Fatal("the same comment paid for two reviews")
	}
}

func TestCommandRefusalsDoNotSpendOrStarve(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	apply(t, s, Event{Pull: &p, Snapshot: true})
	second := p
	second.PR++
	apply(t, s, Event{Pull: &second, Snapshot: true})
	req := Request{p.Target, "bot"}
	if _, err := s.Apply(Event{At: s.Now, Request: &req}); err == nil {
		t.Fatal("manual handoff bypassed active dispatch")
	}
	id := apply(t, s, Event{Reserve: &req})
	apply(t, s, Event{Hold: &Hold{Target: p.Target, Reason: "investigate"}})
	if s.CanDeliver(id, s.Now) == nil {
		t.Fatal("hold raced final authorization")
	}
	retry := s.Now.Add(5 * time.Minute)
	apply(t, s, Event{Delivery: &Delivery{Handoff: id, Status: "blocked", Reason: "not sent", RetryAt: &retry}})
	apply(t, s, Event{Hold: &Hold{Target: p.Target, Release: true}})
	if got := s.NextCommand("bot", s.Now); got == nil || got.PR != 2 {
		t.Fatal("blocked command starved another PR")
	}
	if s.Usage["gate"] != 0 || len(s.PendingReviews()) != 0 || !s.Last["bot"].IsZero() {
		t.Fatal("pre-send refusal spent budget or leaked capacity")
	}
	if got := s.NextCommand("bot", retry); got == nil || got.PR != 1 {
		t.Fatal("retry lost original queue order")
	}
}

func TestCommandNeedsALaterResponse(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	req := Request{p.Target, "bot"}
	old := Review{Request: req, Result: "failed", Observed: base}
	if err := s.Check(Event{At: base, Pull: &p, Reviews: []Review{old}}); err == nil {
		t.Fatal("fenced writer accepted manual evidence")
	}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{old}})
	id := apply(t, s, Event{Reserve: &req})
	post := s.Now.Add(time.Second)
	tied := Review{Request: req, Result: "clean", Observed: post}
	refresh := Event{Pull: &p, Snapshot: true, Reviews: []Review{old, tied}}
	apply(t, s, refresh) // arrives while the response is in transit
	apply(t, s, Event{Delivery: &Delivery{Handoff: id, Status: "posted", CommentID: 23, Actor: "viewer", CreatedAt: post}})
	apply(t, s, refresh)
	d := why(t, s, p.Target, s.Now, "wait")
	if d.Reviewers[0].Status != "requested" || !d.Reviewers[0].InFlight || len(s.PendingReviews()) != 1 {
		t.Fatal("earlier or simultaneous evidence settled this receipt")
	}
	old.Observed = s.Now
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{old}})
	why(t, s, p.Target, s.Now, "blocked")
	if len(s.PendingReviews()) != 0 || s.NextCommand("bot", s.Now) != nil {
		t.Fatal("a later failure must terminate this attempt without firing again")
	}
}

func TestEditedSummaryCannotRetireOutstandingCommand(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	apply(t, s, Event{Pull: &p, Snapshot: true})
	req := Request{p.Target, "bot"}
	id := apply(t, s, Event{Reserve: &req})
	post := s.Now
	refresh := func(result string) {
		t.Helper()
		r := Review{Request: req, CommentID: 31, Observed: s.Now.Add(time.Second), Result: result}
		if result != "running" {
			r.CommentCreatedAt = base
		}
		apply(t, s, Event{At: r.Observed, Pull: &p, Snapshot: true, Reviews: []Review{r}})
	}
	refresh("clean") // first read is an edit while the POST is in flight
	apply(t, s, Event{Delivery: &Delivery{Handoff: id, Status: "posted", CommentID: 23, Actor: "viewer", CreatedAt: post}})
	refresh("clean")
	refresh("unavailable")
	if len(s.PendingReviews()) != 1 {
		t.Fatal("a pre-command summary edit released a receipt")
	}
	why(t, s, p.Target, s.Now, "wait")
	refresh("running")
	refresh("clean")
	why(t, s, p.Target, s.Now, "done")
	if len(s.PendingReviews()) != 0 {
		t.Fatal("a witnessed new run did not settle the receipt")
	}
}

func TestAdoptionAfterPushKeepsOnlyTheOriginalSlotWindow(t *testing.T) {
	m, p := dispatchFixture()
	m.InflightTimeout = Duration(time.Minute)
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	apply(t, s, Event{Pull: &p, Snapshot: true})
	req := Request{p.Target, "bot"}
	id := apply(t, s, Event{Reserve: &req})
	post := s.Now
	p.Head = strings.Repeat("d", 40)
	apply(t, s, Event{At: post.Add(time.Minute), Pull: &p, Snapshot: true})
	apply(t, s, Event{Delivery: &Delivery{Handoff: id, Status: "adopted", CommentID: 23, Actor: "viewer", CreatedAt: post}})
	if s.NextCommand("bot", s.Now) == nil || len(s.PendingReviews()) != 1 {
		t.Fatal("recovery restarted the slot or treated expiry as a response")
	}
	p.Prior = map[string]Witness{"bot": {Head: req.Head, Observed: post.Add(time.Second)}}
	apply(t, s, Event{Pull: &p, Snapshot: true})
	if len(s.PendingReviews()) != 0 || s.NextCommand("bot", s.Now) == nil {
		t.Fatal("old-head witness did not retire exactly the old receipt")
	}
}

func TestExclusionDelaysDeadlineAndSuppressesRetries(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].RetryChecks = []CheckRef{{AppSlug: "ci", Name: "build"}}
	p.Checks = []Check{{ID: "123", AppSlug: "ci", Name: "build", State: "fail"}}
	p.SkipReason, p.Merge = "excluded by label", "fix"
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	apply(t, s, Event{Pull: &p, Snapshot: true})
	later := base.Add(time.Hour)
	if d := why(t, s, p.Target, later, "blocked"); len(d.RetryChecks) > 0 || !d.StartedAt.IsZero() || s.NextCommand("bot", later) != nil {
		t.Fatal("excluded PR created work or started its deadline")
	}
	p.SkipReason = ""
	apply(t, s, Event{At: later, Pull: &p, Snapshot: true})
	if d := why(t, s, p.Target, later, "review"); !d.StartedAt.Equal(later) || len(d.RetryChecks) != 1 {
		t.Fatal("removing the exclusion did not start an eligible round")
	}
}

func TestFailedCheckCannotUndoEarlierOnceAnswer(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", Once: true}
	p.Prior = map[string]Witness{"bot": {Head: strings.Repeat("e", 40), Observed: base.Add(-time.Hour)}}
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	failure := Review{Request: Request{p.Target, "bot"}, Result: "failed", Observed: base}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{failure}})
	if d := why(t, s, p.Target, s.Now, "done"); d.Reviewers[0].Status != "answered_once" || s.NextCommand("bot", s.Now) != nil {
		t.Fatal("failure requested another review after a witnessed once answer")
	}
}

func TestVerifiedPublicationNeedsOriginalClaim(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	r := Review{Request: Request{p.Target, "bot"}, Observed: base, Result: "findings", Findings: []Finding{{ID: "a", Title: "problem", Head: p.Head}}}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{r}})
	who := WorkEvent{Target: p.Target, Host: "host", Runner: "t3", Action: "claim"}
	id := apply(t, s, Event{Work: &who})
	action := func(w WorkEvent) {
		w.Target, w.Host, w.Receipt = p.Target, "host", id
		apply(t, s, Event{Version: JournalVersion, Work: &w})
	}
	newHead := strings.Repeat("c", 40)
	action(WorkEvent{Action: "start", ProjectID: "project"})
	action(WorkEvent{Action: "bind", ThreadID: "thread"})
	action(WorkEvent{Action: "finished", Commit: newHead})
	verify := WorkEvent{Target: p.Target, Host: "host", Receipt: id, Action: "verify_publish", Commit: newHead}
	if _, err := s.VerifyPublish(verify, s.Now); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Pull){
		func(p *Pull) { p.Branch = "other" }, func(p *Pull) { p.BaseHead = strings.Repeat("d", 40) },
		func(p *Pull) { p.HeadRepo = "other/fork" }, func(p *Pull) { p.ReviewBlocked = true },
		func(p *Pull) { p.SkipReason = "excluded" }, func(p *Pull) { p.Merge = "wait" },
	} {
		changed := p
		change(&changed)
		apply(t, s, Event{Pull: &changed, Snapshot: true, Reviews: []Review{r}})
		if _, err := s.VerifyPublish(verify, s.Now); err == nil {
			t.Fatalf("published with changed PR: %+v", changed)
		}
	}
	red := p
	red.Merge, red.Reason = "wait", ReviewerRed+"Codzee review"
	apply(t, s, Event{Pull: &red, Snapshot: true, Reviews: []Review{r}})
	if _, err := s.VerifyPublish(verify, s.Now); err != nil {
		t.Fatal("a reviewer's own check is no reason to keep the fix of its findings", err)
	}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{r}})
	grant := verify
	grant.Action = "begin_publish"
	hold := Hold{Target: p.Target, Reason: "stop"}
	apply(t, s, Event{Hold: &hold})
	if s.Check(Event{At: s.Now, Work: &grant}) == nil {
		t.Fatal("a hold overtaken by publication")
	}
	apply(t, s, Event{Hold: &Hold{Target: p.Target, Release: true}})
	apply(t, s, Event{Work: &grant})
	until := s.Now.Add(PublishLease)
	if !s.Jobs[p.Key()].Work.PublishUntil.Equal(until) {
		t.Fatal("publication did not reserve the receipt")
	}
	ack := WorkEvent{Target: p.Target, Host: "host", Receipt: id, Action: "ack", Reason: "inspected"}
	if s.Check(Event{At: s.Now, Hold: &hold}) == nil || s.Check(Event{At: s.Now, Work: &ack}) == nil ||
		s.Check(Event{At: until, Hold: &hold}) != nil || s.Check(Event{At: until, Work: &grant}) == nil {
		t.Fatal("an in-flight publication was interrupted or renewed")
	}
	p.Head, p.Merge = newHead, "wait"
	apply(t, s, Event{Pull: &p, Snapshot: true})
	if d, err := s.VerifyPublish(verify, s.Now); err != nil || !d.Work.Pushed {
		t.Fatalf("pending CI lost evidence of exact push: %v", err)
	}
	if err := s.Check(Event{At: s.Now, Work: &ack}); err != nil {
		t.Fatal("confirmed push should release the publication guard", err)
	}
	p.Head = strings.Repeat("e", 40)
	apply(t, s, Event{Pull: &p, Snapshot: true})
	if _, err := s.VerifyPublish(verify, s.Now); err == nil {
		t.Fatal("accepted a subsequent unrelated push")
	}
}
