package v3

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDismissedIsWhatThisReviewerWasTold(t *testing.T) {
	s, policy := New(), fixPolicy()
	policy.Reviewers["other"] = Reviewer{Login: "other[bot]"}
	apply(t, s, Event{At: base, Policy: policy})
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	proof := "It fails."
	round := func(head, reviewer string, findings ...Finding) {
		p.Head = head
		var body strings.Builder
		for _, f := range findings {
			body.WriteString(f.Section() + "About " + f.ID + ".\n\n" + proof + "\n\n")
		}
		body.WriteString(NotShown + "logo.png")
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, reviewer}, Result: "findings", Observed: s.Now.Add(time.Second), Findings: findings, Body: body.String()}}})
	}
	dismiss := func(id, reason string) { apply(t, s, Event{Resolve: &Resolution{p.Target, id, reason}}) }

	long := strings.Repeat("ø", maxDismissalBytes)
	round("a", "bot", Finding{ID: "one", Title: "Overflow", Path: "a.go", Line: 1}, Finding{ID: "two", Title: "Race", Path: "b.go", Line: 2}, Finding{ID: "open", Title: "Leak"})
	dismiss("one", "prices are small")
	dismiss("two", long)
	round("a", "other", Finding{ID: "theirs", Title: "Typo"})
	dismiss("theirs", "not for bot")
	again := Finding{ID: "three", Title: "Overflow", Path: "a.go", Line: 9}
	round("b", "bot", again)
	dismiss("three", "still small")
	proof = "It also fails for small ones."
	round("b", "bot", again)

	got := s.Dismissed(Request{p.Target, "bot"})
	if len(got) != 3 || got[0] != (Dismissal{"Overflow", "a.go", 9, "About three.\n\nIt fails.", "still small"}) ||
		got[1].Title != "Race" || got[2].Detail != "About one.\n\nIt fails." || got[2].Reason != "prices are small" ||
		len(got[1].Reason) > maxDismissalBytes || !utf8.ValidString(got[1].Reason) {
		t.Fatalf("%.200v", got)
	}
	dismiss("three", "accepted")
	if got := s.Dismissed(Request{p.Target, "bot"}); len(got) != 4 || got[0].Detail != "About three.\n\nIt also fails for small ones." || got[1].Reason != "still small" {
		t.Fatalf("a reason belongs to the report it was given for: %.300v", got)
	}
	if got := s.Dismissed(Request{Target{"o/r", 2, "a"}, "bot"}); got != nil {
		t.Fatal("another pull request", got)
	}

	var many []Finding
	for i := range maxDismissals + 1 {
		many = append(many, Finding{ID: string(rune('A' + i)), Title: "Issue " + string(rune('A'+i))})
	}
	round("c", "bot", many...)
	for _, f := range many {
		dismiss(f.ID, "no")
	}
	if got := s.Dismissed(Request{p.Target, "bot"}); len(got) != maxDismissals || got[0].Title != many[maxDismissals].Title ||
		slices.ContainsFunc(got, func(d Dismissal) bool { return d.Title == many[0].Title }) {
		t.Fatal("the latest have to stay", got)
	}
}
