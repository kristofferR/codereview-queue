package v3

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func pilotSeed() Import {
	p := *fixPolicy()
	p.Rules[0].Scope.Repo = "o/r"
	return Import{
		SHA256: strings.Repeat("ab", 32), Repos: []string{"o/r"}, Primary: "bot", Policy: p,
		Jobs: map[string]ImportedJob{},
	}
}

func TestImportedHeadCanUseAnotherMatchingReceipt(t *testing.T) {
	j := ImportedJob{ReviewedHeads: []string{"abcdef0", "abcdef012"}}
	rounds := map[string]*Round{"abcdef0999": {}}
	if !j.reviewed("abcdef0123", rounds) || j.reviewed("abcdef0777", rounds) {
		t.Fatal("an occupied short prefix hid a free receipt or counted twice")
	}
}

func TestImportNeedsOneFreshScopedSeed(t *testing.T) {
	for _, edit := range []func(*Import){
		func(m *Import) { m.FenceID = "only" },
		func(m *Import) { m.WriterHost = "only" },
		func(m *Import) { m.FenceID, m.WriterHost = "ready", "../host" },
		func(m *Import) { m.Policy.Rules[0].Scope.Repo = "" },
		func(m *Import) { m.Jobs["o/else#1"] = ImportedJob{Hold: true} },
		func(m *Import) { m.Jobs["o/r#2"] = ImportedJob{Queued: true} },
		func(m *Import) { m.Fires = []time.Time{base.Add(time.Second)} },
	} {
		m := pilotSeed()
		edit(&m)
		if _, err := New().Apply(Event{At: base, Import: &m}); err == nil {
			t.Fatal("accepted invalid seed")
		}
	}
	m := pilotSeed()
	s := New()
	apply(t, s, Event{At: base, Policy: &Policy{Reviewers: m.Policy.Reviewers}})
	apply(t, s, Event{Import: &m})
	if _, err := s.Apply(Event{At: s.Now, Import: &m}); err == nil {
		t.Fatal("reseeded a journal")
	}
	p := Pull{Target: Target{Repo: "o/r", PR: 1, Head: "a"}}
	apply(t, s, Event{Pull: &p})
	if !why(t, s, p.Target, s.Now, "wait").Unverified || s.Next("bot", s.Now) != nil {
		t.Fatal("metadata alone admitted an imported job")
	}
	// Broadening the policy later cannot expand the imported scope.
	apply(t, s, Event{Policy: fixPolicy()})
	outside := Pull{Target: Target{Repo: "o/other", PR: 1, Head: "a"}}
	apply(t, s, Event{Pull: &outside, Snapshot: true})
	if s.Next("bot", s.Now) != nil {
		t.Fatal("offered an out-of-scope job")
	}
	apply(t, s, Event{Pull: &p, Snapshot: true})
	if offer := s.Next("bot", s.Now); offer == nil || offer.Target != p.Target {
		t.Fatal("verified job did not become eligible")
	}
}

func TestImportUnmeteredPilotCannotSpend(t *testing.T) {
	m := pilotSeed()
	m.FenceID, m.WriterHost = "id-4", "host"
	m.Policy.Reviewers["free"] = Reviewer{Model: "local"}
	m.Policy.Rules[0].Reviewers["free"] = Selection{Mode: "required"}
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	p := Pull{Target: Target{Repo: "o/r", PR: 1, Head: "a"}}
	apply(t, s, Event{Snapshot: true, Pull: &p})
	if s.Next("free", s.Now) == nil {
		t.Fatal("an unmetered pilot needs no v2 account grant")
	}
	if s.Next("bot", s.Now) != nil {
		t.Fatal("a pilot spent the metered reviewer's account without a grant")
	}
}

func TestImportReplaysOrderHoldsAndWeeklySpend(t *testing.T) {
	m := pilotSeed()
	n := 1
	m.WeeklyLimit = &n
	reset := base.Add(time.Hour)
	m.Fires = []time.Time{reset.Add(-fireWindow)}
	m.Jobs["o/r#2"] = ImportedJob{Queued: true, Head: "aaaaaaa", Sequence: 8}
	m.Jobs["o/r#3"] = ImportedJob{Queued: true, Head: "bbbbbbb", Sequence: -1}
	m.Jobs["o/r#4"] = ImportedJob{Queued: true, Head: "ccccccc", Sequence: -2, Hold: true}
	var journal bytes.Buffer
	appendRecord := func(e Event) {
		if e.At.IsZero() {
			e.At = base
		}
		e.Version = JournalVersion
		if err := json.NewEncoder(&journal).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	replay := func() *State {
		s, err := Replay(bytes.NewReader(journal.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	appendRecord(Event{Import: &m})
	for i, h := range []string{"new", "aaaaaaa1", "bbbbbbb2", "ccccccc3"} {
		appendRecord(Event{Snapshot: true, Pull: &Pull{Target: Target{Repo: "o/r", PR: i + 1, Head: h}}})
	}
	s := replay()
	at := reset.Add(time.Nanosecond)
	if s.Next("bot", reset) != nil {
		t.Fatal("spent at the inclusive weekly boundary")
	}
	if next := s.Next("bot", at); next == nil || next.PR != 3 {
		t.Fatalf("lost the imported priority: %+v", next)
	}
	held := s.Jobs["o/r#4"].Pull.Target
	why(t, s, held, at, "blocked")
	newPR := s.Jobs["o/r#1"].Pull.Target
	appendRecord(Event{At: at, Prioritize: &newPR})
	s = replay()
	next := s.Next("bot", at)
	if next == nil || next.Target != newPR {
		t.Fatal("explicit priority did not override the import")
	}
	appendRecord(Event{At: at, Request: &next.Request})
	if replay().Next("bot", at.Add(time.Second)) != nil {
		t.Fatal("replay refunded the new metered handoff")
	}
}

func TestImportPendingConfirmationAndCountedHeads(t *testing.T) {
	m := pilotSeed()
	n := 1
	m.Policy.Rules[0].MaxReviewRounds = &n
	cutoff := base.Add(-time.Hour)
	m.Jobs["o/r#1"] = ImportedJob{
		Head: "123456789", ReviewedHeads: []string{"123456789"}, ConfirmationAfter: cutoff,
		Commands: []ImportedCommand{{Reviewer: "bot", Head: "123456789", ID: 4, At: cutoff.Add(-time.Minute)}},
	}
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	p := Pull{Target: Target{Repo: "o/r", PR: 1, Head: "123456789abc"}, Merge: "ready"}
	refresh := func(at time.Time) {
		apply(t, s, Event{Snapshot: true, Pull: &p, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: at}}})
	}
	refresh(cutoff)
	if d := why(t, s, p.Target, s.Now, "review"); d.ReviewedHeads != 1 || !d.ConfirmationAfter.Equal(cutoff) {
		t.Fatalf("pre-confirmation evidence promoted or charged twice: %+v", d)
	}
	refresh(base)
	if why(t, s, p.Target, s.Now, "done").ReviewedHeads != 1 {
		t.Fatal("same head was charged twice")
	}
	p.Head = "123456789def"
	apply(t, s, Event{Snapshot: true, Pull: &p})
	why(t, s, p.Target, s.Now, "blocked")
}

func TestImportedCutoffsApplyToFirstDatedSummary(t *testing.T) {
	const old = "123456789"
	previous := old + strings.Repeat("b", 31)
	cutoff := base.Add(-time.Minute)
	summary := ReviewSummary{Reviewer: "bot", Head: previous, CommentID: 5, CreatedAt: cutoff.Add(time.Second), Completed: base}
	for _, tc := range []struct {
		name    string
		job     ImportedJob
		allowed bool
	}{
		{"command", ImportedJob{Head: old, Commands: []ImportedCommand{{Reviewer: "bot", Head: old, ID: 4, At: cutoff}}}, false},
		{"confirmation", ImportedJob{Head: old, ConfirmationAfter: cutoff}, false},
		{"different head", ImportedJob{Head: "7654321", ConfirmationAfter: cutoff}, true},
		{"unsolicited", ImportedJob{}, true},
	} {
		for _, head := range []string{previous, strings.Repeat("a", 40)} {
			m, p := dispatchFixture()
			m.Policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", Once: true}
			p.Head = head
			m.Jobs[p.Key()] = tc.job
			s := New()
			apply(t, s, Event{At: base, Version: JournalVersion, Import: &m})
			e := Event{Version: JournalVersion, Pull: &p, Snapshot: true}
			if head == previous {
				e.Reviews = []Review{{Request: Request{p.Target, "bot"}, CommentID: summary.CommentID, CommentCreatedAt: summary.CreatedAt,
					DatedSummary: true, Result: "clean", Observed: summary.Completed}}
			} else {
				p.PriorSummaries = []ReviewSummary{summary}
			}
			apply(t, s, e)
			d, err := s.Why(p.Repo, p.PR, s.Now)
			if err != nil || (d.Action == "done") != tc.allowed || s.SummaryAllowed(p.Key(), summary, time.Time{}) != tc.allowed {
				t.Errorf("%s on current=%t: %s, %v", tc.name, head == previous, d.Action, err)
			}
		}
	}
}

func TestRecoverCleanSummaryAcrossTransferAndRestart(t *testing.T) {
	m, p := dispatchFixture()
	posted, started := base.Add(-2*time.Minute), base.Add(-time.Minute)
	m.Jobs[p.Key()] = ImportedJob{Head: p.Head[:9], Commands: []ImportedCommand{{
		Reviewer: "bot", Head: p.Head[:9], ID: 71, At: posted,
	}}}
	r := Review{Request: Request{p.Target, "bot"}, CommentID: 45, CommentCreatedAt: base.Add(-time.Hour),
		Observed: base, Result: "clean", Body: "summary"}
	var trace bytes.Buffer
	record := func(e Event) *State {
		t.Helper()
		if err := json.NewEncoder(&trace).Encode(e); err != nil {
			t.Fatal(err)
		}
		s, err := Replay(bytes.NewReader(trace.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := record(Event{At: base, Version: 12, Import: &m})
	check := func(s *State, after, cached time.Time) {
		t.Helper()
		if a, c := s.SummaryTiming(r); !a.Equal(after) || !c.Equal(cached) {
			t.Fatalf("lookup after %v cached %v, want %v and %v", a, c, after, cached)
		}
	}
	check(s, posted, time.Time{})
	e := Event{At: base, Version: 12, Pull: &p, Snapshot: true, Reviews: []Review{r}}
	s = record(e)
	if d, _ := s.Why(p.Repo, p.PR, base); d.Reviewers[0].Status != "requested" {
		t.Fatal("legacy edit alone became an answer", d)
	}
	check(s, posted, time.Time{})
	e.Reviews[0].SummaryStartedAt = started
	if err := s.Check(e); err == nil {
		t.Fatal("version 12 cannot record recovered starts")
	}
	e.Version = JournalVersion
	s = record(e)
	check(s, time.Time{}, started)
	if d, _ := s.Why(p.Repo, p.PR, base); d.Action != "done" || s.NextCommand("bot", base) != nil {
		t.Fatal("exact command still needs a review", d)
	}
	if _, changed := s.Observation(p, e.Reviews); changed {
		t.Fatal("unchanged summary should not cause a write")
	}
	r.Body, r.Observed = "cosmetic change", base.Add(time.Minute)
	check(s, time.Time{}, time.Time{})
	e.At, e.Reviews[0] = r.Observed, r
	s = record(e)
	if d, _ := s.Why(p.Repo, p.PR, s.Now); d.Action != "done" || !d.Reviewers[0].ObservedAt.Equal(base) {
		t.Fatal("cosmetic edit changed the original answer", d)
	}
	e.Reviews = nil
	s = record(e)
	if d, _ := s.Why(p.Repo, p.PR, s.Now); d.Action == "done" {
		t.Fatal("withdrawn summary still counted", d)
	}
}

func TestImportOnlyExplicitRetryCanReplaceAnOutstandingCommand(t *testing.T) {
	m := pilotSeed()
	at := base.Add(time.Hour)
	for i := 1; i <= 4; i++ {
		j := ImportedJob{Head: "a"}
		switch i {
		case 1, 2:
			j.Commands = []ImportedCommand{{Reviewer: "bot", Head: "a", ID: int64(i), At: base}}
			if i == 2 {
				j.Queued = true
				j.RetryAt = at
			}
		case 3:
			j.Finalized = true
		case 4:
			j.Uncertain = true
		}
		m.Jobs[Key("o/r", i)] = j
	}
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	for i := 1; i <= 4; i++ {
		p := Pull{Target: Target{Repo: "o/r", PR: i, Head: "a"}, Merge: "ready"}
		apply(t, s, Event{Snapshot: true, Pull: &p})
	}
	if s.Next("bot", s.Now) != nil {
		t.Fatal("duplicate or premature request")
	}
	if next := s.Next("bot", at); next == nil || next.PR != 2 {
		t.Fatalf("retry did not survive the response deadline: %+v", next)
	}
}

func TestReconcileV2SupersededChecksAndUndatedReceipts(t *testing.T) {
	m := pilotSeed()
	m.FenceID, m.WriterHost, m.PrimaryEpoch = "pilot", "test", 1
	m.Jobs["o/r#1"] = ImportedJob{Uncertain: true, Commands: []ImportedCommand{
		{Reviewer: "bot", ID: 11, Head: "a"}, {Reviewer: "bot", ID: 12, Head: "c"},
	}}
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	read := func(head, result string, when time.Time) Target {
		p := Pull{Target: Target{"o/r", 1, head}, Merge: "ready"}
		e := Event{Snapshot: true, Pull: &p}
		if result != "" {
			e.Reviews = []Review{{Request: Request{p.Target, "bot"}, Result: result, Observed: when}}
		}
		apply(t, s, e)
		return p.Target
	}
	read("a", "running", base)
	if _, _, err := s.V2Cancellation("o/r#1"); err == nil {
		t.Fatal("allowed a current check to be canceled")
	}
	b := read("b", "", s.Now)
	runs, first, err := s.V2Cancellation(b.Key())
	if err != nil || first == "" || len(runs) != 1 {
		t.Fatalf("undated receipt hid prior activity: %q %v", first, err)
	}
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	q := Request{p.Target, "bot"}
	var stop string
	for _, id := range []string{"check-2", "check-3"} {
		apply(t, s, Event{Snapshot: true, Pull: &p, Reviews: []Review{
			{Request: q, Result: "running", Observed: base},
			{Request: q, Result: "running", Observed: base.Add(-time.Minute), CheckID: id},
		}})
		read("b", "", s.Now)
		runs, stop, err = s.V2Cancellation(b.Key())
		if err != nil || stop == first || len(runs) != 2 || !slices.ContainsFunc(runs, func(r ImportedRun) bool { return r.CheckID == id }) {
			t.Fatalf("earlier run missing from cancellation: %v %s %v", runs, stop, err)
		}
		if id == "check-2" {
			first = stop
		}
	}
	h := Hold{Target: b, Reason: "verified", ReconciledV2: true}
	for _, digest := range []string{"", first} {
		h.CancelPrior = digest
		if err := s.Check(Event{At: s.Now, Hold: &h}); err == nil {
			t.Fatal("accepted a missing or changed cancellation witness")
		}
	}
	h.CancelPrior = stop
	apply(t, s, Event{Hold: &h})
	if len(s.PendingReviews()) != 0 || s.Jobs[b.Key()].Hold != "verified" {
		t.Fatal("cancellation failed to preserve the hold or retire the old run")
	}
	apply(t, s, Event{Hold: &Hold{Target: b, Release: true}})
	for _, head := range []string{"a", "c"} {
		read(head, "clean", base)
		d, err := s.Why("o/r", 1, s.Now)
		if err != nil || d.Action != "done" {
			t.Fatalf("undated receipt masked review on %s: %+v %v", head, d, err)
		}
	}
}
