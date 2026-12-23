package dialect

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Codzee wording, verified against testdata/v3/codzee-*. It reviews every
// push, and `@codzee review` asks for a full review, up to three times per
// pull request and once per 30 minutes on the same commit.
//
// The "Codzee review" check run carries the verdict. It passes with findings
// open when they are below the repository's merge gate, and a failure always
// means findings: a review Codzee could not finish or did not start is
// neutral. About ten findings open threads. The rest are listed only in the
// summary comment, where they link to the code instead of a thread.
const (
	CodzeeLogin     = "codzee-app[bot]"
	codzeeCheckName = "Codzee review"
	// CodzeeStatus is a legacy commit status that repeats the check's verdict.
	CodzeeStatus = "codzee-app"
	codzeeOpen   = "| ⏳ Open |" // one row per open finding
)

var (
	codzeeHeadRE   = regexp.MustCompile("(?m)^- \\*\\*Reviewed up to:\\*\\* \\[`[0-9a-f]+`\\]\\(https://github\\.com/[^\\s)]+/commits/([0-9a-f]{40})\\)$")
	codzeeThreadRE = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(codzeeOpen) + `.+#discussion_r\d+\) \|$`)
	codzeeRowRE    = regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(codzeeOpen) + ` ([^|\n]+) \| [^|\n]+ \| (.+) \| \[[^\]\n]+\]` +
		`\(https://github\.com/[^/\s]+/[^/\s]+/blob/[0-9a-f]{40}/([^\s#)]+)#L(\d+)(?:-L\d+)?\) \|$`)
	codzeeLabelRE  = regexp.MustCompile(`(?m)^(?:🔺|🔶|🟡) \*\*([^*\n]+)\*\* \| (Critical|Major|Minor)$`)
	codzeeRecentRE = regexp.MustCompile("^Codzee reviewed this commit \\(`[0-9a-f]+`\\) recently\\b")
)

// codzeeReview returns the open findings that have no thread. Only the check
// run can call a review clean.
func codzeeReview(body string) CommentReview {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	heads := codzeeHeadRE.FindAllStringSubmatch(body, 2)
	if !strings.HasPrefix(body, "## Codzee Review — ") || len(heads) != 1 {
		return CommentReview{}
	}
	rows := codzeeRowRE.FindAllStringSubmatch(body, -1)
	r := CommentReview{Head: heads[0][1]}
	r.Complete = len(rows)+len(codzeeThreadRE.FindAllString(body, -1)) == strings.Count(body, "\n"+codzeeOpen)
	for _, row := range rows {
		f := Finding{Severity: severityFromLabel(row[1]), Title: row[2], Path: row[3]}
		if path, err := url.PathUnescape(row[3]); err == nil {
			f.Path = path
		}
		f.Line, _ = strconv.Atoi(row[4])
		r.Findings = append(r.Findings, f)
	}
	if len(r.Findings) > 0 {
		r.Result = "findings"
	}
	return r
}

// codzeeLabels reads "🟡 **Bug** | Minor" above an inline finding, or the row
// of a finding that has no thread. Callers ask only for a text that carries
// one finding, since several would share it.
func codzeeLabels(body string) ReviewLabels {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	if m := codzeeLabelRE.FindStringSubmatch(body); m != nil {
		return ReviewLabels{Category: m[1], Severity: severityFromLabel(m[2]), Scale: m[2]}
	}
	if row := codzeeRowRE.FindStringSubmatch(body); row != nil {
		return ReviewLabels{Severity: severityFromLabel(row[1]), Scale: labelText(row[1])}
	}
	return ReviewLabels{}
}

func classifyCodzeeCheck(title, status, conclusion string) CheckVerdict {
	if !strings.EqualFold(status, "completed") {
		return CheckInProgress
	}
	switch strings.ToLower(conclusion) {
	case "success":
		switch {
		case title == "No issues found":
			return CheckDoneClean
		case title != "" && title[0] >= '1' && title[0] <= '9':
			return CheckDone // "3 findings · 1 major · not blocking (merge gate: Critical)"
		}
	case "failure":
		return CheckDone
	}
	// "Not reviewed: plan limit reached" can mean this repository's share of
	// the allowance or the whole account's, so it only speaks for this commit.
	return CheckFailed
}

func codzeeNotice(body string) (string, bool) {
	switch {
	case strings.HasPrefix(body, "<!-- codzee:review-limit -->\n**Codzee — your trial's reviewed pull requests are used up**"):
		return "Codzee's trial is used up. Choose a plan or change the policy.", true
	case strings.HasPrefix(body, "<!-- codzee:review-limit -->"):
		return "Codzee has used up this month's reviews for the repository or the account. Wait for the reset or change the policy.", false
	case codzeeRecentRE.MatchString(body):
		return "Codzee will not review the same commit again within 30 minutes. Push a change or ask again later.", false
	}
	return "", false
}
