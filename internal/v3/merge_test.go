package v3

import (
	"strings"
	"testing"
	"time"
)

// mergeJournal holds a finished pull request in a repository that opted in.
// Codex is required and has reviewed this commit. Rabbit is optional.
func mergeJournal(t *testing.T) (*journal, Pull) {
	t.Helper()
	j, p := nativeJournal(t)
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}},
		set(Rule{ID: "optional", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": {Mode: "optional"}}}),
		Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
	return j, p
}

func reviewed(p Pull, more ...Review) []Review {
	return append([]Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base.Add(5 * time.Second)}}, more...)
}

func mergeOf(p Pull) Merge { return Merge{Target: p.Target, Base: p.BaseBranch, Method: "squash"} }

func anyPull(string) bool { return false }

func TestMergeNeedsMoreThanDone(t *testing.T) {
	running := func(p Pull) []Review {
		return reviewed(p, Review{Request: Request{p.Target, "rabbit"}, Result: "running", Observed: base.Add(5 * time.Second)})
	}
	for name, tc := range map[string]struct {
		pull    func(*Pull)
		reviews func(Pull) []Review
		event   func(Pull) Event
		after   time.Duration
		want    string
	}{
		"ready":            {},
		"not opted in":     {event: func(Pull) Event { return Event{Repo: &RepoRecord{Repo: "o/r"}} }, want: "has not chosen"},
		"other method":     {event: func(Pull) Event { return Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("rebase")}}} }, want: "has not chosen"},
		"draft":            {pull: func(p *Pull) { p.Draft = true }, want: "draft"},
		"closed":           {pull: func(p *Pull) { p.Closed = true }, want: "closed"},
		"excluded":         {pull: func(p *Pull) { p.SkipReason = "has a skip label" }, want: "skip label"},
		"fork":             {pull: func(p *Pull) { p.HeadRepo, p.ManagedHead = "other/r", false }, want: "branches in the repository"},
		"native stack":     {pull: func(p *Pull) { p.Stack, p.StackBase = "4", "main" }, want: "stack"},
		"parent not in":    {pull: func(p *Pull) { p.BaseBranch = "parent" }, want: "default branch"},
		"merge gate waits": {pull: func(p *Pull) { p.Merge, p.Reason = "wait", "CI pending" }, want: "CI pending"},
		"finding": {reviews: func(p Pull) []Review {
			return reviewed(p, Review{Request: Request{p.Target, "rabbit"}, Result: "findings", Observed: base.Add(6 * time.Second),
				Findings: []Finding{{ID: "one", Title: "bug", Head: p.Head}}})
		}, want: "findings"},
		"no answer":  {reviews: func(Pull) []Review { return nil }, want: "not done"},
		"held":       {event: func(p Pull) Event { return Event{Hold: &Hold{Target: p.Target, Reason: "waiting for release"}} }, want: "waiting for release"},
		"unverified": {event: func(p Pull) Event { return Event{Invalidate: []Target{p.Target}} }, want: "observation"},
		"child branch": {event: func(p Pull) Event {
			p.PR, p.Head, p.Branch, p.BaseBranch = 2, strings.Repeat("c", 40), "child", p.Branch
			return Event{Pull: &p, Snapshot: true}
		}, want: "builds on this branch"},
		// The round itself ends after 30 minutes. The hold still applies then.
		"optional review running":       {reviews: running, after: 30 * time.Minute, want: "waiting for rabbit"},
		"optional review took too long": {reviews: running, after: 31 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			j, p := mergeJournal(t)
			if tc.pull != nil {
				tc.pull(&p)
			}
			reviews := reviewed(p)
			if tc.reviews != nil {
				reviews = tc.reviews(p)
			}
			j.record(Event{Pull: &p, Snapshot: true, Reviews: reviews})
			if tc.event != nil {
				j.record(tc.event(p))
			}
			at := j.s.Now.Add(time.Second)
			if tc.after != 0 {
				at = base.Add(tc.after)
			}
			until, err := j.s.CheckMerge(mergeOf(p), at)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused a finished pull request: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || (tc.after != 0) != until.After(at) {
				t.Fatalf("want %q, got %v until %v", tc.want, err, until)
			}
			m := mergeOf(p)
			if j.s.Check(Event{At: at, Version: JournalVersion, Merge: &m}) == nil {
				t.Fatal("the journal reserved a merge the rules refuse")
			}
		})
	}
}

// done can be reached without a required reviewer, or without anybody having
// seen this commit. A merge cannot.
func TestMergeNeedsRequiredReviewsOfThisCommit(t *testing.T) {
	window := Duration(10 * time.Minute)
	skip := set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &window, DeadlineFor: "cubic", OnTimeout: TimeoutSkip})
	second := set(Rule{ID: "second", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": {Mode: "required"}}})
	for name, tc := range map[string]struct {
		events []Event
		want   string
	}{
		"skipped": {[]Event{second, skip}, "cubic is required and has not reviewed this pull request (skipped)"},
		"waived": {[]Event{second, {Outage: &Outage{Reviewer: "cubic", Owner: "o", Since: base, Means: "usage limit"}}},
			"cubic is required and has not reviewed this pull request (waived)"},
		"answered an older commit": {[]Event{set(Rule{ID: "once", Scope: Scope{Repo: "o/r"},
			Reviewers: map[string]Selection{"codex": {Mode: "required", Once: true}}})}, "this exact commit"},
	} {
		t.Run(name, func(t *testing.T) {
			j, p := mergeJournal(t)
			j.record(tc.events...)
			answers := reviewed(p)
			if name == "answered an older commit" {
				p.Prior, answers = map[string]Witness{"codex": {Head: p.Head, Observed: base}}, nil
				p.Head = strings.Repeat("d", 40)
			}
			j.record(Event{Pull: &p, Snapshot: true, Reviews: answers})
			at := base.Add(time.Hour)
			why(t, j.s, p.Target, at, "done")
			if _, err := j.s.CheckMerge(mergeOf(p), at); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestMergeReservationOwnsTheCommitUntilSettled(t *testing.T) {
	j, p := mergeJournal(t)
	next := j.s.NextMerge(anyPull, j.s.Now)
	if next == nil || *next != mergeOf(p) || j.s.NextMerge(func(string) bool { return true }, j.s.Now) != nil {
		t.Fatalf("unexpected candidate %+v", next)
	}
	j.record(Event{Merge: next})
	receipt := j.s.Seq
	if err := j.s.CanSendMerge(receipt, j.s.Now); err != nil {
		t.Fatal(err)
	}
	why(t, j.s, p.Target, j.s.Now, "wait")
	again := mergeOf(p)
	j.refuses(Event{Merge: &again}, "already merging")
	settle := func(status, request, commit, reason string) Merge {
		m := mergeOf(p)
		m.Receipt, m.Status, m.Request, m.Commit, m.Reason = receipt, status, request, commit, reason
		return m
	}
	const id = "630b9d5e-3f2a-4f7e-8b0c-2d5f9a8c1e42"
	other := settle(MergeAccepted, id, "", "")
	other.Head = strings.Repeat("d", 40)
	for _, bad := range []Merge{other, settle(MergeAccepted, "", "", ""), settle(MergeMerged, "", "short", ""),
		settle(MergeMerged, id, "", ""), settle(MergeMerged, "", "", "and a reason"), settle(MergeBlocked, "", "", ""), settle("unknown", "", "", "x")} {
		if j.s.Check(Event{At: j.s.Now, Version: JournalVersion, Merge: &bad}) == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	// Whatever was reserved may already be on its way, so nobody is told that
	// a hold worked, and nobody starts fixing a commit that may be merged.
	j.refuses(Event{Hold: &Hold{Target: p.Target, Reason: "stop"}}, "cannot stop it")
	j.refuses(Event{Repo: &RepoRecord{Repo: "o/r"}}, "being merged")
	bug := reviewed(p, Review{Request: Request{p.Target, "rabbit"}, Result: "findings", Observed: j.s.Now,
		Findings: []Finding{{ID: "one", Title: "bug", Head: p.Head}}})
	j.record(Event{Pull: &p, Snapshot: true, Reviews: bug})
	if j.s.CanSendMerge(receipt, j.s.Now) == nil {
		t.Fatal("sent a merge with an open finding")
	}
	j.refuses(Event{Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "host", Runner: "manual", Lease: Duration(ManualLease), FixBase: p.Head}}, "being merged")
	accepted, merged := settle(MergeAccepted, id, "", ""), settle(MergeMerged, id, strings.Repeat("e", 40), "")
	j.record(Event{Merge: &accepted}, Event{Merge: &merged})
	for _, s := range j.both() {
		if last := s.LastMerge(p.Key()); last == nil || last.Merge != merged || len(s.PendingMerges()) != 0 {
			t.Fatalf("lost the merge record: %+v", last)
		}
		why(t, s, p.Target, s.Now, "wait") // until GitHub shows it closed
	}
}

func TestRefusedMergeStopsAfterThreeAttempts(t *testing.T) {
	j, p := mergeJournal(t)
	for range mergeAttempts {
		m := mergeOf(p)
		j.record(Event{Merge: &m})
		m.Receipt, m.Status, m.Reason, m.RetryAt = j.s.Seq, MergeBlocked, "GitHub refused the merge", j.s.Now.Add(10*time.Minute)
		j.record(Event{Merge: &m})
		if until, err := j.s.CheckMerge(mergeOf(p), j.s.Now); err == nil || !until.Equal(m.RetryAt) && !strings.Contains(err.Error(), "yourself") {
			t.Fatalf("retried at once: %v, %v", until, err)
		}
		j.at += 10 * time.Minute
	}
	if _, err := j.s.CheckMerge(mergeOf(p), j.s.Now.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "merge it yourself") {
		t.Fatalf("kept asking: %v", err)
	}
	p.Head = strings.Repeat("d", 40)
	answer := reviewed(p)
	answer[0].Observed = j.s.Now
	j.record(Event{Pull: &p, Snapshot: true, Reviews: answer})
	if _, err := j.s.CheckMerge(mergeOf(p), j.s.Now); err != nil {
		t.Fatalf("a new commit starts over: %v", err)
	}
}

func TestOnlyAJournalWithSettingsMerges(t *testing.T) {
	m, p := dispatchFixture()
	j := &journal{t: t, s: New()}
	j.record(Event{Import: &m}, Event{Pull: &p, Snapshot: true})
	j.refuses(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}}, "migrate it")
	merge := mergeOf(p)
	j.refuses(Event{Merge: &merge}, "has not chosen")
	native, _ := nativeJournal(t)
	native.refuses(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("fast")}}}, "merge, squash or rebase")
	if native.s.Check(Event{At: native.s.Now, Version: 20, Merge: &merge}) == nil {
		t.Fatal("an older journal version admitted a merge")
	}
}

func TestTrimKeepsAPendingMerge(t *testing.T) {
	j, p := mergeJournal(t)
	m := mergeOf(p)
	j.record(Event{Merge: &m})
	m.Receipt = j.s.Seq
	p.Closed, p.Merged, p.Merge = true, true, ""
	j.record(Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
	j.at += KeepMerged + time.Hour
	j.record(Event{Tick: true})
	next := trimmed(t, j.s)
	if got := next.PendingMerges(); len(got) != 1 || got[0].Receipt != m.Receipt {
		t.Fatalf("dropped a merge GitHub has not settled: %+v", got)
	}
	m.Status = MergeMerged
	j.record(Event{Merge: &m})
	j.at += KeepMerged + time.Hour
	j.record(Event{Tick: true})
	if trimmed(t, j.s).Jobs[p.Key()] != nil {
		t.Fatal("kept a settled merge for ever")
	}
}
