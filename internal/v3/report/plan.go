package report

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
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
	Change    *Change   `json:"change,omitempty"`     // absent when GitHub could not list it
	Closed    bool      `json:"closed,omitempty"`
	// Offline snapshots support proposals only. The GitHub reader supplies
	// the authenticated viewer and actor types for operational previews.
	Verified bool `json:"-"`
	// Auto plans what the writer publishes without asking anybody.
	Auto bool `json:"-"`
	// Behalf is the person named in the note above a model's text, or empty.
	Behalf string `json:"-"`
}

type Comment struct {
	ID        int64  `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	Minimized bool   `json:"minimized,omitempty"`
	Owner     bool   `json:"-"`
	Bot       bool   `json:"-"`
}

type Proposal struct {
	v3.Target
	Action      string          `json:"action"` // create, update, unchanged or unavailable
	SummaryID   int64           `json:"summary_id,omitempty"`
	Body        string          `json:"body"`
	View        string          `json:"-"` // see v3.ReportGrant
	Cleanup     []Cleanup       `json:"cleanup,omitempty"`
	RetryChecks []v3.RetryCheck `json:"retry_checks,omitempty"`
	RestackOnto *v3.Target      `json:"restack_onto,omitempty"`
}

type Cleanup struct {
	CommentID int64  `json:"comment_id"`
	Action    string `json:"action"` // minimize or delete
}

// ErrSummary means that someone else changed crq's comment. It stays as they
// left it.
var ErrSummary = errors.New("crq's comment was edited, hidden or removed")

// OwnedSummary fails closed on a hidden, altered, missing or ambiguous
// marker. A marker quoted by a different account never claims ownership.
func (live Snapshot) OwnedSummary() (Comment, error) {
	var found Comment
	if !live.Complete || strings.TrimSpace(live.Actor) == "" {
		return Comment{}, fmt.Errorf("need posting identity and complete issue comments")
	}
	seen := map[int64]bool{}
	for _, c := range live.Comments {
		if c.ID <= 0 || seen[c.ID] {
			return Comment{}, fmt.Errorf("invalid or duplicate issue comment id %d", c.ID)
		}
		seen[c.ID] = true
		if !strings.EqualFold(c.Author, live.Actor) || !strings.Contains(c.Body, marker) {
			continue
		}
		_, _, ok := summary.Parse(live.Key(), c.Body)
		if !ok || c.Minimized || live.Verified && !c.Owner || found.ID != 0 {
			return Comment{}, fmt.Errorf("%w, or more than one matches", ErrSummary)
		}
		found = c
	}
	if live.SummaryID != 0 && live.SummaryID != found.ID {
		return Comment{}, fmt.Errorf("%w, comment %d no longer matches", ErrSummary, live.SummaryID)
	}
	return found, nil
}

// Plan only proposes cleanup of a comment whose text is already published in
// the archive. A proposal alone never authorizes a write.
func Plan(s *v3.State, live Snapshot, now time.Time) (Proposal, error) {
	d, err := s.Why(live.Repo, live.PR, now)
	if err != nil {
		return Proposal{}, err
	}
	if d.Pull.ObservationOnly {
		return Proposal{}, fmt.Errorf("no changes proposed without repository admin permission")
	}
	job := s.Jobs[live.Key()]
	if job.Unverified || d.Pull.Target != live.Target || d.Pull.Closed != live.Closed {
		return Proposal{}, fmt.Errorf("need a verified head that matches GitHub")
	}
	// An edited or missing archive prevents every comment action. A
	// workflow rerun has its own witnesses and needs no comment access.
	withoutComments := func(err error) (Proposal, error) {
		if live.Verified && live.Complete && live.Actor != "" && len(d.RetryChecks) > 0 {
			return Proposal{Target: live.Target, Action: Unavailable, RetryChecks: d.RetryChecks}, nil
		}
		return Proposal{}, err
	}
	owned, err := live.OwnedSummary()
	if err != nil {
		return withoutComments(err)
	}
	// Render around the published archive. An earlier cleanup may have left
	// it as the only public copy of a comment.
	_, old, _ := summary.Parse(live.Key(), owned.Body)
	archived, ok := summary.Blocks(old)
	if !ok {
		return withoutComments(fmt.Errorf("published archive is unreadable"))
	}
	if owned.ID == 0 && (d.Pull.Closed || d.Pull.Draft || d.Pull.SkipReason != "") {
		return withoutComments(fmt.Errorf("a new report needs an eligible open pull request"))
	}
	// The journal can lag behind an edited or deleted comment. Only archive
	// and clean up what is on GitHub right now.
	candidates, fold := s.CleanupCandidates(d), map[int64]v3.CleanupCandidate{}
	if live.Auto {
		candidates = automatic(s, d)
	}
	for _, c := range live.Comments {
		candidate, ok := candidates[c.ID]
		if ok && c.ID != owned.ID && !c.Minimized && (c.Bot || !live.Verified) &&
			c.Body == candidate.Review.Body && strings.EqualFold(c.Author, candidate.Login) {
			fold[c.ID] = candidate
		}
	}
	body := render(s, d, live, archived, fold)
	p := Proposal{Target: live.Target, Action: Create, Body: body, View: BodyDigest(preview(s, d, live.Behalf)), RetryChecks: d.RetryChecks, RestackOnto: d.RestackOnto}
	if owned.ID != 0 {
		p.Action, p.SummaryID = Update, owned.ID
	}
	if owned.Body != body {
		return p, nil
	}
	p.Action = Unchanged
	for _, c := range live.Comments {
		if candidate, ok := fold[c.ID]; ok && summary.HasArchive(old, c.Body) {
			p.Cleanup = append(p.Cleanup, Cleanup{CommentID: c.ID, Action: candidate.Action})
		}
	}
	return p, nil
}
