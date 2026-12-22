package gh

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
)

const reportQuery = `query ReportWitness($owner:String!, $name:String!, $pr:Int!, $after:String, $rerun:Boolean!) {
  viewer { login }
  repository(owner:$owner, name:$name) {
    nameWithOwner isArchived viewerPermission
    pullRequest(number:$pr) {
      number state isDraft headRefOid updatedAt
      comments(first:50, after:$after) @skip(if:$rerun) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes { __typename id fullDatabaseId author { login __typename } body viewerDidAuthor isMinimized }
      }
      statusCheckRollup @include(if:$rerun) {
        commit { oid }
        contexts(first:50, after:$after) {
          totalCount pageInfo { hasNextPage endCursor }
          nodes { __typename ... on CheckRun { id name status conclusion checkSuite { app { slug } commit { oid } } } }
        }
      }
    }
  }
}`

type reportNodeData struct {
	ID             string
	Type           string `json:"__typename"`
	FullDatabaseID json.Number
	Author         struct {
		Login string
		Type  string `json:"__typename"`
	}
	Body                         *string
	ViewerDidAuthor, IsMinimized *bool
	Name, Status, Conclusion     string
	CheckSuite                   struct {
		App    struct{ Slug string }
		Commit struct{ OID string }
	}
}

type reportPage struct {
	TotalCount *int
	Nodes      []reportNodeData
	PageInfo   struct {
		HasNextPage *bool
		EndCursor   string
	}
}

type reportWitness struct {
	Viewer     struct{ Login string }
	Repository struct {
		NameWithOwner, ViewerPermission string
		IsArchived                      *bool
		PullRequest                     struct {
			Number            int
			State, HeadRefOID string
			IsDraft           *bool
			UpdatedAt         time.Time
			Comments          reportPage
			StatusCheckRollup struct {
				Commit   struct{ OID string }
				Contexts reportPage
			}
		}
	}
}

var errReportChanged = errors.New("stale or incomplete report evidence")

// Return a node ID only for an authenticated bot issue comment from this
// exact PR. No caller can provide a GraphQL mutation target directly.
func (g *GitHub) verifyReport(ctx context.Context, op ReportOperation) (string, error) {
	owner, name, _ := strings.Cut(op.Repo, "/")
	rerun := op.Action == "rerun"
	vars := map[string]any{"owner": owner, "name": name, "pr": op.PR, "rerun": rerun}
	var updated time.Time
	var summaryID int64
	var botNode string
	var checkFound bool
	seen := make(map[int64]bool)
	nodes := make(map[string]bool)
	cursors := make(map[string]bool)
	total, read := -1, 0
	for {
		var data reportWitness
		if err := g.GraphQL(ctx, reportQuery, vars, &data); err != nil {
			return "", err
		}
		repo := data.Repository
		pr := repo.PullRequest
		if !strings.EqualFold(data.Viewer.Login, op.Actor) || !strings.EqualFold(repo.NameWithOwner, op.Repo) ||
			repo.IsArchived == nil || *repo.IsArchived || repo.ViewerPermission != "ADMIN" ||
			pr.Number != op.PR || pr.HeadRefOID != op.Head || pr.IsDraft == nil ||
			// An existing summary and its archive also follow a closed PR.
			(op.Action == "create" || rerun) && pr.State != "OPEN" || op.Action != "update" && *pr.IsDraft ||
			pr.UpdatedAt.IsZero() || !updated.IsZero() && !updated.Equal(pr.UpdatedAt) {
			return "", errReportChanged
		}
		updated = pr.UpdatedAt
		page := pr.Comments
		if rerun {
			if pr.StatusCheckRollup.Commit.OID != op.Head {
				return "", errReportChanged
			}
			page = pr.StatusCheckRollup.Contexts
		}
		if page.TotalCount == nil || page.PageInfo.HasNextPage == nil || page.Nodes == nil || *page.TotalCount < 0 ||
			total != -1 && total != *page.TotalCount {
			return "", errReportChanged
		}
		total = *page.TotalCount
		read += len(page.Nodes)
		for _, c := range page.Nodes {
			if c.ID != "" {
				if nodes[c.ID] {
					return "", errReportChanged
				}
				nodes[c.ID] = true
			}
			if rerun {
				if c.Type == "StatusContext" {
					continue
				}
				if c.Type != "CheckRun" || c.ID == "" {
					return "", errReportChanged
				}
				if c.ID == op.CheckID || c.Name == op.CheckName && c.CheckSuite.App.Slug == "github-actions" {
					if checkFound || c.ID != op.CheckID || c.Name != op.CheckName || c.CheckSuite.App.Slug != "github-actions" ||
						c.CheckSuite.Commit.OID != op.Head || !failedAction(strings.ToLower(c.Status), strings.ToLower(c.Conclusion)) {
						return "", errReportChanged
					}
					checkFound = true
				}
				continue
			}
			id, err := c.FullDatabaseID.Int64()
			if err != nil || id <= 0 || seen[id] || c.Type != "IssueComment" || c.ID == "" || c.Body == nil || c.ViewerDidAuthor == nil || c.IsMinimized == nil {
				return "", errReportChanged
			}
			seen[id] = true
			if strings.Contains(*c.Body, summary.Marker) && (*c.ViewerDidAuthor || strings.EqualFold(c.Author.Login, op.Actor)) {
				expected := op.SummaryBody
				if op.Action == "update" {
					expected = op.PreviousBody
				}
				if id != op.SummaryID || summaryID != 0 || *c.IsMinimized || !*c.ViewerDidAuthor || c.Author.Type != "User" ||
					!strings.EqualFold(c.Author.Login, op.Actor) || *c.Body != expected {
					return "", errReportChanged
				}
				summaryID = id
			}
			if id == op.CommentID {
				login := strings.TrimSuffix(strings.ToLower(c.Author.Login), "[bot]") + "[bot]"
				if c.Author.Type != "Bot" || !strings.EqualFold(login, op.BotLogin) || *c.ViewerDidAuthor || *c.Body != op.BotBody ||
					*c.IsMinimized || !reportNode.MatchString(c.ID) {
					return "", errReportChanged
				}
				botNode = c.ID
			}
		}
		if !*page.PageInfo.HasNextPage {
			break
		}
		cursor := page.PageInfo.EndCursor
		if read >= total || len(page.Nodes) == 0 || cursor == "" || cursors[cursor] {
			return "", errReportChanged
		}
		cursors[cursor] = true
		vars["after"] = cursor
	}
	if read != total || rerun != checkFound || summaryID != op.SummaryID || op.CommentID != 0 && botNode == "" {
		return "", errReportChanged
	}
	return botNode, nil
}
