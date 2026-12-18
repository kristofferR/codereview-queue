package v3

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func approvedReport(s *State, g ReportGrant) ReportGrant {
	g.Previous = s.LastReport(g.Key())
	g.Digest = g.ComputeDigest()
	return g
}

func reportHash(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}

func TestLostReportStaysReservedAcrossRestartAndPush(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	var log bytes.Buffer
	record := func(e Event) uint64 {
		t.Helper()
		e.Version, e.At = JournalVersion, base.Add(time.Duration(s.Seq)*time.Second)
		if s.Seq < 2 {
			e.Version = 6 // imported before the writer gained report receipts
		}
		if err := json.NewEncoder(&log).Encode(e); err != nil {
			t.Fatal(err)
		}
		return apply(t, s, e)
	}
	restart := func() *State {
		t.Helper()
		view, err := Replay(bytes.NewReader(log.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	record(Event{Import: &m})
	record(Event{Pull: &p, Snapshot: true})
	g := approvedReport(s, ReportGrant{Target: p.Target, Kind: "create", Actor: "owner", BodyDigest: reportHash("private summary")})
	if s.NextCommand("bot", s.Now) == nil {
		t.Fatal("expected a review offer")
	}
	if s.Check(Event{At: s.Now, Version: 6, Report: &g}) == nil {
		t.Fatal("an older journal version admitted a report grant")
	}
	receipt := record(Event{Report: &g})
	if err := s.CanReport(g.Digest, s.Now); err != nil {
		t.Fatal(err)
	}
	if !s.HasPendingReports() || s.PendingReport(p.Key()) == nil || s.NextCommand("bot", s.Now) != nil || strings.Contains(log.String(), "private summary") {
		t.Fatal("expected a body-free reservation fencing the next command")
	}
	blocked := ReportOutcome{Receipt: receipt, Digest: g.Digest, Status: "blocked", Reason: "not sent"}
	checkLost := func(view *State) {
		t.Helper()
		if view.CanReport(g.Digest, view.Now) == nil || view.Check(Event{Version: JournalVersion, At: view.Now, Reported: &blocked}) == nil {
			t.Fatal("ambiguous effect allowed a resend or a negative acknowledgement")
		}
		copy := approvedReport(view, g)
		if view.Check(Event{Version: JournalVersion, At: view.Now, Report: &copy}) == nil || !view.HasPendingReports() {
			t.Fatal("lost reservation")
		}
	}
	checkLost(restart())
	unknown := blocked
	unknown.Status, unknown.Reason = "uncertain", "connection lost"
	record(Event{Reported: &unknown})
	s = restart()
	checkLost(s)
	next := p
	next.Head = strings.Repeat("d", 40)
	record(Event{Pull: &next, Snapshot: true})
	checkLost(s)
	for _, bad := range []ReportOutcome{
		{Receipt: receipt + 1, Digest: g.Digest, Status: "confirmed", SummaryID: 21},
		{Receipt: receipt, Digest: g.Digest, Status: "confirmed"},
		{Receipt: receipt, Digest: g.Digest, Status: "confirmed", SummaryID: 21, CommentID: 22},
		{Receipt: receipt, Digest: reportHash("other"), Status: "confirmed", SummaryID: 21},
	} {
		if s.Check(Event{Version: JournalVersion, At: s.Now, Reported: &bad}) == nil {
			t.Fatalf("accepted unmatched readback %+v", bad)
		}
	}
	positive := ReportOutcome{Receipt: receipt, Digest: g.Digest, Status: "confirmed", SummaryID: 21}
	record(Event{Reported: &positive})
	s = restart()
	history := s.ReportHistory()
	history[0].Outcome.SummaryID = 0
	if s.HasPendingReports() || s.ReportSummaryID(p.Key()) != 21 || s.LastReport(p.Key()) != receipt ||
		s.Check(Event{Version: JournalVersion, At: s.Now, Reported: &positive}) == nil || s.NextCommand("bot", s.Now) == nil {
		t.Fatal("readback failed to preserve summary ownership or release this PR")
	}
}

func TestReportApprovalBindsEachTransition(t *testing.T) {
	m, p := dispatchFixture()
	s := New()
	apply(t, s, Event{Version: JournalVersion, At: base, Import: &m})
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
	g := approvedReport(s, ReportGrant{Target: p.Target, Kind: "update", Actor: "owner", SummaryID: 17,
		PreviousDigest: reportHash("A"), BodyDigest: reportHash("B")})
	receipt := apply(t, s, Event{Version: JournalVersion, Report: &g})
	apply(t, s, Event{Version: JournalVersion, Invalidate: []Target{p.Target}})
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
	if s.CanReport(g.Digest, s.Now) == nil {
		t.Fatal("observation changed during approval")
	}
	apply(t, s, Event{Version: JournalVersion, Reported: &ReportOutcome{Digest: g.Digest, Receipt: receipt, Status: "blocked", Reason: "not sent"}})
	applyUpdate := func(a ReportGrant) {
		t.Helper()
		if s.Check(Event{Version: JournalVersion, At: s.Now, Report: &a}) == nil {
			t.Fatal("reused old approval")
		}
		next := approvedReport(s, a)
		id := apply(t, s, Event{Version: JournalVersion, Report: &next})
		apply(t, s, Event{Version: JournalVersion, Reported: &ReportOutcome{Digest: next.Digest, Receipt: id, Status: "confirmed", SummaryID: 17}})
	}
	applyUpdate(g)
	returnToA := g
	returnToA.PreviousDigest, returnToA.BodyDigest = g.BodyDigest, g.PreviousDigest
	for _, edit := range []func(*ReportGrant){
		func(a *ReportGrant) { a.Actor = "other" },
		func(a *ReportGrant) { a.SummaryID++ },
		func(a *ReportGrant) { a.PreviousDigest = reportHash("unexpected") },
		func(a *ReportGrant) { a.SummaryID, a.PreviousDigest, a.Kind = 0, "", "create" },
	} {
		bad := returnToA
		edit(&bad)
		bad = approvedReport(s, bad)
		if s.Check(Event{Version: JournalVersion, At: s.Now, Report: &bad}) == nil {
			t.Fatalf("lost previous summary identity %+v", bad)
		}
	}
	applyUpdate(returnToA)
	applyUpdate(g)
}

func TestReportRerunOncePerWorkflowRun(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Rules[0].RetryChecks = []CheckRef{{AppSlug: "github-actions", Name: "build"}}
	p.Merge = "fix"
	p.Checks = []Check{{AppSlug: "github-actions", Name: "build", State: "fail", ID: "CR_1"}}
	s := New()
	apply(t, s, Event{Version: JournalVersion, At: base, Import: &m})
	apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true})
	other := p
	other.PR++
	apply(t, s, Event{Version: JournalVersion, Pull: &other, Snapshot: true})
	g := ReportGrant{Target: p.Target, Kind: "rerun", Actor: "owner", Rule: "gate", CheckName: "build", CheckID: "CR_1", RunID: 8, JobID: 13, Attempt: 2}
	for _, edit := range []func(*ReportGrant){
		func(a *ReportGrant) { a.Rule = "other" },
		func(a *ReportGrant) { a.CheckID = "CR_2" },
		func(a *ReportGrant) { a.BodyDigest = reportHash("unexpected") },
		func(a *ReportGrant) { a.JobID = 0 },
		func(a *ReportGrant) { a.Attempt = 0 },
	} {
		bad := g
		edit(&bad)
		bad = approvedReport(s, bad)
		if s.Check(Event{Version: JournalVersion, At: s.Now, Report: &bad}) == nil {
			t.Fatalf("accepted malformed rerun %+v", bad)
		}
	}
	g = approvedReport(s, g)
	receipt := apply(t, s, Event{Version: JournalVersion, Report: &g})
	second := g
	second.Target = other.Target
	second = approvedReport(s, second)
	if s.CanReport(g.Digest, s.Now) != nil || s.Check(Event{Version: JournalVersion, At: s.Now, Report: &second}) == nil {
		t.Fatal("rerun not bound to its reservation")
	}
	apply(t, s, Event{Version: JournalVersion, Reported: &ReportOutcome{Receipt: receipt, Digest: g.Digest, Status: "blocked", Reason: "not sent"}})
	id := apply(t, s, Event{Version: JournalVersion, Report: &second})
	out := ReportOutcome{Receipt: id, Digest: second.Digest, Status: "confirmed", RunID: 8, JobID: 13, Attempt: 2}
	for _, edit := range []func(*ReportOutcome){
		func(o *ReportOutcome) { o.Attempt++ },
		func(o *ReportOutcome) { o.RunID++ },
		func(o *ReportOutcome) { o.JobID++ },
	} {
		bad := out
		edit(&bad)
		if s.Check(Event{Version: JournalVersion, At: s.Now, Reported: &bad}) == nil {
			t.Fatalf("accepted another job attempt %+v", bad)
		}
	}
	apply(t, s, Event{Version: JournalVersion, Reported: &out})
	g.JobID++
	g.Attempt++
	g = approvedReport(s, g)
	if s.Check(Event{Version: JournalVersion, At: s.Now, Report: &g}) == nil {
		t.Fatal("admitted another rerun through a different PR")
	}
}

func TestReportCleanupProtectsLiveEvidence(t *testing.T) {
	m, p := dispatchFixture()
	bot := m.Policy.Reviewers["bot"]
	bot.Cleanup = "delete"
	m.Policy.Reviewers["bot"] = bot
	s := New()
	apply(t, s, Event{Version: JournalVersion, At: base, Import: &m})
	for i, head := range []string{p.Head, strings.Repeat("c", 40)} {
		p.Head = head
		r := Review{Request: Request{p.Target, "bot"}, Result: "clean", Observed: s.Now,
			CommentID: int64(i + 42), Body: "observed text"}
		apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: []Review{r}})
	}
	why(t, s, p.Target, s.Now, "done")
	g := ReportGrant{Target: p.Target, Kind: "delete", Actor: "owner", SummaryID: 18, BodyDigest: reportHash("archive"),
		CommentID: 42, BotLogin: bot.Login, BotDigest: reportHash("observed text")}
	for _, edit := range []func(*ReportGrant){
		func(a *ReportGrant) { a.CommentID = 43 },
		func(a *ReportGrant) { a.BotDigest = reportHash("edited") },
		func(a *ReportGrant) { a.BotLogin = "other[bot]" },
		func(a *ReportGrant) { a.Kind = "minimize" },
	} {
		bad := g
		edit(&bad)
		bad = approvedReport(s, bad)
		if s.Check(Event{Version: JournalVersion, At: s.Now, Report: &bad}) == nil {
			t.Fatalf("accepted unsafe cleanup %+v", bad)
		}
	}
	g = approvedReport(s, g)
	id := apply(t, s, Event{Version: JournalVersion, Report: &g})
	result := ReportOutcome{Receipt: id, Digest: g.Digest, Status: "confirmed", SummaryID: 18, CommentID: 43}
	if s.Check(Event{Version: JournalVersion, At: s.Now, Reported: &result}) == nil {
		t.Fatal("confirmed the wrong comment")
	}
	result.CommentID = 42
	apply(t, s, Event{Version: JournalVersion, Reported: &result})
	if s.ReportSummaryID(p.Key()) != 18 {
		t.Fatal("forgot existing summary ownership")
	}
}

func TestReportRequiresActiveVerifiedIdlePull(t *testing.T) {
	for _, test := range []string{"shadow", "closed", "draft", "skipped", "observe only", "held", "stale", "wrong head", "command", "running", "work"} {
		t.Run(test, func(t *testing.T) {
			m, p := dispatchFixture()
			s := New()
			var reviews []Review
			switch test {
			case "shadow":
				m = pilotSeed()
			case "closed":
				p.Closed = true
			case "draft":
				p.Draft = true
			case "skipped":
				p.SkipReason = "opted out"
			case "observe only":
				p.ManagedHead, p.ObservationOnly = false, true
			case "running":
				reviews = []Review{{Request: Request{p.Target, "bot"}, Result: "running", Observed: base}}
			case "work":
				reviews = []Review{{Request: Request{p.Target, "bot"}, Result: "findings", Observed: base,
					Findings: []Finding{{ID: "fix", Title: "fix"}}}}
			}
			apply(t, s, Event{Version: JournalVersion, At: base, Import: &m})
			apply(t, s, Event{Version: JournalVersion, Pull: &p, Snapshot: true, Reviews: reviews})
			switch test {
			case "held":
				apply(t, s, Event{Version: JournalVersion, Hold: &Hold{Target: p.Target, Reason: "on hold"}})
			case "stale":
				apply(t, s, Event{Version: JournalVersion, Invalidate: []Target{p.Target}})
			case "wrong head":
				p.Head = strings.Repeat("b", 40)
			case "command":
				apply(t, s, Event{Version: JournalVersion, Reserve: &Request{p.Target, "bot"}})
			case "work":
				apply(t, s, Event{Version: JournalVersion, Work: &WorkEvent{Target: p.Target, Action: "claim", Host: "host", Runner: "manual"}})
			}
			g := approvedReport(s, ReportGrant{Target: p.Target, Kind: "create", Actor: "owner", BodyDigest: reportHash("A")})
			if s.Check(Event{Version: JournalVersion, At: s.Now, Report: &g}) == nil {
				t.Fatal("allowed an ineligible action")
			}
		})
	}
}
