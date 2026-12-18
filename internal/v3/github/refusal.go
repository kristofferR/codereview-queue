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

// A comment's edit timestamp alone says nothing about when a review ran.
const reviewEdits = `query ReviewEdits($id: ID!, $Edits: String) {
  node(id: $id) {
    ... on IssueComment {
      fullDatabaseId
      userContentEdits(first: 25, after: $Edits) {
        totalCount pageInfo { hasNextPage endCursor }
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

func readSummaryEdits(ctx context.Context, client Observer, m message) editHistory {
	var data editHistory
	data.Node.FullDatabaseID = m.FullDatabaseID
	vars := map[string]any{"id": m.ID}
	// Bound this optional proof to ten pages. A partial history can
	// never establish the first appearance of a run.
	for range 10 {
		var page editHistory
		if err := client.GraphQL(ctx, reviewEdits, vars, &page); err != nil ||
			page.Node.FullDatabaseID != m.FullDatabaseID ||
			collect(vars, "Edits", &data.Node.UserContentEdits, page.Node.UserContentEdits) != nil {
			break
		}
		if vars["skipEdits"] == true {
			return data
		}
	}
	return editHistory{}
}

// A fast review may start and finish between polls. Consult history only
// when the clean comment predates a request that it might answer.
func (s snapshot) verifySummaries(ctx context.Context, client Observer, reviews []v3.Review, opts ObservationOptions) {
	for i := range reviews {
		r := &reviews[i]
		if r.Result != "clean" || r.CommentID == 0 || r.Unbound || r.DatedSummary || !r.Observed.After(r.CommentCreatedAt) {
			continue
		}
		for _, m := range s.comments.Nodes {
			id, err := m.FullDatabaseID.Int64()
			if err != nil || id != r.CommentID || m.Author.botLogin() != dialect.CodeRabbitLogin || m.ID == "" {
				continue
			}
			cutoff, cached := opts.SummaryTiming(*r)
			r.SummaryStartedAt = cached
			if cutoff.IsZero() {
				break
			}
			data := readSummaryEdits(ctx, client, m)
			_, r.SummaryStartedAt = data.precedingRun(m, r.Head, cutoff, false)
			break
		}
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
				if err := client.GraphQL(ctx, reviewEdits, map[string]any{"id": m.ID}, &data); err != nil {
					// History is optional. Keep the authenticated cooldown and
					// leave the receipt pending until a later read can prove it.
					break
				}
				if closed {
					if id, start := data.precedingRun(m, head, cutoff, true); id != "" {
						r.RefusedRun = &v3.RefusedRun{ID: id, Head: head, IntroducedAt: start}
						r.CommentCreatedAt = m.CreatedAt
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

// A terminal comment can omit the run ID. Require the immediately preceding
// revision to introduce exactly one new run after delivery on this head.
func (h editHistory) precedingRun(m message, head string, cutoff time.Time, canceled bool) (string, time.Time) {
	edits := h.authenticated(m)
	if len(edits) < 2 || !edits[1].EditedAt.Truncate(time.Second).After(cutoff) {
		return "", time.Time{}
	}
	id := dialect.V3ProcessingRun(m.Author.botLogin(), edits[1].Diff, head)
	if id == "" {
		return "", time.Time{}
	}
	for _, earlier := range edits[2:] {
		// Unlike clean coverage, a cancellation may lack its own head
		// marker. Require a single intervening revision for that case.
		if canceled && !earlier.EditedAt.Before(cutoff.Truncate(time.Second)) || strings.Contains(earlier.Diff, id) {
			return "", time.Time{}
		}
	}
	return id, edits[1].EditedAt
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
