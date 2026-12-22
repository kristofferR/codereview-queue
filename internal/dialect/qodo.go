package dialect

import (
	"html"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Qodo wording, verified against testdata/v3/qodo-*. The hosted product runs
// as two GitHub apps: the paid one, and a free one for public repositories.
// Both review a pull request when it opens and re-review a push only if the
// repository turned that on. `/qodo-review` asks for a review at any time.
//
// Qodo submits no check run. Its verdict is one "Code Review by Qodo" issue
// comment, edited in place, which dates its latest run and links the commit
// that run covered. A finding is listed there and may also open an inline
// thread, so the summary is often the only record of it.
const (
	QodoLogin    = "qodo-code-review[bot]"
	QodoOSSLogin = "qodo-free-for-open-source-projects[bot]"
)

const (
	qodoHeading       = "<h3>Code Review by Qodo</h3>\n"
	qodoClean         = "\n<h3>Great, no issues found!</h3>\n"
	qodoCompactClean  = "No code issues found.\n"
	qodoHistory       = "<!-- qodo-previous-reviews:start -->"
	qodoBillingMarker = "<!-- qodo:billing-blocked -->"
)

var (
	qodoRunRE = regexp.MustCompile(`(?m)^Review updated until commit <a href="https://github\.com/[^/"\s]+/[^/"\s]+/commit/([0-9a-f]{40})">[0-9a-f]+</a>` +
		` · ([A-Z][a-z]{2} \d{1,2}, \d{4} \d{2}:\d{2} UTC) <code>([^<\n]+)</code>$`)
	qodoItemRE  = regexp.MustCompile(`(?m)^<summary> *(\d+)\. +(.+)</summary>$`)
	qodoPlaceRE = regexp.MustCompile(`<code>(?:\[|↗ )([^\[\]<>\s]+)\[R(\d+)(?:-\d+)?\]`)
	qodoCountRE = regexp.MustCompile(`<code>[^<\n]* \((\d+)\)</code>`)
	// The inline copy of a finding escapes the period after its number.
	qodoInlineRE = regexp.MustCompile(`(?m)^(?:<s>)?\d+\\\. +(.+)$`)
	htmlTagRE    = regexp.MustCompile(`<[^>]+>`)
)

func qodoReview(body string) CommentReview {
	body = strings.TrimLeft(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	// Earlier runs keep their own verdicts and commits below this marker.
	body, _, _ = strings.Cut(body, qodoHistory)
	compact := strings.HasPrefix(body, qodoCompactClean)
	runs := qodoRunRE.FindAllStringSubmatch(body, 2)
	if len(runs) != 1 || !compact && !strings.HasPrefix(body, qodoHeading) {
		return CommentReview{}
	}
	completed, err := time.Parse("Jan 2, 2006 15:04 MST", runs[0][2])
	if err != nil {
		return CommentReview{}
	}
	r := CommentReview{Head: runs[0][1], Completed: completed}
	switch runs[0][3] {
	case "🚀 Fast", "⚖️ Balanced", "🧠 Deep":
	case "⏭️ Skipped":
		// A skipped change still says "no issues found".
		r.Result = "unavailable"
		return r
	default:
		return CommentReview{}
	}
	items := qodoItemRE.FindAllStringSubmatchIndex(body, -1)
	r.Complete = true
	for i, at := range items {
		// Items are numbered from one. A gap is an item this cannot read.
		r.Complete = r.Complete && body[at[2]:at[3]] == strconv.Itoa(i+1)
		title := body[at[4]:at[5]]
		if strings.HasPrefix(title, "<s>") {
			continue // resolved, dismissed or outdated
		}
		end := len(body)
		if i+1 < len(items) {
			end = items[i+1][0]
		}
		f := Finding{Title: qodoTitle(title)}
		if place := qodoPlaceRE.FindStringSubmatch(body[at[1]:end]); place != nil {
			f.Path = place[1]
			f.Line, _ = strconv.Atoi(place[2])
		}
		r.Findings = append(r.Findings, f)
	}
	// Most layouts count the open findings by kind above the first image.
	header, _, _ := strings.Cut(body, "<img ")
	if counts := qodoCountRE.FindAllStringSubmatch(header, -1); counts != nil {
		open := 0
		for _, m := range counts {
			n, _ := strconv.Atoi(m[1])
			open += n
		}
		r.Complete = r.Complete && open == len(r.Findings)
	}
	switch {
	case len(r.Findings) > 0:
		r.Result = "findings"
	case r.Complete && (compact || len(items) > 0 || strings.Contains(body, qodoClean)):
		r.Result = "clean"
	default:
		return CommentReview{}
	}
	return r
}

// qodoTitle drops the labels after a title. Both copies of a finding use it.
func qodoTitle(line string) string {
	line, _, _ = strings.Cut(line, " <code>")
	return strings.TrimSpace(html.UnescapeString(htmlTagRE.ReplaceAllString(line, "")))
}

func qodoInlineTitle(body string) string {
	if m := qodoInlineRE.FindStringSubmatch(body); m != nil {
		return qodoTitle(m[1])
	}
	return ""
}

func qodoNotice(body string) (string, bool) {
	if strings.HasPrefix(body, qodoBillingMarker) {
		return "Qodo reviews are paused because its trial or subscription ended. Renew it or change the policy.", true
	}
	return "", false
}
