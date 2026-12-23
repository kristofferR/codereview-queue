package v3

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

func askOf(p Pull, name string) Event { return Event{Ask: &Ask{Request{p.Target, name}}} }

// Asking again drops one reviewer's word and nobody else's.
func TestAskingOneReviewerAgain(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate, "rabbit": {Mode: "optional"}}}))
	answers := []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}, {Request: Request{p.Target, "cubic"}, Result: "clean", Observed: j.s.Now}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: answers})
	why(t, j.s, p.Target, j.s.Now, "done")
	if again, err := j.s.CanAsk(Request{p.Target, "codex"}, j.s.Now); err != nil || !again {
		t.Fatal(again, err)
	}
	if again, err := j.s.CanAsk(Request{p.Target, "rabbit"}, j.s.Now); err != nil || again {
		t.Fatal("an optional one that was never asked", again, err)
	}
	j.record(askOf(p, "codex"))
	asked := j.s.Now
	for _, s := range j.both() {
		d := why(t, s, p.Target, s.Now, "review")
		if reviewer(d, "codex").Status != "ready" || reviewer(d, "cubic").Status != "clean" || s.NextCommand("cubic", s.Now) != nil || s.NextCommand("rabbit", s.Now) != nil {
			t.Fatalf("asks somebody else as well: %+v", d.Reviewers)
		}
		next := s.NextCommand("codex", s.Now)
		if next == nil || !next.ConfirmationAfter.Equal(asked) {
			t.Fatalf("an older comment could pass for this request: %+v", next)
		}
		if _, err := s.CanAsk(Request{p.Target, "codex"}, s.Now); err == nil || !strings.Contains(err.Error(), "already in the queue") {
			t.Fatal(err)
		}
	}
	j.refuses(askOf(p, "codex"), "already in the queue")

	// GitHub still shows the old answer. It counts for nothing now.
	j.record(Event{Pull: &p, Snapshot: true, Reviews: answers})
	why(t, j.s, p.Target, j.s.Now, "review")
	j.ask(p, "codex")
	if j.s.NextCommand("codex", j.s.Now.Add(time.Hour)) != nil {
		t.Fatal("asked twice")
	}
	j.refuses(askOf(p, "codex"), "a moment ago")
	fresh := append(answers, Review{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now})
	j.record(Event{Pull: &p, Snapshot: true, Reviews: fresh})
	for _, s := range j.both() {
		why(t, s, p.Target, s.Now, "done")
		if s.NextCommand("codex", s.Now) != nil {
			t.Fatal("still wants an answer")
		}
	}
	// A person may do that as often as they like, on one commit.
	j.record(askOf(p, "codex"))
	why(t, j.s, p.Target, j.s.Now, "review")
	if j.s.Check(Event{At: j.s.Now, Version: 24, Ask: &Ask{Request{p.Target, "cubic"}}}) == nil {
		t.Fatal("an older record asks again")
	}
}

// A reviewer that was asked long ago and never answered is asked once more.
func TestAskingWhoeverNeverAnswered(t *testing.T) {
	j, p := nativeJournal(t)
	never := Duration(0)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}, Deadline: &never}),
		Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}}})
	first := j.ask(p, "rabbit")
	j.refuses(askOf(p, "rabbit"), "a moment ago")
	j.at = 14 * time.Minute
	j.record(Event{Tick: true})
	j.refuses(askOf(p, "rabbit"), "a moment ago")
	j.at = 20 * time.Minute
	j.record(askOf(p, "rabbit"))
	for _, s := range j.both() {
		if s.Busy("rabbit", s.Now) != 0 || len(s.PendingReviews()) != 0 {
			t.Fatal("the old request still holds its slot")
		}
		next := s.NextCommand("rabbit", s.Now)
		if next == nil || next.RetryOf != 0 || !next.ConfirmationAfter.After(first) {
			t.Fatalf("%+v", next)
		}
	}
	// It answers the old request after all, before the new one is sent.
	late := []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: base.Add(4 * time.Second)}, {Request: Request{p.Target, "rabbit"}, Result: "clean", Observed: j.s.Now.Add(time.Second)}}
	j.at += time.Minute
	j.record(Event{Pull: &p, Snapshot: true, Reviews: late})
	if why(t, j.s, p.Target, j.s.Now, "done"); j.s.NextCommand("rabbit", j.s.Now) != nil {
		t.Fatal("asks although it has answered")
	}
}

// crq repeats a request that got no reaction. One that a person asked for is
// not repeated, because that person can do it.
func TestAPersonsRequestIsNotRepeated(t *testing.T) {
	j, p := nativeJournal(t)
	never := Duration(0)
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "assistant", Set: Reviewer{Login: dialect.CodexBotLogin, Command: "@codex review"}}},
		set(Rule{ID: "one", Scope: Scope{Repo: "o/r"}, Only: true, Reviewers: map[string]Selection{"assistant": gate}, Deadline: &never}), Event{Pull: &p, Snapshot: true})
	repeats := func(sent time.Time) bool {
		return j.s.NextCommand("assistant", sent.Add(time.Hour)) != nil
	}
	if !repeats(j.ask(p, "assistant")) {
		t.Fatal("this reviewer's silence means nothing, so the test does not either")
	}
	j.at = time.Hour
	j.record(askOf(p, "assistant"))
	if repeats(j.ask(p, "assistant")) {
		t.Fatal("one press of a button posts two comments")
	}
	j.at = 2 * time.Hour
	j.record(Event{Tick: true}, askOf(p, "assistant"))
	if j.s.NextCommand("assistant", j.s.Now) == nil {
		t.Fatal("nobody can ask it again")
	}
}

// Asking one of several that still owe an answer changes nothing for the rest.
func TestAskingAgainWhileOthersAreAwaited(t *testing.T) {
	j, p := nativeJournal(t)
	never := Duration(0)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": gate, "rabbit": {Mode: "optional"}}, Deadline: &never}))
	j.record(Event{Pull: &p, Snapshot: true})
	j.ask(p, "codex")
	j.at = 20 * time.Minute
	j.record(askOf(p, "codex"))
	for _, s := range j.both() {
		if s.NextCommand("rabbit", s.Now) == nil {
			t.Fatal("the optional one is left out although the round goes on")
		}
	}
	// A dismissal opens the whole round again, also for one asked alone before.
	j, p = nativeJournal(t)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": {Mode: "optional"}}}),
		Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}}}, askOf(p, "codex"))
	found := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now.Add(time.Second), Findings: []Finding{{ID: "f1", Title: "Wrong", Head: p.Head}}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}})
	if j.s.NextCommand("rabbit", j.s.Now) != nil {
		t.Fatal("asked although nobody was waited for")
	}
	j.record(Event{Resolve: &Resolution{Target: p.Target, ID: "f1", Reason: "wrong"}})
	for _, s := range j.both() {
		if s.NextCommand("rabbit", s.Now) == nil {
			t.Fatal("a new round leaves the optional one out")
		}
	}
}

// What became of its limit says nothing about whether it is still at work.
func TestALimitDoesNotMakeItIdle(t *testing.T) {
	j, p := nativeJournal(t)
	soon := Duration(5 * time.Minute)
	j.record(set(Rule{ID: "soon", Scope: Scope{Repo: "o/r"}, Deadline: &soon, OnTimeout: TimeoutSkip}), Event{Pull: &p, Snapshot: true})
	j.ask(p, "codex")
	j.at = 10 * time.Minute
	j.record(Event{Tick: true})
	if d, _ := j.s.Why("o/r", p.PR, j.s.Now); reviewer(d, "codex").Status != "skipped" {
		t.Fatalf("%+v", d.Reviewers)
	}
	j.refuses(askOf(p, "codex"), "a moment ago")
	j.at = 40 * time.Minute
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "running", Observed: j.s.Now}}})
	j.refuses(askOf(p, "codex"), "right now")
}

// Done can also mean that nobody answered in time. That is not something to
// merge with one press among others.
func TestNobodyMergesWhatNobodyReviewed(t *testing.T) {
	j, p := nativeJournal(t)
	window := Duration(10 * time.Minute)
	j.record(set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &window, OnTimeout: TimeoutSkip}))
	p.Head, p.Merge = strings.Repeat("e", 40), "ready"
	j.record(Event{Pull: &p, Snapshot: true})
	j.at = time.Hour
	j.record(Event{Tick: true})
	why(t, j.s, p.Target, j.s.Now, "done")
	j.refuses(Event{Merge: &Merge{Target: p.Target, Base: p.BaseBranch, Method: "squash", Person: true}}, "no reviewer has reviewed it")
}

// A local model reports with its receipt, which asking again would make useless.
// And like an optional bot, one that nobody waited for stays out of it.
func TestAskingAgainAndLocalModels(t *testing.T) {
	j, p := nativeJournal(t)
	never := Duration(0)
	j.edit("local", func(r *Reviewer) { r.Slots, r.Lease = 1, Duration(time.Hour) })
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"local": {Mode: "optional"}}, Deadline: &never}))
	j.record(Event{Request: &Request{p.Target, "local"}, RequestID: "local-1", ReviewBase: p.BaseHead})
	j.at = 20 * time.Minute
	j.record(Event{Tick: true})
	j.refuses(askOf(p, "local"), "right now")

	j, p = nativeJournal(t)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"local": {Mode: "optional"}}}),
		Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "codex"}, Result: "clean", Observed: j.s.Now}}}, askOf(p, "codex"))
	for _, s := range j.both() {
		if s.Next("local", s.Now) != nil || len(s.Plan(s.Now)["local"]) != 0 || len(s.Plan(s.Now)["codex"]) != 1 {
			t.Fatal("asks somebody else as well", s.Plan(s.Now))
		}
	}
	// Not even when it finds something this time.
	found := Review{Request: Request{p.Target, "codex"}, Result: "findings", Observed: j.s.Now.Add(time.Second), Findings: []Finding{{ID: "f1", Title: "Wrong", Head: p.Head}}}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{found}})
	for _, s := range j.both() {
		if why(t, s, p.Target, s.Now, "fix"); s.Next("local", s.Now) != nil || len(s.Plan(s.Now)["local"]) != 0 {
			t.Fatal("the answer brings somebody else along", s.Plan(s.Now))
		}
	}
	j.record(askOf(p, "local"))
	for _, s := range j.both() {
		if s.Next("local", s.Now) == nil || len(s.Plan(s.Now)["local"]) != 1 {
			t.Fatal("does not ask whom the person named", s.Plan(s.Now))
		}
	}
}

func TestWhoCannotBeAskedAgain(t *testing.T) {
	found := func(p Pull, name, result string) Event {
		return Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, name}, Result: result, Observed: base.Add(4 * time.Second)}}}
	}
	for name, tc := range map[string]struct {
		play func(*journal, *Pull)
		want string
	}{
		"right now": {func(j *journal, p *Pull) { j.record(found(*p, "codex", "running")) }, "right now"},
		"not asked here": {func(j *journal, p *Pull) {
			j.record(set(Rule{ID: "off", Reviewers: map[string]Selection{"codex": {Mode: "off"}, "cubic": gate}}))
		}, "does not review"},
		"account out": {func(j *journal, p *Pull) {
			j.record(Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: base, Means: "usage limit"}})
		}, "account is out"},
		"on hold": {func(j *journal, p *Pull) {
			j.record(found(*p, "codex", "clean"), Event{Hold: &Hold{Target: p.Target, Reason: "wait"}})
		}, "nobody can be asked"},
		"another commit": {func(j *journal, p *Pull) {
			next := *p
			next.Head = strings.Repeat("c", 40)
			j.record(found(next, "codex", "clean"))
		}, "another commit"},
		"being merged": {func(j *journal, p *Pull) {
			j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{Merge: new("squash")}}}, found(*p, "codex", "clean"))
			m := mergeOf(*p)
			j.record(Event{Merge: &m})
		}, "nobody can be asked"},
	} {
		t.Run(name, func(t *testing.T) {
			j, p := nativeJournal(t)
			tc.play(j, &p)
			j.refuses(askOf(p, "codex"), tc.want)
		})
	}
	// A request whose reply was lost may be on GitHub already.
	j, p := nativeJournal(t)
	j.record(Event{Reserve: &Request{p.Target, "codex"}})
	j.record(Event{Delivery: &Delivery{Status: "uncertain", Handoff: j.s.Seq, Reason: "no reply"}})
	if _, err := j.s.CanAsk(Request{p.Target, "codex"}, j.s.Now.Add(time.Hour)); !errors.Is(err, ErrSending) {
		t.Fatal(err)
	}
}

// A person may merge what crq itself would not, and accepts what is missing.
// Nobody merges what is not done.
func TestAPersonMerges(t *testing.T) {
	window := Duration(10 * time.Minute)
	second := set(Rule{ID: "second", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"cubic": {Mode: "required"}}})
	skip := set(Rule{ID: "skip", Scope: Scope{Repo: "o/r"}, Deadline: &window, DeadlineFor: "cubic", OnTimeout: TimeoutSkip})
	for name, tc := range map[string]struct {
		pull   func(*Pull)
		events func(Pull) []Event
		want   string
	}{
		"not opted in, another method": {},
		"without one that was skipped": {events: func(Pull) []Event { return []Event{second, skip} }},
		"while an optional one runs": {events: func(p Pull) []Event {
			return []Event{set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": {Mode: "optional"}}}),
				{Pull: &p, Snapshot: true, Reviews: reviewed(p, Review{Request: Request{p.Target, "rabbit"}, Result: "running", Observed: base.Add(5 * time.Second)})}}
		}},
		"not reviewed": {events: func(p Pull) []Event { return []Event{{Pull: &p, Snapshot: true}} }, want: "not done"},
		"held":         {events: func(p Pull) []Event { return []Event{{Hold: &Hold{Target: p.Target, Reason: "later"}}} }, want: "on hold"},
		"in a stack":   {pull: func(p *Pull) { p.Stack, p.StackBase = "4", "main" }, want: "stack"},
		"from a fork":  {pull: func(p *Pull) { p.HeadRepo, p.ManagedHead = "other/r", false }, want: "fork"},
		"not to main":  {pull: func(p *Pull) { p.BaseBranch = "next" }, want: "default branch"},
	} {
		t.Run(name, func(t *testing.T) {
			j, p := nativeJournal(t)
			if tc.pull != nil {
				tc.pull(&p)
			}
			j.record(Event{Pull: &p, Snapshot: true, Reviews: reviewed(p)})
			if tc.events != nil {
				j.record(tc.events(p)...)
			}
			j.at = time.Hour // every limit has passed
			m := Merge{Target: p.Target, Base: p.BaseBranch, Method: "rebase", Person: true}
			if tc.want != "" {
				j.refuses(Event{Merge: &m}, tc.want)
				return
			}
			alone := m
			alone.Person = false
			if j.s.Check(Event{At: j.s.Now, Version: JournalVersion, Merge: &alone}) == nil || j.s.Check(Event{At: j.s.Now, Version: 24, Merge: &m}) == nil {
				t.Fatal("crq did that by itself, or in an older journal")
			}
			for range mergeAttempts + 1 { // GitHub's refusals only stop crq
				j.record(Event{Merge: &m})
				blocked := m
				blocked.Receipt, blocked.Status, blocked.Reason, blocked.RetryAt = j.s.Seq, MergeBlocked, "GitHub refused the merge", j.s.Now.Add(time.Hour)
				j.record(Event{Merge: &blocked})
			}
			for _, s := range j.both() {
				if last := s.LastMerge(p.Key()); !last.Person || last.Method != "rebase" {
					t.Fatalf("%+v", last)
				}
			}
		})
	}
}
