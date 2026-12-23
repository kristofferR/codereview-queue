package v3

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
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
	if !s.HasPendingReports() || s.PendingReport(p.Key()) == nil || strings.Contains(log.String(), "private summary") {
		t.Fatal("expected a body-free reservation")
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

func TestReportRequiresActiveVerifiedPull(t *testing.T) {
	// A summary describes any state of a verified PR. Everything else also
	// needs the PR to be open and idle.
	describes := map[string]string{"closed": "update", "draft": "update", "skipped": "update", "held": "create", "command": "create", "running": "create", "work": "create"}
	for _, test := range []string{"shadow", "closed", "draft", "skipped", "observe only", "held", "stale", "wrong head", "command", "running", "work"} {
		t.Run(test, func(t *testing.T) {
			m, p := dispatchFixture()
			m.Policy.Rules[0].RetryChecks = []CheckRef{{AppSlug: "github-actions", Name: "build"}}
			p.Merge, p.Checks = "fix", []Check{{AppSlug: "github-actions", Name: "build", State: "fail", ID: "CR_1"}}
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
			for _, g := range []ReportGrant{
				{Kind: "create", BodyDigest: reportHash("A")},
				{Kind: "update", SummaryID: 7, PreviousDigest: reportHash("A"), BodyDigest: reportHash("B")},
				{Kind: "rerun", Rule: "gate", CheckName: "build", CheckID: "CR_1", RunID: 8, JobID: 13, Attempt: 2},
			} {
				g.Target, g.Actor = p.Target, "owner"
				g = approvedReport(s, g)
				want := g.Kind == "create" && describes[test] == "create" || g.Kind == "update" && describes[test] != ""
				if err := s.Check(Event{Version: JournalVersion, At: s.Now, Report: &g}); (err == nil) != want {
					t.Errorf("%s allowed %t, %v", g.Kind, !want, err)
				}
			}
		})
	}
}

func TestAutomaticReportsNeedStandingPermission(t *testing.T) {
	j, p := nativeJournal(t)
	auto := func() ReportGrant {
		return approvedReport(j.s, ReportGrant{Target: p.Target, Kind: "create", Actor: "owner", BodyDigest: reportHash("A"), View: reportHash("view"), Auto: true})
	}
	g := auto()
	j.refuses(Event{Report: &g}, "automatic reports are off")
	if gone, err := j.s.Try(Event{Repo: &RepoRecord{Repo: p.Repo, Removed: true, Reason: "gone", Options: Options{AutoReport: new(true)}}}); err != nil || gone.AutoReports(p.Repo) {
		t.Fatal("a removed repository gets reports", err)
	}
	j.record(Event{Repo: &RepoRecord{Repo: p.Repo, Options: Options{AutoReport: new(true)}}})
	if j.s.Check(Event{Version: 20, At: j.s.Now, Report: &g}) == nil {
		t.Fatal("an older journal version admitted an automatic report")
	}
	j.record(Event{Report: &g})
	receipt := j.s.ReportReceipt(g.Digest)
	limit := 3
	rule := Rule{ID: "rounds", Scope: Scope{Repo: p.Repo}, MaxReviewRounds: &limit}
	for _, s := range j.both() {
		if last, ok := s.LastSummary(p.Key()); !ok || last.Receipt != receipt || !last.Pending() || last.Grant.View != g.View {
			t.Fatal("lost the attempt")
		}
		// A view of the reviews holds nothing back while its outcome is open.
		if s.NextCommand("codex", s.Now) == nil {
			t.Fatal("a pending summary blocked the next review")
		}
		if err := s.Check(Event{Version: JournalVersion, At: s.Now, RuleEdit: &RuleEdit{ID: rule.ID, Set: &rule}}); err != nil {
			t.Fatalf("a pending summary blocked a rule edit: %v", err)
		}
	}
	next := auto()
	j.refuses(Event{Report: &next}, "pending report")

	// Only a long wait turns an unseen effect into proof that it never came.
	j.record(Event{Reported: &ReportOutcome{Receipt: receipt, Digest: g.Digest, Status: "uncertain", Reason: "connection lost"}})
	lapsed := Event{Version: JournalVersion, Reported: &ReportOutcome{Receipt: receipt, Digest: g.Digest, Status: "blocked", Reason: "no effect"}}
	for _, s := range j.both() {
		for early, want := range map[time.Duration]bool{time.Second: false, 0: true} {
			lapsed.At = s.ReportReservedAt(g.Digest).Add(ReportLapse - early)
			if err := s.Check(lapsed); (err == nil) != want {
				t.Fatalf("released %s early: %v", early, err)
			}
		}
	}
	j.at += ReportLapse
	j.record(lapsed)
	next = auto()
	if next.Digest == g.Digest {
		t.Fatal("a proven failure needs a fresh reservation")
	}
	j.record(Event{Report: &next})
	if err := j.s.CanReport(next.Digest, j.s.Now); err != nil {
		t.Fatal(err)
	}
	// Turning it off stops a reserved write that was not sent yet.
	j.record(Event{Repo: &RepoRecord{Repo: p.Repo}})
	if j.s.CanReport(next.Digest, j.s.Now) == nil || j.s.AutoReports(p.Repo) {
		t.Fatal("still publishing after the permission was withdrawn")
	}
}

func TestEarlierReportsStillHoldBackReviews(t *testing.T) {
	m, p := dispatchFixture()
	for _, version := range []uint8{20, 21} {
		s := New()
		apply(t, s, Event{Version: version, At: base, Import: &m})
		apply(t, s, Event{Version: version, Pull: &p, Snapshot: true})
		g := approvedReport(s, ReportGrant{Target: p.Target, Kind: "create", Actor: "owner", BodyDigest: reportHash("A")})
		apply(t, s, Event{Version: version, Report: &g})
		if held := s.NextCommand("bot", s.Now) == nil; held != (version == 20) {
			t.Errorf("version %d held back a review: %t", version, held)
		}
	}
}

func TestOnlyFinishedCommentsAreFoldedAway(t *testing.T) {
	j, p := nativeJournal(t)
	set := func(name, cleanup string) Event {
		cfg := j.s.Policy.Reviewers[name]
		cfg.Cleanup = cleanup
		return Event{ReviewerEdit: &ReviewerEdit{Name: name, Set: cfg}}
	}
	j.refuses(Event{Repo: &RepoRecord{Repo: p.Repo, Options: Options{AutoCleanup: new(true)}}}, "needs auto_report")
	j.record(Event{Repo: &RepoRecord{Repo: p.Repo, Options: Options{AutoReport: new(true), AutoCleanup: new(true)}}}, set("codex", "delete"), set("cubic", "minimize"))
	comment := func(name string, id int64, body string, findings ...Finding) Review {
		r := Review{Request: Request{p.Target, name}, Result: "clean", CommentID: id, Body: body, Observed: j.s.Now}
		if len(findings) > 0 {
			r.Result, r.Findings = "findings", findings
		}
		return r
	}
	want := func(actions map[int64]string) {
		t.Helper()
		// Trimming drops the text of a closed PR. What was not folded away by
		// then stays, so leave the trimmed state out.
		for _, s := range j.both()[:2] {
			got := map[int64]string{}
			d, err := s.Why(p.Repo, p.PR, s.Now)
			if err != nil {
				t.Fatal(err)
			}
			for id, c := range s.CleanupCandidates(d) {
				got[id] = c.Action
			}
			if !maps.Equal(got, actions) || s.CleanupDue(p.Key(), s.Now) != (len(actions) > 0) {
				t.Fatalf("got %v (due %t), want %v", got, s.CleanupDue(p.Key(), s.Now), actions)
			}
		}
	}
	p.Merge = "wait"
	first := []Review{comment("codex", 1, "receipt"), comment("codex", 2, "status, commit 1"), comment("rabbit", 3, "walkthrough"),
		comment("cubic", 4, "open problem", Finding{ID: "comment:4", Title: "open problem"}), comment("cubic", 5, "settled problem", Finding{ID: "comment:5", Title: "gone", Head: p.Head})}
	j.record(Event{Pull: &p, Snapshot: true, Reviews: first})
	want(map[int64]string{}) // the round still runs, all of it is current

	p.Head = strings.Repeat("e", 40)
	second := comment("codex", 2, "status, commit 2")
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{second}})
	want(map[int64]string{1: "delete", 5: "minimize"})

	// Nothing moves under a review, a hold or a draft.
	req := Request{p.Target, "cubic"}
	j.record(Event{RuleEdit: &RuleEdit{ID: "cubic", Set: &Rule{ID: "cubic", Scope: Scope{Repo: p.Repo}, Reviewers: map[string]Selection{"cubic": gate}}}}, Event{Reserve: &req})
	if j.s.CleanupDue(p.Key(), j.s.Now) {
		t.Fatal("tidied up while a reviewer was being asked")
	}
	j.record(Event{Delivery: &Delivery{Handoff: j.s.latestCommand[req], Status: "posted", CommentID: 90, Actor: "owner", CreatedAt: j.s.Now}}, Event{Tick: true})
	answer := comment("cubic", 6, "all good")
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{second, answer}}, Event{Resolve: &Resolution{Target: p.Target, ID: "comment:4", Reason: "settled"}}, Event{Hold: &Hold{Target: p.Target, Reason: "wait"}})
	if j.s.CleanupDue(p.Key(), j.s.Now) {
		t.Fatal("tidied up on a held pull request")
	}
	j.record(Event{Hold: &Hold{Target: p.Target, Release: true}})
	p.Closed = true
	j.record(Event{Pull: &p, Snapshot: true, Reviews: []Review{second, answer}})
	want(map[int64]string{1: "delete", 2: "minimize", 4: "minimize", 5: "minimize", 6: "minimize"})

	g := approvedReport(j.s, ReportGrant{Target: p.Target, Kind: "delete", Actor: "owner", SummaryID: 9, BodyDigest: reportHash("report"),
		CommentID: 1, BotLogin: "codex[bot]", BotDigest: reportHash("receipt"), Auto: true})
	for _, edit := range []func(*ReportGrant){
		func(g *ReportGrant) { g.CommentID, g.BotDigest = 2, reportHash("status, commit 2") }, // may only be minimized
		func(g *ReportGrant) {
			g.CommentID, g.BotLogin, g.BotDigest = 3, "rabbit[bot]", reportHash("walkthrough")
		},
	} {
		bad := g
		edit(&bad)
		bad = approvedReport(j.s, bad)
		j.refuses(Event{Report: &bad}, "cleanup requires")
	}
	j.record(Event{Report: &g}, Event{Reported: &ReportOutcome{Receipt: j.s.Seq + 1, Digest: g.Digest, Status: "confirmed", SummaryID: 9, CommentID: 1}})
	j.record(Event{Repo: &RepoRecord{Repo: p.Repo, Options: Options{AutoReport: new(true)}}})
	next := approvedReport(j.s, ReportGrant{Target: p.Target, Kind: "minimize", Actor: "owner", SummaryID: 9, BodyDigest: reportHash("report"),
		CommentID: 5, BotLogin: "cubic[bot]", BotDigest: reportHash("settled problem"), Auto: true})
	j.refuses(Event{Report: &next}, "off for this repository")
	next.Auto = false // a person can still approve the same one
	next = approvedReport(j.s, next)
	j.record(Event{Report: &next})
}

func TestEarlierDeletionsStillReplay(t *testing.T) {
	m, p := dispatchFixture()
	m.Policy.Reviewers["bot"] = Reviewer{Login: "chatgpt-codex-connector[bot]", Command: "review", Slots: 1, EstimateCents: m.Policy.Reviewers["bot"].EstimateCents, Cleanup: "delete"}
	const status = "<!-- codex-review-state:v1 {} -->"
	for _, version := range []uint8{20, 21} {
		s := New()
		apply(t, s, Event{Version: version, At: base, Import: &m})
		for i, head := range []string{strings.Repeat("d", 40), p.Head} {
			next := p
			next.Head = head
			r := Review{Request: Request{next.Target, "bot"}, Result: "clean", Observed: s.Now, CommentID: int64(42 + i), Body: status}
			apply(t, s, Event{Version: version, Pull: &next, Snapshot: true, Reviews: []Review{r}})
		}
		g := approvedReport(s, ReportGrant{Target: p.Target, Kind: "delete", Actor: "owner", SummaryID: 18, BodyDigest: reportHash("archive"),
			CommentID: 42, BotLogin: "chatgpt-codex-connector[bot]", BotDigest: reportHash(status)})
		if err := s.Check(Event{Version: version, At: s.Now, Report: &g}); (err == nil) != (version == 20) {
			t.Errorf("version %d: %v", version, err)
		}
	}
}
