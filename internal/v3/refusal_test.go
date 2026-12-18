package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCancelOnClosureOnlyRetiresTheExactDeliveredRun(t *testing.T) {
	for _, test := range []string{"confirmed", "same second", "still active", "missing proof"} {
		t.Run(test, func(t *testing.T) {
			m, p := dispatchFixture()
			s := New()
			var log bytes.Buffer
			appendEvent := func(e Event) uint64 {
				t.Helper()
				if e.At.IsZero() {
					e.At = s.Now.Add(time.Second)
				}
				if err := json.NewEncoder(&log).Encode(e); err != nil {
					t.Fatal(err)
				}
				return apply(t, s, e)
			}
			appendEvent(Event{At: base, Version: 5, Import: &m})
			appendEvent(Event{Version: 5, Pull: &p, Snapshot: true})
			req := Request{p.Target, "bot"}
			id := appendEvent(Event{Version: 5, Reserve: &req})
			delivered := s.Now.Add(time.Second)
			appendEvent(Event{Version: 5, Delivery: &Delivery{Handoff: id, Status: "posted", Actor: "sender", CommentID: 5, CreatedAt: delivered}})
			start := delivered.Add(time.Second)
			active := Review{Request: req, Observed: start, Result: "running", CommentID: 7}
			appendEvent(Event{Version: 5, Pull: &p, Snapshot: true, Reviews: []Review{active}})
			p.Closed = true
			r := Review{Request: req, Unbound: true, CommentID: 7, Result: "notice", Notice: "failure", Observed: start.Add(time.Second)}
			appendEvent(Event{Version: 5, Pull: &p, Snapshot: true, Reviews: []Review{r}})
			if len(s.PendingReviews()) != 1 {
				t.Fatal("closure without proof released the command")
			}
			r.CommentCreatedAt = base
			r.RefusedRun = &RefusedRun{ID: "run", Head: p.Head, IntroducedAt: start}
			reviews := []Review{r}
			switch test {
			case "same second":
				r.RefusedRun.IntroducedAt = delivered.Add(time.Millisecond)
			case "still active":
				active.CommentID = 8
				reviews = append(reviews, active)
			case "missing proof":
				reviews[0].RefusedRun = nil
				reviews[0].CommentCreatedAt = time.Time{}
			}
			appendEvent(Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: reviews})
			replay, err := Replay(&log)
			if err != nil {
				t.Fatal(err)
			}
			for _, view := range []*State{s, replay} {
				settled := test == "confirmed"
				if (len(view.PendingReviews()) == 0) != settled || view.commands[id].RefusedAt.Equal(r.Observed) != settled {
					t.Fatal("wrong receipt settlement", view.PendingReviews())
				}
				if view.Usage["gate"] != 12 || !view.Until["bot"].IsZero() || view.NextCommand("bot", view.Now.Add(time.Hour)) != nil ||
					!view.Jobs[p.Key()].Rounds[p.Head].attempts["bot"].current.answered.IsZero() {
					t.Fatal("cancellation changed the charge, cooldown, answer or eligibility")
				}
			}
		})
	}
}

func TestExactRefusalCanRetryOnlyItsOwnCommand(t *testing.T) {
	for _, test := range []string{"after post", "during post", "after push", "lost response", "same second", "old edit", "verified edit", "other comment", "late proof", "same second edit", "duplicate", "duplicate before adoption", "different head", "generic", "active review"} {
		t.Run(test, func(t *testing.T) {
			m, p := dispatchFixture()
			s := New()
			var log bytes.Buffer
			record := func(e Event) uint64 {
				t.Helper()
				if e.At.IsZero() {
					e.At = s.Now.Add(time.Second)
				}
				e.Version = JournalVersion
				if err := json.NewEncoder(&log).Encode(e); err != nil {
					t.Fatal(err)
				}
				return apply(t, s, e)
			}
			record(Event{At: base, Import: &m})
			record(Event{Pull: &p, Snapshot: true})
			req := Request{p.Target, "bot"}
			id := record(Event{Reserve: &req})
			issued := s.Now.Add(3 * time.Second)
			outcome := Delivery{Handoff: id, Status: "posted", Actor: "sender", CommentID: 5, CreatedAt: issued}
			switch test {
			case "during post":
			case "lost response", "duplicate before adoption":
				record(Event{Delivery: &Delivery{Handoff: id, Status: "uncertain", Reason: "lost response"}})
			default:
				record(Event{At: issued, Delivery: &outcome})
			}
			if test == "after push" {
				p.Head = strings.Repeat("c", 40)
			}
			observed := issued.Add(2 * time.Second)
			reset := observed.Add(2 * time.Minute)
			refusal := Review{Request: Request{p.Target, "bot"}, CommentID: 17, CommentCreatedAt: observed, Observed: observed,
				Result: "retry", RetryAt: &reset, Unbound: true, RefusedRun: &RefusedRun{ID: "unique", Head: req.Head}}
			switch test {
			case "different head":
				refusal.RefusedRun.Head = strings.Repeat("d", 40)
			case "generic":
				refusal.RefusedRun = nil
				refusal.CommentCreatedAt = time.Time{}
			case "same second":
				refusal.CommentCreatedAt = issued.Add(time.Millisecond)
			case "old edit", "verified edit", "other comment", "late proof", "same second edit", "duplicate", "duplicate before adoption":
				refusal.CommentCreatedAt = issued.Add(-2 * time.Hour)
			}
			reviews := []Review{refusal}
			if test == "duplicate" || test == "duplicate before adoption" {
				older := refusal
				older.CommentID++
				older.RefusedRun = &RefusedRun{ID: "unique", Head: req.Head}
				refusal.RefusedRun.IntroducedAt = observed
				if test == "duplicate before adoption" {
					if len(s.PendingCommands(req.Key())) != 0 {
						t.Fatal("requested proof before delivery")
					}
					record(Event{At: observed, Pull: &p, Snapshot: true, Reviews: reviews})
				}
				reviews = append(reviews, older)
			}
			if test == "active review" {
				reviews = append(reviews, Review{Request: req, Observed: issued.Add(time.Second), Result: "running"})
			}
			if test == "lost response" {
				// A previously unseen edit to a different run arrives last.
				edited := refusal
				edited.CommentID, edited.CommentCreatedAt = 18, issued.Add(-time.Second)
				edited.RefusedRun = &RefusedRun{ID: "earlier", Head: req.Head}
				reviews = append(reviews, edited)
			}
			record(Event{At: observed, Pull: &p, Snapshot: true, Reviews: reviews})
			switch test {
			case "verified edit", "other comment", "late proof", "same second edit":
				// Upgrade an existing journal with the first complete history.
				proof := refusal
				proof.Observed = observed.Add(time.Second)
				proof.RefusedRun = &RefusedRun{ID: "unique", Head: req.Head, IntroducedAt: observed}
				switch test {
				case "other comment":
					proof.CommentID++
				case "late proof":
					proof.RefusedRun.IntroducedAt = proof.Observed
				case "same second edit":
					proof.RefusedRun.IntroducedAt = issued.Add(time.Millisecond)
				}
				record(Event{At: proof.Observed, Pull: &p, Snapshot: true, Reviews: []Review{proof}})
			}
			if test == "during post" || test == "lost response" || test == "duplicate before adoption" {
				if len(s.PendingReviews()) != 1 {
					t.Fatal("refusal retired a command before confirmation")
				}
				outcome.Status = "adopted"
				record(Event{Delivery: &outcome})
			}
			again, err := Replay(bytes.NewReader(log.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			for _, view := range []*State{s, again} {
				if !view.Until["bot"].Equal(reset) || view.NextCommand("bot", reset.Add(-time.Second)) != nil || view.Usage["gate"] != 12 {
					t.Fatal("wrong account block, admission or charge")
				}
				switch test {
				case "different head", "generic", "same second", "old edit", "active review", "other comment", "late proof", "same second edit", "duplicate", "duplicate before adoption":
					if len(view.PendingReviews()) != 1 || view.NextCommand("bot", reset) != nil {
						t.Fatal("unverified refusal retired a live command")
					}
				default:
					if len(view.PendingReviews()) != 0 {
						t.Fatal("rejected attempt still blocks rollback")
					}
					apply(t, view, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
					next := view.NextCommand("bot", reset)
					if next == nil || next.Target != p.Target || test != "after push" && !next.After.Equal(observed) {
						t.Fatal("no fresh offer with the right cutoff")
					}
					second := apply(t, view, Event{Version: JournalVersion, At: reset, Reserve: &next.Request})
					apply(t, view, Event{Version: JournalVersion, Delivery: &Delivery{Handoff: second, Status: "posted", Actor: "sender", CommentID: 6, CreatedAt: reset}})
					edit := refusal
					edit.Observed = reset.Add(2 * time.Second)
					newReset := reset.Add(time.Minute)
					edit.RetryAt = &newReset
					apply(t, view, Event{Version: JournalVersion, At: edit.Observed, Pull: &p, Snapshot: true, Reviews: []Review{edit}})
					if pending := view.PendingReviews(); len(pending) != 1 || pending[0].Handoff != second || view.NextCommand("bot", newReset) != nil {
						t.Fatal("a cosmetic edit retired a second command")
					}
				}
			}
		})
	}
}

func TestRefusalCollisionBeforeAdoption(t *testing.T) {
	for _, order := range []string{"new first", "old first", "later poll", "legacy"} {
		t.Run(order, func(t *testing.T) {
			m, p := dispatchFixture()
			req := Request{p.Target, "bot"}
			sent := base.Add(5 * time.Second)
			observed := sent.Add(time.Second)
			reset := observed.Add(time.Minute)
			fresh := Review{Request: req, CommentID: 9, CommentCreatedAt: observed, Observed: observed, Result: "retry", RetryAt: &reset, Unbound: true, RefusedRun: &RefusedRun{ID: "same", Head: p.Head}}
			older := fresh
			older.CommentID, older.CommentCreatedAt = 8, base.Add(-time.Hour)
			events := []Event{{Import: &m}, {Pull: &p, Snapshot: true}, {Reserve: &req}, {Delivery: &Delivery{Handoff: 3, Status: "uncertain", Reason: "lost response"}}}
			rs := []Review{fresh, older}
			switch order {
			case "old first":
				rs = []Review{older, fresh}
			case "later poll":
				events = append(events, Event{At: observed, Pull: &p, Snapshot: true, Reviews: []Review{fresh}})
				rs = []Review{older}
			}
			events = append(events, Event{At: observed.Add(time.Second), Pull: &p, Snapshot: true, Reviews: rs}, Event{Delivery: &Delivery{Handoff: 3, Status: "adopted", Actor: "sender", CommentID: 5, CreatedAt: sent}})
			var log bytes.Buffer
			s := New()
			for i, e := range events {
				if e.At.IsZero() {
					e.At = base.Add(time.Duration(i+1) * time.Second)
					if e.At.Before(s.Now) {
						e.At = s.Now
					}
				}
				e.Version = JournalVersion
				if order == "legacy" {
					e.Version = 4
				}
				if err := json.NewEncoder(&log).Encode(e); err != nil {
					t.Fatal(err)
				}
				apply(t, s, e)
			}
			replayed, err := Replay(&log)
			if err != nil {
				t.Fatal(err)
			}
			for _, view := range []*State{s, replayed} {
				if (len(view.PendingReviews()) == 0) != (order == "legacy") || !view.Until["bot"].Equal(reset) || view.Usage["gate"] != 12 {
					t.Fatal("ambiguous evidence or replay changed command settlement")
				}
			}
		})
	}
}

func TestNewRefusalCannotReviveDisqualifiedRun(t *testing.T) {
	for _, first := range []bool{false, true} {
		m, p := dispatchFixture()
		s := New()
		record := func(e Event) uint64 { e.Version = JournalVersion; return apply(t, s, e) }
		record(Event{At: base, Import: &m})
		record(Event{Snapshot: true, Pull: &p})
		req := Request{p.Target, "bot"}
		id := record(Event{Reserve: &req})
		sent := s.Now.Add(5 * time.Second)
		record(Event{At: sent, Delivery: &Delivery{Handoff: id, Status: "posted", Actor: "sender", CommentID: 5, CreatedAt: sent}})
		after := sent.Add(time.Second)
		reset := after.Add(time.Hour)
		fresh := Review{Request: req, CommentID: 7, CommentCreatedAt: after, Observed: after, Result: "retry", RetryAt: &reset, Unbound: true, RefusedRun: &RefusedRun{ID: "same", Head: p.Head}}
		running := Review{Request: req, Observed: after, Result: "running"}
		record(Event{At: after, Pull: &p, Snapshot: true, Reviews: []Review{fresh, running}})
		older, duplicate := fresh, fresh
		older.CommentID, older.CommentCreatedAt = 8, sent.Add(-time.Second)
		older.RefusedRun = &RefusedRun{ID: "different", Head: p.Head}
		duplicate.CommentID = 9
		rs := []Review{older, duplicate}
		if first {
			rs[0], rs[1] = rs[1], rs[0]
		}
		record(Event{Pull: &p, Snapshot: true, Reviews: rs})
		if len(s.PendingReviews()) != 1 {
			t.Fatalf("disqualified refusal released a receipt (duplicate first=%v)", first)
		}
	}
}
