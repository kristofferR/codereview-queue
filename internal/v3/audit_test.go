package v3

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Synthetic histories from the T3 audit, pinned to the intended action after
// each event. A transient false done is a failure even if the last row is safe.
func TestAuditHistories(t *testing.T) {
	for _, tc := range []struct{ name, actions string }{
		{"ci-pending", "review wait fix done"},
		{"cooldown-near-deadline", "review review wait wait advance"},
		{"dismissal", "review wait fix review"},
		{"late-finding", "review wait done review done done fix"},
		{"metadata-refresh", "review wait done wait wait done"},
		{"no-review", "review blocked"},
		{"other-reviewer", "review wait done fix"},
		{"parent-moved", "wait wait wait wait"}, // this legacy trace has no verified stack root
		{"priority-after-cooldown", "review review wait wait review"},
		{"push-hint", "review wait done wait wait"},
		{"resolved-thread", "review fix review"},
		{"running-during-cooldown", "review wait wait wait done"},
		{"stale-answer", "review wait done review review"},
		{"withdrawal", "review done blocked"},
		{"worker-retry-redelivery", "review wait fix review review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, actions := replayAudit(t, tc.name)
			if !slices.Equal(actions, strings.Fields(tc.actions)) {
				t.Errorf("got %v, want %s", actions, tc.actions)
			}
			d, err := s.Why("example/app", 2, s.Now)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "worker-retry-redelivery":
				if len(d.Findings) != 0 || len(d.Resolutions) != 1 || d.Resolutions[0].ID != "body-1" {
					t.Fatalf("redelivery changed settled work: %+v", d)
				}
			case "stale-answer", "withdrawal":
				if len(d.Reviewers) != 1 || d.Reviewers[0].Name != "metered" || d.Reviewers[0].AnsweredHead != "" {
					t.Fatalf("counted a stale or withdrawn result: %+v", d)
				}
				if tc.name == "stale-answer" && (d.Pull.Head != "cc33333" || d.Reviewers[0].Status != "ready") {
					t.Fatalf("lost the current request: %+v", d)
				}
			case "priority-after-cooldown":
				if o := s.Next("metered", s.Now); o == nil || o.PR != 2 || s.Jobs[o.Key()].Rounds[o.Head].Priority != 3 {
					t.Fatal("explicitly prioritized handoff lost its place")
				}
			}
		})
	}
}

func replayAudit(t *testing.T, name string) (*State, []string) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "audit", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var got []string
	s, err := ReplayEach(f, func(s *State) error {
		if s.Jobs["example/app#2"] != nil {
			d, err := s.Why("example/app", 2, s.Now)
			if err != nil {
				return err
			}
			got = append(got, d.Action)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, got
}

func TestRoundLimitCountsDeliveredHeadsOnlyOnce(t *testing.T) {
	s := New()
	policy := fixPolicy()
	limit := 2
	policy.Rules = append(policy.Rules, Rule{ID: "limit", MaxReviewRounds: &limit})
	apply(t, s, Event{At: base, Policy: policy})
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	for _, head := range []string{"a", "a", "b"} {
		p.Head = head
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Observed: s.Now, Result: "clean"}}})
		why(t, s, p.Target, s.Now, "done")
	}
	p.Head = "c"
	apply(t, s, Event{Pull: &p})
	if d := why(t, s, p.Target, s.Now, "blocked"); d.ReviewedHeads != 2 || s.Next("bot", s.Now) != nil {
		t.Fatal(d)
	}
	apply(t, s, Event{Policy: fixPolicy()})
	why(t, s, p.Target, s.Now, "review")
}

func historicalTrace(t *testing.T, events ...Event) *bytes.Buffer {
	t.Helper()
	var log bytes.Buffer
	for i, e := range events {
		if e.At.IsZero() {
			e.At = base.Add(time.Duration(i) * time.Minute)
		}
		if err := json.NewEncoder(&log).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	return &log
}

func TestHistoricalStageAndSlotSurviveConfirmation(t *testing.T) {
	p := fixPolicy()
	p.Reviewers["second"] = Reviewer{Model: "test2", Slots: 1}
	p.Rules[0].Reviewers["second"] = Selection{Mode: "required", Stage: 1}
	a := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	first, second := Request{a.Target, "bot"}, Request{a.Target, "second"}
	events := []Event{
		{Policy: p}, {Pull: &a},
		{Review: &Review{Request: first, Result: "findings", Findings: []Finding{{ID: "f", Title: "issue"}}}},
		{Resolve: &Resolution{a.Target, "f", "by design"}},
		{Request: &second},
	}
	s, err := Replay(historicalTrace(t, events...))
	if err != nil {
		t.Fatal(err)
	}
	if end, ok := s.activeSlot(second, s.Now); !ok || !end.Equal(base.Add(31*time.Minute)) {
		t.Fatal("historical slot did not keep its original deadline", end)
	}
	if pending := s.PendingReviews(); len(pending) != 1 || pending[0].Handoff != 5 || pending[0].Request != second {
		t.Fatal("lost historical receipt", pending)
	}
	if offer := s.Next(first.Reviewer, s.Now); offer == nil || offer.Request != first {
		t.Fatal("old first-stage answer certified the new confirmation", offer)
	}
	late := Event{At: base.Add(32 * time.Minute), Review: &Review{Request: second, Handoff: 5, Result: "running"}}
	if _, err := Replay(historicalTrace(t, append(events, late)...)); err == nil || !strings.Contains(err.Error(), "record 6") {
		t.Fatal("confirmation extended an old lease", err)
	}
	events[4].Version = JournalVersion
	if _, err := Replay(historicalTrace(t, events...)); err == nil || !strings.Contains(err.Error(), "record 5") {
		t.Fatal("new journal skipped stage one", err)
	}
}

func TestLegacyMetadataGrantKeepsVerificationFence(t *testing.T) {
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	req := Request{p.Target, "bot"}
	log := historicalTrace(t, Event{Policy: fixPolicy()}, Event{Pull: &p, Snapshot: true},
		Event{Invalidate: []Target{p.Target}}, Event{Pull: &p}, Event{Request: &req},
		Event{Version: JournalVersion, Review: &Review{Request: req, Handoff: 5, Result: "clean"}})
	s, err := Replay(log)
	if err != nil {
		t.Fatal(err)
	}
	if d := why(t, s, p.Target, s.Now, "wait"); !d.Unverified || len(s.PendingReviews()) > 0 {
		t.Fatal("recovered receipt changed the verification requirement", d)
	}
	apply(t, s, Event{Pull: &p, Snapshot: true})
	why(t, s, p.Target, s.Now, "done")
}

func TestOldHandoffPredatesConfirmationAndDefaultLimit(t *testing.T) {
	a := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	events := []Event{
		{Policy: fixPolicy()},
		{Pull: &a, Snapshot: true, Reviews: []Review{{Request: Request{a.Target, "bot"}, Result: "findings", Observed: base, Findings: []Finding{{ID: "f", Title: "issue"}}}}},
		{Resolve: &Resolution{a.Target, "f", "by design"}},
	}
	b := Pull{Target: Target{"o/r", 2, "b"}, Merge: "ready"}
	for _, head := range strings.Fields("a b c d e f g h i j") {
		p := b
		p.Head = head
		events = append(events, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: base}}})
	}
	b.Head = "next"
	events = append(events, Event{Pull: &b}, Event{Request: &Request{b.Target, "bot"}})
	s, err := Replay(historicalTrace(t, events...))
	if err != nil {
		t.Fatal(err)
	}
	if pending := s.PendingReviews(); len(pending) != 1 || pending[0].Target != b.Target {
		t.Fatal("new confirmation displaced a historical handoff", pending)
	}
	why(t, s, a.Target, s.Now, "review")
	b.Head = "another"
	apply(t, s, Event{Pull: &b})
	why(t, s, b.Target, s.Now, "blocked")
}

func TestExpiredReceiptStillNeedsReconciliation(t *testing.T) {
	s := New()
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	apply(t, s, Event{At: base, Policy: fixPolicy()})
	apply(t, s, Event{Pull: &p})
	req := Request{p.Target, "bot"}
	first := apply(t, s, Event{Request: &req})
	apply(t, s, Event{Review: &Review{Request: req, Handoff: first, Result: "running"}})
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: req, Unbound: true, Result: "findings", Observed: s.Now, Findings: []Finding{{ID: "other", Title: "comment"}}}}})
	apply(t, s, Event{At: base.Add(5 * time.Minute), Resolve: &Resolution{p.Target, "other", "by design"}})
	second := apply(t, s, Event{At: base.Add(31 * time.Minute), Request: &req})
	if pending := s.PendingReviews(); len(pending) != 2 || pending[0].Handoff != first || pending[1].Handoff != second {
		t.Fatal(pending)
	}
	apply(t, s, Event{Review: &Review{Request: req, Handoff: first, Result: "clean"}})
	why(t, s, p.Target, s.Now, "wait")
	if pending := s.PendingReviews(); len(pending) != 1 || pending[0].Handoff != second {
		t.Fatal(pending)
	}
	if _, held := s.activeSlot(req, s.Now); !held {
		t.Fatal("a late result released the new receipt")
	}
}

func TestConfirmationCannotReusePriorReceiptOrSnapshot(t *testing.T) {
	for _, name := range []string{"dismissal", "resolved-thread"} {
		t.Run(name, func(t *testing.T) {
			s, _ := replayAudit(t, name)
			j := s.Jobs["example/app#2"]
			last := j.History[0]
			if last.Handoff > 0 {
				last.Result, last.Findings, last.Observed = "clean", nil, time.Time{}
				apply(t, s, Event{Review: &last})
			} else {
				apply(t, s, Event{Pull: &j.Pull, Snapshot: true, Reviews: []Review{last}})
			}
			d := why(t, s, j.Pull.Target, s.Now, "review")
			if len(d.Findings) != 0 || d.ConfirmationAfter.IsZero() || !d.StartedAt.Equal(d.ConfirmationAfter) {
				t.Fatalf("bad confirmation: %+v", d)
			}
			offer := s.Next("metered", s.Now)
			if offer == nil {
				t.Fatal("missing confirmation offer")
			}
			id := apply(t, s, Event{Request: &offer.Request})
			why(t, s, j.Pull.Target, s.Now, "wait")
			res := Review{Request: offer.Request, Handoff: id, Result: "clean"}
			apply(t, s, Event{Review: &res})
			why(t, s, j.Pull.Target, s.Now, "done")
			res.Result, res.Findings = "findings", []Finding{{ID: "second", Head: res.Head, Title: "another issue"}}
			apply(t, s, Event{Review: &res})
			apply(t, s, Event{Resolve: &Resolution{Target: j.Pull.Target, ID: "second", Reason: "false positive"}})
			why(t, s, j.Pull.Target, s.Now, "blocked")
			if s.Next("metered", s.Now) != nil {
				t.Fatal("confirmation looped")
			}
			p := j.Pull
			p.Head = "changed"
			apply(t, s, Event{Pull: &p})
			why(t, s, p.Target, s.Now, "review")
		})
	}
}

func TestResolvedThreadsNeedEvidenceOfANewSameHeadReview(t *testing.T) {
	started, saved := base.Add(1500*time.Millisecond), base.Add(10*time.Second)
	fresh := saved.Add(time.Second)
	for _, tc := range []struct {
		name, previousHead string
		submitted          time.Time
		onePass            bool
		want               string
	}{
		{"new submission", "current", fresh, false, "review"},
		{"same second", "current", started.Truncate(time.Second), false, "review"},
		{"during slow read", "current", base.Add(3 * time.Second), false, "review"},
		{"initial scan", "", fresh, false, "done"},
		{"new head", "previous", fresh, false, "done"},
		{"older submission", "current", base, false, "done"},
		{"one pass", "current", fresh, true, "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			policy := fixPolicy()
			policy.Rules[0].OnePass = &tc.onePass
			apply(t, s, Event{At: base, Policy: policy})
			p := Pull{Target: Target{"example/app", 1, tc.previousHead}, Merge: "ready"}
			if tc.previousHead != "" {
				e, _ := s.Observation(p, nil)
				e.ReadStartedAt, e.At = started, saved
				apply(t, s, e)
			}
			p.Head, p.Threads = "current", map[string]bool{"thread:new": true}
			e, _ := s.Observation(p, []Review{{Request: Request{p.Target, "bot"}, Result: "findings",
				Observed: tc.submitted, Findings: []Finding{{ID: "thread:new", Title: "boundary"}}}})
			e.At = fresh
			apply(t, s, e)
			why(t, s, p.Target, s.Now, tc.want)
		})
	}
}

func TestConfirmedOnlyAfterFinalDismissalAndOnePassOptOut(t *testing.T) {
	for _, once := range []bool{true, false} {
		s := New()
		policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "a"}}, Rules: []Rule{{ID: "gate", OnePass: &once, Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
		p := Pull{Target: Target{"example/app", 1, "v1"}, Merge: "ready"}
		apply(t, s, Event{At: base, Policy: &policy})
		apply(t, s, Event{Pull: &p})
		req := Request{p.Target, "bot"}
		apply(t, s, Event{Review: &Review{Request: req, Result: "findings", Findings: []Finding{{ID: "1", Title: "first"}, {ID: "2", Title: "second"}}}})
		apply(t, s, Event{Resolve: &Resolution{p.Target, "1", "not applicable"}})
		if d := why(t, s, p.Target, s.Now, "fix"); !d.ConfirmationAfter.IsZero() {
			t.Fatal("premature confirmation")
		}
		apply(t, s, Event{Resolve: &Resolution{p.Target, "2", "intentional"}})
		want := "review"
		if once {
			want = "done"
		}
		d := why(t, s, p.Target, s.Now, want)
		if len(d.Resolutions) != 2 || d.Resolutions[1].Reason != "intentional" || d.OnePass != once {
			t.Fatalf("lost dismissal history: %+v", d)
		}
	}
}

func TestPriorWorkerSatisfiesOnlyExplicitOnce(t *testing.T) {
	s := New()
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	apply(t, s, Event{At: base, Policy: fixPolicy()})
	apply(t, s, Event{Pull: &p})
	req := s.Next("bot", s.Now).Request
	id := apply(t, s, Event{Request: &req})
	apply(t, s, Event{Review: &Review{Request: req, Handoff: id, Result: "clean"}})
	p.Head = "b"
	apply(t, s, Event{Pull: &p})
	why(t, s, p.Target, s.Now, "review")
	policy := fixPolicy()
	policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", Once: true}
	apply(t, s, Event{Policy: policy})
	d := why(t, s, p.Target, s.Now, "done")
	if d.Reviewers[0].AnsweredHead != "a" || d.Reviewers[0].Status != "answered_once" || s.Next("bot", s.Now) != nil {
		t.Fatal("prior answer misrepresented", d)
	}
	apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "running", Observed: s.Now}}})
	why(t, s, p.Target, s.Now, "wait")
}

func TestParentInvalidationBlocksAllDescendants(t *testing.T) {
	s := New()
	policy := Policy{Reviewers: map[string]Reviewer{"bot": {Model: "a"}}, Rules: []Rule{{ID: "gate", Reviewers: map[string]Selection{"bot": {Mode: "required"}}}}}
	apply(t, s, Event{At: base, Policy: &policy})
	var pulls []Pull
	for i, branch := range []string{"one", "two", "three"} {
		p := Pull{Target: Target{"example/app", i + 1, branch}, Stack: "7", Branch: branch, DefaultBranch: "main", BaseBranch: "main", BaseHead: "root", Merge: "ready"}
		if i > 0 {
			p.BaseBranch, p.BaseHead = pulls[i-1].Branch, pulls[i-1].Head
		}
		pulls = append(pulls, p)
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{{Request: Request{p.Target, "bot"}, Result: "clean", Observed: s.Now}}})
		why(t, s, p.Target, s.Now, "done")
	}
	apply(t, s, Event{Invalidate: []Target{pulls[0].Target}})
	why(t, s, pulls[2].Target, s.Now, "wait")
	pulls[0].Head = "new"
	apply(t, s, Event{Pull: &pulls[0], Snapshot: true})
	why(t, s, pulls[2].Target, s.Now, "wait")
	pulls[1].BaseHead = "new"
	pulls[1].Head = "restacked"
	apply(t, s, Event{Pull: &pulls[1]})
	why(t, s, pulls[2].Target, s.Now, "wait")
	pulls[2].BaseHead = "restacked"
	apply(t, s, Event{Pull: &pulls[2]})
	why(t, s, pulls[2].Target, s.Now, "done")
	// Switching the stack to another branch needs a matching root witness
	// and consistent observations through all its dependent PRs.
	pulls[0].BaseBranch = "release"
	apply(t, s, Event{Pull: &pulls[0]})
	why(t, s, pulls[2].Target, s.Now, "wait")
	for i := range pulls {
		pulls[i].StackBase = "release"
		apply(t, s, Event{Pull: &pulls[i]})
	}
	why(t, s, pulls[2].Target, s.Now, "done")
	pulls[1].StackBase = "another-release"
	apply(t, s, Event{Pull: &pulls[1]})
	why(t, s, pulls[2].Target, s.Now, "wait")
}

func TestEditedCommentNeedsFreshConfirmation(t *testing.T) {
	s := New()
	apply(t, s, Event{At: base, Policy: fixPolicy()})
	p := Pull{Target: Target{"o/r", 1, "a"}, Merge: "ready"}
	r := Review{Request: Request{p.Target, "bot"}, CommentID: 12, Body: "reviewed", Result: "clean"}
	refresh := func() {
		r.Observed = s.Now
		apply(t, s, Event{Pull: &p, Snapshot: true, Reviews: []Review{r}})
	}
	refresh()
	apply(t, s, Event{Review: &Review{Request: r.Request, Unbound: true, Result: "findings", Findings: []Finding{{ID: "f", Title: "check the setting"}}}})
	apply(t, s, Event{Resolve: &Resolution{p.Target, "f", "intentional"}})
	apply(t, s, Event{Tick: true})
	refresh()
	why(t, s, p.Target, s.Now, "review")
	r.Body += "\n<!-- updated footer -->"
	refresh()
	why(t, s, p.Target, s.Now, "review")
	r.Result = "running"
	refresh()
	why(t, s, p.Target, s.Now, "wait")
	r.Result = "clean"
	refresh()
	why(t, s, p.Target, s.Now, "done")
}
