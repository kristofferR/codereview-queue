package report

import (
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
	// Offline snapshots support proposals only. The GitHub reader supplies
	// the authenticated viewer and actor types for operational previews.
	Verified bool `json:"-"`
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
	Action          string          `json:"action"` // create, update, unchanged or unavailable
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
			return Comment{}, fmt.Errorf("summary was edited, hidden, unowned or more than one matches")
		}
		found = c
	}
	if live.SummaryID != 0 && live.SummaryID != found.ID {
		return Comment{}, fmt.Errorf("recorded summary %d is missing or no longer matches", live.SummaryID)
	}
	return found, nil
}

// Plan only proposes cleanup once the full archive is visible on GitHub.
// A proposal alone never authorizes a write.
func Plan(s *v3.State, live Snapshot, now time.Time, adjust ...Adjust) (Proposal, error) {
	return PlanAs(s, live, now, "", adjust...)
}

// PlanAs includes an optional model attribution within the integrity check.
func PlanAs(s *v3.State, live Snapshot, now time.Time, attribution string, adjust ...Adjust) (Proposal, error) {
	note, err := summary.Note(attribution)
	if err != nil {
		return Proposal{}, err
	}
	d, err := decide(s, live.Repo, live.PR, now, adjust)
	if err != nil {
		return Proposal{}, err
	}
	if d.Pull.ObservationOnly {
		return Proposal{}, fmt.Errorf("no changes proposed without repository admin permission")
	}
	if d.Unverified || d.Pull.Closed || d.Pull.Draft || d.Pull.SkipReason != "" || d.Hold != "" || d.Pull.Target != live.Target {
		return Proposal{}, fmt.Errorf("need a verified, eligible open head")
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
	// A cleanup preview compares against the already-published attribution.
	// It has no new author and never needs to invent or remove a note.
	if live.Verified && attribution == "" && owned.ID != 0 {
		note, _, _ = summary.Parse(live.Key(), owned.Body)
	}
	job := s.Jobs[live.Key()]
	body, full := render(d, job, note, live.Verified)
	p := Proposal{Target: live.Target, Action: Create, Body: body, ArchiveComplete: full,
		RetryChecks: d.RetryChecks, RestackOnto: d.RestackOnto}
	if owned.ID != 0 {
		p.Action, p.SummaryID = Update, owned.ID
		if owned.Body == body {
			p.Action = "unchanged"
		} else {
			// An earlier cleanup may have left the summary as the only
			// published copy. Overflow cannot silently evict that evidence.
			_, old, _ := summary.Parse(live.Key(), owned.Body)
			_, next, ok := summary.Parse(live.Key(), body)
			if !ok || !summary.PreservesArchive(old, next) {
				return withoutComments(fmt.Errorf("update would remove previously archived review evidence"))
			}
		}
	}
	if p.Action != "unchanged" || !full {
		return p, nil
	}
	candidates := v3.CleanupCandidates(d, job, s.Policy)
	for _, c := range live.Comments {
		candidate, ok := candidates[c.ID]
		if !ok || c.ID == p.SummaryID || c.Minimized || live.Verified && !c.Bot {
			continue
		}
		if c.Body == candidate.Review.Body && strings.EqualFold(c.Author, candidate.Login) {
			p.Cleanup = append(p.Cleanup, Cleanup{CommentID: c.ID, Action: candidate.Action})
		}
	}
	return p, nil
}
