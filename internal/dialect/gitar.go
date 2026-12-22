package dialect

import (
	"html"
	"regexp"
	"strings"
)

// Gitar wording, verified against testdata/v3/gitar-*. It reviews every push
// to an allowlisted repository. Findings open inline threads.
//
// crq only observes it. The "Gitar" check passes once processing ends,
// whether or not there are findings or even a review, and the dashboard
// comment's verdict names no commit. The one commit-bound verdict is the
// approving review it submits where the repository enables auto-approve.
const (
	GitarLogin     = "gitar-bot[bot]"
	gitarCheckName = "Gitar"
)

var gitarTitleRE = regexp.MustCompile(`(?m)^<summary>[^<\n]*<b>([^<\n]+:)</b> (.+)</summary>$`)

// gitarTitle reads the collapsed heading. The bold text below it belongs to
// the suggested fix.
func gitarTitle(body string) string {
	if m := gitarTitleRE.FindStringSubmatch(body); m != nil {
		return html.UnescapeString(m[1] + " " + m[2])
	}
	return ""
}

func gitarNotice(body string) (string, bool) {
	switch {
	case strings.HasPrefix(body, "> [!IMPORTANT]\n> You are using the Gitar free plan."):
		return "The Gitar free plan includes no code review. Apply for its open source plan or change the policy.", true
	case strings.HasPrefix(body, "Monthly PR review limit reached for this author,"):
		return "Gitar's monthly review limit is used up for this pull request author. Wait for the reset or change the policy.", false
	case strings.HasPrefix(body, "> [!NOTE]\n> Automatic reviews are paused because your team has used its included automatic processing"):
		return "Gitar has paused automatic reviews for this billing period. Comment `gitar review` to ask for one.", false
	}
	return "", false
}
