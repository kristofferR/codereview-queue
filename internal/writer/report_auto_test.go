//go:build linux || darwin

package writer

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

// keptReports runs the real loop at speed against a journal that owns its
// settings, with GitHub played by testReportWriter.
type keptReports struct {
	*control
	t    *testing.T
	g    *testReportWriter
	pull v3.Pull
}

func newKeptReports(t *testing.T, dir string, g *testReportWriter) (*keptReports, func()) {
	t.Helper()
	k := &keptReports{t: t, g: g, pull: v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: reportHead}, Branch: "feature", ManagedHead: true,
		HeadRepo: "o/r", BaseHead: strings.Repeat("a", 40), BaseBranch: "main", DefaultBranch: "main", Merge: "wait", Reason: privateDiagnostic}}
	c, stop := startWith(t, dir, func(c *control) {
		c.reportPace = reportPace{interval: 20 * time.Millisecond, settle: time.Millisecond, pause: time.Millisecond, idle: 5 * time.Millisecond}
		c.actNatively(&authority{client: g})
		var err error
		if c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}, WebhookPerHour: 360000},
			func(context.Context, []string, func(string, int)) error { return nil }, func(context.Context, string, int) error { return nil }); err != nil {
			t.Fatal(err)
		}
		var fresh bool
		c.store.Read(func(s *v3.State) { fresh = s.Seq == 0 })
		if !fresh {
			return
		}
		policy := v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]"}},
			Rules: []v3.Rule{{ID: "base", Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}}}}}
		for _, e := range []v3.Event{{Policy: &policy}, {Repo: &v3.RepoSettings{Repo: "o/r"}}} {
			if err := c.store.Apply(e); err != nil {
				t.Fatal(err)
			}
		}
	})
	k.control = c
	cli(t, dir, "policy") // answers once start-up has marked older reads as stale
	return k, stop
}

func (k *keptReports) apply(e v3.Event) {
	k.t.Helper()
	if err := k.write(func(*v3.State, time.Time) (v3.Event, error) { return e, nil }); err != nil {
		k.t.Fatal(err)
	}
}

func (k *keptReports) observe(edit func(*v3.Pull), reviews ...v3.Review) {
	k.t.Helper()
	edit(&k.pull)
	p := k.pull
	k.apply(v3.Event{Pull: &p, Snapshot: true, Reviews: reviews})
}

func (k *keptReports) body() string {
	k.g.mu.Lock()
	defer k.g.mu.Unlock()
	for _, c := range k.g.replies {
		if c["fullDatabaseId"] == "711" {
			return c["body"].(string)
		}
	}
	return ""
}

// until waits for the published text, then makes sure nothing else follows.
func (k *keptReports) until(want string, calls int32) {
	k.t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if strings.Contains(k.body(), want) && k.g.calls.Load() >= calls {
			break
		}
		if time.Now().After(deadline) {
			k.t.Fatalf("no %q after %d writes in\n%s", want, k.g.calls.Load(), k.body())
		}
	}
	time.Sleep(60 * time.Millisecond)
	if n := k.g.calls.Load(); n != calls {
		k.t.Fatalf("%d writes for %q, want %d", n, want, calls)
	}
	if strings.Contains(k.body(), privateDiagnostic) {
		k.t.Fatal("published a private reason")
	}
}

func TestReportsStayUpToDateOnceTurnedOn(t *testing.T) {
	g, dir := new(testReportWriter), t.TempDir()
	k, _ := newKeptReports(t, dir, g)
	k.observe(func(*v3.Pull) {})
	k.until("", 0)
	cli(t, dir, "repos", "add", "o/r", "--auto-report")
	k.until("**Review in progress.**", 1)

	k.observe(func(*v3.Pull) {}) // the same evidence again
	k.until("**Review in progress.**", 1)
	clean := v3.Review{Request: v3.Request{Target: k.pull.Target, Reviewer: "audit"}, Body: "Published review", Result: "clean", CommentID: 93, Observed: time.Now().UTC()}
	k.observe(func(p *v3.Pull) { p.Merge = "ready" }, clean)
	k.until("**Ready to merge.**", 2)
	k.apply(v3.Event{Hold: &v3.Hold{Target: k.pull.Target, Reason: privateDiagnostic}})
	k.until("- Reviews are on hold", 3)

	k.apply(v3.Event{Hold: &v3.Hold{Target: k.pull.Target, Release: true}})
	k.until("**Ready to merge.**", 4) // the same text as two edits ago

	k.apply(v3.Event{Repo: &v3.RepoSettings{Repo: "o/r"}})
	k.apply(v3.Event{Hold: &v3.Hold{Target: k.pull.Target, Reason: privateDiagnostic}})
	k.until("**Ready to merge.**", 4)
}

func TestReportsNeverOverwriteAPerson(t *testing.T) {
	for name, change := range map[string]func(*testReportWriter){
		"edited":  func(g *testReportWriter) { g.replies[0]["body"] = g.replies[0]["body"].(string) + "\nMy own note" },
		"hidden":  func(g *testReportWriter) { g.replies[0]["isMinimized"] = true },
		"deleted": func(g *testReportWriter) { g.replies = nil },
	} {
		t.Run(name, func(t *testing.T) {
			g := new(testReportWriter)
			k, _ := newKeptReports(t, t.TempDir(), g)
			k.apply(v3.Event{Repo: &v3.RepoSettings{Repo: "o/r", AutoReport: true}})
			k.observe(func(*v3.Pull) {})
			k.until("**Review in progress.**", 1)
			g.mu.Lock()
			change(g)
			g.mu.Unlock()
			before := k.body()
			k.observe(func(p *v3.Pull) { p.Conflict, p.Merge = true, "fix" })
			k.until("", 1)
			if k.body() != before {
				t.Fatal("overwrote a person's change")
			}
		})
	}
}

func TestLostReportIsFoundAgainAfterRestart(t *testing.T) {
	dir := t.TempDir()
	g := new(testReportWriter)
	g.lose = true
	k, stop := newKeptReports(t, dir, g)
	k.apply(v3.Event{Repo: &v3.RepoSettings{Repo: "o/r", AutoReport: true}})
	k.observe(func(*v3.Pull) {})
	k.until("**Review in progress.**", 1)
	stop()
	g.mu.Lock()
	g.lose = false
	g.mu.Unlock()
	k, _ = newKeptReports(t, dir, g)
	k.observe(func(p *v3.Pull) { p.Merge = "ready" })
	k.observe(func(p *v3.Pull) { p.Conflict, p.Merge = true, "fix" })
	k.until("- Merge conflict with `main`", 2)
	k.store.Read(func(s *v3.State) {
		history := s.ReportHistory()
		if len(history) != 2 || history[0].Outcome.Status != report.Confirmed || history[1].Grant.SummaryID != 711 || s.HasPendingReports() {
			t.Fatalf("the first write was not recovered: %+v", history)
		}
	})
}

func TestReportKeeperWaitsItsTurn(t *testing.T) {
	keeper := reportKeeper{reportPace: defaultReportPace, settled: map[string]string{}, failed: map[string]reportFailure{}}
	policy := v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]"}}, Rules: []v3.Rule{{ID: "base", Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}}}}}
	s := v3.New()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	apply := func(e v3.Event) {
		t.Helper()
		at = at.Add(time.Second)
		e.At, e.Version = at, v3.JournalVersion
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	first := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: reportHead}, Merge: "wait"}
	second := first
	second.PR = 2
	next := func(at time.Time) *reportJob { return keeper.next(s, at, func(*v3.Decision) {}) }
	apply(v3.Event{Policy: &policy})
	apply(v3.Event{Repo: &v3.RepoSettings{Repo: "o/r", AutoReport: true}})
	apply(v3.Event{Pull: &first, Snapshot: true})
	apply(v3.Event{Pull: &second, Snapshot: true})
	grant := func(job *reportJob, kind string, id int64, before, body string) {
		t.Helper()
		g := v3.ReportGrant{Target: job.Target, Kind: kind, Actor: "operator", Auto: true, View: job.view, SummaryID: id,
			BodyDigest: report.BodyDigest(body), PreviousDigest: report.BodyDigest(before), Previous: s.LastReport(job.Key())}
		g.Digest = g.ComputeDigest()
		apply(v3.Event{Report: &g})
		apply(v3.Event{Reported: &v3.ReportOutcome{Receipt: s.ReportReceipt(g.Digest), Digest: g.Digest, Status: report.Confirmed, SummaryID: max(id, 700)}})
	}
	job := next(at)
	if job == nil || job.PR != 1 {
		t.Fatalf("expected the first PR, got %+v", job)
	}
	grant(job, report.Create, 0, "", "one")
	if job = next(at); job == nil || job.PR != 2 {
		t.Fatalf("the published PR kept its turn: %+v", job)
	}
	keeper.fail(*job, at)
	if job = next(at); job != nil {
		t.Fatalf("no pause after a failure: %+v", job)
	}
	// A marker from before the last write must not hide a return to that text.
	keeper.settled["o/r#1"] = "older"
	if err := keeper.outcome(reportJob{Target: first.Target}, reportView{Result: &report.Result{Status: report.Confirmed}}, nil); err != nil || len(keeper.settled) != 0 {
		t.Fatal("kept a marker from before the last write", err)
	}
	first.Conflict, first.Merge = true, "fix"
	apply(v3.Event{Pull: &first, Snapshot: true})
	if job = next(at); job != nil {
		t.Fatalf("edited again within the interval: %+v", job)
	}
	keeper.fail(reportJob{Target: second.Target}, at.Add(2*time.Minute))
	if job = next(at.Add(2*time.Minute + time.Second)); job == nil || job.PR != 1 {
		t.Fatalf("the change was forgotten: %+v", job)
	}
	at = at.Add(2 * time.Minute)
	first.Closed = true
	apply(v3.Event{Pull: &first, Snapshot: true})
	job = next(at)
	if job == nil || job.PR != 1 {
		t.Fatal("the last word on a closed PR is missing")
	}
	grant(job, report.Update, 700, "one", "closed")
	if job = next(at.Add(time.Hour)); job != nil && job.PR == 1 {
		t.Fatal("still working on a finished PR")
	}

	at = at.Add(time.Hour)
	second.Conflict, second.Merge = true, "fix"
	apply(v3.Event{Pull: &second, Snapshot: true})
	g := v3.ReportGrant{Target: second.Target, Kind: report.Create, Actor: "operator", Auto: true, BodyDigest: report.BodyDigest("lost")}
	g.Digest = g.ComputeDigest()
	apply(v3.Event{Report: &g})
	apply(v3.Event{Repo: &v3.RepoSettings{Repo: "o/r"}})
	if job = next(at); job == nil || job.pending != g.Digest {
		t.Fatalf("turning reports off orphaned a write without an answer: %+v", job)
	}
	apply(v3.Event{Reported: &v3.ReportOutcome{Receipt: s.ReportReceipt(g.Digest), Digest: g.Digest, Status: report.Confirmed, SummaryID: 701}})
	if job = next(at.Add(time.Hour)); job != nil {
		t.Fatalf("still publishing after reports were turned off: %+v", job)
	}
}

func TestReportThatNeverArrivedIsSentAgain(t *testing.T) {
	for age, writes := range map[time.Duration]int32{v3.ReportLapse / 2: 0, 2 * v3.ReportLapse: 1} {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		store, err := journal.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: reportHead}, Merge: "wait"}
		lost := v3.ReportGrant{Target: pull.Target, Kind: report.Create, Actor: "operator", BodyDigest: report.BodyDigest("never sent"), Auto: true}
		lost.Digest = lost.ComputeDigest()
		for _, e := range []v3.Event{
			{Policy: &v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]"}}, Rules: []v3.Rule{{ID: "base", Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}}}}}},
			{Repo: &v3.RepoSettings{Repo: "o/r", AutoReport: true}}, {Pull: &pull, Snapshot: true}, {Report: &lost},
		} {
			e.At = time.Now().UTC().Add(-age)
			if err := store.Apply(e); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		g := new(testReportWriter)
		k, stop := newKeptReports(t, dir, g)
		k.observe(func(*v3.Pull) {})
		k.until(map[int32]string{1: "- Audit did not answer before the deadline"}[writes], writes)
		stop()
	}
}

func (g *testReportWriter) bot(id int64, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.replies = append(g.replies, map[string]any{"fullDatabaseId": strconv.FormatInt(id, 10), "body": body, "viewerDidAuthor": false, "isMinimized": false,
		"author": map[string]string{"login": "audit", "__typename": "Bot"}})
}

func TestFinishedCommentsAreArchivedThenFolded(t *testing.T) {
	for _, lose := range []bool{false, true} {
		g := new(testReportWriter)
		g.lose = lose
		dir := t.TempDir()
		k, _ := newKeptReports(t, dir, g)
		cli(t, dir, "reviewers", "edit", "audit", "--cleanup", "minimize")
		cli(t, dir, "repos", "add", "o/r", "--auto-report", "--auto-cleanup")
		g.bot(93, "First receipt")
		g.bot(94, "Edited since it was read")
		reviews := make([]v3.Review, 2)
		for i, body := range []string{"First receipt", "As it was read"} {
			reviews[i] = v3.Review{Request: v3.Request{Target: k.pull.Target, Reviewer: "audit"}, Body: body, Result: "clean", CommentID: int64(93 + i), Observed: time.Now().UTC()}
		}
		k.observe(func(p *v3.Pull) { p.Merge = "ready" }, reviews...)
		k.until("Archived bot comments · 1", 2)
		g.mu.Lock()
		folded, kept := g.comment(93)["isMinimized"], g.comment(94)["isMinimized"]
		g.mu.Unlock()
		if folded != true || kept != false || !strings.Contains(k.body(), "First&#32;receipt") || strings.Contains(k.body(), "read") {
			t.Fatalf("lost answers %t: folded %v, kept %v\n%s", lose, folded, kept, k.body())
		}
	}
}

// Automatic reports alone must not take the cleanup by hand away.
func TestCleanupByHandWorksNextToAutomaticReports(t *testing.T) {
	g := new(testReportWriter)
	dir := t.TempDir()
	k, _ := newKeptReports(t, dir, g)
	cli(t, dir, "reviewers", "edit", "audit", "--cleanup", "minimize")
	cli(t, dir, "repos", "add", "o/r", "--auto-report")
	g.bot(93, "Receipt")
	review := v3.Review{Request: v3.Request{Target: k.pull.Target, Reviewer: "audit"}, Body: "Receipt", Result: "clean", CommentID: 93, Observed: time.Now().UTC()}
	k.observe(func(p *v3.Pull) { p.Merge = "ready" }, review)
	k.until("Ready to merge", 1)
	if strings.Contains(k.body(), "Archived") {
		t.Fatal("archived a comment by itself")
	}
	if err := k.configureReports(t.Context(), "o/r", "o/r", ""); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{report.Update, report.Minimize} { // the copy first, then the original
		reportCLI(t, dir, false, "--apply", reportChoice(t, reportCLI(t, dir, false), kind, true).Digest)
	}
	k.until("Archived bot comments · 1", 3) // the next automatic report keeps the archive
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.comment(93)["isMinimized"] != true {
		t.Fatal("the approved cleanup did nothing")
	}
}

func TestLostCleanupNeverHoldsUpThePullRequest(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: reportHead}, Merge: "ready"}
	at := time.Now().UTC().Add(-2 * v3.ReportLapse)
	review := v3.Review{Request: v3.Request{Target: pull.Target, Reviewer: "audit"}, Body: "Receipt", Result: "clean", CommentID: 93, Observed: at}
	lost := v3.ReportGrant{Target: pull.Target, Kind: report.Minimize, Actor: "operator", SummaryID: 711, BodyDigest: report.BodyDigest("published"),
		CommentID: 93, BotLogin: "audit[bot]", BotDigest: report.BodyDigest("Receipt"), Auto: true}
	lost.Digest = lost.ComputeDigest()
	for _, e := range []v3.Event{
		{Policy: &v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]", Cleanup: "minimize"}}, Rules: []v3.Rule{{ID: "base", Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}}}}}},
		{Repo: &v3.RepoSettings{Repo: "o/r", AutoReport: true, AutoCleanup: true}}, {Pull: &pull, Snapshot: true, Reviews: []v3.Review{review}}, {Report: &lost},
	} {
		e.At = at
		if err := store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// Somebody deleted the report while the answer was lost.
	k, _ := newKeptReports(t, dir, new(testReportWriter))
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		var pending bool
		k.store.Read(func(s *v3.State) { pending = s.HasPendingReports() })
		if !pending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still waiting for an effect that cannot be confirmed anymore")
		}
	}
}

func TestFoldingNeverHurriesAnEdit(t *testing.T) {
	g := new(testReportWriter)
	k, _ := newKeptReports(t, t.TempDir(), g) // reports are off, so only this call acts
	k.observe(func(*v3.Pull) {})
	keeper := reportKeeper{reportPace: k.reportPace, settled: map[string]string{}, failed: map[string]reportFailure{}}
	job := reportJob{Target: k.pull.Target, edit: time.Now().Add(time.Hour)}
	if err := k.keepReport(t.Context(), g, &keeper, job); err != nil || g.calls.Load() != 0 || !keeper.failed[job.Key()].until.Equal(job.edit) {
		t.Fatalf("%d writes before the interval passed, %v, %+v", g.calls.Load(), err, keeper.failed)
	}
}
