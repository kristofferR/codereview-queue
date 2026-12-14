package report

import (
	"fmt"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Snapshot must describe a fresh, fully paginated issue-comment read for
// this PR. Inline review threads and review submissions are never candidates.
type Snapshot struct {
	v3.Target
	Actor     string    `json:"actor"` // authenticated GitHub login
	Complete  bool      `json:"complete"`
	Comments  []Comment `json:"comments"`
	SummaryID int64     `json:"summary_id,omitempty"` // prior receipt, when known
}

type Comment struct {
	ID     int64  `json:"id"`
	Author string `json:"author"`
	Body   string `json:"body"`
}

type Proposal struct {
	v3.Target
	Action          string          `json:"action"` // create, update or unchanged
	SummaryID       int64           `json:"summary_id,omitempty"`
	Body            string          `json:"body"`
	ArchiveComplete bool            `json:"archive_complete"`
	Cleanup         []Cleanup       `json:"cleanup,omitempty"`
	RetryChecks     []v3.RetryCheck `json:"retry_checks,omitempty"`
	RestackOnto     *v3.Target      `json:"restack_onto,omitempty"`
}

type Cleanup struct {
	CommentID int64  `json:"comment_id"`
	Action    string `json:"action"` // minimize or delete
}

// Plan only proposes cleanup once the full archive is visible on GitHub.
// A future executor must reacquire the snapshot and revalidate before each
// operation. A proposal alone never authorizes a write.
func Plan(s *v3.State, live Snapshot, now time.Time) (Proposal, error) {
	d, err := s.Why(live.Repo, live.PR, now)
	if err != nil {
		return Proposal{}, err
	}
	if d.Pull.ObservationOnly {
		return Proposal{}, fmt.Errorf("no changes proposed without repository admin permission")
	}
	if d.Unverified || d.Pull.Closed || d.Pull.Draft || d.Hold != "" || d.Pull.Target != live.Target || !live.Complete || strings.TrimSpace(live.Actor) == "" {
		return Proposal{}, fmt.Errorf("need a verified open head, posting identity and complete issue comments")
	}
	job := s.Jobs[live.Key()]
	body, full := render(d, job)
	p := Proposal{Target: live.Target, Action: "create", Body: body, ArchiveComplete: full,
		RetryChecks: d.RetryChecks, RestackOnto: d.RestackOnto}
	seen := map[int64]bool{}
	for _, c := range live.Comments {
		if c.ID <= 0 || seen[c.ID] {
			return Proposal{}, fmt.Errorf("invalid or duplicate issue comment id %d", c.ID)
		}
		seen[c.ID] = true
		if !strings.EqualFold(c.Author, live.Actor) || !strings.Contains(c.Body, marker) {
			continue
		}
		_, payload, ok := strings.Cut(c.Body, "\n")
		if !ok || c.Body != stamp(live.Key(), payload) || p.SummaryID != 0 {
			return Proposal{}, fmt.Errorf("summary was edited or more than one matches")
		}
		p.Action, p.SummaryID = "update", c.ID
		if c.Body == body {
			p.Action = "unchanged"
		}
	}
	if live.SummaryID != 0 && live.SummaryID != p.SummaryID {
		return Proposal{}, fmt.Errorf("recorded summary %d is missing or no longer matches", live.SummaryID)
	}
	if p.Action != "unchanged" || !full || d.Action != "done" || len(d.Findings) > 0 {
		return p, nil
	}
	latest := map[int64]*v3.Review{}
	current := map[int64]bool{}
	once := map[string]string{}
	for _, r := range d.Reviewers {
		if r.Once {
			once[r.Name] = r.AnsweredHead
		}
	}
	for i := range job.History {
		r := &job.History[i]
		// An archive cannot replace live evidence on the next GitHub read.
		// A bot may reuse an issue comment across heads. A once-per-PR
		// gate can also depend on a summary from a previous head.
		if r.Head == live.Head || r.Head == once[r.Reviewer] {
			current[r.CommentID] = true
		}
		if old := latest[r.CommentID]; old == nil || !r.Observed.Before(old.Observed) {
			latest[r.CommentID] = r
		}
	}
	for _, c := range live.Comments {
		r := latest[c.ID]
		if r == nil || c.ID == p.SummaryID || r.Body == "" || c.Body != r.Body || (r.Result != "clean" && r.Result != "findings") {
			continue
		}
		bot := s.Policy.Reviewers[r.Reviewer]
		if strings.EqualFold(c.Author, bot.Login) && strings.HasSuffix(strings.ToLower(c.Author), "[bot]") &&
			(bot.Cleanup == "minimize" || bot.Cleanup == "delete" && !current[c.ID]) {
			p.Cleanup = append(p.Cleanup, Cleanup{CommentID: c.ID, Action: bot.Cleanup})
		}
	}
	return p, nil
}
