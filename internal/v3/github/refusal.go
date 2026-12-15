package github

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// An edited countdown alone says nothing about when the review ran.
// Read history only for a reused comment that could settle a live receipt.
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

func (s snapshot) verifyRefusals(ctx context.Context, client Observer, reviews []v3.Review, pending []v3.Command) {
	for _, r := range reviews {
		f := r.RefusedRun
		if f == nil || !r.Observed.After(r.CommentCreatedAt) {
			continue
		}
		for _, c := range pending {
			if c.Unconfirmed() {
				continue
			}
			cutoff := c.ReservedAt
			if c.Outcome.CreatedAt.After(cutoff) {
				cutoff = c.Outcome.CreatedAt
			}
			if c.Reviewer != r.Reviewer || c.Key() != r.Key() || c.Head != f.Head ||
				r.CommentCreatedAt.Truncate(time.Second).After(cutoff) ||
				!r.Observed.Truncate(time.Second).After(cutoff) {
				continue
			}
			for _, m := range s.comments.Nodes {
				id, err := m.FullDatabaseID.Int64()
				if err != nil || id != r.CommentID || m.ID == "" {
					continue
				}
				var data editHistory
				if err := client.GraphQL(ctx, refusalEdits, map[string]any{"id": m.ID}, &data); err != nil {
					// History is optional. Keep the authenticated cooldown and
					// leave the receipt pending until a later read can prove it.
					break
				}
				f.IntroducedAt = data.introduction(m, *f)
				break
			}
			break
		}
	}
}

// For issue comments GitHub's diff is the entire text at that revision.
// Require an unbroken history back to creation, with the same authenticated
// author. A redaction, ambiguous order or any earlier use of the run ID
// outside a recognized refusal leaves the receipt pending.
func (h editHistory) introduction(m message, f v3.RefusedRun) time.Time {
	edits := h.Node.UserContentEdits
	login := m.Author.botLogin()
	if login == "" || h.Node.FullDatabaseID != m.FullDatabaseID || edits.TotalCount == nil ||
		*edits.TotalCount != len(edits.Nodes) || len(edits.Nodes) < 2 ||
		edits.Nodes[0].Diff != m.Body || !edits.Nodes[0].EditedAt.Equal(m.UpdatedAt) ||
		!edits.Nodes[len(edits.Nodes)-1].EditedAt.Equal(m.CreatedAt) {
		return time.Time{}
	}
	var first time.Time
	for i, e := range edits.Nodes {
		if e.Diff == "" || e.Editor.botLogin() != login || !e.DeletedAt.IsZero() ||
			i > 0 && !e.EditedAt.Before(edits.Nodes[i-1].EditedAt) {
			return time.Time{}
		}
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
