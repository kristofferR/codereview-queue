package dialect

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

// These sources belong to the v3 catalog only. An install or an available
// command is not consent to trigger a review.
const (
	CubicLogin    = "cubic-dev-ai[bot]"
	SourceryLogin = "sourcery-ai[bot]"
	CopilotLogin  = "copilot-pull-request-reviewer[bot]"
)

type ReviewSource struct {
	Name, Login, Command, AppSlug, CheckName string
}

func V3Sources() []ReviewSource {
	out := []ReviewSource{
		{"coderabbit", CodeRabbitLogin, "@coderabbitai review", "", ""},
		{"cubic", CubicLogin, "@cubic-dev-ai review this PR", "cubic-dev-ai", "cubic · AI code reviewer"},
		{"sourcery", SourceryLogin, "@sourcery-ai review", "sourcery-ai", "Sourcery review"},
		// GitHub requests Copilot through its reviewers API, never a PR comment.
		{"copilot", CopilotLogin, "", "", ""},
	}
	checks := map[string]string{
		BugbotLogin: bugbotCheckName, GreptileLogin: greptileCheckName, MacroscopeLogin: macroscopeCorrectnessCheck,
	}
	for _, bot := range KnownCoReviewers() {
		out = append(out, ReviewSource{bot.Name, bot.Login, bot.Command, bot.AppSlug, checks[bot.Login]})
	}
	return out
}

var (
	reviewLimitRE        = regexp.MustCompile(`(?im)^\s*>?\s*(?:#{1,4}\s*)?review limit reached(?:\s*$|[^\n]*\bnext included review available in\b)`)
	coverageRE           = regexp.MustCompile(`(?m)^<!-- final_review_risk_coverage:(\{[^\r\n]*\}) -->\r?$`)
	cubicCleanRE         = regexp.MustCompile(`^<!-- cubic:review-summary:start -->\r?\n(?:<!-- cubic:review-summary:confidence-score:[0-5]/5 -->\r?\n)?\*\*(?:No issues found|All reported issues were addressed)\*\* across [1-9][0-9]* files?\b`)
	cubicCheckCleanRE    = regexp.MustCompile(`^AI review completed with [1-9][0-9]* reviews?\. (?:No issues found in|0 issues found across) [1-9][0-9]* files?\b`)
	greptileAdditionalRE = regexp.MustCompile(`(?i)^\s*<details>\s*<summary>\s*Additional Comments \(([1-9][0-9]*)\)\s*</summary>`)
)

// V3UnboundFinding extracts standalone work that has no commit witness.
// Greptile's collapsed prompt repeats the same finding. Keep the entire
// issue comment together, including all suggestions when there are several.
func V3UnboundFinding(login, body string) string {
	if login != GreptileLogin {
		return ""
	}
	match := greptileAdditionalRE.FindStringSubmatch(body)
	if match == nil {
		return ""
	}
	title := greptileTitle(body)
	if title != "" && match[1] != "1" {
		title += " (" + match[1] + " comments)"
	}
	return title
}

// V3SummaryOnly requires the generated plan footer. Ordinary references
// to a free plan in a walkthrough are diagnostic only.
func V3SummaryOnly(login, body string) bool {
	const start = "<!-- tips_start -->"
	if login != CodeRabbitLogin || strings.Count(body, start) != 1 || strings.Count(body, "<!-- tips_end -->") != 1 {
		return false
	}
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.TrimPrefix(body, "<!-- coderabbit-ai-generated:v1 -->\n\n")
	if !strings.HasPrefix(body, "<!-- This is an auto-generated comment: summarize by coderabbit.ai -->\n") {
		return false
	}
	_, footer, ok := strings.Cut(body, "\n"+start+"\n")
	return ok && freePlanFooter.MatchString(strings.Trim(footer, "\n"))
}

var freePlanFooter = regexp.MustCompile(`^(?:---\n+)?>` +
	` \[!NOTE\]\n> <details>\n` +
	`> <summary>(?:<strong>Summarized by CodeRabbit Free</strong>|🎁 Summarized by CodeRabbit Free)</summary>\n` +
	`(?:> <dl>\n> <dd>\n> <br>\n)?> ?\n` +
	`> Your organization is on the Free plan\. CodeRabbit will generate a high-level summary and a walkthrough for each pull request\. [^\n]*\n` +
	`> ?\n(?:> </dd>\n> </dl>\n)?> </details>\n+` +
	`(?:<sub>Comment [^\n]+</sub>\n+)?<!-- tips_end -->$`)

// V3Notice describes a reply that cannot be tied to a particular head.
// It is safe to explain the recovery, never to infer a new review from it.
func V3Notice(login, body string) string {
	if login == CodeRabbitLogin {
		cr := CodeRabbit{RateLimitMarker: DefaultRateLimitMarker, CompletionMarker: "Review finished", CalibrationMarker: "auto-generated reply by CodeRabbit"}
		switch {
		case cr.IsSummaryOnlyPlan(body):
			return "Summary-only plan. Select a reviewer that can review this repository."
		case cr.IsReviewsPaused(body):
			return "Reviews paused. Resume reviews or change the policy."
		case cr.IsReviewFailure(body):
			return "Review failed. Verify the request before reporting a retry."
		case cr.IsReviewInProgress(body), cr.IsReviewSkipped(body), strings.Contains(body, "final_review_risk_coverage:"):
			return ""
		case cr.IsAutoReply(body) && (cr.IsCompletionReply(body) || cr.IsReviewAlreadyDone(body)), V3CleanReview(login, body):
			return "Review completion has no commit witness. Verify the head before requesting another review."
		}
	}
	if co, ok := CoReviewerByName(login); ok && login == co.Login && co.ClassifyComment != nil {
		switch co.ClassifyComment(body).Kind {
		case EvCoFailed:
			return "Review failed. Verify the request before reporting a retry."
		case EvCoUnable:
			return "Reviewer unavailable (" + co.UnableMeans + "). Check the allowance or change the policy."
		}
	}
	return ""
}

// V3ReviewedCommit returns the single commit named in a clean summary.
// A copied footer, a mixed activity log or a failure is not an answer.
func V3ReviewedCommit(login, body string) string {
	var matches [][]string
	switch login {
	case CodexBotLogin:
		if IsCodexReviewSummary(body) || strings.Contains(body, codexReviewStateMarker) {
			head, _ := CodexReviewCompletion(body)
			return head
		}
		if !IsCodexNoActionReviewCompletion(body) ||
			IsCodexUsageLimit(body) || IsCodexReviewError(body) || codexBlobLinkRE.MatchString(body) {
			return ""
		}
		matches = codexReviewedCommitRE.FindAllStringSubmatch(body, 2)
	case GreptileLogin:
		if ClassifyGreptileComment(body).Kind != EvCoClean || greptileCreditPauseRE.MatchString(body) ||
			len(greptileSummaryRE.FindAllStringIndex(body, 2)) != 1 {
			return ""
		}
		matches = greptileReviewedRE.FindAllStringSubmatch(body, 2)
	}
	if len(matches) != 1 {
		return ""
	}
	return strings.ToLower(matches[0][1])
}

// V3ReviewMatches checks for contradictions in an already commit-bound
// GitHub submission. Older submissions need not repeat the commit in text.
func V3ReviewMatches(login, body, head string) bool {
	if login == CodeRabbitLogin && strings.Contains(body, "final_review_risk_coverage:") {
		return head != "" && coverageCommit(body) == head
	}
	if login != CodexBotLogin {
		return true
	}
	if matches := codexReviewedCommitRE.FindAllStringSubmatch(body, 2); len(matches) > 1 ||
		len(matches) == 1 && !strings.HasPrefix(head, strings.ToLower(matches[0][1])) {
		return false
	}
	for _, link := range codexBlobLinkRE.FindAllStringSubmatch(body, -1) {
		if !strings.HasPrefix(head, strings.ToLower(link[1])) {
			return false
		}
	}
	return !IsCodexReviewSummary(body) && !IsCodexReviewError(body) && !IsCodexUsageLimit(body)
}

// The run and commit must come from the same generated refusal. The
// surrounding walkthrough can contain old commit ranges or quoted input.
var refusedRunRE = regexp.MustCompile("(?m)^> - \\*\\*Run ID\\*\\*: `([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`\n" +
	`> ?\n> </dd>\n> </dl>\n> </details>\n> ?\n> <details>\n` +
	`> <summary><strong><picture><source [^<>\n]+><img [^<>\n]+></picture> Commits</strong></summary>\n` +
	`> <dl>\n> <dd>\n> <br>\n> ?\n> Reviewing files that changed (?:from the base of the PR and )?between [0-9a-f]{40} and ([0-9a-f]{40})\.\n` +
	`> ?\n> </dd>\n> </dl>\n> </details>$`)

// V3RefusedRun returns no identity for account-only cooldowns.
func V3RefusedRun(login, body string) (id, head string) {
	const start = "<!-- This is an auto-generated comment: rate limited by coderabbit.ai -->"
	const end = "<!-- end of auto-generated comment: rate limited by coderabbit.ai -->"
	const prefix = "<!-- coderabbit-ai-generated:v1 -->\n\n<!-- This is an auto-generated comment: summarize by coderabbit.ai -->\n"
	if login != CodeRabbitLogin || strings.Count(body, start) != 1 || strings.Count(body, end) != 1 {
		return "", ""
	}
	body = strings.ReplaceAll(body, "\r\n", "\n")
	notice, _, _ := strings.Cut(body, end)
	if !strings.HasPrefix(notice, prefix+start+"\n\n> [!WARNING]\n> ## Review limit reached\n") ||
		strings.Count(notice, "**Run ID**") != 1 || strings.Count(notice, "Reviewing files that changed ") != 1 ||
		strings.Contains(notice[len(prefix)+len(start):], "<!--") || strings.Contains(notice, "```") || strings.Contains(notice, "~~~") {
		return "", ""
	}
	if m := refusedRunRE.FindStringSubmatch(notice); m != nil {
		return m[1], m[2]
	}
	return "", ""
}

// V3Comment requires a commit witness for PR-local verdicts. Account
// exhaustion is the exception, as the allowance applies across heads.
func V3Comment(login, body, head string, at time.Time) (string, *time.Time) {
	matches := func(sha string) bool {
		return sha != "" && strings.HasPrefix(strings.ToLower(head), sha)
	}
	if login == CodeRabbitLogin {
		cr := CodeRabbit{RateLimitMarker: DefaultRateLimitMarker}
		if cr.IsReviewSkipped(body) {
			if matches(ReviewSkippedHeadSHA(body)) {
				return "unavailable", nil
			}
			return "", nil
		}
		if reviewLimitRE.MatchString(body) || cr.IsRateLimited(body) {
			// ParseAvailableIn already adds 30s. Cover a full minute of
			// countdown rounding and anchor it to the edit, not the poll.
			until := at.Add(time.Hour)
			if window := ParseAvailableIn(body, at); window != nil {
				until = window.Add(30 * time.Second)
			}
			return "retry", &until
		}
		if cr.IsReviewInProgress(body) {
			if matches(ReviewSkippedHeadSHA(body)) {
				return "running", nil
			}
			return "", nil
		}
		if cr.IsReviewFailure(body) || cr.IsSummaryOnlyPlan(body) || cr.IsReviewsPaused(body) {
			return "", nil
		}
		if head != "" && coverageCommit(body) == head && strings.Contains(body, "No actionable comments were generated in the recent review.") {
			return "clean", nil
		}
		return "", nil
	}
	if login == CodexBotLogin && IsCodexReviewSummary(body) {
		if strings.Contains(body, codexReviewStateMarker) {
			if sha, _ := CodexReviewStart(body); sha != "" && sha == head {
				return "running", nil
			}
			if sha, _ := CodexReviewCompletion(body); sha != "" && sha == head {
				return "clean", nil
			}
			return "", nil
		}
		for _, run := range codexRunningRowRE.FindAllStringSubmatch(body, -1) {
			if matches(strings.ToLower(run[1])) {
				return "running", nil
			}
		}
	} else if matches(V3ReviewedCommit(login, body)) {
		return "clean", nil
	}
	return "", nil
}

func coverageCommit(body string) string {
	if strings.Count(body, "final_review_risk_coverage:") != 1 {
		return ""
	}
	match := coverageRE.FindStringSubmatch(body)
	var marker struct{ SourceCommitID, CoveredCommitID, Kind string }
	if match == nil || json.Unmarshal([]byte(match[1]), &marker) != nil ||
		marker.Kind != "reviewed" || marker.SourceCommitID != marker.CoveredCommitID {
		return ""
	}
	return marker.CoveredCommitID
}

// V3CleanReview interprets a COMMENTED review already bound to the exact
// commit by GitHub. A non-empty body or an empty review shell is insufficient.
func V3CleanReview(login, body string) bool {
	body = strings.TrimSpace(body)
	switch login {
	case CubicLogin:
		return cubicCleanRE.MatchString(body) &&
			strings.Contains(body, "\n<!-- cubic:review-summary:end -->")
	case SourceryLogin:
		return strings.HasPrefix(body, "Hey - I've reviewed your changes and they look great!") &&
			strings.Contains(body, "\n**Approved.**") && !strings.Contains(body, "**Approval pending.**")
	case CopilotLogin:
		// "No open issues" also appears when Copilot wants human review.
		body = strings.ReplaceAll(body, "\r\n", "\n")
		return strings.HasPrefix(body, "<!-- ccr-overview-v2 -->\n\n### 🟢 Approval recommended\n") &&
			strings.Contains(body, "\n**No open issues**")
	case CodeRabbitLogin:
		return strings.HasPrefix(body, "**Actionable comments posted: 0**") && IsNoActionReviewCompletion(body)
	case CodexBotLogin:
		return IsCodexNoActionReviewCompletion(body)
	}
	return false
}

// V3CustomCleanReview compares complete, unmodified submissions. A built-in
// bot keeps its own classifier even if policy assigns it another name.
func V3CustomCleanReview(login, body string, corpus []string) bool {
	if !slices.Contains(corpus, body) || strings.TrimSpace(body) == "" {
		return false
	}
	for _, bot := range V3Sources() {
		if strings.EqualFold(login, bot.Login) {
			return false
		}
	}
	return true
}

// V3Check classifies only a policy-bound app and check name. A custom
// reviewer opts into the ordinary success contract by setting both fields.
func V3Check(login, name, title, summary, status, conclusion string) CheckVerdict {
	if co, ok := CoReviewerByName(login); ok && login == co.Login && co.ClassifyCheck != nil {
		verdict := co.ClassifyCheck(name, title, summary, status, conclusion)
		if (verdict == CheckDoneClean || verdict == CheckDone) && !strings.EqualFold(conclusion, "success") &&
			!(login == MacroscopeLogin && strings.EqualFold(conclusion, "skipped")) {
			return CheckFailed
		}
		return verdict
	}
	if !strings.EqualFold(status, "completed") {
		return CheckInProgress
	}
	if !strings.EqualFold(conclusion, "success") {
		return CheckFailed
	}
	switch login {
	case CubicLogin:
		if title == "AI review completed" && cubicCheckCleanRE.MatchString(summary) {
			return CheckDoneClean
		}
		return CheckDone
	case SourceryLogin:
		// Success excludes blocking security issues only. This same check
		// passes on reviews that found ordinary bugs.
		return CheckDone
	case CodeRabbitLogin, CodexBotLogin, CopilotLogin:
		return CheckDone
	}
	return CheckDoneClean
}
