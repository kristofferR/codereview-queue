package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func none(string) bool { return false }

// A silent request and its one retry are the longest life a request comment
// can have. Neither may go while anything could still read it.
func TestRequestCommentIsSpentOnlyOnceSettled(t *testing.T) {
	events, p, req := silentCommand()
	s, log := New(), new(bytes.Buffer)
	record := func(e Event) {
		t.Helper()
		if e.At.IsZero() {
			e.Version, e.At = JournalVersion, s.Now.Add(time.Second)
		}
		if err := json.NewEncoder(log).Encode(e); err != nil {
			t.Fatal(err)
		}
		apply(t, s, e)
	}
	keeps := func(when string) {
		t.Helper()
		if got := s.NextTidy(none, s.Now); len(got) != 0 {
			t.Fatalf("%s: would delete %+v", when, got)
		}
		if s.Check(Event{Version: JournalVersion, At: s.Now, Tidy: &Tidy{Handoff: 3, Status: TidyReserved}}) == nil {
			t.Fatalf("%s: the journal reserved the deletion", when)
		}
	}
	for _, e := range events[:3] {
		record(e)
	}
	keeps("while the reply may be lost")
	record(events[3])
	keeps("while the request is unanswered")
	at := s.Now.Add(15 * time.Minute)
	record(Event{Version: JournalVersion, At: at, Reserve: &req})
	keeps("while the retry checks the original")
	record(Event{Delivery: &Delivery{Handoff: 5, Status: "posted", CommentID: 502, CreatedAt: at.Add(time.Second), Actor: "operator"}})
	keeps("while both may still get a reaction")
	running := Review{Request: req, Result: "running", Observed: s.Now.Add(time.Second)}
	record(Event{Pull: &p, Snapshot: true, Reviews: []Review{running}})
	keeps("while the reviewer works")
	answer := Review{Request: req, Result: "clean", Observed: s.Now.Add(time.Second)}
	record(Event{Pull: &p, Snapshot: true, Reviews: []Review{running, answer}})

	ready := s.NextTidy(none, s.Now)
	if len(ready) != 2 || ready[0].Handoff != 3 || ready[1].Handoff != 5 || len(s.NextTidy(func(string) bool { return true }, s.Now)) != 0 {
		t.Fatalf("expected the request and its retry: %+v", ready)
	}
	record(Event{Hold: &Hold{Target: p.Target, Reason: "look first"}})
	keeps("on hold")
	record(Event{Hold: &Hold{Target: p.Target, Release: true}})
	record(Event{Invalidate: []Target{p.Target}})
	keeps("without a complete observation")
	record(Event{Pull: &p, Snapshot: true, Reviews: []Review{running, answer}})
	closed := p
	closed.Closed = true
	record(Event{Pull: &closed, Snapshot: true, Reviews: []Review{running, answer}})
	keeps("closed")
	record(Event{Pull: &p, Snapshot: true, Reviews: []Review{running, answer}})

	before := why(t, s, p.Target, s.Now, "fix")
	retry := s.Now.Add(time.Hour)
	for _, bad := range []Event{
		{Version: 20, Tidy: &Tidy{Handoff: 3, Status: TidyReserved}},
		{Version: JournalVersion, Tidy: &Tidy{Handoff: 4, Status: TidyReserved}},
		{Version: JournalVersion, Tidy: &Tidy{Handoff: 3, Status: TidySkipped}},
		{Version: JournalVersion, Tidy: &Tidy{Handoff: 3, Status: TidyDeleted}},
		{Version: JournalVersion, Tidy: &Tidy{Handoff: 3, Status: TidyBlocked, Reason: "never reserved", RetryAt: retry}},
	} {
		bad.At = s.Now
		if s.Check(bad) == nil {
			t.Fatalf("accepted %+v", bad.Tidy)
		}
	}
	record(Event{Tidy: &Tidy{Handoff: 3, Status: TidyReserved}})
	if s.CanDelete(3) != nil || s.CanDelete(5) == nil || !s.Commands()[0].Removed() {
		t.Fatal("only the reserved comment may be deleted, and it may already be gone")
	}
	record(Event{Tidy: &Tidy{Handoff: 3, Status: TidyBlocked, Reason: "throttled", RetryAt: retry}})
	if got := s.NextTidy(none, s.Now); len(got) != 1 || got[0].Handoff != 5 || len(s.NextTidy(none, retry)) != 2 {
		t.Fatalf("a refusal waits its turn: %+v", got)
	}
	record(Event{Version: JournalVersion, At: retry, Tidy: &Tidy{Handoff: 3, Status: TidyReserved}})
	record(Event{Tidy: &Tidy{Handoff: 3, Status: TidyDeleted}})
	record(Event{Tidy: &Tidy{Handoff: 5, Status: TidySkipped, Reason: "edited since"}})
	view, err := Replay(bytes.NewReader(log.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []*State{s, view} {
		cmds := state.Commands()
		after := why(t, state, p.Target, state.Now, "fix")
		if len(cmds) != 2 || !cmds[0].Removed() || cmds[0].Outcome.CommentID != 501 || cmds[1].Removed() || len(state.NextTidy(none, state.Now)) != 0 ||
			after.Reviewers[0].Status != before.Reviewers[0].Status || state.NextCommand(req.Reviewer, state.Now) != nil {
			t.Fatalf("deleting a comment changed what was asked: %+v", cmds)
		}
	}
}

func TestLostDeletionStaysReserved(t *testing.T) {
	events, p, req := silentCommand()
	s := New()
	for _, e := range events {
		apply(t, s, e)
	}
	answer := Review{Request: req, Result: "clean", Observed: s.Now.Add(time.Second)}
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{answer}})
	apply(t, s, Event{Version: JournalVersion, Tidy: &Tidy{Handoff: 3, Status: TidyReserved}})
	// A push in between makes the comment no less gone.
	next := p
	next.Head = strings.Repeat("d", 40)
	apply(t, s, Event{Version: JournalVersion, Pull: &next, Snapshot: true})
	if got := s.NextTidy(none, s.Now); len(got) != 1 || !got[0].Removed() {
		t.Fatalf("nothing would settle the reservation: %+v", got)
	}
	merged := next
	merged.Closed, merged.Merged = true, true
	apply(t, s, Event{Version: JournalVersion, Pull: &merged, Snapshot: true})
	apply(t, s, Event{Version: JournalVersion, At: s.Now.Add(KeepMerged + time.Hour), Tick: true})
	if got := trimmed(t, s).NextTidy(none, s.Now); len(got) != 1 {
		t.Fatalf("trimming dropped an unsettled deletion: %+v", got)
	}
	apply(t, s, Event{Version: JournalVersion, Tidy: &Tidy{Handoff: 3, Status: TidyDeleted}})
}

func TestRepositoryCanKeepItsRequests(t *testing.T) {
	j, p := nativeJournal(t)
	req := Request{p.Target, "codex"}
	j.record(Event{Reserve: &req})
	sent := j.s.Seq
	at := j.s.Now.Add(time.Second)
	j.record(Event{Delivery: &Delivery{Handoff: sent, Status: "posted", CommentID: 501, CreatedAt: at, Actor: "operator"}})
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: req, Result: "clean", Observed: j.s.Now.Add(time.Second)}}})
	if got := j.s.NextTidy(none, j.s.Now); len(got) != 1 || got[0].Handoff != sent {
		t.Fatalf("tidying is on unless a repository says otherwise: %+v", got)
	}
	j.record(Event{Repo: &RepoRecord{Repo: "o/r", Options: Options{KeepRequests: new(true)}}})
	j.refuses(Event{Tidy: &Tidy{Handoff: sent, Status: TidyReserved}}, "no request comment")
	j.record(Event{Repo: &RepoRecord{Repo: "o/r"}}, Event{Tidy: &Tidy{Handoff: sent, Status: TidyReserved}}, Event{Tidy: &Tidy{Handoff: sent, Status: TidyDeleted}})
	for _, s := range j.both() {
		if !s.Commands()[0].Removed() {
			t.Fatal("lost the record of a deleted comment")
		}
	}
}
