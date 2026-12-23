package report

import (
	"fmt"
	"html"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

var target = v3.Target{Repo: "o/r", PR: 19, Head: "abc123abc123abcdef"}

func record(t *testing.T, s *v3.State, e v3.Event) {
	t.Helper()
	e.At = s.Now.Add(time.Second)
	if _, err := s.Apply(e); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) *v3.State {
	t.Helper()
	s := v3.New()
	record(t, s, v3.Event{Policy: &v3.Policy{
		Reviewers: map[string]v3.Reviewer{
			"one":   {Login: "one[bot]", Cleanup: "minimize"},
			"two":   {Login: "two[bot]", Cleanup: "delete"},
			"three": {Login: "three[bot]"},
			"human": {Login: "someone", Cleanup: "delete"},
		},
		Rules: []v3.Rule{{ID: "baseline", Reviewers: map[string]v3.Selection{"one": {Mode: "required"}}}},
	}})
	record(t, s, v3.Event{Pull: &v3.Pull{Target: target, Merge: "ready"}})
	return s
}

func TestSummarySuggestedChecks(t *testing.T) {
	s := fixture(t)
	r := v3.Rule{ID: "ui", Scope: v3.Scope{Repo: target.Repo}, SuggestChecks: []v3.CheckSuggestion{
		{CheckRef: v3.CheckRef{AppSlug: "github-actions", Name: "Layout"}, Paths: []string{"private/"}},
		{CheckRef: v3.CheckRef{AppSlug: "github-actions", Name: "private suite"}, Paths: []string{"private/"}},
	}}
	record(t, s, v3.Event{Version: 14, RuleEdit: &v3.RuleEdit{ID: r.ID, Set: &r}})
	p := v3.Pull{Target: target, Merge: "ready", ChangedPaths: []string{"private/source"}, Checks: []v3.Check{{Name: "Layout", AppSlug: "github-actions", State: "pass"}}}
	p.Checks = append(p.Checks, v3.Check{Name: "Smoke", AppSlug: "github-actions", State: "pass", PassReason: "skipped"})
	record(t, s, v3.Event{Version: 14, Pull: &p})
	got, err := Summary(s, target.Repo, target.PR, s.Now, "")
	if err != nil || !strings.Contains(got, "Checks on this commit · 1 passed, 1 skipped") || !strings.Contains(got, "Smoke, skipped") ||
		!strings.Contains(got, "1 suggested check for these files did not run here") || strings.Contains(got, "private") || strings.Contains(got, "ui") {
		t.Fatalf("wrong check advice, %v:\n%s", err, got)
	}
}

func TestReportShowsStateFindingsAndHistory(t *testing.T) {
	s := fixture(t)
	const link = "https://github.com/o/r/pull/19#"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	first := v3.Target{Repo: "o/r", PR: 19, Head: "feedfeedfeedfeed"}
	observe := func(p v3.Pull, reviews ...v3.Review) string {
		t.Helper()
		for i := range reviews {
			reviews[i].Target, reviews[i].Observed = p.Target, at
		}
		e := v3.Event{At: at, Version: v3.JournalVersion, Pull: &p, Snapshot: true, Reviews: reviews}
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Hour)
		body, err := Summary(s, p.Repo, p.PR, at, "")
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	by := func(name, anchor string, findings ...v3.Finding) v3.Review {
		r := v3.Review{Request: v3.Request{Reviewer: name}, Result: "clean", URL: link + anchor, Body: "review text"}
		if len(findings) > 0 {
			r.Result, r.Findings = "findings", findings
		}
		return r
	}
	body := observe(v3.Pull{Target: first, Merge: "fix", Conflict: true, BaseBranch: "main", Checks: []v3.Check{
		{Name: "Build", AppSlug: "ci", State: "fail", URL: "https://github.com/o/r/runs/7"},
		{Name: "Deploy", State: "pending", URL: "https://evil.invalid/x"},
	}, Threads: map[string]bool{"thread:a": false, "thread:b": false, "thread:c": false, "thread:d": false}},
		by("one", "discussion_r1", v3.Finding{ID: "thread:a", Title: "Close the reader | @actor\n### [x](evil)", Path: "lib/api.go", Line: 12, URL: link + "discussion_r1"}),
		by("two", "discussion_r2", v3.Finding{ID: "thread:b", Title: "Reader leaks on error", Path: "lib/api.go", Line: 12, URL: link + "discussion_r2"}),
		by("two", "discussion_r3", v3.Finding{ID: "thread:c", Title: "Unrelated problem", Path: "lib/api.go", Line: 40, URL: link + "x)[bad](https://evil.invalid)"}),
		by("one", "discussion_r4", v3.Finding{ID: "thread:d", Title: "<picture> </picture> Minor", Path: "@user/<details>.go", URL: link + "discussion_r4"}))
	for _, want := range []string{
		"## Review status · [`feedfeedfeed`](https://github.com/o/r/commit/feedfeedfeedfeed)\n\n**Changes needed.**\n",
		"- 3 open findings to fix\n- Merge conflict with `main`\n- Failed check: [Build](https://github.com/o/r/runs/7)\n- Checks are still running\n",
		"One | 🔧 2 open findings | [2026-12-01 09:00 UTC](" + link + "discussion_r1)",
		"### Open findings (3)",
		"`lib/api.go:12` · [One](" + link + "discussion_r1), also [Two](" + link + "discussion_r2) as “Reader leaks on error”",
		"- Unrelated problem · `lib/api.go:40` · Two\n",
		"- Minor finding · &#64;\u200buser/&#60;details&#62;.go · [One](" + link + "discussion_r4)",
		"Checks on this commit · 1 failed, 1 running", "- ⏳ Deploy, running",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, "@") || strings.Contains(body, "evil.invalid") || strings.Contains(body, "[x](evil)") || strings.Contains(body, "History") || strings.Contains(body, "review text") {
		t.Errorf("unsafe or premature text in\n%s", body)
	}

	next := target
	next.Head = "deadbeef"
	settled := map[string]bool{"thread:a": true, "thread:b": true, "thread:c": true, "thread:d": true}
	body = observe(v3.Pull{Target: next, Merge: "ready", Threads: settled, Prior: map[string]v3.Witness{"three": {Head: "cafe", Observed: at.Add(-time.Minute)}}},
		by("one", "issuecomment-5"))
	for _, want := range []string{
		"**Ready to merge.**", "One | ✅ No findings | [2026-12-01 10:00 UTC](" + link + "issuecomment-5)",
		"History · 2 earlier commits reviewed", "Commit | Last answer | One | Three | Two\n",
		"[`cafe`](https://github.com/o/r/commit/cafe) | 2026-12-01 09:59 UTC | – | Reviewed | –",
		"2026-12-01 09:00 UTC | 🔧 [2 findings](" + link + "discussion_r1) | – | 🔧 [2 findings](" + link + "discussion_r2)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, "Open findings") || strings.Contains(body, "\n- ") {
		t.Errorf("a finished review still lists work in\n%s", body)
	}
}

func TestSameLineMeansTheSameProblemOnlyOnOneCommit(t *testing.T) {
	at := func(name, title string, line int, earlier bool) issue {
		return issue{title: title, path: "a.go", line: line, earlier: earlier, reports: []reported{{reviewer: name, title: title}}}
	}
	old := at("one", "Localize the interpolated label", 12, false)
	for _, test := range []struct {
		next issue
		want bool
	}{
		{at("two", "Reschedule text stays English", 12, false), true},
		{at("two", "Reschedule text stays English", 12, true), false}, // a line number from another commit
		{at("two", "Reschedule text stays English", 14, false), false},
		{at("two", "Interpolated label is not translated", 14, true), true},
		{at("two", "Interpolated label is not translated", 30, false), false},
		{at("one", "Reschedule text stays English", 12, false), false},
		{at("one", "Localize the interpolated label", 90, true), true},
		{at("one", "Localize the interpolated label", 90, false), false},
	} {
		if got := test.next.same(old); got != test.want {
			t.Errorf("%s %q on line %d (earlier %t): merged %t", test.next.reports[0].reviewer, test.next.title, test.next.line, test.next.earlier, got)
		}
	}
}

func TestReportFollowsAPullRequestToTheEnd(t *testing.T) {
	s := fixture(t)
	live := Snapshot{Target: target, Actor: "owner", Complete: true, Verified: true, Comments: []Comment{{ID: 5, Author: "owner", Owner: true}}}
	live.Comments[0].Body, _ = Summary(s, target.Repo, target.PR, s.Now, "")
	for _, test := range []struct {
		pull v3.Pull
		edit func(*Snapshot)
		want string
	}{
		{v3.Pull{Draft: true}, func(*Snapshot) {}, "**Draft.**"},
		{v3.Pull{SkipReason: "private text"}, func(*Snapshot) {}, "**Not reviewed.**"},
		{v3.Pull{Closed: true}, func(l *Snapshot) { l.Closed = true }, "**Closed.**\n"},
		{v3.Pull{Closed: true, Merged: true}, func(l *Snapshot) { l.Closed = true }, "**Merged.**\n"},
	} {
		test.pull.Target = target
		record(t, s, v3.Event{Version: v3.JournalVersion, Pull: &test.pull})
		now := live
		test.edit(&now)
		p, err := Plan(s, now, s.Now)
		if err != nil || p.Action != Update || p.SummaryID != 5 || !strings.Contains(p.Body, test.want) || strings.Contains(p.Body, "private text") {
			t.Errorf("want %q, got %s, %v", test.want, p.Action, err)
		}
		if view, err := View(s, target.Repo, target.PR, s.Now, ""); err != nil || p.View != view {
			t.Error("the plan and the journal disagree about the view", err)
		}
		now.Comments = nil
		if p, err := Plan(s, now, s.Now); err == nil {
			t.Errorf("offered a new report on an ineligible PR: %s", p.Action)
		}
		now.Comments, now.Closed = live.Comments, !now.Closed
		if _, err := Plan(s, now, s.Now); err == nil {
			t.Error("the journal has not seen this PR open or close yet")
		}
	}
}

func TestReportExplainsMissingReviewers(t *testing.T) {
	for _, test := range []struct {
		edit func(*v3.Decision)
		want string
	}{
		{func(d *v3.Decision) { d.Action, d.Hold = "blocked", "private text" }, "**Needs a decision.**\n\n- Reviews are on hold\n"},
		{func(d *v3.Decision) { d.Action, d.Reviewers[0].Status = "wait", "running" }, "**Review in progress.**\n\n- One is reviewing this commit\n"},
		{func(d *v3.Decision) {
			d.Action, d.CancelledAt, d.Reviewers[0].Status = "blocked", time.Now(), "requested"
		}, "**Needs a decision.**\n\n- The review round of this commit was cancelled\n- One was asked to review this commit\n"},
		{func(d *v3.Decision) { d.Action, d.Reviewers[0].Status = "advance", "timed_out" }, "- One did not answer before the deadline\n"},
		{func(d *v3.Decision) {
			d.Action, d.Reviewers[0].Status, d.Reviewers[0].Mode = "done", "skipped", "optional"
		},
			"**Ready to merge.** GitHub allows the merge.\n\n- One did not answer before the deadline, continuing without it\n"},
		{func(d *v3.Decision) { d.Action, d.Reviewers, d.Reason = "blocked", nil, "private text" }, "- No required reviewer is set"},
		{func(d *v3.Decision) {
			d.Action, d.Reviewers[0].AnsweredHead, d.Reason = "wait", target.Head, "private text"
		},
			"**Not ready to merge yet.**\n\n- Waiting for a fresh check of this pull request\n"},
		{func(d *v3.Decision) { d.Pull.Closed = true }, "**Closed.**\n\nReviewer"},
		{func(d *v3.Decision) { d.Action, d.Pull.Draft = "blocked", true }, "**Draft.** Reviews start once the pull request is ready.\n\nReviewer"},
		{func(d *v3.Decision) {
			d.Action, d.Pull.SkipReason, d.Pull.Checks = "blocked", "private text", []v3.Check{{Name: "Build", State: "fail"}}
		}, "**Not reviewed.** Reviews are turned off for this pull request.\n\n- Failed check: Build\n\nReviewer"},
		{func(d *v3.Decision) {
			d.Action, d.Pull.Merge, d.Reviewers[0].Status, d.Reviewers[0].Mode = "wait", "wait", "waived", "optional"
		}, "- Waiting for GitHub to confirm that it can merge\n- One is not available, continuing without it\n"},
		{func(d *v3.Decision) {
			d.Action, d.Pull.Merge, d.Pull.ReviewBlocked, d.Pull.Reason = "blocked", "blocked", true, "private text"
			d.Pull.Checks = []v3.Check{{Name: "Build", State: "pending"}}
		}, "- Checks are still running\n- GitHub does not allow the merge yet, check approvals and branch rules\n"},
	} {
		s := fixture(t)
		d, err := s.Why(target.Repo, target.PR, time.Now())
		test.edit(&d)
		body := preview(s, d, "")
		if err != nil || !strings.Contains(body, test.want) || strings.Contains(body, "private text") {
			t.Errorf("want %q, %v, in\n%s", test.want, err, body)
		}
	}
}

func TestChangeSummary(t *testing.T) {
	s := fixture(t)
	live := Snapshot{Target: target, Complete: true, Actor: "owner", Verified: true, Change: &Change{Base: "main", Files: 103, Additions: 90, Deletions: 12, Commits: 12,
		Latest: []Commit{{Head: "aaa", Title: "feat: start"}, {Head: target.Head, Title: "fix: call @bot <b>now</b> www.evil.invalid"}},
		Paths: []File{{Path: "src/app/a.go", Kind: "MODIFIED", Additions: 40, Deletions: 10}, {Path: "src/app/deep/b.go", Kind: "ADDED", Additions: 30},
			{Path: "src/app/a_test.go", Kind: "MODIFIED", Additions: 15, Deletions: 1}, {Path: "README.md", Kind: "MODIFIED", Additions: 5, Deletions: 1}}}}
	p, err := Plan(s, live, s.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"What changed · 103 files, +90 −12", "Compared with `main` ([full diff](https://github.com/o/r/pull/19/files))",
		"Touches 2 source files, 1 test file, 1 doc. New: `src/app/deep/b.go`.",
		"`src/app/a.go` | 1 | +40 | −10\n`src/app/deep/` | 1 | +30 | −0\n", "99 more files not listed.",
		"12 commits, newest first:\n\n- [`abc123abc123`](https://github.com/o/r/commit/abc123abc123abcdef) fix&#58; call &#64;\u200bbot &#60;b&#62;now&#60;/b&#62; www&#46;evil.invalid", "- 10 older commits",
	} {
		if !strings.Contains(p.Body, want) {
			t.Errorf("missing %q in\n%s", want, p.Body)
		}
	}
	files := make([]File, 40)
	for i := range files {
		files[i] = File{Path: strings.Repeat("d", i+1) + "/x.go", Additions: i}
	}
	if list := areas(files); len(list) != maxAreas || list[maxAreas-1].name != "" || len(list[maxAreas-1].files) != 33 {
		t.Fatalf("areas not capped: %+v", list)
	}
}

func TestPlanWaitsForCompletePublishedArchive(t *testing.T) {
	s := fixture(t)
	live := Snapshot{Target: target, Complete: true, Actor: "owner"}
	p, err := Plan(s, live, s.Now)
	if err != nil || p.Action != Create {
		t.Fatalf("initial proposal: %#v, %v", p, err)
	}
	live.SummaryID = 100
	body0 := p.Body
	live.Comments = []Comment{{ID: 100, Author: live.Actor, Body: p.Body}, {ID: 101, Author: "other", Body: p.Body}}
	for i, name := range []string{"one", "two", "three", "human", "one", "one"} {
		id := int64(i + 1)
		record(t, s, v3.Event{Review: &v3.Review{Request: v3.Request{Target: target, Reviewer: name}, CommentID: id, Result: "clean", Body: "Archived"}})
		c := Comment{ID: id, Author: s.Policy.Reviewers[name].Login, Body: "Archived"}
		switch id {
		case 5:
			c.Body = "Edited since observation"
		case 6:
			c.Author = "two[bot]"
		}
		live.Comments = append(live.Comments, c)
	}
	p, err = Plan(s, live, s.Now)
	if err != nil || p.Action != "update" || p.SummaryID != 100 || len(p.Cleanup) != 0 {
		t.Fatalf("update must precede cleanup: %#v, %v", p, err)
	}
	live.Comments[0].Body = p.Body
	p, err = Plan(s, live, s.Now.Add(time.Second))
	if err != nil || p.Action != "unchanged" || !slices.Equal(p.Cleanup, []Cleanup{{1, "minimize"}, {2, "minimize"}}) {
		t.Fatalf("unexpected cleanup: %#v, %v", p, err)
	}
	// Automatic reports without automatic cleanup archive nothing new by
	// themselves. They keep what is there, and approving by hand still works.
	native, policy := v3.New(), s.Policy
	seen := []v3.Review{}
	for i, name := range []string{"one", "two"} {
		seen = append(seen, v3.Review{Request: v3.Request{Target: target, Reviewer: name}, CommentID: int64(i + 1), Result: "clean", Body: "Archived", Observed: s.Now})
	}
	for _, e := range []v3.Event{{Policy: &policy}, {Repo: &v3.RepoRecord{Repo: target.Repo, Options: v3.Options{AutoReport: new(true)}}},
		{Pull: &v3.Pull{Target: target, Merge: "ready"}, Snapshot: true, Reviews: seen}} {
		e.Version, native.Now = v3.JournalVersion, s.Now
		record(t, native, e)
	}
	byHand, bySelf := live, live
	bySelf.Auto = true
	hand, err := Plan(native, byHand, native.Now)
	self, selfErr := Plan(native, bySelf, native.Now)
	if err != nil || selfErr != nil || len(hand.Cleanup) != 2 || self.Action != Unchanged || len(self.Cleanup) != 0 || hand.View != self.View {
		t.Fatalf("by hand %+v, %v\nby itself %+v, %v", hand, err, self, selfErr)
	}
	bySelf.Comments = slices.Clone(live.Comments)
	bySelf.Comments[0].Body = body0
	if self, err = Plan(native, bySelf, native.Now); err != nil || strings.Contains(self.Body, "<pre>") {
		t.Fatalf("archived a comment that stays: %v\n%s", err, self.Body)
	}

	for name, mutate := range map[string]func(*Snapshot){
		"changed ownership": func(s *Snapshot) { s.Comments[0].Author = "other" },
		"human edit":        func(s *Snapshot) { s.Comments[0].Body += "Handwritten note" },
		"duplicate":         func(s *Snapshot) { s.Comments[1].Author = s.Actor },
		"stale head":        func(s *Snapshot) { s.Head = "deadbeef" },
		"partial read":      func(s *Snapshot) { s.Complete = false },
	} {
		t.Run(name, func(t *testing.T) {
			changed := live
			changed.Comments = slices.Clone(live.Comments)
			mutate(&changed)
			if _, err := Plan(s, changed, s.Now); err == nil {
				t.Fatal("unsafe write proposed")
			}
		})
	}
}

func TestPlanPreservesCurrentReviewEvidence(t *testing.T) {
	s := fixture(t)
	policy := s.Policy
	policy.Rules = []v3.Rule{{ID: "baseline", Reviewers: map[string]v3.Selection{"two": {Mode: "required"}}}}
	record(t, s, v3.Event{Policy: &policy})
	live := Snapshot{Target: target, Complete: true, Actor: "owner"}
	for i, head := range []string{target.Head, "def456abc"} {
		live.Head = head
		r := v3.Review{Request: v3.Request{Target: live.Target, Reviewer: "two"},
			CommentID: int64(i + 1), Observed: s.Now, Result: "clean", Body: "Reviewed " + head}
		record(t, s, v3.Event{Pull: &v3.Pull{Target: live.Target, Merge: "ready"}, Snapshot: true, Reviews: []v3.Review{r}})
		live.Comments = append(live.Comments, Comment{ID: r.CommentID, Author: "two[bot]", Body: r.Body})
	}
	body, err := Summary(s, live.Repo, live.PR, s.Now, "")
	if err != nil {
		t.Fatal(err)
	}
	live.Comments = append(live.Comments, Comment{ID: 10, Author: live.Actor, Body: body})
	p, err := Plan(s, live, s.Now)
	if err != nil || !slices.Equal(p.Cleanup, []Cleanup{{1, "delete"}, {2, "minimize"}}) {
		t.Fatalf("only the old head's evidence can be deleted, got %+v, %v", p.Cleanup, err)
	}
	// After another push the same summary can still carry a once-per-PR
	// answer. Only its superseded predecessor can be deleted.
	policy.Rules = []v3.Rule{{ID: "baseline", Reviewers: map[string]v3.Selection{"two": {Mode: "required", Once: true}}}}
	record(t, s, v3.Event{Policy: &policy})
	prior := v3.Witness{Head: live.Head, Observed: s.Now}
	live.Head = "abcd12345"
	record(t, s, v3.Event{Snapshot: true, Pull: &v3.Pull{Target: live.Target, Merge: "ready", Prior: map[string]v3.Witness{"two": prior}}})
	live.Comments[2].Body, err = Summary(s, live.Repo, live.PR, s.Now, "")
	if err != nil {
		t.Fatal(err)
	}
	p, err = Plan(s, live, s.Now)
	if err != nil || !slices.Equal(p.Cleanup, []Cleanup{{1, "delete"}, {2, "minimize"}}) {
		t.Fatalf("the second comment still answers this PR, got %+v, %v", p.Cleanup, err)
	}
}

func TestKeepCommentsWithOpenOrOversizedEvidence(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		s := fixture(t)
		r := v3.Review{Request: v3.Request{Target: target, Reviewer: "one"}, CommentID: 1, Result: "findings", Body: "Needs work",
			Findings: []v3.Finding{{ID: "f", Title: "Open issue"}}}
		if oversized {
			r.Body, r.Findings, r.Result = strings.Repeat("🧪", 20_000), nil, "clean"
		}
		record(t, s, v3.Event{Review: &r})
		body, err := Summary(s, target.Repo, target.PR, s.Now, "")
		if err != nil || strings.Contains(body, "<pre>") {
			t.Fatalf("oversized %t: archived a comment that has to stay, %v", oversized, err)
		}
		live := Snapshot{Target: target, Complete: true, Actor: "owner", Comments: []Comment{
			{ID: 10, Author: "owner", Body: body}, {ID: 1, Author: "one[bot]", Body: r.Body},
		}}
		if p, err := Plan(s, live, s.Now); err != nil || p.Action != Unchanged || len(p.Cleanup) != 0 {
			t.Fatalf("oversized %t: %#v, %v", oversized, p, err)
		}
	}
}

func TestCheckAndStackAdviceRequireMatchingEvidence(t *testing.T) {
	s := fixture(t)
	p := s.Policy
	p.Rules = append(slices.Clone(p.Rules), v3.Rule{ID: "flaky", Scope: v3.Scope{Repo: "o/r", Stack: "5"}, RetryChecks: []v3.CheckRef{{AppSlug: "trusted", Name: "UI test"}}})
	record(t, s, v3.Event{Policy: &p})
	live := Snapshot{Target: target, Actor: "owner", Complete: true}
	child := v3.Pull{Target: target, Branch: "child", BaseBranch: "parent", BaseHead: "abcd", Stack: "5", Merge: "fix",
		Checks: []v3.Check{
			{Name: "UI test", AppSlug: "trusted", ID: "run", State: "fail"},
			{Name: "UI test", AppSlug: "trusted", ID: "running", State: "pending"},
			{Name: "UI test", AppSlug: "other", ID: "similar", State: "fail"},
			{Name: "UI test", State: "fail"},
			{Name: "Build", AppSlug: "trusted", ID: "good", State: "pass"},
		}}
	record(t, s, v3.Event{Pull: &child})
	const waits = "- Waiting for the pull request below this one in the stack\n"
	if p, err := Plan(s, live, s.Now); err != nil || len(p.RetryChecks) != 0 || !strings.Contains(p.Body, waits) {
		t.Fatal("unknown parent was treated as the root", err)
	}
	parent := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 14, Head: child.BaseHead}, Branch: "parent", Stack: "5", BaseBranch: "main", DefaultBranch: "main", BaseHead: "root"}
	record(t, s, v3.Event{Pull: &parent})
	plan, err := Plan(s, live, s.Now)
	if err != nil || len(plan.RetryChecks) != 1 || plan.RetryChecks[0].ID != "run" || !strings.Contains(plan.Body, "Checks on this commit · 3 failed, 1 running, 1 passed") {
		t.Fatalf("wrong check suggestions: %+v %v", plan, err)
	}
	child.Behind = true
	record(t, s, v3.Event{Pull: &child})
	parent.Head = "stale"
	record(t, s, v3.Event{Pull: &parent})
	plan, err = Plan(s, live, s.Now)
	if err != nil || plan.RestackOnto != nil || len(plan.RetryChecks) != 0 || !strings.Contains(plan.Body, waits) {
		t.Fatal("stale parent or check was proposed")
	}
	parent.Head = child.BaseHead
	record(t, s, v3.Event{Pull: &parent})
	plan, err = Plan(s, live, s.Now)
	if err != nil || plan.RestackOnto == nil || *plan.RestackOnto != parent.Target || !strings.Contains(plan.Body, "/pull/14)") {
		t.Fatal("known stack base missing")
	}
	record(t, s, v3.Event{Invalidate: []v3.Target{target}})
	if _, err := Plan(s, live, s.Now); err == nil {
		t.Fatal("proposed changes against an unverified pull")
	}
}

func TestArchiveOutlivesItsEvidenceWithinTheLimit(t *testing.T) {
	s := fixture(t)
	live := Snapshot{Target: target, Actor: "owner", Complete: true, Comments: []Comment{{ID: 90, Author: "owner"}}}
	hostile := "</code></pre>\n</details>\n\n<!-- crq:v3:summary bad -->\n@team review\n& &#64; [go](https://evil.invalid)\n"
	for i := range 9 {
		r := v3.Review{Request: v3.Request{Target: target, Reviewer: "one"}, CommentID: int64(i + 1), Result: "clean", Body: hostile + strings.Repeat("x", 8_000) + strings.Repeat("!", i)}
		record(t, s, v3.Event{Review: &r})
		live.Comments = append(live.Comments, Comment{ID: r.CommentID, Author: "one[bot]", Body: r.Body})
		if live.Comments[0].Body == "" {
			live.Comments[0].Body, _ = Summary(s, target.Repo, target.PR, s.Now, "")
		}
		p, err := Plan(s, live, s.Now)
		if err != nil || len(p.Body) > bodyLimit || !utf8.ValidString(p.Body) || strings.Contains(p.Body, "@") {
			t.Fatalf("round %d, %d bytes, %v", i, len(p.Body), err)
		}
		live.Comments[0].Body = p.Body
	}
	body := live.Comments[0].Body
	if !strings.Contains(body, "Archived bot comments · 4") || strings.Count(html.UnescapeString(body), hostile) != 4 {
		t.Fatalf("expected a bounded archive of literal comments, %d bytes", len(body))
	}
	// The evidence behind the archive can disappear. Its copy cannot.
	next := target
	next.Head = "deadbeef"
	record(t, s, v3.Event{Pull: &v3.Pull{Target: next, Merge: "wait"}})
	live.Target = next
	p, err := Plan(s, live, s.Now)
	if err != nil || p.Action != Update || !strings.Contains(p.Body, "Archived bot comments · 4") || !strings.Contains(p.Body, "**Review in progress.**") {
		t.Fatalf("lost the published archive after a push: %v\n%.400s", err, p.Body)
	}
}

func TestModelTextOpensWithItsAttribution(t *testing.T) {
	s := fixture(t)
	live := Snapshot{Target: target, Complete: true, Actor: "owner", Verified: true, Change: &Change{Base: "main", Files: 1, Paths: []File{{Path: "a.go"}}}}
	plain, err := Plan(s, live, s.Now)
	if err != nil || !strings.HasPrefix(plain.Body, marker) {
		t.Fatalf("attributed a report no model wrote: %v", err)
	}
	record(t, s, v3.Event{Version: v3.JournalVersion, ChangeText: &v3.ChangeText{Target: target, Model: "GPT-6-Astra", Before: "It called @team.", After: "It stays <b>quiet</b>.", Points: []string{"See #12."}, Seen: 2, Files: 3}})
	p, err := Plan(s, live, s.Now)
	if err != nil || !strings.HasPrefix(p.Body, "> [!NOTE]\n> 🤖 **GPT-6-Astra wrote the description of this change**\n\n"+marker) || p.View == plain.View {
		t.Fatalf("model text without attribution, %v:\n%.300s", err, p.Body)
	} // The person in the settings is named in the same place, and nothing else
	// about the plan depends on it.
	named := live
	named.Behalf = "Alex"
	view, _ := View(s, live.Repo, live.PR, s.Now, "Alex")
	if q, err := Plan(s, named, s.Now); err != nil || !strings.HasPrefix(q.Body, "> [!NOTE]\n> 🤖 **GPT-6-Astra responding on behalf of Alex**\n\n"+marker) || q.View != view || q.View == p.View {
		t.Fatalf("%v\n%s", err, q.Body)
	}

	const want = summary.Described + "\n\n**Before:** It called &#64;\u200bteam.\n\n**After:** It stays &#60;b&#62;quiet&#60;/b&#62;.\n\n- See &#35;\u200b12.\n\nIt saw the diff of 2 of 3 changed files.\n\nCompared with `main`"
	if !strings.Contains(p.Body, want) {
		t.Fatalf("missing %q in\n%s", want, p.Body)
	}
}

func TestReportFitsWithAFullArchive(t *testing.T) {
	s := fixture(t)
	var findings []v3.Finding
	for i := range 60 {
		findings = append(findings, v3.Finding{ID: fmt.Sprint(i), Title: strings.Repeat("#[", 200) + fmt.Sprint(i), Path: strings.Repeat("@", 300) + fmt.Sprint(i), Line: 9})
	}
	record(t, s, v3.Event{Review: &v3.Review{Request: v3.Request{Target: target, Reviewer: "one"}, Result: "findings", CommentID: 3, Body: "text", Findings: findings}})
	for _, size := range []int{archiveLimit, 45_000, 59_000} { // the last two only from another version
		full := summary.Block{Caption: "One", Payload: strings.Repeat("x", size-100)}
		old := summary.Stamp(target.Key(), "", "## Review status\n"+details(section{"Archived bot comments · 1", full.String()}))
		p, err := Plan(s, Snapshot{Target: target, Actor: "owner", Complete: true, Comments: []Comment{{ID: 5, Author: "owner", Body: old}}}, s.Now)
		if err != nil || p.Action != Update || len(p.Body) > 65_536 || !strings.Contains(p.Body, full.Payload) || !strings.Contains(p.Body, "Open findings (60)") ||
			!strings.Contains(p.Body, "more open findings: left out, the report is at GitHub's size limit.") {
			t.Fatalf("%s of %d bytes with %d archived, %v", p.Action, len(p.Body), size, err)
		}
	}
}

func TestArchiveOnlyWhatIsStillOnGitHub(t *testing.T) {
	s := fixture(t)
	r := v3.Review{Request: v3.Request{Target: target, Reviewer: "one"}, CommentID: 3, Result: "clean", Body: "First wording"}
	record(t, s, v3.Event{Review: &r})
	for name, now := range map[string][]Comment{"edited": {{ID: 3, Author: "one[bot]", Body: "Second wording"}}, "deleted": nil, "already hidden": {{ID: 3, Author: "one[bot]", Body: r.Body, Minimized: true}}} {
		p, err := Plan(s, Snapshot{Target: target, Actor: "owner", Complete: true, Comments: now}, s.Now)
		if err != nil || strings.Contains(p.Body, "wording") {
			t.Errorf("republished a comment that was %s, %v", name, err)
		}
	}
}

func TestSecondLookReplacesTheFirstAnswer(t *testing.T) {
	s := fixture(t)
	const link = "https://github.com/o/r/pull/19#pullrequestreview-"
	next := target
	next.Head = "feedfeedfeed"
	see := func(result string, resolved bool, id string, more ...v3.Review) {
		t.Helper()
		r := v3.Review{Request: v3.Request{Target: next, Reviewer: "one"}, Result: result, Observed: s.Now.Add(time.Second), URL: link + id}
		if result == "findings" {
			r.Findings = []v3.Finding{{ID: "thread:a", Title: "Fix this", URL: link + id}}
		}
		record(t, s, v3.Event{Version: v3.JournalVersion, Pull: &v3.Pull{Target: next, Merge: "ready", Threads: map[string]bool{"thread:a": resolved}}, Snapshot: true, Reviews: append(more, r)})
	}
	see("findings", false, "1")
	see("findings", true, "1")
	body, _ := Summary(s, next.Repo, next.PR, s.Now, "")
	if !strings.Contains(body, "One | ⏳ Not asked yet | –") {
		t.Fatalf("the dismissed review still speaks for the commit:\n%s", body)
	}
	// A check from before the request can still finish after it.
	late := v3.Review{Request: v3.Request{Target: next, Reviewer: "one"}, Result: "clean", CheckID: "CR_1", CheckStartedAt: s.Now.Add(-time.Hour),
		Observed: s.Now.Add(time.Millisecond), URL: link + "1"}
	see("clean", true, "2", late)
	if body, _ = Summary(s, next.Repo, next.PR, s.Now, ""); !strings.Contains(body, "One | ✅ No findings | [") || !strings.Contains(body, link+"2)") || strings.Contains(body, link+"1)") {
		t.Fatalf("the second look is not linked:\n%s", body)
	}
}

// GitHub's own renderer showed that each of these needs breaking up.
func TestUntrustedTextStaysLiteral(t *testing.T) {
	for in, want := range map[string]string{
		"- item": "&#45; item", "+ item": "&#43; item", "12. item": "12&#46; item", "1.5 times": "1.5 times", "-O2 flag": "-O2 flag",
		"see #12": "see &#35;\u200b12", "gh-12 again": "gh-\u200b12 again", "@team": "&#64;\u200bteam", "go www.x.y": "go www&#46;x.y",
		"a | `b` <c>": "a &#124; &#96;b&#96; &#60;c&#62;",
	} {
		if got := inline(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

func TestPublishedReportOmitsLocalCommentsAndRulings(t *testing.T) {
	s := fixture(t)
	private := "internalDiagnostic"
	record(t, s, v3.Event{Pull: &v3.Pull{Target: target, Merge: "fix", Reason: private}})
	record(t, s, v3.Event{Review: &v3.Review{Request: v3.Request{Target: target, Reviewer: "one"},
		Result: "findings", Body: private, Findings: []v3.Finding{{ID: "old", Title: private}, {ID: "open", Title: private, Path: "local.go", Line: 21}}}})
	record(t, s, v3.Event{Resolve: &v3.Resolution{Target: target, ID: "old", Reason: private}})
	p, err := Plan(s, Snapshot{Target: target, Actor: "owner", Complete: true, Verified: true}, s.Now)
	if err != nil || strings.Contains(p.Body, private) || strings.Contains(p.Body, "local.go") || !strings.Contains(p.Body, "Open findings (1)\n\n- 1 finding from a local review, not shown here") {
		t.Fatalf("published a local diagnostic or lost open work: %v %s", err, p.Body)
	}
}

func TestFindingsShowNoLocalPath(t *testing.T) {
	for path, want := range map[string]string{"web/app.ts": "web/app.ts", "/home/me/secret/app.ts": "", `C:\work\app.ts`: "", "C:/work/app.ts": "", "../other/app.ts": "", "": ""} {
		if got := inRepository(path); got != want {
			t.Errorf("%q became %q", path, got)
		}
	}
}
