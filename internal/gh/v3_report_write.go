package gh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const minimizeReportComment = `mutation MinimizeReportComment($id:ID!) {
  minimizeComment(input:{subjectId:$id,classifier:OUTDATED}) {
    minimizedComment { ... on IssueComment { id isMinimized } }
  }
}`

// A mutation with a non-replayable body also avoids a transport replay
// of a bodyless DELETE on a reused HTTP/2 connection.
const deleteReportComment = `mutation DeleteReportComment($id:ID!, $receipt:String!) {
  deleteIssueComment(input:{id:$id,clientMutationId:$receipt}) { clientMutationId }
}`

// All failures in this phase are known no-send outcomes, including a
// failed read. No write is retried on either side of the gateway.
func (g *GitHub) reportPreflight(ctx context.Context, op ReportOperation) (string, error) {
	var suiteID int64
	if op.Action == "rerun" {
		job, run, err := g.ResolveReportCheck(ctx, op.Repo, op.Head, op.CheckID, op.CheckName)
		if err != nil {
			return "", err
		}
		if job.ID != op.JobID || run.ID != op.RunID || run.RunAttempt != op.Attempt {
			return "", errReportChanged
		}
		suiteID = run.CheckSuiteID
	}
	node, err := g.verifyReport(ctx, op)
	if err != nil {
		return "", err
	}
	if op.Action == "rerun" {
		// The PR rollup can keep displaying a failed job after a sibling
		// has already triggered a newer attempt of the same run.
		run, err := g.GetActionsRun(ctx, op.Repo, op.RunID)
		if err != nil {
			return "", err
		}
		if run.HeadSHA != op.Head || run.RunAttempt != op.Attempt || run.CheckSuiteID != suiteID || !failedAction(run.Status, run.Conclusion) {
			return "", errReportChanged
		}
	}
	return node, nil
}

// ForwardReportOnce runs on the direct, authenticated gateway only. All
// GitHub routes are constructed from a verified repository and integer IDs.
func (g *GitHub) ForwardReportOnce(ctx context.Context, op ReportOperation) (ReportReceipt, error) {
	credential := g.authToken()
	if g.gatewayURL != "" || credential == "" || !op.Valid() {
		return ReportReceipt{}, &CommentRefusal{Status: http.StatusBadRequest, Local: true}
	}
	readCtx, cancel := context.WithTimeout(ctx, 55*time.Second)
	node, err := g.reportPreflight(readCtx, op)
	cancel()
	if err != nil || ctx.Err() != nil {
		var throttle *RateLimitError
		if errors.As(err, &throttle) {
			until := throttle.Until.UTC()
			if !until.After(time.Now()) {
				until = time.Now().UTC().Add(2 * time.Minute)
			}
			return ReportReceipt{}, &CommentRefusal{Status: http.StatusTooManyRequests, Local: true, RetryAt: until}
		}
		return ReportReceipt{}, &CommentRefusal{Status: http.StatusConflict, Local: true}
	}
	base := g.apiBase + "/repos/" + repoPath(op.Repo)
	method, address := http.MethodPost, ""
	var input any
	var deletion string
	switch op.Action {
	case "create", "update":
		address = fmt.Sprintf("%s/issues/%d/comments", base, op.PR)
		if op.Action == "update" {
			method, address = http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", base, op.SummaryID)
		}
		input = map[string]string{"body": op.SummaryBody}
	case "minimize":
		address = g.graphBase
		input = map[string]any{"query": minimizeReportComment, "variables": map[string]string{"id": node}}
	case "delete":
		address, deletion = g.graphBase, rand.Text()
		input = map[string]any{"query": deleteReportComment, "variables": map[string]string{"id": node, "receipt": deletion}}
	case "rerun":
		address = fmt.Sprintf("%s/actions/jobs/%d/rerun", base, op.JobID)
		input = map[string]bool{"enable_debug_logging": false}
	}
	payload, err := marshalBody(input)
	if err != nil {
		return ReportReceipt{}, &CommentRefusal{Status: http.StatusBadRequest, Local: true}
	}
	response, err := g.writeOnce(ctx, method, address, payload, credential)
	if err != nil {
		return ReportReceipt{}, err
	}
	receipt := op.receipt()
	switch op.Action {
	case "create", "update":
		var c struct {
			ID       int64
			Body     string
			IssueURL string `json:"issue_url"`
			User     struct{ Login, Type string }
		}
		expected := http.StatusCreated
		if op.Action == "update" {
			expected = http.StatusOK
		}
		issue := fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", op.Repo, op.PR)
		if response.Status == expected && json.Unmarshal(response.Body, &c) == nil && c.ID > 0 &&
			(op.Action == "create" || c.ID == op.SummaryID) && c.User.Type == "User" && strings.EqualFold(c.User.Login, op.Actor) &&
			strings.EqualFold(c.IssueURL, issue) && c.Body == op.SummaryBody {
			receipt.SummaryID = c.ID
			return receipt, nil
		}
	case "minimize", "delete":
		var out struct {
			Errors []json.RawMessage
			Data   struct {
				DeleteIssueComment struct{ ClientMutationID string }
				MinimizeComment    struct {
					MinimizedComment struct {
						ID          string
						IsMinimized bool
					}
				}
			}
		}
		if response.Status != http.StatusOK || json.Unmarshal(response.Body, &out) != nil || len(out.Errors) != 0 {
			break
		}
		minimized := out.Data.MinimizeComment.MinimizedComment
		if op.Action == "minimize" && minimized.ID == node && minimized.IsMinimized ||
			op.Action == "delete" && out.Data.DeleteIssueComment.ClientMutationID == deletion {
			return receipt, nil
		}
	case "rerun":
		reply := bytes.TrimSpace(response.Body)
		if response.Status == http.StatusCreated && (len(reply) == 0 || string(reply) == "{}") {
			return receipt, nil
		}
	}
	return ReportReceipt{}, ErrReportUnconfirmed
}
