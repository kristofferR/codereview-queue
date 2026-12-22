package v3

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Rabbit reviews one pull request at a time, a minute apart, and usually takes
// four minutes. Codex has no limit, and nobody knows how long it takes.
func TestPlanFollowsTheQueue(t *testing.T) {
	j, p := nativeJournal(t)
	j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}}))
	pull := func(n int) Pull {
		q := p
		q.PR, q.Head = n, strings.Repeat(string("0123456789abcdef"[n]), 40)
		return q
	}
	ask := func(q Pull) {
		j.record(Event{Reserve: &Request{q.Target, "rabbit"}})
		j.record(Event{Delivery: &Delivery{Status: "posted", Handoff: j.s.Seq, CommentID: int64(j.s.Seq), CreatedAt: j.s.Now.Add(time.Second), Actor: "operator"}})
	}
	answer := func(q Pull, took time.Duration) {
		asked := j.s.Now
		j.at += took
		q.Closed = true
		j.record(Event{Pull: &q, Snapshot: true, Reviews: []Review{{Request: Request{q.Target, "rabbit"}, Result: "clean", Observed: asked.Add(took)}}})
	}
	closed := p
	closed.Closed = true
	j.record(Event{Pull: &closed, Snapshot: true})
	for i, took := range []time.Duration{3, 4, 4, 5, 20} {
		q := pull(i + 2)
		j.record(Event{Pull: &q, Snapshot: true})
		ask(q)
		if i == 4 && j.s.Pace("rabbit").Median != 0 {
			t.Fatal("four answers are no habit")
		}
		answer(q, took*time.Minute)
	}
	if got := j.s.Pace("rabbit"); got != (Pace{Median: 4 * time.Minute, Slow: 20 * time.Minute, Samples: 5}) {
		t.Fatalf("%+v", got)
	}

	first, second, third := pull(10), pull(11), pull(12)
	for _, q := range []Pull{first, second, third} {
		j.record(Event{Pull: &q, Snapshot: true})
	}
	ask(first)
	j.record(Event{Prioritize: &third.Target})
	asked := j.s.Jobs[first.Key()].Rounds[first.Head].attempts["rabbit"].requested
	plan := func(now time.Time) []Planned {
		return j.s.Plan(now)["rabbit"]
	}
	for _, s := range j.both() {
		now := s.Now
		got := s.Plan(now)
		want := []Planned{
			{Request: Request{third.Target, "rabbit"}, Start: asked.Add(4 * time.Minute), End: asked.Add(8 * time.Minute)},
			{Request: Request{second.Target, "rabbit"}, Start: asked.Add(8 * time.Minute), End: asked.Add(12 * time.Minute)},
		}
		if r := got["rabbit"]; !slices.EqualFunc(r, want, func(a, b Planned) bool { return a.Request == b.Request && a.Start.Equal(b.Start) && a.End.Equal(b.End) }) {
			t.Fatalf("got %+v\nwant %+v", r, want)
		}
		if c := got["codex"]; len(c) != 3 || !c[0].Start.Equal(now) || !c[0].End.IsZero() || !c[2].Start.Equal(now) {
			t.Fatalf("codex takes them all now, for who knows how long: %+v", c)
		}
		if at, late := s.Expected(Request{first.Target, "rabbit"}, s.Pace("rabbit"), now); late || !at.Equal(asked.Add(4*time.Minute)) {
			t.Fatal(at, late)
		}
	}
	// Once the running one takes longer than usual, its slot is only free for
	// certain when its lease ends.
	late := asked.Add(5 * time.Minute)
	if at, over := j.s.Expected(Request{first.Target, "rabbit"}, j.s.Pace("rabbit"), late); !over || !at.IsZero() {
		t.Fatal("still expects an overdue answer", at, over)
	}
	if got := plan(late); len(got) != 2 || !got[0].Start.Equal(asked.Add(15*time.Minute)) || !got[1].Start.Equal(asked.Add(19*time.Minute)) {
		t.Fatalf("%+v", got)
	}
	// An allowance that is used up moves everything.
	until := j.s.Now.Add(20 * time.Minute)
	j.record(Event{Pull: &first, Snapshot: true, Reviews: []Review{
		{Request: Request{first.Target, "rabbit"}, Result: "clean", Observed: j.s.Now},
		{Request: Request{first.Target, "rabbit"}, Unbound: true, Result: "retry", Observed: j.s.Now, RetryAt: &until}}})
	if got := plan(j.s.Now); len(got) != 2 || !got[0].Start.Equal(until) || !got[1].Start.Equal(until.Add(4*time.Minute)) {
		t.Fatalf("%+v, want from %s", got, until)
	}
}

// Whatever crq would not do is not planned either.
func TestPlanKeepsToTheRulesOfAsking(t *testing.T) {
	clean := func(p Pull, name string) Review {
		return Review{Request: Request{p.Target, name}, Result: "clean", Observed: base.Add(5 * time.Second)}
	}
	need := func(name string, sel Selection) Event {
		return set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{name: sel}})
	}
	at := func(j *journal, name string) string {
		var out []string
		for _, p := range j.s.Plan(j.s.Now)[name] {
			when := "?"
			if !p.Start.IsZero() {
				when = p.Start.Sub(j.s.Now).String()
			}
			out = append(out, fmt.Sprintf("#%d %s", p.PR, when))
		}
		return strings.Join(out, ", ")
	}
	second := func(p Pull) Pull {
		p.PR, p.Head = 2, strings.Repeat("c", 40)
		return p
	}
	for name, tc := range map[string]struct {
		reviewer, want string
		play           func(*journal, Pull)
	}{
		"asked now": {"codex", "#1 0s", func(*journal, Pull) {}},
		"a comment that may have arrived": {"codex", "#1 ?, #2 ?", func(j *journal, p Pull) {
			next := second(p)
			j.record(Event{Pull: &next, Snapshot: true}, Event{Reserve: &Request{p.Target, "codex"}})
			j.record(Event{Delivery: &Delivery{Status: "uncertain", Handoff: j.s.Seq, Reason: "no reply"}})
		}},
		"required, and its account is out": {"rabbit", "", func(j *journal, p Pull) {
			j.record(need("rabbit", Selection{Mode: "optional"}), Event{Outage: &Outage{Reviewer: "codex", Owner: "o", Since: base, Means: "usage limit"}})
		}},
		"a model somebody has to start": {"local", "#1 ?", func(j *journal, p Pull) { j.record(need("local", gate)) }},
		"the first one may still begin by itself": {"shy", "#2 0s, #1 9m59s", func(j *journal, p Pull) {
			next := second(p)
			j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "shy", Set: Reviewer{Login: "shy[bot]", Command: "@shy review", SelfStart: Duration(10 * time.Minute)}}}, need("shy", gate),
				Event{Pull: &next, Snapshot: true, Reviews: []Review{clean(next, "codex")}})
			j.at = 10 * time.Minute
			late := p
			late.Head = strings.Repeat("d", 40)
			j.record(Event{Pull: &late, Snapshot: true, Reviews: []Review{clean(late, "codex")}}, Event{Prioritize: &late.Target})
		}},
		"its limit passes before its allowance is back": {"rabbit", "#1 ?", func(j *journal, p Pull) {
			window, until := Duration(30*time.Minute), base.Add(2*time.Hour)
			j.record(set(Rule{ID: "more", Scope: Scope{Repo: "o/r"}, Reviewers: map[string]Selection{"rabbit": gate}, Deadline: &window, OnTimeout: TimeoutSkip}),
				Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "rabbit"}, Unbound: true, Result: "retry", Observed: base.Add(5 * time.Second), RetryAt: &until}}})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			j, p := nativeJournal(t)
			tc.play(j, p)
			got := at(j, tc.reviewer)
			t.Log(got)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if next := j.s.NextCommand(tc.reviewer, j.s.Now); (next != nil) != strings.HasSuffix(strings.Split(got, ",")[0], " 0s") {
				t.Fatalf("planned %q, and would ask %+v", got, next)
			}
		})
	}

	// A limit that was lowered has to be reached again first.
	j, p := nativeJournal(t)
	two := j.s.Policy.Reviewers["rabbit"]
	two.Slots, two.Interval = 2, 0
	j.record(Event{ReviewerEdit: &ReviewerEdit{Name: "rabbit", Set: two}}, need("rabbit", gate))
	ends := []time.Duration{4 * time.Minute, 9 * time.Minute}
	for i := range ends {
		q := p
		q.PR, q.Head = 10+i, strings.Repeat(string("ab"[i]), 40)
		j.record(Event{Pull: &q, Snapshot: true})
		j.s.inFlight[Request{q.Target, "rabbit"}] = base.Add(time.Hour)
		j.s.Jobs[q.Key()].Rounds[q.Head].attempts["rabbit"] = attempt{requested: j.s.Now.Add(ends[i])}
	}
	one := two
	one.Slots = 1
	j.s.Policy.Reviewers["rabbit"] = one
	list := []Planned{{Request: Request{p.Target, "rabbit"}, from: j.s.Now}}
	for range paceSamples {
		// Five answers that took no time worth naming.
		j.s.Jobs[p.Key()].Rounds[fmt.Sprint(len(j.s.Jobs[p.Key()].Rounds))] = &Round{attempts: map[string]attempt{"rabbit": {requested: base, current: verdict{answered: base.Add(time.Second)}}}}
	}
	last := j.s.Jobs[Key("o/r", 11)].Rounds[strings.Repeat("b", 40)].attempts["rabbit"].requested.Add(time.Second)
	if got := j.s.schedule("rabbit", list, j.s.Now); len(got) != 1 || !got[0].Start.Equal(last) {
		t.Fatalf("got %+v, want it after both, at %s", got, last)
	}
}
