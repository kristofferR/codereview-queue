package dialect

import (
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// CodeRabbit classifies CodeRabbit's comment bodies. The markers come from
// config (CRQ_COMPLETION_MARKER, CRQ_RL_MARKER, CRQ_CAL_REPLY_MARKER); the
// remaining phrasings are CodeRabbit's own current wording, pinned by the
// golden corpus in testdata/coderabbit.
type CodeRabbit struct {
	CompletionMarker  string
	RateLimitMarker   string
	CalibrationMarker string
}

// ConfirmationReviewCommand asks CodeRabbit to re-read an unchanged head.
// The normal review command is incremental and can refuse already-read code.
// Explicit custom commands and other reviewers retain their configured wording.
func ConfirmationReviewCommand(bot, command string) string {
	if NormalizeBotName(bot) == "coderabbitai" && strings.TrimSpace(command) == "@coderabbitai review" {
		return "@coderabbitai full review"
	}
	return command
}

// IsCodeRabbitCheck reports CodeRabbit's own commit status ("CodeRabbit", with
// descriptions such as "Review completed" or "Review skipped") or check run.
func IsCodeRabbitCheck(appSlug, name string) bool {
	return appSlug == "coderabbitai" || strings.EqualFold(strings.TrimSpace(name), "CodeRabbit")
}

// Default CodeRabbit dialect vocabulary. These literals live here — the one
// package that owns bot-message text — so crq/config and the engine inject them
// without spelling out the "rate limit" wording themselves.
const (
	// DefaultRateLimitCommand is the probe crq posts to read CodeRabbit's
	// account-wide review quota without spending a real review.
	DefaultRateLimitCommand = "@coderabbitai rate limit"
	// DefaultRateLimitMarker is the legacy phrase in CodeRabbit's account-quota
	// notice (the newer Fair Usage format is matched separately).
	DefaultRateLimitMarker = "rate limited by coderabbit.ai"
	// ReasonRateLimited is the requeue reason recorded when a fired review comes
	// back account-blocked. It is the human-readable string users grep in the
	// daemon log (requeue ... reason="rate limited"); the engine and crq
	// reference it so the literal stays in this package.
	ReasonRateLimited = "rate limited"
)

// IsCompletionReply reports whether body is the bot's reply to a processed
// review command (CodeRabbit: "Review finished."). An empty marker disables
// the completion-reply convergence fallback entirely.
func (d CodeRabbit) IsCompletionReply(body string) bool {
	marker := strings.TrimSpace(d.CompletionMarker)
	if marker == "" {
		return false
	}
	return strings.Contains(strings.ToLower(body), strings.ToLower(marker))
}

// IsAutoReply reports whether body is one of the bot's auto-generated replies
// to a command — completion, rate-limit, skip, or progress. The bot posts
// exactly one per command, which is what lets completions be paired to the
// command they answer.
func (d CodeRabbit) IsAutoReply(body string) bool {
	marker := strings.TrimSpace(d.CalibrationMarker)
	if marker == "" {
		return false
	}
	return strings.Contains(strings.ToLower(body), strings.ToLower(marker))
}

// The same help about previously reviewed commits follows every command
// outcome. Read the first sentence in the bot's failure block, never a
// quoted command reply or the explanatory footer.
var failedCommandRE = regexp.MustCompile(`^(?:<!-- coderabbit-ai-generated:v1 -->\n\n)?` +
	`<!-- this is an auto-generated reply by coderabbit -->\n` +
	`<!-- coderabbit review command invocation: (?:v2:[a-f0-9]{64}|[a-f0-9-]{36}) -->\n` +
	`<details>\n<summary>(?:⚠️ )?action not completed</summary>\n(?:<dl>\n<dd>\n(?:<br>\n)?)?\n([^\n.]+)\.`)

func failedCommandReason(lower string) string {
	if strings.Contains(lower, "action not completed") {
		if m := failedCommandRE.FindStringSubmatch(strings.ReplaceAll(lower, "\r\n", "\n")); m != nil {
			return m[1]
		}
	}
	return ""
}

// IsRateLimited reports whether a CodeRabbit comment is a rate-limit notice. It
// matches the configured CRQ_RL_MARKER plus CodeRabbit's current phrasings (the
// "Fair Usage Limits Policy" / "currently rate limited" message), which the old
// "rate limited by coderabbit.ai" marker alone misses — so a fired review that
// comes back rate-limited is detected and crq backs off instead of firing on.
func (d CodeRabbit) IsRateLimited(body string) bool {
	l := strings.ToLower(body)
	if m := strings.ToLower(strings.TrimSpace(d.RateLimitMarker)); m != "" && strings.Contains(l, m) {
		return true
	}
	return strings.Contains(l, "currently rate limited") ||
		strings.Contains(l, "rate limited under") ||
		strings.Contains(l, "fair usage limits policy") ||
		failedCommandReason(l) == "review rate limited"
}

// IsReviewsPaused reports whether a CodeRabbit comment is the "Reviews paused"
// auto-pause notice. CodeRabbit posts this when a branch is under active
// development (an influx of new commits) and auto_pause_after_reviewed_commits
// kicks in. It acknowledges the branch but is not a review of the fired head, so
// — like a rate-limit notice — it must not be mistaken for a completed review
// round: doing so would falsely converge a loop with zero findings. crq keeps
// triggering reviews explicitly, and "@coderabbitai review" still produces a
// single review while auto-review is paused, so the round completes on the real
// review, not this note.
func (d CodeRabbit) IsReviewsPaused(body string) bool {
	l := strings.ToLower(body)
	return strings.Contains(l, "reviews paused") ||
		strings.Contains(l, "automatically paused this review") ||
		strings.Contains(l, "auto_pause_after_reviewed_commits")
}

// IsReviewAlreadyDone identifies CodeRabbit's "does not re-review already
// reviewed commits" acknowledgement. The text is only a claim, not completion
// evidence: callers require a matching GitHub review before trusting it.
// The same boilerplate can appear inside a rate-limit notice's help section, so
// a comment that is itself a rate limit is excluded.
func (d CodeRabbit) IsReviewAlreadyDone(body string) bool {
	l := strings.ToLower(body)
	if !strings.Contains(l, "does not re-review already reviewed") &&
		!strings.Contains(l, "already reviewed commit") {
		return false
	}
	return failedCommandReason(l) == "" && !d.IsRateLimited(l)
}

// IsSummaryOnlyPlan reports whether a CodeRabbit comment declares that the
// account's plan produces a high-level summary and walkthrough ONLY, with no
// line-by-line review. CodeRabbit ships this notice on private repositories
// under the Free plan; public repositories get Pro-grade reviews for free and
// carry "**Plan**: Pro" instead, so the notice is exactly the "CodeRabbit will
// never submit a review of this PR" signal — no repo-visibility lookup needed.
//
// Both anchors are statements about THIS account ("Summarized by CodeRabbit
// Free", "on the Free plan"), never generic marketing copy: a false positive
// would stop crq firing CodeRabbit on a PR it could really review.
func (d CodeRabbit) IsSummaryOnlyPlan(body string) bool {
	l := strings.ToLower(body)
	return strings.Contains(l, "summarized by coderabbit free") ||
		(strings.Contains(l, "on the free plan") &&
			strings.Contains(l, "high-level summary and a walkthrough"))
}

var (
	// reviewSkippedRE matches CodeRabbit's "Review skipped" callout heading.
	// Anchored to the heading (optionally inside a blockquote callout) rather
	// than matched as loose prose: a false positive stops crq firing CodeRabbit
	// on a PR it could really review.
	reviewSkippedRE = regexp.MustCompile(`(?mi)^\s*>?\s*#{1,4}\s*review skipped\s*$`)
	// autoReviewsDisabledRE matches the routine "auto-review is off, ask me
	// explicitly" notice that shares the "Review skipped" heading. crq REQUIRES
	// auto-review to be off, so this fires on every push it manages: reading it
	// as a refusal would stop crq firing CodeRabbit on every repo.
	autoReviewsDisabledRE = regexp.MustCompile(`(?i)auto reviews are disabled`)
	// reviewSkippedHeadRE captures the head SHA a skip was evaluated against,
	// from "Reviewing files that changed ... between <base> and <head>.".
	reviewSkippedHeadRE = regexp.MustCompile(`(?i)between\s+[0-9a-f]{7,40}\s+and\s+([0-9a-f]{7,40})`)
	// reviewSkippedReasonRE captures the human-readable reason CodeRabbit gives
	// under the heading (the first non-empty, non-heading callout line).
	reviewSkippedReasonRE = regexp.MustCompile(`(?mi)^\s*>\s*(?:##+\s*)?([A-Z][^\n]*?[.!])\s*$`)
)

// IsReviewSkipped reports whether body is CodeRabbit REFUSING to review this
// head (too many files, no usage credits, an unsupported diff). This is NOT a
// rate limit even though the notice carries the rate-limit marker — there is no
// window after which it clears, so waiting and re-firing produce the same
// refusal forever while poisoning the account-wide quota with a fabricated
// block. Treat it as "no CodeRabbit review is coming for this head" and let the
// co-reviewers decide the round.
//
// CodeRabbit reuses the same "Review skipped" heading for a notice that is the
// exact OPPOSITE of a refusal: "Auto reviews are disabled on this repository …
// To trigger a single review, invoke the `@coderabbitai review` command." That
// one says a review IS available on request — it is what CodeRabbit posts on
// every push once auto-review is off, which is crq's REQUIRED prerequisite and
// therefore its steady state on every repo it manages. Reading it as a refusal
// stops crq firing CodeRabbit anywhere, so it is excluded explicitly.
func (d CodeRabbit) IsReviewSkipped(body string) bool {
	return reviewSkippedRE.MatchString(body) && !autoReviewsDisabledRE.MatchString(body)
}

// ReviewSkippedHeadSHA returns the head commit the skip was evaluated against,
// or "" when the notice names none. The refusal is per-head — splitting the PR
// produces a new head that CodeRabbit may well review — so binding to this SHA
// is what lets the next head fire normally.
func ReviewSkippedHeadSHA(body string) string {
	if match := reviewSkippedHeadRE.FindStringSubmatch(body); len(match) == 2 {
		return strings.ToLower(match[1])
	}
	return ""
}

// ReviewSkippedReason returns the first explanatory sentence CodeRabbit gives
// for skipping ("Too many files!", "This PR contains 119 files, ..."), for
// surfacing to the agent as actionable work. Empty when none parses.
func ReviewSkippedReason(body string) string {
	for _, line := range reviewSkippedReasonRE.FindAllStringSubmatch(body, -1) {
		text := strings.TrimSpace(line[1])
		if text == "" || strings.EqualFold(text, "Review skipped") {
			continue
		}
		return text
	}
	return ""
}

// IsReviewInProgress reports whether body is CodeRabbit's editable top-summary
// state for a review that has started but has not finished. CodeRabbit can post
// a "Review finished" command reply before this summary leaves the processing
// state, so the reply alone is not a terminal signal.
func (d CodeRabbit) IsReviewInProgress(body string) bool {
	lower := strings.ToLower(body)
	return strings.Contains(lower, "currently processing new changes in this pr") ||
		strings.Contains(lower, "review in progress by coderabbit.ai")
}

// IsReviewFailure reports whether body is CodeRabbit's editable top-summary
// failure state. CodeRabbit can still change the command reply to "Review
// finished" after this summary reports that the review itself failed, so the
// reply is not evidence that the current head was reviewed successfully.
func (d CodeRabbit) IsReviewFailure(body string) bool {
	lower := strings.ToLower(body)
	return strings.Contains(lower, "auto-generated comment: failure by coderabbit.ai") ||
		strings.Contains(lower, "## review failed")
}

// ParseAvailableIn extracts CodeRabbit's "next review available in <duration>"
// window from a rate-limit comment and returns base+duration+30s. The safety
// margin covers countdown rounding and timestamp skew before a queued retry.
// It tolerates the markdown and punctuation around the value — the current
// phrasing is "**Next review available in:** **40 minutes**", where a colon and
// bold markers sit between "in" and the number. An unparseable body returns nil;
// the caller then falls back to a conservative fixed window rather than a short
// retry (getting this wrong is exactly what let the daemon re-fire every couple
// of minutes instead of honouring a 40-minute limit).
func ParseAvailableIn(text string, base time.Time) *time.Time {
	lower := strings.ToLower(text)
	idx := strings.Index(lower, "available in")
	if idx < 0 {
		return nil
	}
	frag := lower[idx+len("available in"):]
	// Normalise markdown/punctuation to spaces so "in:** **40 minutes**" scans as
	// "40 minutes". Do this before splitting into fields so bold/colon can't fuse
	// onto the number ("**40") and defeat the numeric parse.
	frag = strings.Map(func(r rune) rune {
		switch r {
		case '*', ':', '`', ',', '_', '(', ')':
			return ' '
		}
		return r
	}, frag)
	// Stop at a sentence boundary so a later number in the body isn't read as part
	// of the window.
	if dot := strings.IndexByte(frag, '.'); dot >= 0 {
		frag = frag[:dot]
	}
	d := scanDurationPhrase(frag)
	if d <= 0 {
		return nil
	}
	t := base.Add(d + 30*time.Second)
	return &t
}

// scanDurationPhrase sums the "<n> <unit>" pairs in an already-normalised
// fragment ("40 minutes", "1 hour 5 minutes"). Shared by every place CodeRabbit
// states a window in prose, so a new phrasing is taught to one scanner.
//
// A non-positive total is not a window. Atoi accepts a leading minus, so a
// mangled body really can scan negative — and every caller adds the result to
// now, which would put a block in the past and read as "not blocked".
func scanDurationPhrase(frag string) time.Duration {
	fields := strings.Fields(frag)
	var d time.Duration
	for i := 0; i+1 < len(fields); i++ {
		n, err := strconv.Atoi(fields[i])
		if err != nil {
			continue
		}
		switch unit := fields[i+1]; {
		case strings.HasPrefix(unit, "hour"):
			d += time.Duration(n) * time.Hour
		case strings.HasPrefix(unit, "minute"):
			d += time.Duration(n) * time.Minute
		case strings.HasPrefix(unit, "second"):
			d += time.Duration(n) * time.Second
		}
	}
	return d
}

// ParseCLIWaitTime reads the local CLI's bare wait-time value ("32 minutes",
// from the rate_limit error's metadata) and returns base+duration.
//
// The CLI states the window without the "available in" preamble its PR comments
// use, so it needs its own entry point — but the same scanner, so both formats
// stay in step. An unparseable value returns nil and the caller falls back to its
// conservative window rather than inventing a short one.
func ParseCLIWaitTime(waitTime string, base time.Time) *time.Time {
	d := scanDurationPhrase(strings.ToLower(strings.TrimSpace(waitTime)))
	if d <= 0 {
		return nil
	}
	t := base.Add(d)
	return &t
}

func ParseQuota(text string, base time.Time) (*int, *time.Time) {
	remaining := ParseRemainingReviews(text)
	reset := ParseAvailableIn(text, base)
	return remaining, reset
}

func ParseRemainingReviews(text string) *int {
	lower := strings.ToLower(text)
	words := strings.FieldsFunc(lower, func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	})
	for i := 0; i < len(words); i++ {
		n, err := strconv.Atoi(words[i])
		if err != nil {
			continue
		}
		if i+2 < len(words) && strings.HasPrefix(words[i+1], "review") && (words[i+2] == "remaining" || words[i+2] == "left") {
			return &n
		}
		if i > 0 && (words[i-1] == "remaining" || words[i-1] == "left") {
			return &n
		}
	}
	return nil
}

var (
	detailSummaryRE = regexp.MustCompile(`(?i)<summary>\s*([^<]+?)\s+\([0-9]+\)\s*</summary>`)
	// New CodeRabbit file groups use "path: N" alongside older "path (N)" headings.
	codeRabbitSummaryRE = regexp.MustCompile(`(?i)<summary>\s*([^<]+?)(?:\s+\([0-9]+\)|:\s+[0-9]+)\s*</summary>`)
	// Line headers come backticked in "Outside diff range comments" (`12-15`:) and
	// un-backticked in "Comments failed to post" (12-15:) — accept both.
	detailHeaderRE = regexp.MustCompile("^`?([0-9]+)(?:\\s*-\\s*([0-9]+))?`?: *(.*)$")
	// Per-finding summaries carry a full location below the summary instead of
	// grouping line-only headers beneath a "<path> (N)" summary.
	detailLocationRE  = regexp.MustCompile("^`([^`]+):([0-9]+)(?:\\s*-\\s*[0-9]+)?`$")
	promptBlockRE     = regexp.MustCompile("(?is)<summary>[^<]*(?:Prompt for all review comments with AI agents|Prompt to fix review comments)[^<]*</summary>.*?```\\s*(.*?)\\s*```")
	promptFileRE      = regexp.MustCompile("^In (?:`@([^`]+)`|@([^:]+)):$")
	promptBulletRE    = regexp.MustCompile("^- (?:Around line|Line)\\s+([0-9]+)(?:\\s*-\\s*([0-9]+))?:\\s*(.*)$")
	preMergeFailureRE = regexp.MustCompile(`^(?:(?:[ \t]*|---|<!--[^<>\n]*-->)\n)*\*\*(Failed pre-merge checks \([1-9][0-9]*\))\*\*(?:\n|$)`)
	preMergeCounterRE = regexp.MustCompile(`^<!-- coderabbit-ai-generated:v1 -->\n+<details>\n<summary><strong>Pre-merge checks: <sup><picture>` +
		`<img src="https://storage\.googleapis\.com/coderabbit_public_assets/pre-merge-checks-counter-failed-[^"/\n]+\.svg" [^<>\n]*alt="Failed"[^<>\n]*></picture></sup> ([1-9][0-9]*)</strong></summary>\n`)
	preMergeMarkerRE = regexp.MustCompile("(?i)<!--|-->|</?(?:pre|code)\\b[^>]*>|`+")
	preMergeRangeRE  = regexp.MustCompile(`(?m)^<details>\n<summary>(?:📥 |<picture>[^\n]*</picture> )?Commits</summary>\n` +
		`(?:<dl>\n<dd>\n<br>\n)?\n?Reviewing files that changed (?:from the base of the PR and )?between [0-9a-f]{40} and ([0-9a-f]{40})\.\n` +
		`\n?(?:</dd>\n</dl>\n)?</details>$`)
)

func ParseDetailedReviewFindings(body string, review ReviewMeta, bot string) []Finding {
	return parseDetailedReviewFindings(body, review, bot, nil)
}

// A fenced example can itself contain a complete review and shorter fences.
type reviewFence string

func (f *reviewFence) consume(line string) bool {
	if marker := string(*f); marker != "" {
		if strings.HasPrefix(line, marker) && strings.Trim(line, marker[:1]) == "" {
			*f = ""
		}
		return true
	}
	if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
		*f = reviewFence(line[:len(line)-len(strings.TrimLeft(line, line[:1]))])
		return true
	}
	return false
}

type detailFence struct {
	marker    reviewFence
	margin    int
	paragraph bool
}

var listPrefixRE = regexp.MustCompile(`^(?:[-*+]|[0-9]{1,9}[.)]) {1,4}`)

func listPrefix(line string, paragraph bool) string {
	prefix := listPrefixRE.FindString(line)
	if prefix == "" {
		return ""
	}
	// A thematic break wins over a bullet. Only an ordered list
	// starting at one can interrupt an existing paragraph.
	if (line[0] == '-' || line[0] == '*') && strings.Trim(line, line[:1]+" \t") == "" {
		return ""
	}
	if paragraph && line[0] >= '0' && line[0] <= '9' && prefix[:2] != "1." && prefix[:2] != "1)" {
		return ""
	}
	return prefix
}

func (f *detailFence) consume(raw string) bool {
	raw = strings.TrimRight(raw, " \t\r")
	line := strings.TrimLeft(raw, " ")
	if line == "" {
		f.paragraph = false
		return f.marker != ""
	}
	// Inside a list the three-space allowance starts at the item's text.
	indent := len(raw) - len(line)
	if indent < f.margin {
		*f = detailFence{}
	}
	if indent > f.margin+3 {
		return f.marker != ""
	}
	if f.marker == "" {
		if prefix := listPrefix(line, f.paragraph); prefix != "" {
			f.margin = indent + len(prefix)
			line = line[len(prefix):]
		}
	}
	inFence := f.marker.consume(line)
	f.paragraph = !inFence
	return inFence
}

func parseDetailedReviewFindings(body string, review ReviewMeta, bot string, repeated map[reviewText]bool) []Finding {
	lines := strings.Split(body, "\n")
	var out []Finding
	currentPath := ""
	var fence detailFence
	codeRabbit := NormalizeBotName(bot) == NormalizeBotName(CodeRabbitLogin)
	group := detailSummaryRE
	if codeRabbit {
		group = codeRabbitSummaryRE
	}
	for i := 0; i < len(lines); i++ {
		if fence.consume(lines[i]) {
			continue
		}
		line := strings.TrimSpace(lines[i])
		if codeRabbit && strings.HasSuffix(line, "</details>") {
			currentPath = ""
		}
		if match := group.FindStringSubmatch(line); match != nil {
			summary := strings.TrimSpace(match[1])
			if codeRabbit {
				// A category such as Follow-ups is not a root-level filename.
				currentPath = ""
				if summary == "Follow-ups" {
					continue
				}
			}
			if LooksLikePath(summary) {
				currentPath = summary
			}
			continue
		}
		path, lineNumber, meta := currentPath, "", ""
		if match := detailLocationRE.FindStringSubmatch(line); codeRabbit && match != nil && LooksLikePath(match[1]) {
			path, lineNumber = match[1], match[2]
		} else if match := detailHeaderRE.FindStringSubmatch(line); match != nil {
			lineNumber, meta = match[1], strings.TrimSpace(match[3])
		}
		if lineNumber == "" || path == "" {
			continue
		}
		startLine, _ := strconv.Atoi(lineNumber)
		if IsNonActionableText(meta) {
			continue
		}
		start := i + 1
		end := len(lines)
		depth := 0
		var blockFence detailFence
		inPrompt, promptStart := false, 0
		var prompt string
		for j := start; j < len(lines); j++ {
			if blockFence.consume(lines[j]) {
				if inPrompt && promptStart == 0 {
					promptStart = j + 1
				} else if promptStart != 0 && blockFence.marker == "" {
					prompt = strings.Join(lines[promptStart:j], "\n")
					inPrompt, promptStart = false, 0
				}
				continue
			}
			next := strings.TrimSpace(lines[j])
			// Nested AI prompts belong to this finding; the enclosing details
			// close ends it, before later findings or review metadata can leak in.
			depth += strings.Count(next, "<details>") - strings.Count(next, "</details>")
			if repeated != nil {
				if depth == 1 && detailPromptRE.MatchString(next) {
					inPrompt = true
				} else if depth <= 0 {
					inPrompt = false
				}
			}
			if codeRabbit && depth > 0 {
				continue
			}
			if depth < 0 || detailHeaderRE.MatchString(next) || (codeRabbit && detailLocationRE.MatchString(next)) || group.MatchString(next) {
				end = j
				break
			}
		}
		block := strings.TrimSpace(strings.Join(lines[start:end], "\n"))
		title := TitleFromDetailedBlock(block)
		if title == "" {
			title = TitleOf(block)
		}
		bodyText := CompactReviewBody(block)
		finding := Finding{
			Bot:       bot,
			Severity:  SeverityOf(meta + "\n" + block),
			Path:      strings.TrimPrefix(path, "@"),
			Line:      startLine,
			Title:     title,
			Body:      bodyText,
			ReviewID:  review.ID,
			Commit:    ShortOID(review.CommitID),
			URL:       review.HTMLURL,
			Source:    "review_body",
			CreatedAt: review.SubmittedAt,
		}
		if IsActionableFinding(finding) {
			out = append(out, finding)
			if repeated != nil {
				repeated[reviewText{finding.Path, startLine, strings.ReplaceAll(finding.Body, "\n", " ")}] = true
				// The per-finding prompt often rewrites the visible description.
				// Compare its exact instruction before the compact body loses it.
				if m := detailInstructionRE.FindStringSubmatch(prompt); m != nil && firstNonEmpty(m[1], m[2]) == finding.Path && m[3] == lineNumber {
					repeated[reviewText{finding.Path, startLine, promptWrapRE.ReplaceAllString(strings.TrimSpace(m[4]), " ")}] = true
				}
			}
		}
		i = end - 1
	}
	return out
}

type reviewText struct {
	path string
	line int
	text string
}

var (
	detailPromptRE      = regexp.MustCompile(`^<summary>(?:🤖 |<picture>.*</picture> )?Prompt for AI Agents</summary>$`)
	detailInstructionRE = regexp.MustCompile("(?ms)^(?:In `@([^`\\n]+)`|Review comment at @([^\\n]+?)) around lines? ([0-9]+)(?:\\s*-\\s*[0-9]+)?[,:]\\s+(.+)")
	promptWrapRE        = regexp.MustCompile(`[ \t]*\n[ \t\n]*`)
)

// ParseCodeRabbitSubmittedFindings keeps body-only findings, including prompt
// items outside the diff. Inline prompt quotes are owned by review threads.
func ParseCodeRabbitSubmittedFindings(raw string, review ReviewMeta) []Finding {
	body := StripMarkdownQuote(strings.ReplaceAll(raw, "\r\n", "\n"))
	prompts := parsePromptReviewFindings(body, review, CodeRabbitLogin, true)
	var detailed map[reviewText]bool
	if len(prompts) > 0 {
		detailed = make(map[reviewText]bool)
	}
	out := parseDetailedReviewFindings(body, review, CodeRabbitLogin, detailed)
	for _, f := range prompts {
		const footer = " After applying the fix, consider running `coderabbit review --agent` for local review. Visit https://docs.coderabbit.ai/cli?utm_source=ghpr"
		text := strings.TrimSuffix(f.Body, footer)
		if !detailed[reviewText{f.Path, f.Line, text}] {
			out = append(out, f)
		}
	}
	out = append(out, layoutFindings(body, review)...)
	if title := preMergeFailure(raw, review.CommitID); title != "" {
		out = append(out, Finding{
			Bot: CodeRabbitLogin, Title: title, Body: raw,
			ReviewID: review.ID, Commit: ShortOID(review.CommitID), URL: review.HTMLURL,
			Source: "review_body", CreatedAt: review.SubmittedAt,
		})
	}
	return out
}

const (
	findingsLayout      = "<!-- coderabbit-ai-generated:v1 -->\n\n<!-- actionable-findings-layout:v1 -->\n"
	architectureHeading = "#### Architecture Findings"
)

var (
	layoutArchitectureRE = regexp.MustCompile(`(?s)<!-- actionable-architecture-row:start -->\s*<!-- severity:([a-z]+) -->\s*<div>(.*?)</div>\s*<!-- actionable-architecture-row:end -->`)
	layoutOutsideRE      = regexp.MustCompile(`(?s)<li><div><strong>([^\n]+)</strong></div>\n<div><code>([^<\n]+)</code>, lines? <code>([0-9]+)[^<\n]*</code>([^\n]*)</div>\n(.*?)<!-- cr-comment:v1:[0-9a-f]+ --></li>`)
	layoutTagRE          = regexp.MustCompile(`<[^<>]*>`)
	firstSentenceRE      = regexp.MustCompile(`^.+?[.!?](?:\s|$)`)
)

// layoutFindings reads the findings CodeRabbit's current layout posts only in
// the review body. Those outside the diff name their file. Architecture
// findings are about the whole change and have no location. An inline comment
// can carry an architecture row too, as context. That one belongs to its thread.
func layoutFindings(body string, review ReviewMeta) []Finding {
	if !strings.HasPrefix(body, findingsLayout) {
		return nil
	}
	// A suggested fix or a prompt can quote the layout itself.
	var fence detailFence
	body = strings.Join(slices.DeleteFunc(strings.Split(body, "\n"), fence.consume), "\n")
	var out []Finding
	add := func(title, severity, path string, line int, text string) {
		plain := func(s string) string {
			s = strings.NewReplacer("<code>", "`", "</code>", "`").Replace(CompactReviewBody(s))
			return strings.TrimSpace(html.UnescapeString(layoutTagRE.ReplaceAllString(s, "")))
		}
		if text = plain(text); text == "" {
			return
		}
		// The row itself says this is a finding. Its prose may well mention a
		// related case that is "already fixed".
		out = append(out, Finding{
			Bot: CodeRabbitLogin, Severity: FloorSeverity(SeverityOf(severity), SeverityMinor), Path: path, Line: line,
			Title: TitleOf(firstNonEmpty(plain(title), firstSentenceRE.FindString(text), text)), Body: text,
			ReviewID: review.ID, Commit: ShortOID(review.CommitID), URL: review.HTMLURL,
			Source: "review_body", CreatedAt: review.SubmittedAt,
		})
	}
	for _, m := range layoutOutsideRE.FindAllStringSubmatch(body, -1) {
		line, _ := strconv.Atoi(m[3])
		add(m[1], m[4], html.UnescapeString(m[2]), line, m[5])
	}
	_, section, _ := strings.Cut(body, "\n"+architectureHeading+"\n")
	for _, end := range []string{"\n#### ", "\n---\n"} {
		section, _, _ = strings.Cut(section, end)
	}
	for _, m := range layoutArchitectureRE.FindAllStringSubmatch(section, -1) {
		add("", m[1], "", 0, m[2])
	}
	return out
}

// A check-only submission has no inline location. Require its own commit
// section and leading heading. Never promote examples in the check text.
func preMergeFailure(raw, head string) string {
	if !strings.Contains(raw, "**Failed pre-merge checks (") && !strings.Contains(raw, "pre-merge-checks-counter-failed-") {
		return ""
	}
	body := strings.ReplaceAll(raw, "\r\n", "\n")
	var title string
	if match := preMergeFailureRE.FindStringSubmatch(body); match != nil {
		title = match[1]
	} else if match := preMergeCounterRE.FindStringSubmatch(body); match != nil {
		title = "Failed pre-merge checks (" + match[1] + ")"
	} else {
		return ""
	}
	ranges := preMergeRangeRE.FindAllStringSubmatch(reportMetadata(body), 2)
	if len(ranges) != 1 || ranges[0][1] != head {
		return ""
	}
	return title
}

// A suggested fix can quote the report itself. Read code and comment
// boundaries in order so a literal marker in one cannot close another.
func reportMetadata(body string) string {
	var visible strings.Builder
	var fence reviewFence
	var sample []string
	var comment bool
	for raw := range strings.Lines(body) {
		line := strings.TrimSpace(raw)
		if !comment && len(sample) == 0 {
			wasOpen := fence != ""
			if fence.consume(line) {
				if !wasOpen {
					visible.WriteString("...\n")
				}
				continue
			}
			visible.WriteString(raw)
		}
		var inline string
		for _, marker := range preMergeMarkerRE.FindAllString(line, -1) {
			switch {
			case comment:
				comment = marker != "-->"
			case inline != "":
				if marker == inline {
					inline = ""
				}
			case marker == "<!--":
				comment = true
			case marker[0] == '`':
				if len(sample) == 0 {
					inline = marker
				}
			case strings.HasPrefix(marker, "</"):
				if n := len(sample); n > 0 && strings.EqualFold(marker, sample[n-1]) {
					sample = sample[:n-1]
				}
			case marker[0] == '<':
				if strings.HasPrefix(strings.ToLower(marker), "<pre") {
					sample = append(sample, "</pre>")
				} else {
					sample = append(sample, "</code>")
				}
			}
		}
	}
	return visible.String()
}
func ParsePromptReviewFindings(body string, review ReviewMeta, bot string) []Finding {
	return parsePromptReviewFindings(body, review, bot, false)
}

func parsePromptReviewFindings(body string, review ReviewMeta, bot string, outsideOnly bool) []Finding {
	var out []Finding
	for _, blockMatch := range promptBlockRE.FindAllStringSubmatch(body, -1) {
		block := blockMatch[1]
		lines := strings.Split(block, "\n")
		currentPath := ""
		outside := false
		for i := 0; i < len(lines); i++ {
			line := strings.TrimSpace(lines[i])
			if outsideOnly && (line == "Outside diff comments:" || line == "Inline comments:") {
				outside = line == "Outside diff comments:"
				currentPath = ""
				continue
			}
			if outsideOnly && !outside {
				continue
			}
			if match := promptFileRE.FindStringSubmatch(line); match != nil {
				currentPath = firstNonEmpty(match[1], match[2])
				currentPath = strings.TrimPrefix(currentPath, "@")
				continue
			}
			match := promptBulletRE.FindStringSubmatch(line)
			if match == nil || currentPath == "" {
				continue
			}
			startLine, _ := strconv.Atoi(match[1])
			parts := []string{strings.TrimSpace(match[3])}
			for j := i + 1; j < len(lines); j++ {
				next := strings.TrimSpace(lines[j])
				if next == "" {
					continue
				}
				if outsideOnly && (next == "Outside diff comments:" || next == "Inline comments:") ||
					strings.HasPrefix(next, "---") || promptFileRE.MatchString(next) || promptBulletRE.MatchString(next) {
					break
				}
				parts = append(parts, next)
				i = j
			}
			bodyText := strings.TrimSpace(strings.Join(parts, " "))
			finding := Finding{
				Bot:       bot,
				Severity:  SeverityOf(bodyText),
				Path:      currentPath,
				Line:      startLine,
				Title:     TitleOf(bodyText),
				Body:      bodyText,
				ReviewID:  review.ID,
				Commit:    ShortOID(review.CommitID),
				URL:       review.HTMLURL,
				Source:    "review_prompt",
				CreatedAt: review.SubmittedAt,
			}
			if IsActionableFinding(finding) {
				out = append(out, finding)
			}
		}
	}
	return out
}

// CLIRateLimitErrorType is the local CodeRabbit CLI's own name for an account
// quota block, as emitted on its --agent JSON stream.
//
// The CLI spends the SAME account quota as the PR reviews crq queues, so this
// string is quota evidence — but it is still CodeRabbit's vocabulary, and this
// package is the only place allowed to know it. Orchestration asks
// IsCLIRateLimit instead of matching the literal, so a renamed or added error
// type is a one-line change here plus a corpus row, not a silent fallback to a
// generic failure.
const CLIRateLimitErrorType = "rate_limit"

// IsCLIRateLimit reports whether a CLI error type means the account is blocked.
func IsCLIRateLimit(errorType string) bool {
	return strings.EqualFold(strings.TrimSpace(errorType), CLIRateLimitErrorType)
}

// CLIError is the local CodeRabbit CLI's structured failure, normalized. The
// --agent stream's key names and their meanings are CodeRabbit's format contract,
// so they are read here rather than in orchestration: a renamed key is then one
// change in this package plus a corpus row, not a silent loss of meaning in a
// caller that never knew the shape.
type CLIError struct {
	// Type is the CLI's own classification, e.g. rate_limit.
	Type string
	// Recoverable is whether waiting can clear it.
	Recoverable bool
	// WaitTime is the CLI's stated window, in its own prose ("32 minutes").
	WaitTime string
	// OrgAttributed distinguishes an organisation-wide limit from this user's
	// own. Only the former says anything about the shared account.
	OrgAttributed bool
	// ProUser is the CLI's own "isProUser". It says which plan's allowance the
	// limit belongs to, which is what decides whether a review past it costs
	// money or simply waits.
	ProUser bool
	// PolicyGuidance is the CLI's prose about what to do, which is the only
	// place it states the overage price. Kept verbatim: it is a vendor string
	// and paraphrasing it would put a price in crq's mouth.
	PolicyGuidance string
	// UsageBasedEnabled is read OFF that prose: when the CLI offers to enable
	// usage-based reviews, they are not enabled, so exhausting the allowance
	// stops work rather than billing for it.
	UsageBasedEnabled bool
}

// usageBasedAlreadyEnabled reports whether the guidance does not invite the
// reader to enable usage-based reviews.
func usageBasedAlreadyEnabled(guidance string) bool {
	if guidance == "" {
		return false
	}
	lower := strings.ToLower(guidance)
	return !strings.Contains(lower, "enable **[usage-based reviews]") &&
		!strings.Contains(lower, "enable usage-based reviews")
}

// ParseCLIError reads an error event from the CLI's --agent JSON stream.
func ParseCLIError(event map[string]any) CLIError {
	out := CLIError{Type: cliStringField(event, "errorType")}
	if v, ok := event["recoverable"].(bool); ok {
		out.Recoverable = v
	}
	meta, _ := event["metadata"].(map[string]any)
	if meta != nil {
		out.WaitTime = cliStringField(meta, "waitTime")
		if v, ok := meta["orgAttributed"].(bool); ok {
			out.OrgAttributed = v
		}
		if v, ok := meta["isProUser"].(bool); ok {
			out.ProUser = v
		}
		out.PolicyGuidance = cliStringField(meta, "policyGuidance")
		out.UsageBasedEnabled = usageBasedAlreadyEnabled(out.PolicyGuidance)
	}
	return out
}

// IsAccountBlock reports whether this failure means the shared account quota is
// exhausted, rather than something local being wrong.
func (e CLIError) IsAccountBlock() bool { return IsCLIRateLimit(e.Type) }

func cliStringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}
