package v3

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDeadlineRuleValidation(t *testing.T) {
	unlimited, finite := Duration(0), Duration(time.Hour)
	for _, bad := range []Rule{
		{DeadlineFor: "missing", Deadline: &finite}, {DeadlineFor: "bot"},
		{OnTimeout: TimeoutSkip}, {OnTimeout: TimeoutHalt, Deadline: &unlimited},
		{OnTimeout: "ignore", Deadline: &finite},
	} {
		p := fixPolicy()
		bad.ID = "overlay"
		p.Rules = append(p.Rules, bad)
		if err := p.Validate(); err == nil {
			t.Errorf("accepted invalid rule %+v", bad)
		}
	}
	for _, raw := range []string{
		`{"deadline":"1h","deadline_for":null,"on_timeout":"skip"}`,
		`{"deadline":"1h","deadline_for":"","on_timeout":"skip"}`,
		`{"deadline":"1h","on_timeout":""}`,
	} {
		if err := json.Unmarshal([]byte(raw), new(Rule)); err == nil {
			t.Errorf("accepted ambiguous deadline %s", raw)
		}
	}
	for _, r := range []Rule{
		{ID: "targeted", DeadlineFor: "bot", Deadline: &unlimited},
		{ID: "timeout", Deadline: &finite, OnTimeout: TimeoutSkip},
	} {
		p := fixPolicy()
		p.Rules = append(p.Rules, r)
		for _, e := range []Event{{Policy: p}, {RuleEdit: &RuleEdit{ID: r.ID, Set: &r}}} {
			e.Version, e.At = 15, base
			if err := New().Check(e); err == nil || !strings.Contains(err.Error(), "version 16") {
				t.Fatal("new setting admitted before v16", err)
			}
		}
	}
}

func TestDeadlineRulePrecedence(t *testing.T) {
	m, p := dispatchFixture()
	hour, off := Duration(time.Hour), Duration(0)
	m.Policy.Reviewers["other"] = Reviewer{Login: "other[bot]"}
	expires := base.Add(time.Hour)
	targeted := Rule{ID: "off", Scope: Scope{Repo: p.Repo}, DeadlineFor: "bot", Deadline: &off}
	global := Rule{ID: "temporary", Scope: Scope{Repo: p.Repo}, Deadline: &hour, OnTimeout: TimeoutHalt, Expires: &expires}
	policy := m.Policy
	policy.Rules = append(policy.Rules, targeted, global)
	s := New()
	apply(t, s, Event{Version: JournalVersion, At: base, Policy: &policy})
	apply(t, s, Event{At: base, Pull: &p, Snapshot: true})
	r := why(t, s, p.Target, base, "review").Reviewers[0]
	if r.OnTimeout != TimeoutHalt || !r.MustAnswer || r.NoDeadline {
		t.Fatal("later global rule did not replace targeted deadline", r)
	}
	d := why(t, s, p.Target, expires, "review")
	r = d.Reviewers[0]
	if !r.NoDeadline || r.DeadlineRule != "off" || r.OnTimeout != "" || !d.StartedAt.Equal(base) {
		t.Fatal("targeted exemption was lost at expiry", r)
	}
	permanent := global
	permanent.ID, permanent.Expires = "fixed", nil
	if policy.preservesManualDeadline(&permanent, p, base) {
		t.Fatal("unlimited reviewer fallback can be shortened by a global deadline")
	}
	permanent.DeadlineFor = "other"
	if !policy.preservesManualDeadline(&permanent, p, base) {
		t.Fatal("unrelated reviewer blocked by an unlimited fallback")
	}
}

func TestReviewDeadlineModes(t *testing.T) {
	_, pull := dispatchFixture()
	hour := Duration(time.Hour)
	none := Duration(0)
	for _, tc := range []struct {
		name         string
		window       *Duration
		action       TimeoutAction
		must         bool
		want, status string
	}{
		{"unlimited", &none, "", true, "review", "ready"},
		{"skip", &hour, TimeoutSkip, true, "done", "skipped"},
		{"halt", &hour, TimeoutHalt, false, "blocked", "timed_out"},
		{"legacy required", &hour, "", false, "advance", "timed_out"},
		{"legacy mandatory", &hour, "", true, "blocked", "timed_out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixPolicy()
			r := &p.Rules[0]
			r.Deadline, r.OnTimeout = tc.window, tc.action
			r.Reviewers["bot"] = Selection{Mode: "required", MustAnswer: tc.must}
			s := New()
			apply(t, s, Event{Version: JournalVersion, At: base, Policy: p})
			apply(t, s, Event{At: base, Pull: &pull, Snapshot: true})
			end := base.Add(time.Hour)
			first := why(t, s, pull.Target, end.Add(-time.Nanosecond), "review")
			if (*tc.window == 0) != (first.RecheckAt == nil) || first.RecheckAt != nil && !first.RecheckAt.Equal(end) {
				t.Fatalf("unexpected wake %v", first.RecheckAt)
			}
			d := why(t, s, pull.Target, end, tc.want)
			got := d.Reviewers[0]
			if got.Status != tc.status || got.AnsweredHead != "" || got.OnTimeout != tc.action || (s.Next("bot", end) != nil) != (tc.status == "ready") {
				t.Fatal("wrong outcome or phantom answer", got)
			}
			if tc.action != TimeoutSkip {
				return
			}
			if !strings.Contains(d.Reason, "skipped") || got.Mode != "optional" || got.MustAnswer {
				t.Fatal("skip must be visible and clear only the review gate", d)
			}
			other := pull
			other.Merge = "blocked"
			apply(t, s, Event{At: end, Pull: &other, Snapshot: true})
			if d := why(t, s, other.Target, end, "blocked"); d.DecisionPacket == nil || d.DecisionPacket.Kind != "merge_gate" {
				t.Fatal("skip obscured the merge gate", d)
			}
			other.Head = strings.Repeat("e", 40)
			other.Merge = "ready"
			apply(t, s, Event{At: end, Pull: &other, Snapshot: true})
			why(t, s, other.Target, end, "review")
		})
	}
}

func TestReviewerDeadlineStageAndLease(t *testing.T) {
	_, pull := dispatchFixture()
	for _, globalUnlimited := range []bool{false, true} {
		p := fixPolicy()
		short, off := Duration(5*time.Minute), Duration(0)
		p.Reviewers["second"] = Reviewer{Model: "test"}
		p.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: true}
		p.Rules[0].Reviewers["second"] = Selection{Mode: "required", MustAnswer: true, Stage: 1}
		p.Rules[0].Deadline = &off
		limit := Rule{ID: "limited", DeadlineFor: "bot", Deadline: &short, OnTimeout: TimeoutSkip}
		if !globalUnlimited {
			p.Rules[0].Deadline, p.Rules[0].OnTimeout = &short, TimeoutSkip
			limit = Rule{ID: "unlimited", DeadlineFor: "second", Deadline: &off}
		}
		p.Rules = append(p.Rules, limit)
		s := New()
		apply(t, s, Event{Version: JournalVersion, At: base, Policy: p})
		apply(t, s, Event{At: base, Pull: &pull, Snapshot: true})
		first := Request{pull.Target, "bot"}
		second := Request{pull.Target, "second"}
		end := base.Add(5 * time.Minute)
		if s.Next("second", base) != nil {
			t.Fatal("lower stage was never required")
		}
		apply(t, s, Event{At: base, Request: &first})
		if until, live := s.ReviewSlot(first, base); !live || until != end {
			t.Fatal("bad timed lease", until)
		}
		d := why(t, s, pull.Target, end, "review")
		if d.Reviewers[0].Status != "skipped" || d.Reviewers[1].Status != "ready" || !d.Reviewers[1].NoDeadline || d.Reviewers[1].Due(d.Deadline) != nil {
			t.Fatal("wrong reviewer lost its gate", d.Reviewers)
		}
		apply(t, s, Event{At: end, Request: &second})
		if until, live := s.ReviewSlot(second, end); !live || !until.IsZero() {
			t.Fatal("unlimited reviewer inherited the global lease", until)
		}
		why(t, s, pull.Target, base.Add(24*time.Hour), "wait")
	}
}

func TestDeadlineSkipPreservesReceipt(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: true}
	req := Request{p.Target, "bot"}
	s := New()
	var journal bytes.Buffer
	record := func(e Event) {
		t.Helper()
		e.Version = JournalVersion
		apply(t, s, e)
		if err := json.NewEncoder(&journal).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	end := base.Add(30 * time.Minute)
	window := Duration(30 * time.Minute)
	edit := Rule{ID: "busy", Scope: Scope{Repo: p.Repo}, Deadline: &window, DeadlineFor: "bot", OnTimeout: TimeoutSkip}
	record(Event{At: base, Import: &m})
	record(Event{At: base, Pull: &p, Snapshot: true})
	record(Event{At: base, Reserve: &req})
	change := Event{Version: JournalVersion, At: end, RuleEdit: &RuleEdit{ID: edit.ID, Set: &edit}}
	if s.Check(change) == nil {
		t.Fatal("uncertain command must block policy changes")
	}
	record(Event{At: base.Add(time.Second), Delivery: &Delivery{Status: "posted", Handoff: 3, CommentID: 42, CreatedAt: base.Add(time.Second), Actor: "operator"}})
	record(Event{At: base.Add(time.Minute), Pull: &p, Snapshot: true, Reviews: []Review{{Request: req, Result: "running", Observed: base.Add(time.Minute)}}})
	why(t, s, p.Target, end, "blocked")
	record(change)
	replayed, err := Replay(&journal)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []*State{s, replayed} {
		d := why(t, state, p.Target, end, "done")
		if d.Reviewers[0].Status != "skipped" || d.Reviewers[0].Handoff != 3 || len(state.PendingReviews()) != 1 || state.Usage["gate"] != 12 || state.NextCommand("bot", end) != nil {
			t.Fatal("lost command evidence or issued another review", d)
		}
		late := end.Add(time.Minute)
		review := Review{Request: req, Observed: late, Result: "findings", Findings: []Finding{{ID: "real", Title: "needs a fix", Head: p.Head}}}
		apply(t, state, Event{Version: JournalVersion, At: late, Pull: &p, Snapshot: true, Reviews: []Review{review}})
		d = why(t, state, p.Target, late, "fix")
		if d.Reviewers[0].AnsweredHead != p.Head || len(d.Findings) != 1 || len(state.PendingReviews()) != 0 || state.Usage["gate"] != 12 {
			t.Fatal("real answer after the skip lost or double charged", d)
		}
	}
}

func TestDeadlineSkipSummaryStandIn(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].BudgetCents = nil
	m.Policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: true}
	m.Policy.Reviewers["other"] = Reviewer{Login: "other[bot]", Command: "review"}
	m.Policy.Rules[0].Reviewers["other"] = Selection{Mode: "required", MustAnswer: true, Stage: 1}
	window := Duration(5 * time.Minute)
	r := Rule{ID: "skip-other", Scope: Scope{Repo: p.Repo}, Deadline: &window, DeadlineFor: "other", OnTimeout: TimeoutSkip}
	notice := Review{Request: Request{p.Target, "bot"}, CommentID: 12, Observed: base, Result: "notice", Unbound: true, SummaryOnly: true, Notice: "summary plan"}
	var history bytes.Buffer
	for _, e := range []Event{
		{Import: &m}, {RuleEdit: &RuleEdit{ID: r.ID, Set: &r}}, {Pull: &p, Snapshot: true, Reviews: []Review{notice}},
	} {
		e.At, e.Version = base, JournalVersion
		if err := json.NewEncoder(&history).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Replay(&history)
	if err != nil {
		t.Fatal(err)
	}
	d := why(t, s, p.Target, base, "review")
	if s.NextCommand("bot", base) != nil || s.NextCommand("other", base) == nil || !s.Policy.SummaryWaiver(d, d.Reviewers[0], base) {
		t.Fatal("a future skip disabled the stand-in", d.Reviewers)
	}
	end := base.Add(time.Duration(window))
	d = why(t, s, p.Target, end, "review")
	if d.Reviewers[0].Mode != "required" || d.Reviewers[1].Status != "skipped" {
		t.Fatal("a skipped stand-in waived the primary", d.Reviewers)
	}
	for _, at := range []time.Time{base.Add(time.Minute), end.Add(time.Minute)} {
		answer := Review{Request: Request{p.Target, "other"}, Observed: at, Result: "clean"}
		apply(t, s, Event{Version: JournalVersion, At: at, Pull: &p, Snapshot: true, Reviews: []Review{notice, answer}})
		d = why(t, s, p.Target, end.Add(time.Minute), "done")
		if d.Reviewers[1].AnsweredHead != p.Head || !s.Policy.SummaryWaiver(d, d.Reviewers[0], end.Add(time.Minute)) {
			t.Fatal("stand-in's actual answer was lost", d.Reviewers)
		}
	}
}

func TestDeadlineTemporaryCommandSlot(t *testing.T) {
	m, p := dispatchFixture()
	end := base.Add(time.Hour)
	none, limit := Duration(0), Duration(30*time.Minute)
	m.Policy.Rules[0].Deadline, m.Policy.Rules[0].OnTimeout = &limit, TimeoutSkip
	temporary := Rule{ID: "extra", Scope: Scope{Repo: p.Repo, PRs: []int{p.PR}}, Deadline: &none, DeadlineFor: "bot", Expires: &end}
	other := p
	other.PR++
	req := Request{p.Target, "bot"}
	var trace bytes.Buffer
	for _, e := range []Event{
		{At: base, Import: &m},
		{At: base, RuleEdit: &RuleEdit{ID: temporary.ID, Set: &temporary}},
		{At: base, Pull: &p, Snapshot: true}, {At: base, Reserve: &req},
		{At: base, Delivery: &Delivery{Handoff: 4, Status: "posted", Actor: "operator", CommentID: 12, CreatedAt: base}},
		{At: end.Add(-time.Minute), Pull: &other, Snapshot: true},
	} {
		e.Version = JournalVersion
		if err := json.NewEncoder(&trace).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Replay(&trace)
	if err != nil {
		t.Fatal(err)
	}
	if s.NextCommand("bot", s.Now) != nil {
		t.Fatal("temporary exemption released the slot too early")
	}
	why(t, s, p.Target, end, "done")
	if c := s.NextCommand("bot", end); c == nil || c.PR != other.PR || len(s.PendingReviews()) != 1 || s.Usage["gate"] != 12 {
		t.Fatal("expired exemption trapped capacity or lost the receipt", c)
	}
}

// A reviewer outage: its command was delivered and never answered, while
// another reviewer's findings wait on the same head.
func TestSilentCommandPastDeadline(t *testing.T) {
	end := base.Add(30 * time.Minute)
	claim := func(p Pull, runner string) Event {
		w := WorkEvent{Target: p.Target, Action: "claim", Runner: runner, Host: "host"}
		if runner == "manual" {
			w.FixBase, w.Lease = p.Head, Duration(ManualLease)
		}
		return Event{Version: JournalVersion, At: end, Work: &w}
	}
	for _, tc := range []struct {
		name                    string
		must, findings, running bool
		delivery                string
		before, after, why      string
	}{
		{"findings", true, true, false, "posted", "wait", "fix", "fix"},
		// A check that started with the command cannot answer it.
		{"running check", true, true, true, "posted", "wait", "wait", "fix"},
		{"unconfirmed send", true, true, false, "uncertain", "wait", "wait", "wait"},
		{"mandatory", true, false, false, "posted", "wait", "blocked", "blocked"},
		{"required", false, false, false, "posted", "wait", "advance", "advance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, p := dispatchFixture()
			m.Policy.Rules[0].BudgetCents = nil
			m.Policy.Reviewers["silent"] = Reviewer{Login: "silent[bot]", Command: "review"}
			m.Policy.Rules[0].Reviewers["bot"] = Selection{Mode: "required", MustAnswer: true}
			m.Policy.Rules[0].Reviewers["silent"] = Selection{Mode: "required", MustAnswer: tc.must}
			req := Request{p.Target, "silent"}
			sent := Delivery{Handoff: 3, Status: tc.delivery, Reason: "reply lost"}
			if tc.delivery == "posted" {
				sent = Delivery{Handoff: 3, Status: tc.delivery, CommentID: 42, CreatedAt: base.Add(time.Second), Actor: "operator"}
			}
			answer := Review{Request: Request{p.Target, "bot"}, Observed: base.Add(time.Minute), Result: "clean"}
			if tc.findings {
				answer.Result, answer.Findings = "findings", []Finding{{ID: "one", Title: "needs a fix", Head: p.Head}}
			}
			reviews := []Review{answer}
			if tc.running {
				reviews = append(reviews, Review{Request: req, Observed: sent.CreatedAt, Result: "running"})
			}
			s := New()
			for _, e := range []Event{
				{At: base, Import: &m}, {At: base, Pull: &p, Snapshot: true}, {At: base, Reserve: &req},
				{At: base.Add(time.Second), Delivery: &sent},
				{At: base.Add(time.Minute), Pull: &p, Snapshot: true, Reviews: reviews},
			} {
				e.Version = 17 // the journal as it stood before this admission
				apply(t, s, e)
			}
			for at, want := range map[time.Time]string{end.Add(-time.Second): tc.before, end: tc.after} {
				if d, err := s.ManualDecision(p.Repo, p.PR, at, "host", 0); err != nil || d.Action != want {
					t.Fatalf("agent at %v: want %s, got %s, %q (%v)", at.Sub(base), want, d.Action, d.Reason, err)
				}
			}
			d := why(t, s, p.Target, end, tc.why)
			reason := "no answer before the round deadline"
			if tc.delivery != "posted" {
				reason = "no request recorded before the round deadline"
			}
			if got := d.Reviewers[1]; got.Name != "silent" || got.Status != "timed_out" || got.Reason != reason || len(s.PendingReviews()) != 1 {
				t.Fatal("deadline answered or retired the request", got)
			}
			// Only an interactive fixer may start. Unattended work still
			// needs every required answer or an explicit skip.
			if manual := s.Check(claim(p, "manual")); (manual == nil) != (tc.after == "fix") {
				t.Fatal("wrong manual claim after the deadline:", manual)
			}
			earlier := claim(p, "manual")
			earlier.Version = 17
			if s.Check(earlier) == nil {
				t.Fatal("an earlier journal admitted the claim")
			}
			if s.Check(claim(p, "t3")) == nil || tc.why == "fix" && !strings.Contains(d.AutofixBlocked, "silent review missed its deadline") {
				t.Fatal("silent reviewer released unattended work", d)
			}
		})
	}
}
