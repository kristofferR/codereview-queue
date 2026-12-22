package github

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

// DispatchView contains transient command evidence. The raw issue comments
// must not be persisted, or confused with a reviewer answering the request.
type DispatchView struct {
	v3.Pull
	Viewer      string
	CommittedAt time.Time
	Comments    []DispatchComment
	Reviews     []v3.Review
	Active      bool
	Running     bool
	AnsweredAt  time.Time
	FailedAt    time.Time
}

type DispatchComment struct {
	gh.IssueComment
	Owner, Collaborator, Bot, Edited bool
}

const receiptQuery = `query RecoverReviewCommand($owner:String!, $name:String!, $number:Int!, $Comments:String) {
  viewer { login }
  repository(owner:$owner, name:$name) {
    nameWithOwner
    pullRequest(number:$number) {
      number updatedAt
      comments(first:100, after:$Comments) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes { fullDatabaseId author { login __typename } viewerDidAuthor body createdAt updatedAt lastEditedAt }
      }
    }
  }
}`

// ReceiptComments deliberately has no dependency on the PR's current
// head, review or CI state. The exact receipt marker names the old head.
func ReceiptComments(ctx context.Context, client Observer, target v3.Target, actor string) ([]DispatchComment, error) {
	owner, name, _ := strings.Cut(target.Repo, "/")
	vars := map[string]any{"owner": owner, "name": name, "number": target.PR}
	var comments connection[message]
	var viewer string
	var updated time.Time
	for {
		var result struct {
			Viewer     struct{ Login string }
			Repository struct {
				NameWithOwner string
				PullRequest   struct {
					Number    int
					UpdatedAt time.Time
					Comments  connection[message]
				}
			}
		}
		if err := client.GraphQL(ctx, receiptQuery, vars, &result); err != nil {
			return nil, err
		}
		p := result.Repository.PullRequest
		if !strings.EqualFold(result.Repository.NameWithOwner, target.Repo) || p.Number != target.PR || p.UpdatedAt.IsZero() ||
			result.Viewer.Login == "" || actor != "" && !strings.EqualFold(actor, result.Viewer.Login) ||
			viewer != "" && (viewer != result.Viewer.Login || !updated.Equal(p.UpdatedAt)) {
			return nil, errors.New("mismatched receipt target, viewer or comment snapshot")
		}
		viewer, updated = result.Viewer.Login, p.UpdatedAt
		if err := collect(vars, "Comments", &comments, p.Comments); err != nil {
			return nil, err
		}
		if vars["skipComments"] == true {
			return dispatchComments(comments.Nodes, viewer, time.Now().UTC())
		}
	}
}

func dispatchComments(rows []message, viewer string, now time.Time) ([]DispatchComment, error) {
	out := make([]DispatchComment, 0, len(rows))
	ids := make(map[int64]bool, len(rows))
	for _, c := range rows {
		id, err := c.FullDatabaseID.Int64()
		if err != nil || id < 1 || ids[id] || c.CreatedAt.IsZero() || c.UpdatedAt.Before(c.CreatedAt) || c.UpdatedAt.After(now) {
			return nil, errors.New("unverifiable issue comment")
		}
		ids[id] = true
		item := DispatchComment{Edited: !c.LastEditedAt.IsZero() || c.UpdatedAt.After(c.CreatedAt), IssueComment: gh.IssueComment{
			ID: id, Body: c.Body, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, URL: c.URL,
		}}
		item.User.Login = c.Author.Login
		if login := c.Author.botLogin(); login != "" {
			item.User.Login, item.Bot = login, true
		} else if c.Author.Type == "User" && c.Author.Login != "" {
			item.Owner = c.ViewerDidAuthor && strings.EqualFold(c.Author.Login, viewer)
			switch c.AuthorAssociation {
			case "OWNER", "MEMBER", "COLLABORATOR":
				item.Collaborator = true
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// ReadDispatch uses the same fully paged observation as intake. A reviewer
// can have engaged with this head even without a classifiable clean answer.
// This suppresses another trigger, but never makes the PR ready. A check that
// only says the account could not review stops counting at accountBack.
func ReadDispatch(ctx context.Context, client Observer, offer v3.Offer, confirmationAfter, accountBack time.Time, skip func(author, body string, labels []string) string) (DispatchView, error) {
	s, err := read(ctx, client, offer.Repo, offer.PR, false, false)
	if err != nil {
		return DispatchView{}, err
	}
	if s.viewer == "" || len(s.Commits.Nodes) != 1 || s.Commits.Nodes[0].Commit.OID != s.HeadRefOID ||
		s.Commits.Nodes[0].Commit.CommittedDate.IsZero() {
		return DispatchView{}, errors.New("missing viewer or head commit witness")
	}
	cfg := offer.ReviewerConfig
	policy := v3.Policy{Reviewers: map[string]v3.Reviewer{offer.Reviewer: cfg}}
	now := time.Now().UTC()
	p, reviews, err := s.observe(offer.Repo, policy, now, skip)
	if err != nil {
		return DispatchView{}, err
	}
	v := DispatchView{Pull: p, Viewer: s.viewer, CommittedAt: s.Commits.Nodes[0].Commit.CommittedDate, Reviews: reviews}
	v.Comments, err = dispatchComments(s.comments.Nodes, v.Viewer, now)
	if err != nil {
		return DispatchView{}, err
	}
	for _, c := range v.Comments {
		v.Active = v.Active || c.Bot && c.User.Login == cfg.Login
	}
	return s.reviewActivity(v, policy, cfg, confirmationAfter, accountBack, now)
}

// A pending review, app check or legacy status can veto both a new
// command and the retirement of an old one. Neither grants an answer.
func (s snapshot) reviewActivity(v DispatchView, policy v3.Policy, cfg v3.Reviewer, confirmationAfter, accountBack, now time.Time) (DispatchView, error) {
	p := v.Pull
	for _, r := range s.reviews.Nodes {
		if r.Author.botLogin() != cfg.Login {
			continue
		}
		v.Active = true
		if r.Commit.OID == p.Head && r.State != "DISMISSED" {
			switch r.State {
			case "PENDING":
				v.Running = true
			case "APPROVED", "COMMENTED", "CHANGES_REQUESTED":
				if r.SubmittedAt.IsZero() || r.SubmittedAt.After(now) {
					return DispatchView{}, errors.New("unverifiable review submission time")
				}
				if r.SubmittedAt.After(v.AnsweredAt) {
					v.AnsweredAt = r.SubmittedAt
				}
			default:
				return DispatchView{}, errors.New("unknown reviewer state")
			}
		}
	}
	for _, c := range s.checks.Nodes {
		if c.Type == "StatusContext" {
			// Legacy contexts have no authenticated app. A pending context
			// can conservatively suppress a duplicate but never certify work.
			if cfg.Login == dialect.CodeRabbitLogin && dialect.IsCodeRabbitCheck("", c.Context) && c.State == "PENDING" {
				v.Running = true
			}
			continue
		}
		run := c.run()
		if run.App.Slug == "" || !catalog.ReviewerCheck(policy, run) {
			continue
		}
		owned := catalog.CheckOwner(policy, run) != ""
		if !owned && run.Status == "completed" && run.Conclusion == "skipped" {
			// CodeRabbit emits an app status on every push even when
			// automatic reviews are disabled. Refusals arrive separately.
			continue
		}
		v.Active = true
		verdict := dialect.V3Check(cfg.Login, run.Name, run.Output.Title, run.Output.Summary, run.Status, run.Conclusion)
		previous := owned && !c.StartedAt.IsZero() && !c.StartedAt.After(confirmationAfter)
		switch {
		case verdict == dialect.CheckAuxiliary,
			verdict == dialect.CheckUnable && !run.CompletedAt.IsZero() && !run.CompletedAt.After(accountBack):
			continue
		case verdict == dialect.CheckInProgress:
			// Known earlier checks remain in Reviews. Compare each with
			// the start of the previous pass's terminal evidence there.
			if !previous {
				v.Running = true
			}
		case previous && run.Status == "completed":
			continue
		case owned && verdict == dialect.CheckFailed && catalog.FailedCheck(run):
			if run.CompletedAt.After(now) {
				return DispatchView{}, errors.New("unverifiable reviewer check time")
			}
			if run.CompletedAt.After(v.FailedAt) {
				v.FailedAt = run.CompletedAt
			}
		default:
			if run.CompletedAt.IsZero() || run.CompletedAt.Before(run.StartedAt) || run.CompletedAt.After(now) {
				return DispatchView{}, errors.New("unverifiable reviewer check completion")
			}
			if run.CompletedAt.After(v.AnsweredAt) {
				v.AnsweredAt = run.CompletedAt
			}
		}
	}
	// GitHub can return runs in either order. Only a strictly newer
	// failure supersedes an answer. Live runs always veto a trigger.
	if v.FailedAt.After(v.AnsweredAt) {
		v.AnsweredAt = time.Time{}
	}
	return v, nil
}
