package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestExactRefusalCanRetryOnlyItsOwnCommand(t *testing.T) {
	for _, test := range []string{"after post", "during post", "after push", "lost response", "same second", "old edit", "different head", "generic", "active review"} {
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
			case "lost response":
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
			case "old edit":
				refusal.CommentCreatedAt = issued.Add(-2 * time.Hour)
			}
			reviews := []Review{refusal}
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
			if test == "during post" || test == "lost response" {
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
				case "different head", "generic", "same second", "old edit", "active review":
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
