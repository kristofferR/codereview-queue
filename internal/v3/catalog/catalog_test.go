package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestPlanRestrictionNeedsTheConfiguredBotAndACommentID(t *testing.T) {
	c := gh.IssueComment{ID: 1, CreatedAt: time.Unix(5000, 0).UTC(), Body: string(corpus(t, "coderabbit/review-skipped-auto-reviews-disabled.md"))}
	p := v3.Policy{Reviewers: Reviewers()}
	c.User.Login = p.Reviewers["coderabbit"].Login
	for _, id := range []int64{1, 0} {
		c.ID = id
		r, ok := Comment(p, v3.Target{}, c)
		if !ok || r.Result != "notice" || !r.Unbound || r.SummaryOnly != (id > 0) {
			t.Fatal("plan restriction requires an authenticated summary notice")
		}
	}
}

func TestRefusalIdentifiesRunAndCommitSeparatelyFromAccount(t *testing.T) {
	var captured struct{ Start, Details string }
	if err := json.Unmarshal(corpus(t, "coderabbit/refused-review-run.json"), &captured); err != nil {
		t.Fatal(err)
	}
	p := v3.Policy{Reviewers: Reviewers()}
	c := gh.IssueComment{ID: 12, CreatedAt: time.Unix(5000, 0).UTC(), Body: captured.Start + "\n" + captured.Details}
	c.User.Login = p.Reviewers["coderabbit"].Login
	target := v3.Target{Repo: "o/r", PR: 1, Head: strings.Repeat("a", 40)}
	r, ok := Comment(p, target, c)
	if !ok || !r.Unbound || r.RefusedRun == nil || r.RefusedRun.Head != "f605fda0021909cc6de227411c5dd03b38eaab75" || r.RetryAt == nil || !r.RetryAt.Equal(c.CreatedAt.Add(57*time.Minute)) {
		t.Fatal("missing run or used the current PR head for an old refusal")
	}
	c.UpdatedAt = c.CreatedAt.Add(2 * time.Hour)
	if r, ok := Comment(p, target, c); !ok || r.RefusedRun == nil || !r.CommentCreatedAt.Equal(c.CreatedAt) ||
		!r.Observed.Equal(c.UpdatedAt) || r.RetryAt == nil || !r.RetryAt.Equal(c.UpdatedAt.Add(57*time.Minute)) {
		t.Fatal("a later edit must only move the account cooldown")
	}
	c.User.Login = "person"
	if _, ok := Comment(p, target, c); ok {
		t.Fatal("trusted a quoted refusal")
	}
}

func corpus(t *testing.T, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "dialect", "testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCodexCompletionUsesTheDatedResultAcrossEdits(t *testing.T) {
	policy := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Repo: "org/app", PR: 1, Head: "4d9e8bca82123456789012345678901234567890"}
	when := time.Date(2026, 12, 14, 19, 49, 4, 458235000, time.UTC)
	c := gh.IssueComment{ID: 41, Body: string(corpus(t, "codex/review-summary-completed.md")), CreatedAt: when.Add(-time.Minute)}
	c.User.Login = policy.Reviewers["codex"].Login
	for _, updated := range []time.Time{when.Truncate(time.Second), when.Add(time.Hour)} {
		c.UpdatedAt = updated
		r, ok := Comment(policy, target, c)
		if !ok || r.Result != "clean" || !r.Observed.Equal(when) || !r.CommentCreatedAt.Equal(c.CreatedAt) {
			t.Fatalf("lost the run or used a cosmetic edit as its completion: %v, %v", r.Result, r.Observed)
		}
	}
	c.UpdatedAt = when.Add(-time.Second)
	if _, ok := Comment(policy, target, c); ok {
		t.Fatal("accepted a completion newer than the published summary")
	}
	c.Body = string(corpus(t, "codex/review-summary-running-v1.md"))
	c.CreatedAt = when.Add(-time.Hour)
	r, ok := Comment(policy, target, c)
	if !ok || r.Result != "running" || !r.Observed.Equal(time.Date(2026, 12, 14, 19, 14, 54, 500432000, time.UTC)) {
		t.Fatal("a cosmetic edit changed the start of the run")
	}
	target.Head = target.Head[:39] + "1"
	if _, ok := Comment(policy, target, c); ok {
		t.Fatal("a shared short prefix attributed a run to the wrong commit")
	}
}

func TestChecksMatchAppNameAndCommit(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	p.Reviewers["extra"] = v3.Reviewer{Login: "extra[bot]", AppSlug: "ci-extra", CheckName: "Quality"}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		file, reviewer, result string
	}{
		{"bugbot/check-clean.json", "bugbot", "clean"},
		{"bugbot/check-in-progress.json", "bugbot", "running"},
		{"macroscope/check-correctness-clean.json", "macroscope", "clean"},
		{"macroscope/check-correctness-skipped-billing.json", "macroscope", "unavailable"},
		{"greptile/check-clean.json", "greptile", "clean"},
		{"greptile/check-findings.json", "greptile", ""},
		{"v3/cubic-check.json", "cubic", "clean"},
		{"v3/cubic-incremental.json", "cubic", "clean"},
		{"v3/sourcery-check.json", "sourcery", ""},
		{"v3/sourcery-skipped.json", "sourcery", "unavailable"},
		{"v3/codzee-clean.json", "codzee", "clean"},
		// Both pass or fail on the merge gate alone. The findings follow.
		{"v3/codzee-passing-findings.json", "codzee", ""},
		{"v3/codzee-findings.json", "codzee", ""},
		{"v3/codzee-limit.json", "codzee", "unavailable"},
		{"v3/codzee-incomplete.json", "codzee", "unavailable"},
		{"v3/gitar-check.json", "gitar", ""},
		{"v3/gitar-working.json", "gitar", "running"},
		{"", "extra", "clean"},
	} {
		t.Run(tc.reviewer, func(t *testing.T) {
			var run gh.CheckRun
			if tc.file == "" {
				run = gh.CheckRun{Name: "Quality", Status: "completed", Conclusion: "success", HeadSHA: "ab12345", CompletedAt: time.Unix(1234, 0)}
				run.App.Slug = "ci-extra"
			} else if err := json.Unmarshal(corpus(t, tc.file), &run); err != nil {
				t.Fatal(err)
			}
			// This v2 corpus entry captured only the check output.
			if tc.file == "macroscope/check-correctness-skipped-billing.json" {
				run.HeadSHA, run.CompletedAt = "ab12345", time.Unix(1234, 0)
			}
			target := v3.Target{Head: run.HeadSHA}
			got, ok := Check(p, target, run)
			if !ReviewerCheck(p, run) || ok != (tc.result != "") || ok && (got.Reviewer != tc.reviewer || got.Result != tc.result) {
				t.Fatalf("%s: got %q %q, want %q %q", tc.file, got.Reviewer, got.Result, tc.reviewer, tc.result)
			}
			if billing := strings.Contains(tc.file, "billing"); got.AccountOut != billing {
				t.Fatalf("%s: account out = %v, want %v", tc.file, got.AccountOut, billing)
			}
			for i := range 3 {
				other := run
				switch i {
				case 0:
					other.App.Slug = "other"
				case 1:
					other.Name += " helper"
				case 2:
					other.HeadSHA += "1"
				}
				if _, ok := Check(p, target, other); ok {
					t.Errorf("%s: accepted unrelated check", tc.file)
				}
				if i < 2 && ReviewerCheck(p, other) {
					t.Errorf("%s: hid unrelated CI check", tc.file)
				}
			}
		})
	}
}

func TestFailedChecksSeparateRetryableRunsFromRefusals(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	var run gh.CheckRun
	if err := json.Unmarshal(corpus(t, "greptile/check-clean.json"), &run); err != nil {
		t.Fatal(err)
	}
	target := v3.Target{Head: run.HeadSHA}
	for _, tc := range []struct{ conclusion, result string }{
		{"failure", "failed"}, {"timed_out", "failed"}, {"CANCELLED", "failed"},
		{"skipped", "unavailable"}, {"action_required", "unavailable"}, {"", "unavailable"},
		{"unrecognized", "unavailable"}, {"success", "clean"},
	} {
		run.Conclusion = tc.conclusion
		r, ok := Check(p, target, run)
		if !ok || r.Result != tc.result || r.Unbound || r.RetryAt != nil || !r.Observed.Equal(run.CompletedAt) || !r.CheckStartedAt.Equal(run.StartedAt) {
			t.Fatalf("conclusion %q got %q from %v to %v", tc.conclusion, r.Result, r.CheckStartedAt, r.Observed)
		}
	}
	run.Conclusion = "failure"
	run.CompletedAt = time.Time{}
	if FailedCheck(run) {
		t.Fatal("a missing completion time authorized a retry")
	}
}

func TestIssueNoticeUsesEditTimeAndVerifiedLogin(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	at := time.Unix(1000, 0)
	c := gh.IssueComment{ID: 7, CreatedAt: at, UpdatedAt: at.Add(time.Hour), Body: string(corpus(t, "v3/coderabbit-limit.md"))}
	c.User.Login = "coderabbitai"
	if _, ok := Comment(p, v3.Target{}, c); ok {
		t.Fatal("accepted an ordinary account as an app")
	}
	c.User.Login += "[bot]"
	r, ok := Comment(p, v3.Target{}, c)
	if !ok || r.CommentID != c.ID || !r.Observed.Equal(c.UpdatedAt) || r.RetryAt == nil || !r.RetryAt.Equal(c.UpdatedAt.Add(16*time.Minute)) {
		t.Fatalf("notice = %+v", r)
	}
}

func TestUnboundCommentKeepsSourceAndIdentity(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Head: "0123456789abcdef0123456789abcdef01234567"}
	c := gh.IssueComment{
		ID: 91, URL: "https://example.org/comment/91", Body: string(corpus(t, "greptile/additional-comments.md")),
		CreatedAt: time.Unix(1000, 0), UpdatedAt: time.Unix(1001, 0),
	}
	c.User.Login = p.Reviewers["greptile"].Login
	got, ok := Comment(p, target, c)
	if !ok || !got.Unbound || got.Result != "findings" || got.Reviewer != "greptile" ||
		got.CommentID != c.ID || got.Body != c.Body || got.Observed != c.UpdatedAt ||
		len(got.Findings) != 1 || got.Findings[0].Head != "" || got.Findings[0].URL != c.URL {
		t.Fatalf("lost standalone finding: %+v", got)
	}
	target.Head = "447388ffda8ae3eb7060a6b960ea437a78780045"
	c.Body += "\n"
	c.UpdatedAt = c.UpdatedAt.Add(time.Minute)
	edited, ok := Comment(p, target, c)
	if !ok || len(edited.Findings) != 1 || edited.Findings[0].ID == "" || edited.Findings[0].ID != got.Findings[0].ID {
		t.Fatal("edit or push changed the identity of the open finding")
	}
	c.User.Login = p.Reviewers["codex"].Login
	if _, ok := Comment(p, target, c); ok {
		t.Fatal("accepted a finding quoted by another reviewer")
	}
}

func TestSubmittedOutsideDiffAndShell(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Head: "0123456789abcdef0123456789abcdef01234567"}
	review := gh.Review{ID: 81, SubmittedAt: time.Unix(1000, 0), State: "COMMENTED", CommitID: target.Head}
	review.User.Login, review.User.Type = p.Reviewers["codex"].Login, "Bot"
	if _, ok := Submitted(p, target, review); ok {
		t.Error("accepted shell review")
	}
	review.Body = string(corpus(t, "codex/findings-outside-diff.md"))
	r, ok := Submitted(p, target, review)
	if !ok || r.Result != "findings" || len(r.Findings) != 1 || r.Findings[0].ID == "" || r.Findings[0].Title == "" {
		t.Fatalf("body-only findings lost: %+v", r)
	}
	review.CommitID += "1"
	if _, ok := Submitted(p, target, review); ok {
		t.Error("accepted another head")
	}
	target.Head = strings.Repeat("b", 40)
	review.CommitID = target.Head
	if got, ok := Submitted(p, target, review); !ok || !got.Unbound || got.Result != "notice" || len(got.Findings) != 0 || got.Body != review.Body {
		t.Error("a conflicting blob reference should be visible only as a notice")
	}
	review.Body = string(corpus(t, "codex/clean-summary-tada.md"))
	if _, ok := Submitted(p, target, review); ok {
		t.Error("a conflicting clean summary answered for this head")
	}
}

func TestSubmittedCodeRabbitPromptKeepsOnlyOutsideDiff(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Head: "0123456789abcdef0123456789abcdef01234567"}
	review := gh.Review{
		ID: 85, SubmittedAt: time.Unix(1000, 0), State: "COMMENTED", CommitID: target.Head,
		Body: string(corpus(t, "coderabbit/findings-prompt-block.md")), HTMLURL: "https://example.org/review/85",
	}
	review.User.Login, review.User.Type = p.Reviewers["coderabbit"].Login, "Bot"
	r, ok := Submitted(p, target, review)
	if !ok || r.Result != "findings" || len(r.Findings) != 1 {
		t.Fatalf("outside-diff prompt finding lost or inline quote retained: %+v", r)
	}
	f := r.Findings[0]
	if f.ID == "" || f.Title != "Add the missing install warning." || f.URL != review.HTMLURL || f.Head != target.Head {
		t.Fatalf("prompt finding lost its identity or source: %+v", f)
	}
}

// A review can consist of architecture findings alone. It is still an answer.
func TestSubmittedArchitectureFindingsAnswerTheRequest(t *testing.T) {
	policy := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Repo: "org/app", PR: 7, Head: strings.Repeat("a", 40)}
	review := gh.Review{ID: 9, CommitID: target.Head, State: "COMMENTED", SubmittedAt: time.Now(),
		Body: string(corpus(t, "coderabbit/findings-layout-architecture.md"))}
	review.User.Login, review.User.Type = policy.Reviewers["coderabbit"].Login, "Bot"
	got, ok := Submitted(policy, target, review)
	ids := map[string]bool{}
	for _, f := range got.Findings {
		ids[f.ID] = true
	}
	if !ok || got.Unbound || got.Result != "findings" || len(ids) != 7 {
		t.Fatalf("an architecture review was not an answer: %v %+v", ok, got)
	}
}

func TestSubmittedCoverageCannotContradictTheGitHubCommit(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	target := v3.Target{Head: strings.Repeat("a", 40)}
	review := gh.Review{
		ID: 83, SubmittedAt: time.Unix(1001, 0), State: "COMMENTED", CommitID: target.Head,
		Body: string(corpus(t, "coderabbit/no-actionable-comments.md")) + "\n" + string(corpus(t, "v3/coderabbit-coverage.md")),
	}
	review.User.Login, review.User.Type = p.Reviewers["coderabbit"].Login, "Bot"
	if _, ok := Submitted(p, target, review); ok {
		t.Error("stale coverage answered for another commit")
	}
}

func TestPassiveReviewRequiresBoundBotAndHead(t *testing.T) {
	p := v3.Policy{Reviewers: Reviewers()}
	if p.Reviewers["copilot"].Command != "" {
		t.Fatal("passive review must not produce a trigger comment")
	}
	target := v3.Target{Head: "0123456789abcdef0123456789abcdef01234567"}
	review := gh.Review{ID: 82, SubmittedAt: time.Unix(1001, 0), State: "COMMENTED", CommitID: target.Head}
	review.User.Login, review.User.Type = p.Reviewers["copilot"].Login, "Bot"
	review.Body = string(corpus(t, "v3/copilot-clean.md"))
	if r, ok := Submitted(p, target, review); !ok || r.Result != "clean" || r.Reviewer != "copilot" {
		t.Fatalf("missing approval recommendation: %+v", r)
	}
	review.User.Login = p.Reviewers["sourcery"].Login
	if _, ok := Submitted(p, target, review); ok {
		t.Fatal("accepted a marker quoted by another bot")
	}
}

func TestCustomCleanReviewRequiresExactSubmission(t *testing.T) {
	body := string(corpus(t, "v3/sourcery-clean.md"))
	p := v3.Policy{Reviewers: map[string]v3.Reviewer{
		"extra": {Login: "extra[bot]", CleanReviews: []string{body}},
	}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	target := v3.Target{Head: "0123456789abcdef0123456789abcdef01234567"}
	review := gh.Review{ID: 83, SubmittedAt: time.Unix(1002, 0), State: "COMMENTED", CommitID: target.Head, Body: body}
	review.User.Login, review.User.Type = "extra[bot]", "Bot"
	if got, ok := Submitted(p, target, review); !ok || got.Reviewer != "extra" || got.Result != "clean" || got.Body != body {
		t.Fatalf("missing configured submission: %+v", got)
	}
	for _, tc := range []struct {
		name string
		edit func(*gh.Review)
	}{
		{"missing actor type", func(r *gh.Review) { r.User.Type = "" }},
		{"person", func(r *gh.Review) { r.User.Type = "User" }},
		{"another bot", func(r *gh.Review) { r.User.Login = "other[bot]" }},
		{"missing commit", func(r *gh.Review) { r.CommitID = "" }},
		{"short commit", func(r *gh.Review) { r.CommitID = target.Head[:9] }},
		{"stale commit", func(r *gh.Review) { r.CommitID = "a" + target.Head[1:] }},
		{"dismissed review", func(r *gh.Review) { r.State = "DISMISSED" }},
		{"extra whitespace", func(r *gh.Review) { r.Body += "\n" }},
		{"quoted body", func(r *gh.Review) { r.Body = "> " + r.Body }},
	} {
		other := review
		tc.edit(&other)
		if _, ok := Submitted(p, target, other); ok {
			t.Errorf("accepted %s", tc.name)
		}
	}
	review.State = "CHANGES_REQUESTED"
	if got, ok := Submitted(p, target, review); !ok || got.Result != "findings" || len(got.Findings) != 1 {
		t.Fatalf("corpus overrode request for changes: %+v", got)
	}
	comment := gh.IssueComment{ID: 84, Body: body, CreatedAt: review.SubmittedAt}
	comment.User.Login = review.User.Login
	if _, ok := Comment(p, target, comment); ok {
		t.Error("accepted a timeline comment as a review")
	}
	check := gh.CheckRun{Name: "extra", HeadSHA: target.Head, Status: "completed", Conclusion: "success", CompletedAt: review.SubmittedAt}
	check.App.Slug, check.Output.Summary = "extra", body
	if _, ok := Check(p, target, check); ok {
		t.Error("accepted an unconfigured status as a review")
	}
}

func TestCodexActivityCannotBecomeAnAnswerDuringAnotherReviewersCooldown(t *testing.T) {
	at := time.Date(2026, 8, 29, 13, 5, 0, 0, time.UTC)
	for _, primary := range []string{"off", "required"} {
		t.Run(primary, func(t *testing.T) {
			p := v3.Policy{Reviewers: Reviewers(), Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}, "coderabbit": {Mode: primary}}}}}
			pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: "15d9ec9" + strings.Repeat("0", 33)}, Merge: "ready"}
			read := func(name, file string) v3.Review {
				t.Helper()
				c := gh.IssueComment{ID: 7, CreatedAt: at, Body: string(corpus(t, name+"/"+file))}
				c.User.Login = p.Reviewers[name].Login
				result, ok := Comment(p, pull.Target, c)
				if !ok {
					t.Fatal("missing observation", file)
				}
				return result
			}
			run := read("codex", "review-summary-running.md")
			block := read("coderabbit", "rate-limit-fair-usage.md")
			if run.Result != "running" || block.RetryAt == nil {
				t.Fatal("expected running and cooldown")
			}
			s := v3.New()
			for _, e := range []v3.Event{{At: at, Policy: &p}, {At: at, Pull: &pull, Snapshot: true, Reviews: []v3.Review{run, block}}} {
				if _, err := s.Apply(e); err != nil {
					t.Fatal(err)
				}
			}
			d, err := s.Why("o/r", 1, at)
			if err != nil || d.Action != "wait" || s.Next("codex", at) != nil {
				t.Fatalf("running became ready: %+v %v", d, err)
			}
			for _, r := range d.Reviewers {
				if r.Name == "codex" && (r.Status != "running" || r.AnsweredHead != "") {
					t.Fatal(r)
				}
			}
		})
	}
}

func TestNoticesExplainRecoveryWithoutAuthorizingAnotherHandoff(t *testing.T) {
	for _, tc := range []struct {
		bot, file, result, message string
	}{
		{"codex", "review-error.md", "notice", "Review failed"},
		{"codex", "usage-limit.md", "notice", "usage limit"},
		{"coderabbit", "summary-only-free-plan.md", "notice", "Summary-only"},
		{"coderabbit", "completion-reply.md", "notice", "no commit witness"},
		{"coderabbit", "no-actionable-comments.md", "notice", "no commit witness"},
		{"coderabbit", "already-reviewed.md", "notice", "no commit witness"},
		{"coderabbit", "command-skipped.md", "notice", "Incremental review skipped"},
		{"coderabbit", "command-no-files.md", "notice", "No files to review"},
		{"coderabbit", "command-quota.md", "retry", "cooldown"},
		{"coderabbit", "command-quota-window.md", "retry", "cooldown"},
		{"coderabbit", "rate-limit-fair-usage.md", "retry", "cooldown"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			p := v3.Policy{Reviewers: Reviewers(), Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{tc.bot: {Mode: "required"}}}}}
			pull := v3.Pull{Target: v3.Target{Repo: "example/app", PR: 2, Head: "4d9e8bca82123456789012345678901234567890"}, Merge: "ready"}
			s := v3.New()
			at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			record := func(e v3.Event) uint64 {
				at = at.Add(time.Second)
				e.At, e.Version = at, v3.JournalVersion
				seq, err := s.Apply(e)
				if err != nil {
					t.Fatal(err)
				}
				return seq
			}
			record(v3.Event{Policy: &p})
			record(v3.Event{Pull: &pull})
			req := s.Next(tc.bot, at).Request
			id := record(v3.Event{Request: &req})
			c := gh.IssueComment{ID: 7, CreatedAt: at.Add(time.Second), Body: string(corpus(t, tc.bot+"/"+tc.file))}
			c.User.Login = p.Reviewers[tc.bot].Login
			r, ok := Comment(p, pull.Target, c)
			if !ok || r.Result != tc.result || !r.Unbound || !strings.Contains(r.Notice, tc.message) {
				t.Fatalf("missing recovery: %+v", r)
			}
			if r.RefusedRun != nil {
				t.Fatal("an unbound reply identified an exact review run")
			}
			if tc.file == "command-quota-window.md" && (r.RetryAt == nil || !r.RetryAt.Equal(c.CreatedAt.Add(41*time.Minute))) {
				t.Fatal("expected the reported window plus one minute", r.RetryAt)
			}
			record(v3.Event{Pull: &pull, Snapshot: true, Reviews: []v3.Review{r}})
			d, _ := s.Why(pull.Repo, pull.PR, at)
			if d.Action != "wait" || d.Reviewers[0].Status != "requested" || d.Reviewers[0].Notice == nil || s.Next(tc.bot, at) != nil {
				t.Fatalf("unbound notice altered admission: %+v", d)
			}
			if r.RetryAt != nil {
				if !s.Until[tc.bot].Equal(*r.RetryAt) {
					t.Fatal("lost the shared reset")
				}
				record(v3.Event{Review: &v3.Review{Request: req, Result: "retry", Handoff: id, RetryAt: r.RetryAt}})
			}
			record(v3.Event{Pull: &pull, Snapshot: true})
			if d, _ := s.Why(pull.Repo, pull.PR, at); d.Reviewers[0].Notice != nil {
				t.Fatal("withdrew comment but kept stale notice")
			}
		})
	}
}
