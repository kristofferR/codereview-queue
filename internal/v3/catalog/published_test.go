package catalog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestPublishedReviewUsesItsOwnDateAndCommit(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Repo: "o/r", PR: 1, Head: "f1c8ee86757429fbc5ca5222fa4c493ee98a2953"}
	run := time.Date(2026, 12, 22, 20, 20, 0, 0, time.UTC)
	c := gh.IssueComment{ID: 7, Body: string(corpus(t, "v3/qodo-clean.md")), CreatedAt: run.Add(47 * time.Second), UpdatedAt: run.Add(3 * time.Hour)}
	c.User.Login = p.Reviewers["qodo-oss"].Login
	if r, ok := Comment(p, target, c); !ok || r.Result != "clean" || r.Unbound || !r.Observed.Equal(c.CreatedAt) {
		t.Fatalf("a later edit moved the review: %+v", r)
	}
	c.CreatedAt = run.Add(-time.Hour)
	if r, ok := Comment(p, target, c); !ok || !r.Observed.Equal(run) {
		t.Fatalf("a reused comment lost the date of its latest run: %+v", r)
	}
	for name, edit := range map[string]func(*v3.Target, *gh.IssueComment){
		"other commit":   func(t *v3.Target, _ *gh.IssueComment) { t.Head = strings.Repeat("a", 40) },
		"future run":     func(_ *v3.Target, c *gh.IssueComment) { c.UpdatedAt = run.Add(-time.Minute) },
		"person":         func(_ *v3.Target, c *gh.IssueComment) { c.User.Login = "someone" },
		"another bot":    func(_ *v3.Target, c *gh.IssueComment) { c.User.Login = p.Reviewers["codzee"].Login },
		"no identity":    func(_ *v3.Target, c *gh.IssueComment) { c.ID = 0 },
		"quoted summary": func(_ *v3.Target, c *gh.IssueComment) { c.Body = "> " + strings.ReplaceAll(c.Body, "\n", "\n> ") },
	} {
		target, c := target, c
		edit(&target, &c)
		if r, ok := Comment(p, target, c); ok {
			t.Errorf("%s: accepted %+v", name, r)
		}
	}
}

// Codzee's summary has no date, so its edits prove nothing about when it ran.
func TestEditingAnUndatedSummaryIsNotAnotherReview(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Repo: "o/r", PR: 1, Head: "6f7263b93af91d66b67a5faa7e05d729af7b6bef"}
	c := gh.IssueComment{ID: 7, Body: string(corpus(t, "v3/codzee-summary.md")), CreatedAt: time.Unix(5000, 0), UpdatedAt: time.Unix(9000, 0)}
	c.User.Login = p.Reviewers["codzee"].Login
	r, ok := Comment(p, target, c)
	if !ok || r.Result != "findings" || len(r.Findings) != 1 || !r.Observed.Equal(c.CreatedAt) || r.Findings[0].Path != "frontend/src/App.jsx" {
		t.Fatalf("summary = %+v", r)
	}
}

// Qodo edits one comment for every run, and later edits it again for its own
// reasons. Only a run dated after the request can answer that request.
func TestReusedReviewCommentAnswersOnlyANewerRequest(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers(), Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{"qodo-oss": {Mode: "required"}}}}}
	pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: "f1c8ee86757429fbc5ca5222fa4c493ee98a2953"}, Merge: "ready"}
	c := gh.IssueComment{ID: 7, Body: string(corpus(t, "v3/qodo-clean.md"))}
	c.User.Login = p.Reviewers["qodo-oss"].Login
	const dated = "Dec 22, 2026 20:20 UTC"
	run := time.Date(2026, 12, 22, 20, 20, 0, 0, time.UTC)
	c.CreatedAt = run.Add(-time.Hour) // first published for an earlier commit

	s := v3.New()
	apply := func(e v3.Event) {
		t.Helper()
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	observe := func(at time.Time) string {
		t.Helper()
		c.UpdatedAt = at.Add(-time.Second)
		r, ok := Comment(p, pull.Target, c)
		if !ok {
			t.Fatal("missing review")
		}
		apply(v3.Event{At: at, Pull: &pull, Snapshot: true, Reviews: []v3.Review{r}, Version: v3.JournalVersion})
		d, err := s.Why("o/r", 1, at)
		if err != nil {
			t.Fatal(err)
		}
		return d.Reviewers[0].Status
	}
	request := run.Add(2 * time.Minute)
	apply(v3.Event{At: run.Add(time.Minute), Policy: &p, Version: v3.JournalVersion})
	apply(v3.Event{At: run.Add(time.Minute), Pull: &pull, Snapshot: true, Version: v3.JournalVersion})
	offer := s.Next("qodo-oss", request)
	if offer == nil {
		t.Fatal("no review offered")
	}
	apply(v3.Event{At: request, Request: &offer.Request, Version: v3.JournalVersion})
	if got := observe(request.Add(time.Minute)); got != "requested" {
		t.Fatalf("an edit after the request passed for a new review: %s", got)
	}
	c.Body = strings.Replace(c.Body, dated, "Dec 22, 2026 20:25 UTC", 1)
	if got := observe(request.Add(5 * time.Minute)); got != "clean" {
		t.Fatalf("the requested review did not answer: %s", got)
	}
}

func TestThreadsReplaceTheirCopyInTheSummary(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Repo: "o/r", PR: 1, Head: "728f536129a458a68de82b1697242b50f40afcba"}
	c := gh.IssueComment{ID: 7, URL: "https://example.org/7", Body: string(corpus(t, "v3/qodo-findings.md")), CreatedAt: time.Date(2026, 12, 22, 20, 3, 26, 0, time.UTC)}
	c.UpdatedAt = c.CreatedAt.Add(time.Hour)
	c.User.Login = p.Reviewers["qodo"].Login
	summary, ok := Comment(p, target, c)
	if !ok || len(summary.Findings) != 1 || summary.Findings[0].Head != target.Head || summary.Findings[0].URL != c.URL {
		t.Fatalf("summary = %+v", summary)
	}
	thread := v3.Review{Request: summary.Request, Result: "findings", Observed: c.CreatedAt,
		Findings: []v3.Finding{{ID: "thread:1", Title: strings.ToUpper(summary.Findings[0].Title), Path: summary.Findings[0].Path}}}
	carried, other := thread, thread
	carried.Unbound, other.Reviewer = true, "codzee"
	earlier, elsewhere := thread, thread
	earlier.Observed = summary.Observed.Add(-time.Minute)
	elsewhere.Findings = []v3.Finding{{ID: "thread:1", Title: summary.Findings[0].Title, Path: "main.go"}}
	for _, tc := range []struct {
		name   string
		thread v3.Review
		want   int
	}{{"same run", thread, 1}, {"earlier commit", carried, 2}, {"another reviewer", other, 2}, {"earlier run", earlier, 2}, {"another file", elsewhere, 2}} {
		if got := Unique([]v3.Review{summary, tc.thread}); len(got) != tc.want {
			t.Errorf("%s: kept %d reviews, want %d", tc.name, len(got), tc.want)
		}
	}
	// No number of threads says which of two findings that share a title
	// they cover.
	twice := summary
	second := summary.Findings[0]
	second.ID, second.Line = "comment:7:other", 12
	twice.Findings = append([]v3.Finding{second}, summary.Findings...)
	if got := Unique([]v3.Review{twice, thread, thread}); len(got) != 3 || len(got[0].Findings) != 2 {
		t.Errorf("a thread hid another finding: %+v", got)
	}
}

// Qodo's thread follows its summary by seconds, so a read can see the
// summary alone. The later thread must still settle the finding by itself.
func TestSummaryFindingClosesOnlyAfterACompleteRead(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers(), Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{"qodo": {Mode: "required"}}}}}
	c := gh.IssueComment{ID: 7, Body: string(corpus(t, "v3/qodo-findings.md")), CreatedAt: time.Date(2026, 12, 22, 20, 3, 26, 0, time.UTC)}
	c.User.Login = p.Reviewers["qodo"].Login
	target := v3.Target{Repo: "o/r", PR: 1, Head: "728f536129a458a68de82b1697242b50f40afcba"}
	summary, ok := Comment(p, target, c)
	if !ok {
		t.Fatal("missing summary")
	}
	id := summary.Findings[0].ID
	thread := summary
	thread.CommentID, thread.Observed = 0, c.CreatedAt.Add(3*time.Second)
	thread.Findings = []v3.Finding{{ID: "thread:1", Title: summary.Findings[0].Title, Path: summary.Findings[0].Path}}

	for _, tc := range []struct {
		name      string
		version   uint8
		summaries []int64
		ruled     bool
		left      int
	}{
		{"thread took over", v3.JournalVersion, []int64{7}, false, 0},
		{"comment missing or unreadable", v3.JournalVersion, nil, false, 1},
		{"another comment", v3.JournalVersion, []int64{70}, false, 1},
		{"ruled on by a person", v3.JournalVersion, []int64{7}, true, 0},
		{"older journal", 20, nil, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := v3.New()
			at := c.CreatedAt
			apply := func(e v3.Event) {
				t.Helper()
				at = at.Add(time.Second)
				e.At, e.Version = at, tc.version
				if _, err := s.Apply(e); err != nil {
					t.Fatal(err)
				}
			}
			var action string
			open := func() []v3.Finding {
				t.Helper()
				d, err := s.Why("o/r", 1, at)
				if err != nil {
					t.Fatal(err)
				}
				action = d.Action
				return d.Findings
			}
			observe := func(threads map[string]bool, reviews ...v3.Review) {
				t.Helper()
				pull := v3.Pull{Target: target, Merge: "ready", Threads: threads, Summaries: tc.summaries}
				apply(v3.Event{Pull: &pull, Snapshot: true, Reviews: Unique(reviews)})
			}
			apply(v3.Event{Policy: &p})
			observe(nil, summary)
			if got := open(); len(got) != 1 || got[0].ID != id {
				t.Fatalf("summary alone: %+v", got)
			}
			if tc.ruled {
				apply(v3.Event{Resolve: &v3.Resolution{Target: target, ID: id, Reason: "intended"}})
			}
			observe(map[string]bool{"thread:1": false}, summary, thread)
			if got := open(); len(got) != tc.left+1 || action != "fix" {
				t.Fatalf("summary and thread: %s %+v", action, got)
			}
			observe(map[string]bool{"thread:1": true}, summary, thread)
			if got := open(); len(got) != tc.left {
				t.Fatalf("resolved thread: %+v", got)
			}
			// Moving to the thread did not use up the one confirmation.
			if tc.left == 0 && !tc.ruled && action != "review" {
				t.Fatalf("resolved thread gave %q", action)
			}
			if tc.ruled {
				if observe(map[string]bool{"thread:1": true}, summary); len(open()) != 0 || len(s.Jobs[target.Key()].Resolutions) != 1 {
					t.Fatal("a finding came back after a person ruled on it")
				}
			}
		})
	}
}

// Dismissing the last finding on the bot's own dashboard edits the summary.
// That needs the same fresh review as resolving a thread, and only once.
func TestFindingDismissedInTheSummaryNeedsConfirmation(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers(), Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{"qodo": {Mode: "required"}}}}}
	c := gh.IssueComment{ID: 7, Body: string(corpus(t, "v3/qodo-findings.md")), CreatedAt: time.Date(2026, 12, 22, 20, 3, 26, 0, time.UTC)}
	c.User.Login = p.Reviewers["qodo"].Login
	pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: "728f536129a458a68de82b1697242b50f40afcba"}, Merge: "ready", Summaries: []int64{7}}
	const title = "Old gateway still serves the new listener without its rules"
	dismissed := strings.NewReplacer(title, "<s>"+title+"</s>", "Bugs (1)", "Bugs (0)").Replace(c.Body)

	s := v3.New()
	at := c.CreatedAt
	apply := func(e v3.Event) {
		t.Helper()
		e.At, e.Version = at, v3.JournalVersion
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	observe := func(body, dated string) string {
		t.Helper()
		at = at.Add(10 * time.Minute)
		c.Body, c.UpdatedAt = strings.Replace(body, "Dec 22, 2026 20:03 UTC", dated, 1), at.Add(-time.Second)
		r, ok := Comment(p, pull.Target, c)
		if !ok {
			t.Fatal("unreadable summary")
		}
		apply(v3.Event{Pull: &pull, Snapshot: true, Reviews: Unique([]v3.Review{r})})
		d, err := s.Why("o/r", 1, at)
		if err != nil {
			t.Fatal(err)
		}
		return d.Action
	}
	first := "Dec 22, 2026 20:03 UTC"
	apply(v3.Event{Policy: &p})
	if got := observe(c.Body, first); got != "fix" {
		t.Fatalf("finding gave %q", got)
	}
	found := c.Body
	// A trimmed journal starts over from a snapshot in between.
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Trim()
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var restored v3.Snapshot
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if s, err = restored.Restore(); err != nil {
		t.Fatal(err)
	}
	if got := observe(dismissed, first); got != "review" {
		t.Fatalf("a dismissal passed without a fresh review: %q", got)
	}
	// The confirming run lists it again. A second dismissal needs a person.
	if got := observe(found, at.Add(5*time.Minute).UTC().Format("Jan 2, 2006 15:04 UTC")); got != "fix" {
		t.Fatalf("repeated finding gave %q", got)
	}
	if got := observe(dismissed, at.Add(-time.Minute).UTC().Format("Jan 2, 2006 15:04 UTC")); got != "blocked" {
		t.Fatalf("second dismissal gave %q", got)
	}
}

// CI can finish while the reviews stay the same. That read still names the
// summaries it covered, so the writer must be able to record it.
func TestCIChangeIsRecordedBesideAReadSummary(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	at := time.Unix(5000, 0)
	s := v3.New()
	if _, err := s.Apply(v3.Event{At: at, Policy: &p, Version: v3.JournalVersion}); err != nil {
		t.Fatal(err)
	}
	pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: strings.Repeat("a", 40)}, Summaries: []int64{7}}
	for _, merge := range []string{"wait", "ready"} {
		pull.Merge = merge
		e, changed := s.Observation(pull, nil)
		e.At = at
		if _, err := s.Apply(e); !changed || err != nil {
			t.Fatalf("%s: changed %v, %v", merge, changed, err)
		}
		if d, err := s.Why("o/r", 1, at); err != nil || d.Pull.Merge != merge {
			t.Fatalf("recorded %+v, %v", d.Pull, err)
		}
	}
}

func TestCodzeeStatusIsNotCI(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	status, app := gh.CheckRun{Name: "codzee-app"}, gh.CheckRun{Name: "codzee-app"}
	app.App.Slug = "github-actions"
	if !ReviewerCheck(p, status) || ReviewerCheck(p, app) || ReviewerCheck(p, gh.CheckRun{Name: "codzee-coverage"}) {
		t.Fatal("only Codzee's own verdict status may leave the merge gate")
	}
	delete(p.Reviewers, "codzee")
	if ReviewerCheck(p, status) {
		t.Fatal("hid a status of an unknown reviewer")
	}
}

func TestSubmittedGitarApprovalIsItsOnlyCleanVerdict(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Repo: "o/r", PR: 1, Head: strings.Repeat("a", 40)}
	review := gh.Review{ID: 3, State: "APPROVED", CommitID: target.Head, SubmittedAt: time.Unix(1000, 0), Body: "Gitar has auto-approved this PR"}
	review.User.Login, review.User.Type = p.Reviewers["gitar"].Login, "Bot"
	if r, ok := Submitted(p, target, review); !ok || r.Result != "clean" {
		t.Fatalf("approval = %+v", r)
	}
	c := gh.IssueComment{ID: 4, CreatedAt: time.Unix(1000, 0), Body: string(corpus(t, "v3/gitar-approved.md"))}
	c.User.Login = review.User.Login
	if r, ok := Comment(p, target, c); ok {
		t.Fatalf("a dashboard without a commit answered: %+v", r)
	}
}

func TestSuggestedEligibility(t *testing.T) {
	reviewers := Reviewers()
	for _, tc := range []struct {
		name     string
		stars    int
		eligible bool
	}{
		{"codzee", 0, true}, {"qodo-oss", 199, false}, {"qodo-oss", 200, true},
		{"gitar", 5000, false}, {"qodo", 5000, false}, {"panto", 5000, false},
	} {
		if got := reviewers[tc.name].OSS.Matches(v3.Pull{Public: true, Stars: tc.stars}, tc.name, time.Time{}, time.Time{}); got != tc.eligible {
			t.Errorf("%s with %d stars: %v", tc.name, tc.stars, got)
		}
	}
	for _, name := range []string{"gitar", "panto"} {
		if reviewers[name].Command != "" {
			t.Errorf("%s would be asked for a review it cannot confirm", name)
		}
	}
}
