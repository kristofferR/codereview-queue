package dialect

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"
)

// Panto wording, verified against testdata/v3/panto-*. It reviews a pull
// request once, when it opens or when asked with `/review`, and does not
// return after a push.
//
// crq only observes it. The completion comment names its commit but reads the
// same whether or not the review also opened inline threads, so it never
// proves a clean result. Suggestions listed in it have no thread of their own.
const PantoLogin = "pantoaibot[bot]"

var (
	pantoHeadRE       = regexp.MustCompile(`^Reviewed up to commit:([0-9a-f]{40})\n`)
	pantoSuggestionRE = regexp.MustCompile(`(?s)<details open> <summary>(.*?)</summary>\n(.*?)</details>`)
	pantoPlaceRE      = regexp.MustCompile(`^(\S+), line:(\d+)`)
)

func pantoReview(body string) CommentReview {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	head := pantoHeadRE.FindStringSubmatch(body)
	if head == nil {
		return CommentReview{}
	}
	r := CommentReview{Head: head[1], Result: "findings"}
	for _, m := range pantoSuggestionRE.FindAllStringSubmatch(body, -1) {
		// The text leads. Headings further down belong to suggested code.
		first, _, _ := strings.Cut(strings.TrimSpace(m[2]), "\n")
		f := Finding{Title: cmp.Or(usableTitle(strings.TrimPrefix(first, "- ")), "Additional suggestion")}
		if place := pantoPlaceRE.FindStringSubmatch(strings.TrimSpace(m[1])); place != nil {
			f.Path = place[1]
			f.Line, _ = strconv.Atoi(place[2])
		}
		r.Findings = append(r.Findings, f)
	}
	if len(r.Findings) == 0 {
		return CommentReview{} // the comment never changes, so nothing to close
	}
	return r
}

func pantoNotice(body string) string {
	if strings.Contains(body, "Please comment `/review `") &&
		(strings.HasPrefix(body, "Do you want me to review this PR?") || strings.HasPrefix(body, "Auto review disabled due to large PR.")) {
		return "Panto did not start a review by itself. Comment `/review` to ask for one."
	}
	return ""
}
