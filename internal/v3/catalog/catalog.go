// Package catalog adapts authenticated GitHub observations to v3 evidence.
// It never fetches GitHub data or executes a reviewer command.
package catalog

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Reviewers returns a fresh starter catalog. Eligibility is a suggestion,
// never a guarantee of remaining allowance or a zero-cost estimate.
func Reviewers() map[string]v3.Reviewer {
	out := map[string]v3.Reviewer{}
	for _, source := range dialect.V3Sources() {
		r := v3.Reviewer{
			Login: source.Login, Command: source.Command, Cleanup: "keep",
			AppSlug: source.AppSlug, CheckName: source.CheckName,
		}
		switch source.Login {
		case dialect.CodeRabbitLogin:
			r.Slots, r.Interval = 1, v3.Duration(90*time.Second)
			r.OSS = &v3.Eligibility{}
		case dialect.CubicLogin, dialect.SourceryLogin:
			r.OSS = &v3.Eligibility{}
		case dialect.GreptileLogin, dialect.MacroscopeLogin:
			r.OSS = &v3.Eligibility{Approval: true}
		}
		out[source.Name] = r
	}
	return out
}

// ByLogin expects the REST identity, including [bot]. Callers reading
// GraphQL append that suffix only after verifying the author's Bot type.
func ByLogin(policy v3.Policy, login string) (string, bool) {
	for name, r := range policy.Reviewers {
		if login != "" && strings.EqualFold(r.Login, login) {
			return name, true
		}
	}
	return "", false
}

func Comment(policy v3.Policy, target v3.Target, c gh.IssueComment) (v3.Review, bool) {
	name, ok := ByLogin(policy, c.User.Login)
	at := c.UpdatedAt
	if c.CreatedAt.After(at) {
		at = c.CreatedAt
	}
	if !ok || at.IsZero() {
		return v3.Review{}, false
	}
	login := strings.ToLower(c.User.Login)
	r := v3.Review{
		Request:  v3.Request{Target: target, Reviewer: name},
		Observed: at,
		Body:     c.Body, URL: c.URL, CommentID: c.ID,
	}
	if title := dialect.V3UnboundFinding(login, c.Body); title != "" {
		if c.ID <= 0 {
			return v3.Review{}, false
		}
		// The comment keeps its identity across edits and pushes. Only a
		// new edit can reopen it after an explicit resolution.
		r.Result, r.Unbound = "findings", true
		r.Findings = []v3.Finding{{ID: fmt.Sprintf("comment:%d:body", c.ID), Title: title, URL: c.URL}}
		return r, true
	}
	r.Result, r.RetryAt = dialect.V3Comment(login, c.Body, target.Head, at)
	switch r.Result {
	case "running":
		if login == dialect.CodexBotLogin {
			if head, started := dialect.CodexReviewStart(c.Body); head != "" {
				if head != target.Head || started.Truncate(time.Second).After(at) {
					return v3.Review{}, false
				}
				r.Observed, r.DatedSummary = started, true
			}
		}
	case "clean", "unavailable":
		if c.ID <= 0 || c.CreatedAt.IsZero() {
			return v3.Review{}, false
		}
		r.CommentCreatedAt = c.CreatedAt
		if login == dialect.CodexBotLogin && dialect.IsCodexReviewSummary(c.Body) {
			// The code-review row dates the answer. GitHub truncates the
			// containing comment's edit timestamp to whole seconds.
			head, completed := dialect.CodexReviewCompletion(c.Body)
			if head != target.Head || completed.Before(c.CreatedAt) || completed.Truncate(time.Second).After(at) {
				return v3.Review{}, false
			}
			r.Observed, r.DatedSummary = completed, true
		}
	case "retry":
		// The countdown itself applies account-wide. Only a distinct run
		// on an exact commit can retire a specific delivered request.
		r.Unbound = true
		r.Notice = "Account cooldown. Verify the affected request before retrying it."
		if id, head := dialect.V3RefusedRun(login, c.Body); id != "" && c.ID > 0 && !c.CreatedAt.IsZero() {
			r.RefusedRun = &v3.RefusedRun{ID: id, Head: head}
			r.CommentCreatedAt = c.CreatedAt
			r.Notice = "Account cooldown. Only a new refusal can settle a posted command."
		}
	case "":
		r.Notice = dialect.V3Notice(login, c.Body)
		if r.Notice == "" {
			return v3.Review{}, false
		}
		r.Result, r.Unbound = "notice", true
		r.AccountOut = dialect.V3AccountOut(login, c.Body)
		r.SummaryOnly = c.ID > 0 && dialect.V3SummaryOnly(login, c.Body)
	}
	return r, true
}

// CheckOwner returns the reviewer configured to supply evidence through
// this exact app and check name. Some reviewer statuses only suppress CI.
func CheckOwner(policy v3.Policy, run gh.CheckRun) string {
	for name, r := range policy.Reviewers {
		if run.App.Slug != "" && run.App.Slug == r.AppSlug && run.Name == r.CheckName {
			return name
		}
	}
	return ""
}

// ReviewerCheck separates bot signals from CI. A legacy status context
// carries no app identity and can never become review evidence via Check.
func ReviewerCheck(policy v3.Policy, run gh.CheckRun) bool {
	if CheckOwner(policy, run) != "" {
		return true
	}
	// Restrict the name-only exception to legacy statuses. An unrelated
	// app can use the same display name for an ordinary CI check.
	_, enabled := ByLogin(policy, dialect.CodeRabbitLogin)
	return enabled && (run.App.Slug == "" && dialect.IsCodeRabbitCheck("", run.Name) ||
		dialect.IsCodeRabbitCheck(run.App.Slug, ""))
}

// FailedCheck distinguishes a terminated run from a refusal, a skipped
// check or an action that requires a person. Only use it after CheckFailed.
func FailedCheck(run gh.CheckRun) bool {
	if !strings.EqualFold(run.Status, "completed") || run.CompletedAt.IsZero() || run.CompletedAt.Before(run.StartedAt) {
		return false
	}
	switch strings.ToLower(run.Conclusion) {
	case "failure", "timed_out", "canceled", "cancelled", "stale", "startup_failure":
		return true
	}
	return false
}

func Check(policy v3.Policy, target v3.Target, run gh.CheckRun) (v3.Review, bool) {
	name := CheckOwner(policy, run)
	if name == "" || target.Head == "" || run.HeadSHA != target.Head {
		return v3.Review{}, false
	}
	r := v3.Review{
		Request:  v3.Request{Target: target, Reviewer: name},
		Observed: run.CompletedAt, Body: run.Output.Summary, URL: run.HTMLURL,
	}
	switch dialect.V3Check(strings.ToLower(policy.Reviewers[name].Login), run.Name, run.Output.Title,
		run.Output.Summary, run.Status, run.Conclusion) {
	case dialect.CheckDoneClean:
		r.Result = "clean"
	case dialect.CheckInProgress:
		r.Result, r.Observed = "running", run.StartedAt
	case dialect.CheckFailed:
		r.Result = "unavailable"
		if FailedCheck(run) {
			r.Result = "failed"
		}
	case dialect.CheckUnable:
		r.Result, r.AccountOut = "unavailable", true
	default:
		return v3.Review{}, false
	}
	if r.Result != "running" {
		r.CheckStartedAt = run.StartedAt
	}
	return r, !r.Observed.IsZero()
}

// Submitted extracts body-only findings. Inline findings come from the
// thread observation, never a second time from a prompt quoting them.
func Submitted(policy v3.Policy, target v3.Target, review gh.Review) (v3.Review, bool) {
	login := strings.ToLower(review.User.Login)
	if review.User.Type != "Bot" || !strings.HasSuffix(login, "[bot]") {
		return v3.Review{}, false
	}
	name, ok := ByLogin(policy, review.User.Login)
	if !ok || target.Head == "" || review.CommitID != target.Head || review.SubmittedAt.IsZero() {
		return v3.Review{}, false
	}
	state := strings.ToUpper(review.State)
	if state != "APPROVED" && state != "COMMENTED" && state != "CHANGES_REQUESTED" {
		return v3.Review{}, false
	}
	bound := dialect.V3ReviewMatches(login, review.Body, target.Head)
	r := v3.Review{
		Request:  v3.Request{Target: target, Reviewer: name},
		Observed: review.SubmittedAt, Body: review.Body, URL: review.HTMLURL,
	}
	meta := dialect.ReviewMeta{ID: review.ID, CommitID: review.CommitID, HTMLURL: review.HTMLURL, SubmittedAt: review.SubmittedAt}
	var items []dialect.Finding
	if login == dialect.CodeRabbitLogin {
		items = dialect.ParseCodeRabbitSubmittedFindings(review.Body, meta)
	} else if co, found := dialect.CoReviewerByName(login); found && login == co.Login && co.ReviewBodyFindings != nil {
		items = co.ReviewBodyFindings(review.Body, meta)
	}
	for _, item := range items {
		title := item.Title
		if title == "" {
			title = dialect.TitleOf(item.Body)
		}
		hash := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s", item.Path, item.Line, item.Body)))
		r.Findings = append(r.Findings, v3.Finding{
			ID: fmt.Sprintf("review:%d:%x", review.ID, hash[:12]), Title: title, URL: item.URL, Head: target.Head, Path: item.Path, Line: item.Line,
		})
	}
	switch {
	case len(r.Findings) > 0:
		r.Result = "findings"
	case state == "CHANGES_REQUESTED":
		r.Result = "findings"
		r.Findings = []v3.Finding{{ID: fmt.Sprintf("review:%d", review.ID), Title: name + " requested changes", URL: review.HTMLURL, Head: target.Head}}
	case !bound:
		return v3.Review{}, false
	case state == "APPROVED", dialect.V3CleanReview(login, review.Body),
		state == "COMMENTED" && dialect.V3CustomCleanReview(login, review.Body, policy.Reviewers[name].CleanReviews):
		r.Result = "clean"
	default:
		return v3.Review{}, false
	}
	if !bound {
		// A missing finding head means carry-over work. A contradictory
		// commit is evidence for inspection only, never work for this PR.
		r.Result, r.Unbound, r.Findings = "notice", true, nil
		r.Notice = "Review text conflicts with its submitted commit. Verify the source before acting."
	}
	return r, true
}
