package v3

import (
	"strings"
	"testing"
	"time"
)

func TestTransferredSummaryPlanStillNeedsCurrentHeadReview(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].BudgetCents = nil
	m.Until = base.Add(10 * time.Minute)
	m.Jobs[p.Key()] = ImportedJob{Head: p.Head, Queued: true, RetryAt: m.Until}
	m.Policy.Reviewers["other"] = Reviewer{Login: "other[bot]", Command: "review"}
	sel := m.Policy.Rules[0].Reviewers
	sel["bot"] = Selection{Mode: "required", MustAnswer: true}
	sel["other"] = Selection{Mode: "required", MustAnswer: true, Stage: 1}
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	notice := Review{Request: Request{p.Target, "bot"}, CommentID: 12, Observed: base, Result: "notice", Unbound: true, SummaryOnly: true, Notice: "summary plan"}
	answer := Review{Request: Request{p.Target, "other"}, Observed: base, Result: "clean"}
	see := func(want string, reviews ...Review) Decision {
		t.Helper()
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: reviews})
		return why(t, s, p.Target, s.Now, want)
	}
	see("wait")
	first := s.Now.Add(time.Second)
	d := see("review", notice)
	offer := s.NextCommand("other", s.Now)
	if d.Reviewers[0].Status != "summary_only" || d.Reviewers[0].Mode != "optional" || d.Reviewers[0].AnsweredHead != "" ||
		s.NextCommand("bot", s.Now) != nil || offer == nil || !offer.StartedAt.Equal(first) {
		t.Fatalf("incorrect eligibility: %+v", d.Reviewers)
	}
	if d = see("done", notice, answer); !d.StartedAt.Equal(first) {
		t.Fatal("new observation reset the round clock")
	}
	// A missing plan footer or a public repository restores both gates.
	see("wait", answer)
	p.Public = true
	see("wait", notice, answer)
	p.Public = false
	see("done", notice, answer)
	p.Head = strings.Repeat("d", 40)
	notice.Head = p.Head
	see("review", notice)
	if s.NextCommand("other", s.Now) == nil {
		t.Fatal("prior clean review credited on a new head")
	}
	apply(t, s, Event{At: m.Until, Pull: &p, Snapshot: true})
	id := apply(t, s, Event{Reserve: &notice.Request})
	created := s.Now.Add(time.Second)
	apply(t, s, Event{At: created, Delivery: &Delivery{Handoff: id, Status: "posted", Actor: "operator", CommentID: 16, CreatedAt: created}})
	answer.Head, answer.Observed = p.Head, s.Now
	if d := see("wait", notice, answer); d.Reviewers[0].Status != "requested" || len(s.PendingReviews()) != 1 {
		t.Fatal("a plan notice masked an outstanding request")
	}
}

func TestSummaryPlanCannotWaiveTheLastReview(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{At: base, Import: &m})
	r := Review{Request: Request{p.Target, "bot"}, CommentID: 12, Observed: base, Result: "notice", Unbound: true, SummaryOnly: true, Notice: "summary plan"}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{r}})
	if d, err := s.Why(p.Repo, p.PR, s.Now); err != nil || d.Action == "done" || d.Reviewers[0].Mode != "required" {
		t.Fatal("a head with no co-reviewer passed", err)
	}
}

func TestSummaryOnlyReviewerClocks(t *testing.T) {
	m, p := dispatchFixture()
	m.Until = base.Add(time.Hour)
	limit := Duration(30 * time.Minute)
	m.Policy.Rules[0].Deadline, m.Policy.Rules[0].BudgetCents = &limit, nil
	m.Policy.Reviewers["other"] = Reviewer{Login: "other[bot]", Command: "review"}
	sel := m.Policy.Rules[0].Reviewers
	sel["other"] = Selection{Mode: "required", MustAnswer: true, Stage: 1}
	notice := Review{Request: Request{p.Target, "bot"}, CommentID: 12, Observed: base, Result: "notice", Unbound: true, SummaryOnly: true, Notice: "summary plan"}
	start := func(t *testing.T, mode string, reviews ...Review) *State {
		t.Helper()
		sel["bot"] = Selection{Mode: mode}
		s := New()
		apply(t, s, Event{At: base, Import: &m})
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: append([]Review{notice}, reviews...)})
		return s
	}
	t.Run("confirmation", func(t *testing.T) {
		s := start(t, "required", Review{Request: notice.Request, Observed: base, Result: "findings", Findings: []Finding{{ID: "item", Title: "comment"}}})
		apply(t, s, Event{Resolve: &Resolution{Target: p.Target, ID: "item", Reason: "already addressed"}})
		c := s.NextCommand("other", s.Now)
		if c == nil || !c.StartedAt.Equal(s.Now) || !c.ConfirmationAfter.Equal(s.Now) {
			t.Fatalf("confirmation did not start: %+v", c)
		}
	})
	t.Run("optional", func(t *testing.T) {
		until := m.Until
		m.Until = base.Add(time.Minute)
		defer func() { m.Until = until }()
		s := start(t, "optional")
		d := why(t, s, p.Target, m.Until, "review")
		if d.Reviewers[0].Status != "summary_only" || s.NextCommand("bot", m.Until) != nil {
			t.Fatalf("optional summary-only trigger: %+v", d.Reviewers)
		}
	})
	t.Run("footer withdrawn", func(t *testing.T) {
		other := Review{Request: Request{p.Target, "other"}, Observed: base, Result: "clean"}
		s := start(t, "required", other)
		first := s.Now
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{other}})
		d := why(t, s, p.Target, m.Until, "review")
		c := s.NextCommand("bot", m.Until)
		if !d.StartedAt.Equal(first) || c == nil || !c.StartedAt.Equal(m.Until) ||
			c.Deadline == nil || !c.Deadline.Equal(m.Until.Add(time.Duration(limit))) {
			t.Fatalf("primary did not retain its response window: %+v", c)
		}
	})
	t.Run("gated co-review", func(t *testing.T) {
		s := start(t, "required")
		first := s.Now
		removed := first.Add(5 * time.Minute)
		apply(t, s, Event{At: removed, Pull: &p, Snapshot: true})
		why(t, s, p.Target, m.Until, "review")
		c := s.NextCommand("bot", m.Until)
		if c == nil || !c.StartedAt.Equal(m.Until) {
			t.Fatalf("no primary offer at reset: %+v", c)
		}
		clean := Review{Request: notice.Request, Observed: m.Until, Result: "clean"}
		apply(t, s, Event{At: m.Until, Pull: &p, Snapshot: true, Reviews: []Review{clean}})
		c = s.NextCommand("other", s.Now)
		if c == nil || !c.StartedAt.Equal(first) || c.Deadline == nil || !c.Deadline.Equal(m.Until.Add(25*time.Minute)) {
			t.Fatalf("stand-in lost time behind the primary: %+v", c)
		}
	})
	t.Run("extended by another PR", func(t *testing.T) {
		other := Review{Request: Request{p.Target, "other"}, Observed: base, Result: "clean"}
		s := start(t, "required", other)
		moved := p
		moved.Head = strings.Repeat("d", 40)
		apply(t, s, Event{Pull: &moved, Snapshot: true})
		reset := m.Until.Add(time.Hour)
		another := p
		another.PR++
		warning := Review{Request: Request{another.Target, "bot"}, Result: "retry", RetryAt: &reset, Observed: base, Unbound: true}
		apply(t, s, Event{Pull: &another, Snapshot: true, Reviews: []Review{warning}})
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{other}})
		why(t, s, p.Target, m.Until, "wait")
		c := s.NextCommand("bot", reset)
		if c == nil || c.PR != p.PR || !c.StartedAt.Equal(reset) || c.Deadline == nil || !c.Deadline.Equal(reset.Add(time.Duration(limit))) {
			t.Fatalf("lost account extension: %+v", c)
		}
	})
	t.Run("already posted", func(t *testing.T) {
		s := start(t, "required")
		first := s.Now
		req := Request{p.Target, "other"}
		id := apply(t, s, Event{Reserve: &req})
		posted := s.Now.Add(time.Second)
		apply(t, s, Event{At: posted, Delivery: &Delivery{Handoff: id, Status: "posted", Actor: "operator", CommentID: 16, CreatedAt: posted}})
		apply(t, s, Event{At: first.Add(5 * time.Minute), Pull: &p, Snapshot: true})
		late := Review{Request: req, Observed: first.Add(31 * time.Minute), Result: "clean"}
		apply(t, s, Event{At: late.Observed, Pull: &p, Snapshot: true, Reviews: []Review{notice, late}})
		why(t, s, p.Target, s.Now, "blocked")
	})
	for _, source := range []string{"delayed adoption", "completed check"} {
		t.Run(source, func(t *testing.T) {
			s := start(t, "required")
			first := s.Now
			req := Request{p.Target, "other"}
			posted := first.Add(time.Minute)
			late := Review{Request: req, Observed: first.Add(31 * time.Minute), Result: "clean"}
			var id uint64
			if source == "delayed adoption" {
				id = apply(t, s, Event{Reserve: &req})
				apply(t, s, Event{At: posted, Delivery: &Delivery{Handoff: id, Status: "uncertain", Reason: "lost reply"}})
			} else {
				late.CheckStartedAt = posted
			}
			apply(t, s, Event{At: first.Add(5 * time.Minute), Pull: &p, Snapshot: true})
			apply(t, s, Event{At: first.Add(15 * time.Minute), Pull: &p, Snapshot: true, Reviews: []Review{notice}})
			if id != 0 {
				apply(t, s, Event{Delivery: &Delivery{Handoff: id, Status: "adopted", Actor: "operator", CommentID: 16, CreatedAt: posted}})
			}
			apply(t, s, Event{At: late.Observed, Pull: &p, Snapshot: true, Reviews: []Review{notice, late}})
			why(t, s, p.Target, s.Now, "blocked")
		})
	}
	t.Run("only paused time is returned", func(t *testing.T) {
		s := start(t, "required")
		first := s.Now
		at := func(minute int, reviews ...Review) {
			t.Helper()
			apply(t, s, Event{At: first.Add(time.Duration(minute) * time.Minute), Pull: &p, Snapshot: true, Reviews: reviews})
		}
		at(5)
		at(8)
		at(15, notice)
		c := s.NextCommand("other", s.Now)
		if c == nil || c.Deadline == nil || !c.Deadline.Equal(first.Add(40*time.Minute)) {
			t.Fatalf("co-review should have 25 minutes left: %+v", c)
		}
		at(42)
		at(45, notice)
		why(t, s, p.Target, s.Now, "blocked")
	})
}
