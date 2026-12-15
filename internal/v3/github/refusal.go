package github

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Read history only for a comment that could settle a live receipt. An
// edit timestamp alone says nothing about when the review ran.
const refusalEdits = `query RefusalEdits($id: ID!) {
  node(id: $id) {
    ... on IssueComment {
      fullDatabaseId
      userContentEdits(first: 25) {
        totalCount
        nodes { editedAt deletedAt editor { login __typename } diff }
      }
    }
  }
}`

type commentEdit struct {
	EditedAt, DeletedAt time.Time
	Editor              actor
	Diff                string
}

type editHistory struct {
	Node struct {
		FullDatabaseID   json.Number
		UserContentEdits connection[commentEdit]
	}
}

func (s snapshot) verifyRefusals(ctx context.Context, client Observer, reviews []v3.Review, pending []v3.Command, now time.Time) {
	for i := range reviews {
		r := &reviews[i]
		f := r.RefusedRun
		closed := f == nil && r.Result == "notice" && (s.State == "CLOSED" || s.State == "MERGED")
		if !closed && (f == nil || !r.Observed.After(r.CommentCreatedAt)) {
			continue
		}
		head := r.Head
		if f != nil {
			head = f.Head
		}
		for _, c := range pending {
			if c.Unconfirmed() {
				continue
			}
			cutoff := c.ReservedAt
			if c.Outcome.CreatedAt.After(cutoff) {
				cutoff = c.Outcome.CreatedAt
			}
			if c.Reviewer != r.Reviewer || c.Key() != r.Key() || c.Head != head ||
				r.CommentCreatedAt.Truncate(time.Second).After(cutoff) ||
				!r.Observed.Truncate(time.Second).After(cutoff) {
				continue
			}
			for _, m := range s.comments.Nodes {
				id, err := m.FullDatabaseID.Int64()
				if err != nil || id != r.CommentID || m.ID == "" {
					continue
				}
				if closed {
					if !dialect.V3ClosedFailure(m.Author.botLogin(), m.Body, r.Head) {
						break
					}
					cfg := c.ReviewerConfig
					cfg.Login = m.Author.botLogin()
					policy := v3.Policy{Reviewers: map[string]v3.Reviewer{r.Reviewer: cfg}}
					v, err := s.reviewActivity(DispatchView{Pull: v3.Pull{Target: r.Target}}, policy, cfg, time.Time{}, now)
					if err != nil || v.Running {
						break
					}
				}
				var data editHistory
				if err := client.GraphQL(ctx, refusalEdits, map[string]any{"id": m.ID}, &data); err != nil {
					// History is optional. Keep the authenticated cooldown and
					// leave the receipt pending until a later read can prove it.
					break
				}
				if closed {
					if run := data.canceledRun(m, head, cutoff); run != nil {
						r.RefusedRun, r.CommentCreatedAt = run, m.CreatedAt
						r.Notice = "Review canceled after the pull request closed."
					}
				} else {
					f.IntroducedAt = data.introduction(m, *f)
				}
				break
			}
			break
		}
	}
}

// For issue comments GitHub's diff is the entire text at that revision.
// Require an unbroken history back to creation, with the same authenticated
// author. Redactions and ambiguous ordering leave the receipt pending.
func (h editHistory) authenticated(m message) []commentEdit {
	edits := h.Node.UserContentEdits
	login := m.Author.botLogin()
	// GitHub can advance updatedAt after the body revision. Match the
	// actual edit time and bytes from the original PR read.
	latest := cmp.Or(m.LastEditedAt, m.UpdatedAt)
	if login == "" || h.Node.FullDatabaseID != m.FullDatabaseID || edits.TotalCount == nil ||
		*edits.TotalCount != len(edits.Nodes) || len(edits.Nodes) < 2 ||
		latest.After(m.UpdatedAt) || edits.Nodes[0].Diff != m.Body || !edits.Nodes[0].EditedAt.Equal(latest) ||
		!edits.Nodes[len(edits.Nodes)-1].EditedAt.Equal(m.CreatedAt) {
		return nil
	}
	for i, e := range edits.Nodes {
		if e.Diff == "" || e.Editor.botLogin() != login || !e.DeletedAt.IsZero() ||
			i > 0 && !e.EditedAt.Before(edits.Nodes[i-1].EditedAt) {
			return nil
		}
	}
	return edits.Nodes
}

// A cancellation omits the run ID. Require the immediately preceding
// revision to introduce exactly one new run after delivery on this head.
func (h editHistory) canceledRun(m message, head string, cutoff time.Time) *v3.RefusedRun {
	edits := h.authenticated(m)
	if len(edits) < 2 || !edits[1].EditedAt.Truncate(time.Second).After(cutoff) {
		return nil
	}
	id := dialect.V3ProcessingRun(m.Author.botLogin(), edits[1].Diff, head)
	if id == "" {
		return nil
	}
	for _, earlier := range edits[2:] {
		if !earlier.EditedAt.Before(cutoff.Truncate(time.Second)) || strings.Contains(earlier.Diff, id) {
			return nil
		}
	}
	return &v3.RefusedRun{ID: id, Head: head, IntroducedAt: edits[1].EditedAt}
}

func (h editHistory) introduction(m message, f v3.RefusedRun) time.Time {
	login := m.Author.botLogin()
	var first time.Time
	for _, e := range h.authenticated(m) {
		if strings.Contains(e.Diff, f.ID) {
			id, head := dialect.V3RefusedRun(login, e.Diff)
			if id != f.ID || head != f.Head {
				return time.Time{}
			}
			first = e.EditedAt
		}
	}
	if !first.After(m.CreatedAt) {
		return time.Time{}
	}
	return first
}
