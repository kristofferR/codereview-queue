// Package dialect holds every text-format assumption crq makes about review
// bots: CodeRabbit's and Codex's completion phrases, rate-limit notices,
// findings markup, SHA conventions, and severity vocabulary. Each heuristic
// exists because a real bot message broke crq once; testdata/ pins them as a
// golden corpus. The package is pure text → structure: no I/O, no config
// access (markers are injected as struct fields), no GitHub types.
package dialect

import (
	"strings"
	"time"
)

// Finding is one actionable review item surfaced to agents. The JSON shape is
// part of crq's frozen external contract (llms.txt) — do not change the tags.
type Finding struct {
	ID        string    `json:"id"`
	Bot       string    `json:"bot"`
	Severity  string    `json:"severity"`
	Scale     string    `json:"scale,omitempty"`
	Category  string    `json:"category,omitempty"`
	Effort    string    `json:"effort,omitempty"`
	Path      string    `json:"path,omitempty"`
	Line      int       `json:"line,omitempty"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	ThreadID  string    `json:"thread_id,omitempty"`
	CommentID int64     `json:"comment_id,omitempty"`
	ReviewID  int64     `json:"review_id,omitempty"`
	Commit    string    `json:"commit,omitempty"`
	URL       string    `json:"url,omitempty"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// ListedFindings lists what a review's own text names, whether it was submitted
// as a review or written as a comment. One without a severity did not say.
func ListedFindings(login, body string) []Finding {
	if items := V3CommentReview(login, body).Findings; len(items) > 0 {
		return items
	}
	return SubmittedFindings(login, body, ReviewMeta{})
}

// SubmittedFindings lists what a submitted review says only in its own text.
func SubmittedFindings(login, body string, review ReviewMeta) []Finding {
	var items []Finding
	if login == CodeRabbitLogin {
		items = ParseCodeRabbitSubmittedFindings(body, review)
	} else if co, found := CoReviewerByName(login); found && login == co.Login && co.ReviewBodyFindings != nil {
		items = co.ReviewBodyFindings(body, review)
	}
	for i := range items {
		if items[i].Title == "" {
			items[i].Title = TitleOf(items[i].Body)
		}
	}
	return items
}

// ReviewMeta carries the fields of a submitted review that the body parsers
// attach to extracted findings. It exists so this package needs no GitHub
// wire types.
type ReviewMeta struct {
	ID          int64
	CommitID    string
	HTMLURL     string
	SubmittedAt time.Time
}

func IsActionableFinding(finding Finding) bool {
	title := CompactReviewBody(finding.Title)
	body := CompactReviewBody(finding.Body)
	if title == "" && body == "" {
		return false
	}
	text := strings.ToLower(title + "\n" + body)
	return !IsNonActionableText(text)
}
