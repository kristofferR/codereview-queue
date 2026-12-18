package v3

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// A transferred writer already posted a required request under v16.
// The PR now needs a conflict fix, which must wait for the review.
func silentCommand() ([]Event, Pull, Request) {
	m, p := dispatchFixture()
	reviewer := m.Policy.Reviewers["bot"]
	reviewer.Login = dialect.CodexBotLogin
	m.Policy.Reviewers["assistant"] = reviewer
	window := Duration(3 * time.Hour)
	m.Policy.Rules[0].Deadline = &window
	m.Policy.Rules[0].Reviewers = map[string]Selection{"assistant": {Mode: "required", MustAnswer: true}}
	p.Merge, p.Reason, p.Conflict = "fix", "merge conflict", true
	req := Request{p.Target, "assistant"}
	at := base.Add(3 * time.Second)
	return []Event{
		{Version: 16, At: base, Import: &m},
		{Version: 16, At: base.Add(time.Second), Pull: &p, Snapshot: true},
		{Version: 16, At: base.Add(2 * time.Second), Reserve: &req},
		{Version: 16, At: at, Delivery: &Delivery{Handoff: 3, Status: "posted", CommentID: 501, CreatedAt: at, Actor: "operator"}},
	}, p, req
}

func TestSilentCommandRetryAndRecovery(t *testing.T) {
	events, p, req := silentCommand()
	s := New()
	var trace bytes.Buffer
	record := func(e Event) {
		t.Helper()
		apply(t, s, e)
		if err := json.NewEncoder(&trace).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range events {
		record(e)
	}
	posted := s.Now
	at := posted.Add(15 * time.Minute)
	d := why(t, s, p.Target, posted, "wait")
	if d.RecheckAt == nil || !d.RecheckAt.Equal(at) || !d.Reviewers[0].RetryAfter.Equal(at) ||
		s.NextCommand(req.Reviewer, at.Add(-time.Nanosecond)) != nil || s.Next(req.Reviewer, at) != nil {
		t.Fatal("wrong retry timer or allowed a worker to take the retry")
	}
	retry := s.NextCommand(req.Reviewer, at)
	if retry == nil || retry.RetryOf != 3 || retry.Request != req || !retry.After.Equal(posted) || !retry.Deadline.Equal(*d.Deadline) {
		t.Fatalf("missing or retimed command: %+v", retry)
	}
	if s.Check(Event{Version: 16, At: at, Reserve: &req}) == nil {
		t.Fatal("legacy replay admitted a retry")
	}
	record(Event{Version: JournalVersion, At: at, Reserve: &req})
	if err := s.CanDeliver(5, at); err != nil || s.NextCommand(req.Reviewer, at) != nil {
		t.Fatal("only the reserved retry may be sent", err)
	}
	record(Event{Version: JournalVersion, At: at, Delivery: &Delivery{Handoff: 5, Status: "uncertain", Reason: "reply lost"}})
	if s.NextCommand(req.Reviewer, at.Add(time.Hour)) != nil || s.CanDeliver(5, at) == nil {
		t.Fatal("an ambiguous POST must only be reconciled")
	}
	record(Event{Version: JournalVersion, At: at.Add(time.Minute), Delivery: &Delivery{Handoff: 5, Status: "adopted", CommentID: 502, CreatedAt: at, Actor: "operator"}})
	replayed, err := Replay(&trace)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []*State{s, replayed} {
		stalled := at.Add(15 * time.Minute)
		wait := why(t, state, p.Target, state.Now, "wait")
		if wait.RecheckAt == nil || !wait.RecheckAt.Equal(stalled) || !wait.Reviewers[0].RequestedAt.Equal(posted) ||
			!wait.Deadline.Equal(*d.Deadline) || state.commands[5].RetryOf != 3 || state.Usage["gate"] != 24 {
			t.Fatalf("retry changed the original review or cost: %+v", wait)
		}
		if pending := state.PendingReviews(); len(pending) != 1 || pending[0].Handoff != 3 || state.NextCommand(req.Reviewer, stalled) != nil {
			t.Fatalf("expected one outstanding review and no more retries: %+v", pending)
		}
		why(t, state, p.Target, stalled, "wait")
		apply(t, state, Event{Version: JournalVersion, At: stalled, ReadStartedAt: stalled, Pull: &p, Snapshot: true, Ack: &CommandAck{Handoff: 5}})
		block := why(t, state, p.Target, stalled, "blocked")
		if block.Reviewers[0].Status != "stalled" || block.DecisionPacket == nil || block.DecisionPacket.Kind != "review_stalled" {
			t.Fatal("a second silent command needs intervention")
		}
		// A completion first observed after escalation can answer the first
		// command even when the run started before the retry.
		started := Review{Request: req, CommentID: 51, DatedSummary: true, Observed: posted.Add(time.Minute), Result: "running"}
		clean := Review{Request: req, CommentID: 51, DatedSummary: true, Observed: stalled.Add(time.Minute), Result: "clean", CommentCreatedAt: base}
		apply(t, state, Event{Version: JournalVersion, At: stalled, Pull: &p, Snapshot: true, Reviews: []Review{started}})
		why(t, state, p.Target, stalled, "wait")
		apply(t, state, Event{Version: JournalVersion, At: clean.Observed, Pull: &p, Snapshot: true, Reviews: []Review{clean}})
		fix := why(t, state, p.Target, clean.Observed, "fix")
		if fix.Reviewers[0].AnsweredHead != p.Head || len(state.PendingReviews()) != 0 || state.NextCommand(req.Reviewer, clean.Observed) != nil {
			t.Fatal("a late answer should open the conflict fix and settle both comments")
		}
	}
}

func TestStalledCommandAllowsSameStagePeer(t *testing.T) {
	events, p, req := silentCommand()
	policy := &events[0].Import.Policy
	peer := policy.Reviewers[req.Reviewer]
	peer.Login = dialect.GreptileLogin
	policy.Reviewers["peer"] = peer
	policy.Rules[0].Reviewers["peer"] = Selection{Mode: "required"}
	s := New()
	for _, e := range events {
		apply(t, s, e)
	}
	at := s.Now.Add(15 * time.Minute)
	id := apply(t, s, Event{Version: JournalVersion, At: at, Reserve: &req})
	apply(t, s, Event{Version: JournalVersion, At: at, Delivery: &Delivery{Handoff: id, Status: "posted", CommentID: 502, CreatedAt: at, Actor: "operator"}})
	at = at.Add(15 * time.Minute)
	e := Event{Version: JournalVersion, At: at, Pull: &p, Snapshot: true, ReadStartedAt: at, Ack: &CommandAck{Handoff: id}}
	early, unrelated := e, e
	early.ReadStartedAt = at.Add(-time.Second)
	unrelated.Ack = &CommandAck{Handoff: id, CommentID: 503}
	if s.Check(early) == nil || s.Check(unrelated) == nil {
		t.Fatal("accepted an early check or a reaction on another comment")
	}
	apply(t, s, e)
	why(t, s, p.Target, at, "blocked")
	if next := s.NextCommand("peer", at); next == nil || next.Target != p.Target || s.NextCommand(req.Reviewer, at) != nil {
		t.Fatal("a stalled reviewer should leave an independent peer eligible")
	}
	if _, ok := s.RetryForCheck(req, at.Add(3*time.Hour)); ok {
		t.Fatal("the deadline should end acknowledgement checks")
	}
}

func TestSilentCommandGuards(t *testing.T) {
	for _, tc := range []string{"running with error", "unverified completion", "late submission", "ambiguous delivery", "insufficient budget", "deadline", "pacing", "other bot", "new head"} {
		t.Run(tc, func(t *testing.T) {
			events, p, req := silentCommand()
			policy := &events[0].Import.Policy
			cfg := policy.Reviewers[req.Reviewer]
			switch tc {
			case "ambiguous delivery":
				events[3].Delivery = &Delivery{Status: "uncertain", Handoff: 3, Reason: "lost reply"}
			case "insufficient budget":
				*policy.Rules[0].BudgetCents = 23
			case "deadline":
				*policy.Rules[0].Deadline = Duration(15 * time.Minute)
			case "pacing":
				cfg.Interval = Duration(time.Hour)
			case "other bot":
				cfg.Login = dialect.GreptileLogin
			}
			policy.Reviewers[req.Reviewer] = cfg
			s := New()
			for _, e := range events {
				apply(t, s, e)
			}
			posted := s.Now
			due := posted.Add(15 * time.Minute)
			review := Review{Request: req, Result: "clean", CommentID: 75, DatedSummary: true, CommentCreatedAt: base, Observed: posted.Add(time.Minute)}
			switch tc {
			case "running with error":
				start := Review{Request: req, Result: "running", CommentID: 75, DatedSummary: true, Observed: posted.Add(45 * time.Second)}
				notice := Review{Request: req, Result: "notice", Unbound: true, Observed: review.Observed, Notice: "review failed"}
				apply(t, s, Event{Version: JournalVersion, At: review.Observed, Pull: &p, Snapshot: true, Reviews: []Review{start, notice}})
				if r := why(t, s, p.Target, due, "wait").Reviewers[0]; r.Status != "running" || r.Notice == nil || !r.RetryAfter.IsZero() {
					t.Fatalf("notice obscured active review: %+v", r)
				}
				if s.NextCommand(req.Reviewer, due) != nil {
					t.Fatal("error notice started a duplicate")
				}
				review.Observed = posted.Add(4 * time.Minute)
				apply(t, s, Event{Version: JournalVersion, At: review.Observed, Pull: &p, Snapshot: true, Reviews: []Review{review, notice}})
				why(t, s, p.Target, due, "fix")
			case "unverified completion":
				apply(t, s, Event{Version: JournalVersion, At: review.Observed, Pull: &p, Snapshot: true, Reviews: []Review{review}})
				why(t, s, p.Target, due, "wait")
			case "late submission", "new head":
				id := apply(t, s, Event{Version: JournalVersion, At: due, Reserve: &req})
				update := Event{Version: JournalVersion, Pull: &p, Snapshot: true}
				if tc == "new head" {
					p.Head = p.BaseHead
				} else {
					update.Reviews = []Review{{Request: req, Result: "clean", Observed: due}}
				}
				apply(t, s, update)
				if s.CanDeliver(id, s.Now) == nil {
					t.Fatal("lost the final writer check")
				}
				apply(t, s, Event{Version: JournalVersion, Delivery: &Delivery{Handoff: id, Status: "blocked", Reason: "target changed"}})
				due = s.Now
			}
			if next := s.NextCommand(req.Reviewer, due); next != nil || s.Usage["gate"] != 12 {
				t.Fatalf("unexpected retry or charge: %+v %d", next, s.Usage["gate"])
			}
		})
	}
}
