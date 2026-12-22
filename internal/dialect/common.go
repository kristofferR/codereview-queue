package dialect

import (
	"regexp"
	"strings"
)

const (
	SeverityCritical  = "critical"
	SeverityMajor     = "major"
	SeverityPotential = "potential"
	SeverityMinor     = "minor"
	SeverityUnknown   = "unknown"
)

var (
	boldTitleRE = regexp.MustCompile(`(?m)^\*\*([^*\n]+)\*\*`)
	// CodeRabbit opens a finding with its labels, also in bold:
	// "**<icon> Minor** · **Functional Correctness** · **Quick win**".
	crLabelsRE    = regexp.MustCompile(`(?m)^\*\*<picture>[^\n]*</picture> [A-Z][a-z]+\*\* · .*$`)
	crCommentRE   = regexp.MustCompile(`<!--\s*cr-comment:v1:([a-f0-9]+)\s*-->`)
	htmlCommentRE = regexp.MustCompile(`(?s)<!--.*?-->`)
	rootFileRE    = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
)

func SeverityOf(text string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "critical"), strings.Contains(lower, "🔴"):
		return SeverityCritical
	case strings.Contains(lower, "major"), strings.Contains(lower, "high"), strings.Contains(lower, "🟠"):
		return SeverityMajor
	case strings.Contains(lower, "potential issue"), strings.Contains(lower, "medium"), strings.Contains(lower, "🟡"):
		return SeverityPotential
	case strings.Contains(lower, "nitpick"), strings.Contains(lower, "minor"), strings.Contains(lower, "low"), strings.Contains(lower, "🔵"):
		return SeverityMinor
	default:
		return SeverityUnknown
	}
}

// SeverityFor prefers the reviewer's structured scale, then falls back to the
// generic vocabulary for formats without one.
func SeverityFor(bot, text string) string {
	if labels := ReviewLabelsFor(bot, text); labels.Severity != "" {
		return labels.Severity
	}
	return SeverityOf(text)
}

// FloorSeverity raises sev to at least floor by rank ("unknown" ranks lowest),
// so callers never compare severity literals themselves.
func FloorSeverity(sev, floor string) string {
	if RankSeverity(sev) < RankSeverity(floor) {
		return floor
	}
	return sev
}

func RankSeverity(sev string) int {
	switch sev {
	case SeverityCritical:
		return 5
	case SeverityMajor:
		return 4
	case SeverityPotential:
		return 3
	case SeverityMinor:
		return 2
	default:
		return 1
	}
}

func TitleOf(body string) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		line = strings.Trim(line, "#*_` ")
		if line != "" && !strings.HasPrefix(line, "<details") && !strings.HasPrefix(line, "</") {
			if len(line) > 180 {
				line = line[:180]
			}
			return line
		}
	}
	return "Review finding"
}

func TitleFromDetailedBlock(body string) string {
	if match := boldTitleRE.FindStringSubmatch(crLabelsRE.ReplaceAllString(body, "")); match != nil {
		return strings.TrimSpace(match[1])
	}
	return ""
}

func StripMarkdownQuote(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, " \t")
		// CodeRabbit nests review-body sections (outside-diff-range,
		// duplicates, nitpicks) several blockquote levels deep — strip
		// every leading quote marker, not just the first.
		for strings.HasPrefix(line, ">") {
			line = strings.TrimPrefix(line, ">")
			line = strings.TrimPrefix(line, " ")
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

func CompactReviewBody(body string) string {
	body = crCommentRE.ReplaceAllString(body, "")
	body = htmlCommentRE.ReplaceAllString(body, "")
	body = strings.ReplaceAll(body, "\r\n", "\n")
	lines := strings.Split(body, "\n")
	var out []string
	skipFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			skipFence = !skipFence
			continue
		}
		if skipFence || strings.HasPrefix(trimmed, "<details") || strings.HasPrefix(trimmed, "</details") ||
			strings.HasPrefix(trimmed, "<summary") || strings.HasPrefix(trimmed, "</summary") ||
			strings.HasPrefix(trimmed, "<blockquote") || strings.HasPrefix(trimmed, "</blockquote") {
			continue
		}
		isRule := len(trimmed) >= 3 && strings.Trim(trimmed, "-_* ") == ""
		if trimmed != "" && !isRule {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, "\n")
}

func LooksLikePath(summary string) bool {
	summary = strings.TrimSpace(summary)
	if summary == "" || strings.Contains(summary, " ") {
		return false
	}
	if strings.Contains(summary, "/") || strings.Contains(summary, ".") {
		return true
	}
	// Root-level files often have neither a slash nor a dot (Dockerfile, Makefile,
	// LICENSE). In a "<file> (N)" detail summary a single filename-safe token is a
	// file, so accept it rather than dropping its findings.
	return rootFileRE.MatchString(summary)
}

func IsNonActionableText(text string) bool {
	if IsCodexNoActionReviewCompletion(text) || IsCodexUsageLimit(text) || IsCodexReviewError(text) ||
		IsCodexEnvironmentNotice(text) || IsCodexReviewSummary(text) {
		return true
	}
	text = NormalizeReviewText(text)
	// CodeRabbit appends an "Also applies to: <lines>" trailer to REAL finding
	// bodies listing other affected locations — a substring match on it silently
	// dropped four genuine findings in one review. Only a comment that IS the
	// trailer (an ack pointing at an already-reported location) is noise.
	if strings.HasPrefix(strings.TrimSpace(text), "also applies to:") {
		return true
	}
	nonActionable := []string{
		"lgtm",
		"no issue here",
		"incorrect or invalid review comment",
		"likely an incorrect or invalid review comment",
		"version claim",
		"both referenced files exist",
		"good regression test",
		"already fixed",
		"now fixed",
		"no further action is needed",
		"confirm intended ux",
		"worth confirming",
		"skipped: comment is from another github bot",
	}
	for _, phrase := range nonActionable {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func IsNoActionReviewCompletion(text string) bool {
	text = NormalizeReviewText(text)
	return strings.Contains(text, "no actionable comments were generated in the recent review") ||
		IsCodexNoActionReviewCompletion(text)
}

func NormalizeReviewText(text string) string {
	return strings.NewReplacer("’", "'", "‘", "'").Replace(strings.ToLower(text))
}

func ShortOID(oid string) string {
	if len(oid) >= 9 {
		return oid[:9]
	}
	return oid
}

func NormalizeBotName(login string) string {
	return strings.TrimSuffix(login, "[bot]")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
