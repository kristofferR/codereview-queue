package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// MergeOperation asks GitHub to merge one exact commit into one branch.
type MergeOperation struct {
	Repo   string
	PR     int
	Head   string
	Base   string
	Method string
}

// MergeReceipt identifies the merge GitHub accepted. It runs in the
// background, so acceptance does not say the pull request is merged.
type MergeReceipt struct {
	Request string
}

// MergeRefusal proves GitHub did not accept the merge. Reason is always our
// own wording, because GitHub's can quote names from the repository.
type MergeRefusal struct {
	Reason  string
	RetryAt time.Time
}

func (e *MergeRefusal) Error() string { return e.Reason }

// ErrMergeUnconfirmed means the pull request has to be read to know more.
var ErrMergeUnconfirmed = errors.New("merge request unconfirmed, read the pull request before another attempt")

var mergeRequest = regexp.MustCompile(`^[0-9A-Za-z-]{8,64}$`)

func (op MergeOperation) Valid() bool {
	return validReportRepo(op.Repo) && op.PR > 0 && reportHead.MatchString(op.Head) &&
		strings.TrimSpace(op.Base) != "" && len(op.Base) <= 255 &&
		(op.Method == "merge" || op.Method == "squash" || op.Method == "rebase")
}

const mergeQuery = `query MergeWitness($owner:String!, $name:String!, $pr:Int!) {
  repository(owner:$owner, name:$name) {
    nameWithOwner isArchived defaultBranchRef { name }
    mergeCommitAllowed squashMergeAllowed rebaseMergeAllowed
    pullRequest(number:$pr) {
      number state isDraft headRefOid baseRefName mergeable mergeStateStatus reviewDecision
      headRepository { nameWithOwner } stack { number }
    }
  }
}`

// mergePreflight is the last read before the merge. GitHub guards the head
// itself. Everything else that could have moved since the decision is checked
// here. GitHub lets an administrator merge past branch protection, so only a
// pull request it calls clean goes through.
func (g *GitHub) mergePreflight(ctx context.Context, op MergeOperation) error {
	owner, name, _ := strings.Cut(op.Repo, "/")
	var data struct {
		Repository struct {
			NameWithOwner                                              string
			IsArchived                                                 *bool
			DefaultBranchRef                                           struct{ Name string }
			MergeCommitAllowed, SquashMergeAllowed, RebaseMergeAllowed bool
			PullRequest                                                struct {
				Number                      int
				State                       string
				IsDraft                     *bool
				HeadRefOID, BaseRefName     string
				Mergeable, MergeStateStatus string
				ReviewDecision              *string
				HeadRepository              struct{ NameWithOwner string }
				Stack                       *struct{ Number int }
			}
		}
	}
	// A missing field must not read as "no stack" or "no review required".
	missing := "missing"
	data.Repository.PullRequest.ReviewDecision = &missing
	data.Repository.PullRequest.Stack = &struct{ Number int }{}
	if err := g.GraphQL(ctx, mergeQuery, map[string]any{"owner": owner, "name": name, "pr": op.PR}, &data); err != nil {
		return err
	}
	r := data.Repository
	p := r.PullRequest
	allowed := map[string]bool{"merge": r.MergeCommitAllowed, "squash": r.SquashMergeAllowed, "rebase": r.RebaseMergeAllowed}
	refuse := func(reason string) error { return &MergeRefusal{Reason: reason} }
	switch {
	case !strings.EqualFold(r.NameWithOwner, op.Repo) || r.IsArchived == nil || *r.IsArchived || p.Number != op.PR || p.IsDraft == nil:
		return refuse("GitHub did not return the expected pull request")
	case !allowed[op.Method]:
		return refuse("the repository does not allow the " + op.Method + " merge method")
	case p.State != "OPEN" || *p.IsDraft:
		return refuse("the pull request is no longer open and ready")
	case p.HeadRefOID != op.Head:
		return refuse("the pull request has a newer commit")
	case p.BaseRefName != op.Base || r.DefaultBranchRef.Name != op.Base || !strings.EqualFold(p.HeadRepository.NameWithOwner, op.Repo):
		return refuse("the pull request's branches changed")
	case p.Stack != nil:
		return refuse("the pull request is part of a stack")
	case p.ReviewDecision != nil && *p.ReviewDecision != "APPROVED":
		return refuse("GitHub requires reviewer approval")
	case p.Mergeable != "MERGEABLE" || p.MergeStateStatus != "CLEAN" && p.MergeStateStatus != "HAS_HOOKS":
		return refuse("GitHub does not report the pull request as clean")
	}
	return nil
}

// MergeOnce sends one merge request. It asks GitHub never to bypass a rule and
// never to use a merge queue, and it never repeats a request. Only a
// MergeRefusal proves GitHub did not accept it. After any other error it may
// still merge.
func (g *GitHub) MergeOnce(ctx context.Context, op MergeOperation) (MergeReceipt, error) {
	credential := g.authToken()
	if g.gatewayURL != "" || credential == "" || !op.Valid() {
		return MergeReceipt{}, &MergeRefusal{Reason: "invalid merge request"}
	}
	read, cancel := context.WithTimeout(ctx, 55*time.Second)
	err := g.mergePreflight(read, op)
	cancel()
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if refusal, ok := err.(*MergeRefusal); ok {
			return MergeReceipt{}, refusal
		}
		refusal := &MergeRefusal{Reason: "could not read the pull request before merging"}
		var throttle *RateLimitError
		if errors.As(err, &throttle) {
			refusal.RetryAt = throttle.Until.UTC()
		}
		return MergeReceipt{}, refusal
	}
	payload, err := json.Marshal(map[string]any{
		"sha": op.Head, "merge_method": op.Method, "merge_action": "direct_merge", "bypass_rules": false,
	})
	if err != nil {
		return MergeReceipt{}, &MergeRefusal{Reason: "invalid merge request"}
	}
	r, err := g.writeOnce(ctx, http.MethodPut, fmt.Sprintf("%s/repos/%s/pulls/%d/merge-async", g.apiBase, repoPath(op.Repo), op.PR), payload, credential)
	if refusal, ok := err.(*CommentRefusal); ok && refusal.Valid() {
		return MergeReceipt{}, &MergeRefusal{Reason: refusal.Error(), RetryAt: refusal.RetryAt}
	}
	if err != nil {
		return MergeReceipt{}, errors.Join(ErrMergeUnconfirmed, err)
	}
	var merge AsyncMerge
	readable := json.Unmarshal(r.Body, &merge) == nil && merge.Status == "pending" && mergeRequest.MatchString(merge.Details.UUID)
	same := merge.Details.ExpectedHeadSHA == op.Head && merge.Details.MergeAction == "direct_merge"
	switch {
	case r.Status == http.StatusAccepted && readable, r.Status == http.StatusConflict && readable && same:
		// A conflict names the request already pending. A direct merge of the
		// same commit is the one we want, perhaps an earlier one of our own.
		return MergeReceipt{Request: merge.Details.UUID}, nil
	case r.Status == http.StatusConflict:
		return MergeReceipt{}, &MergeRefusal{Reason: "another merge of this pull request is already under way"}
	case r.Status == http.StatusMethodNotAllowed:
		return MergeReceipt{}, &MergeRefusal{Reason: "GitHub refused the merge"}
	}
	// A 200 says the pull request is already merged or queued, by someone else.
	return MergeReceipt{}, ErrMergeUnconfirmed
}

// AsyncMerge is where a background merge stands. Status is pending, merged,
// enqueued or failed. Message is GitHub's own text, for local logs only.
type AsyncMerge struct {
	Status  string
	Details struct {
		UUID, SHA, Message string
		ExpectedHeadSHA    string `json:"expected_head_sha"`
		MergeAction        string `json:"merge_action"`
	}
}

// ReadAsyncMerge reads an accepted merge. GitHub forgets it after a day.
func (g *GitHub) ReadAsyncMerge(ctx context.Context, repo string, pr int, request string) (AsyncMerge, error) {
	var out AsyncMerge
	if !mergeRequest.MatchString(request) {
		return out, errors.New("invalid merge request ID")
	}
	err := g.request(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d/merge-async/%s", repoPath(repo), pr, request), nil, &out)
	return out, err
}
