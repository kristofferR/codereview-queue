package github

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

type ReportClient interface {
	Observer
	CheckReportGateway(context.Context) error
	ApplyReportOnce(context.Context, gh.ReportOperation) (gh.ReportReceipt, error)
	ResolveReportCheck(ctx context.Context, repo, head, checkID, checkName string) (gh.ActionsJob, gh.ActionsRun, error)
	GetActionsRun(ctx context.Context, repo string, runID int64) (gh.ActionsRun, error)
	FindAttemptJob(ctx context.Context, repo, head string, runID int64, attempt int, name string) (gh.ActionsJob, error)
}

const reportQuery = `query ReportComments($owner:String!, $name:String!, $number:Int!, $Comments:String) {
  viewer { login }
  repository(owner:$owner, name:$name) {
    nameWithOwner isArchived viewerPermission
    pullRequest(number:$number) {
      number headRefOid state isDraft updatedAt
      comments(first:100, after:$Comments) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes { fullDatabaseId author { login __typename } viewerDidAuthor body isMinimized }
      }
    }
  }
}`

type reportComment struct {
	FullDatabaseID               json.Number
	Author                       actor
	ViewerDidAuthor, IsMinimized *bool
	Body                         *string
}

// ReadReport only reads PR issue comments. Neither review bodies nor inline
// discussions can become mutation targets, even if they carry a marker.
func ReadReport(ctx context.Context, client Observer, target v3.Target) (report.Snapshot, error) {
	return readReport(ctx, client, target, false)
}

func readReport(ctx context.Context, client Observer, target v3.Target, recovery bool) (report.Snapshot, error) {
	if !v3.ValidRepo(target.Repo) || target.PR <= 0 || !objectID.MatchString(target.Head) {
		return report.Snapshot{}, errors.New("invalid report target")
	}
	owner, name, _ := strings.Cut(target.Repo, "/")
	vars := map[string]any{"owner": owner, "name": name, "number": target.PR}
	var all connection[reportComment]
	var updated time.Time
	var head, viewer string
	cursors := map[string]bool{}
	for vars["skipComments"] != true {
		var data struct {
			Viewer     struct{ Login string }
			Repository struct {
				NameWithOwner, ViewerPermission string
				IsArchived                      *bool
				PullRequest                     struct {
					Number            int
					HeadRefOID, State string
					IsDraft           *bool
					UpdatedAt         time.Time
					Comments          connection[reportComment]
				}
			}
		}
		if err := client.GraphQL(ctx, reportQuery, vars, &data); err != nil {
			return report.Snapshot{}, err
		}
		r := data.Repository
		p := r.PullRequest
		if strings.TrimSpace(data.Viewer.Login) == "" || !strings.EqualFold(r.NameWithOwner, target.Repo) ||
			p.Number != target.PR || p.UpdatedAt.IsZero() || !objectID.MatchString(p.HeadRefOID) {
			return report.Snapshot{}, errors.New("missing report identity or pull request metadata")
		}
		// A completed write can still be recognized after a push or closure.
		// A recovery snapshot can never be used for a new operation.
		if !recovery && (p.HeadRefOID != target.Head || p.State != "OPEN" || p.IsDraft == nil || *p.IsDraft ||
			r.IsArchived == nil || *r.IsArchived || r.ViewerPermission != "ADMIN") {
			return report.Snapshot{}, errors.New("report requires current open head and repository admin permission")
		}
		if viewer != "" && (viewer != data.Viewer.Login || !updated.Equal(p.UpdatedAt) || head != p.HeadRefOID) {
			return report.Snapshot{}, errors.New("report snapshot changed during pagination")
		}
		viewer, updated, head = data.Viewer.Login, p.UpdatedAt, p.HeadRefOID
		if err := collect(vars, "Comments", &all, p.Comments); err != nil {
			return report.Snapshot{}, err
		}
		if vars["skipComments"] != true {
			next := p.Comments.PageInfo.EndCursor
			if cursors[next] {
				return report.Snapshot{}, errors.New("repeated report comments cursor")
			}
			cursors[next] = true
		}
	}

	live := report.Snapshot{Target: target, Actor: viewer, Complete: true, Verified: !recovery}
	seen := map[int64]bool{}
	for _, c := range all.Nodes {
		id, err := c.FullDatabaseID.Int64()
		if err != nil || id <= 0 || seen[id] || c.ViewerDidAuthor == nil || c.Body == nil || c.IsMinimized == nil {
			return report.Snapshot{}, errors.New("incomplete or duplicate report comment")
		}
		seen[id] = true
		owned := c.Author.Type == "User" && strings.EqualFold(c.Author.Login, viewer)
		if owned != *c.ViewerDidAuthor {
			return report.Snapshot{}, errors.New("inconsistent comment ownership")
		}
		author := c.Author.Login
		bot := c.Author.botLogin()
		if bot != "" {
			author = bot
		}
		live.Comments = append(live.Comments, report.Comment{
			ID: id, Author: author, Body: *c.Body, Minimized: *c.IsMinimized, Owner: owned, Bot: bot != "",
		})
	}
	return live, nil
}
