package github

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type Observer interface {
	GraphQL(context.Context, string, map[string]any, any) error
}

var objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// Most PRs need one query. Continue only connections that have more pages.
// PullRequest.statusCheckRollup is scoped to the head and includes both check
// runs and legacy commit statuses, including their paginated tails.
const queryStart = `query Observe($owner:String!, $name:String!, $number:Int!,
  $Labels:String, $Reviews:String, $Comments:String, $Threads:String, $Checks:String,
  $skipLabels:Boolean = false, $skipReviews:Boolean = false, $skipComments:Boolean = false,
  $skipThreads:Boolean = false, $skipChecks:Boolean = false) {
  viewer { login }
  repository(owner:$owner, name:$name) {
    databaseId nameWithOwner visibility stargazerCount isArchived viewerPermission defaultBranchRef { name } licenseInfo { spdxId }
    pullRequest(number:$number) {`

// GitHub cannot always count a huge diff. Both of these are only read on the
// first page, and each is left out once it failed to.
const sizeFields = `
      changedFiles additions deletions`

const diffFields = `
      changedFiles
      files(first:100) {
        totalCount pageInfo { hasNextPage }
        nodes { path changeType }
      }`

const queryBody = `
      number headRefOid headRefName baseRefOid baseRefName state title body isDraft createdAt updatedAt
      baseRef { target { oid } }
      headRepository { nameWithOwner }
      commits(last:1) { nodes { commit { oid committedDate } } }
      mergeable mergeStateStatus reviewDecision author { login __typename } stack { number baseRefName }
      labels(first:100, after:$Labels) @skip(if:$skipLabels) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes { name }
      }
      reviews(first:100, after:$Reviews) @skip(if:$skipReviews) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes { fullDatabaseId author { login __typename } body url state submittedAt commit { oid } }
      }
      comments(first:100, after:$Comments) @skip(if:$skipComments) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes { id fullDatabaseId author { login __typename } viewerDidAuthor authorAssociation body url createdAt updatedAt lastEditedAt }
      }
      reviewThreads(first:100, after:$Threads) @skip(if:$skipThreads) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes {
          id isResolved isOutdated
          comments(first:1) {
            nodes { author { login __typename } body url path line originalLine createdAt originalCommit { oid } pullRequestReview { fullDatabaseId commit { oid } } }
          }
          latest:comments(last:2) {
            nodes { author { login __typename } viewerDidAuthor body url createdAt }
          }
        }
      }
      statusCheckRollup @skip(if:$skipChecks) {
        commit { oid }
        contexts(first:100, after:$Checks) {
          totalCount pageInfo { hasNextPage endCursor }
          nodes {
            __typename
            ... on CheckRun {
              id name title summary status conclusion url startedAt completedAt
              checkSuite { app { slug } createdAt commit { oid } }
            }
            ... on StatusContext { context state targetUrl }
          }
        }
      }
    }
  }
}`

type actor struct {
	Login string
	Type  string `json:"__typename"`
}

type oid struct{ OID string }

type message struct {
	ID                     string
	FullDatabaseID         json.Number
	Author                 actor
	ViewerDidAuthor        bool
	AuthorAssociation      string
	Body, URL              string
	Path                   string
	Line, OriginalLine     int
	CreatedAt, UpdatedAt   time.Time
	LastEditedAt           time.Time
	State                  string
	SubmittedAt            time.Time
	Commit, OriginalCommit oid
	PullRequestReview      struct {
		FullDatabaseID json.Number
		Commit         oid
	}
}

type thread struct {
	ID                     string
	IsResolved, IsOutdated bool
	Comments, Latest       struct{ Nodes []message }
}

type check struct {
	Type                                          string `json:"__typename"`
	ID                                            string
	Name, Title, Summary, Status, Conclusion, URL string
	StartedAt, CompletedAt                        time.Time
	CheckSuite                                    struct {
		App       struct{ Slug string }
		CreatedAt time.Time
		Commit    oid
	}
	Context, State, TargetURL string
}

type connection[T any] struct {
	Nodes      []T
	TotalCount *int
	PageInfo   *struct {
		HasNextPage *bool
		EndCursor   string
	}
}

type label struct{ Name string }
type stack struct {
	Number      int
	BaseRefName string
}
type commits struct {
	Nodes []struct {
		Commit struct {
			OID           string
			CommittedDate time.Time
		}
	}
}
type rollup struct {
	Commit   oid
	Contexts connection[check]
}

type pullInfo struct {
	Number                                           int
	HeadRefOID, HeadRefName, BaseRefOID, BaseRefName string
	State, Title                                     string
	draft                                            bool
	body                                             string
	CreatedAt, UpdatedAt                             time.Time
	Mergeable, MergeStateStatus, reviewDecision      string
	Author                                           actor
	HeadRepository                                   struct{ NameWithOwner string }
	StackNumber                                      int
	StackBase                                        string
	stackTip                                         string
}

type repository struct {
	DatabaseID                int64
	NameWithOwner, Visibility string
	ViewerPermission          string
	DefaultBranchRef          struct{ Name string }
	StargazerCount            int
	archived                  bool
	LicenseInfo               struct{ SPDXID string }
}

type changedFile struct {
	Path, ChangeType string
}

// A rename does not include its source path. Partial coverage would silently
// drop checks, so fall back to the entire matching set without another read.
func changedPaths(total *int, files connection[changedFile]) []string {
	if total == nil || files.TotalCount == nil || files.PageInfo == nil || files.PageInfo.HasNextPage == nil ||
		*files.PageInfo.HasNextPage || files.Nodes == nil || *total != len(files.Nodes) || *files.TotalCount != *total {
		return nil
	}
	paths := make([]string, len(files.Nodes))
	for i, f := range files.Nodes {
		switch f.ChangeType {
		case "ADDED", "CHANGED", "DELETED", "MODIFIED":
			paths[i] = f.Path
		default:
			return nil
		}
	}
	if !v3.ValidChangedPaths(paths) {
		return nil
	}
	slices.Sort(paths)
	return paths
}

type response struct {
	// The size and files of the diff are extra. An error in them is no reason
	// to distrust the rest.
	requestedFiles, requestedSize, filesError, sizeError bool

	Viewer     struct{ Login string }
	Repository struct {
		repository
		IsArchived  *bool
		PullRequest struct {
			pullInfo
			Body, ReviewDecision *string
			IsDraft              *bool
			Commits              commits
			Stack                *stack
			BaseRef              struct{ Target oid }
			Labels               connection[label]
			ChangedFiles         *int
			Additions, Deletions *int
			Files                connection[changedFile]
			Reviews, Comments    connection[message]
			ReviewThreads        connection[thread]
			StatusCheckRollup    *rollup
		}
	}
}

func (r *response) AcceptGraphQLError(path []any) bool {
	if len(path) < 3 || path[0] != "repository" || path[1] != "pullRequest" {
		return false
	}
	switch path[2] {
	case "files":
		r.filesError = r.requestedFiles
		return r.filesError
	case "additions", "deletions":
		r.sizeError = r.requestedSize
		return r.sizeError
	case "changedFiles": // both use it
		r.filesError, r.sizeError = r.requestedFiles, r.requestedSize
		return r.filesError || r.sizeError
	}
	return false
}

type snapshot struct {
	repository
	pullInfo
	viewer            string
	Commits           commits
	stackUnavailable  bool
	labels            connection[label]
	reviews, comments connection[message]
	threads           connection[thread]
	checks            connection[check]
	paths             []string
	size              *v3.Size
}

func collect[T any](vars map[string]any, key string, dst *connection[T], page connection[T]) error {
	if vars["skip"+key] == true {
		return nil
	}
	if page.PageInfo == nil || page.PageInfo.HasNextPage == nil || page.TotalCount == nil || page.Nodes == nil {
		return fmt.Errorf("missing %s connection", key)
	}
	if dst.TotalCount != nil && *dst.TotalCount != *page.TotalCount {
		return fmt.Errorf("%s changed during observation", key)
	}
	dst.TotalCount = page.TotalCount
	dst.Nodes = append(dst.Nodes, page.Nodes...)
	if *page.PageInfo.HasNextPage {
		next := page.PageInfo.EndCursor
		if next == "" || next == vars[key] || len(page.Nodes) == 0 || len(dst.Nodes) >= *page.TotalCount {
			return fmt.Errorf("inconsistent %s pagination", key)
		}
		vars[key] = next
		return nil
	}
	if len(dst.Nodes) != *page.TotalCount {
		return fmt.Errorf("incomplete %s connection", key)
	}
	vars["skip"+key] = true
	return nil
}

func read(ctx context.Context, client Observer, repo string, pr int, needsStack, withFiles bool) (snapshot, error) {
	owner, name, _ := strings.Cut(repo, "/")
	vars := map[string]any{"owner": owner, "name": name, "number": pr}
	var s snapshot
	withSize := true
	for {
		var result response
		q := queryStart
		if withSize && s.Number == 0 {
			result.requestedSize = true
			q += sizeFields
		}
		if withFiles && s.Number == 0 {
			result.requestedFiles = true
			q += diffFields
		}
		q += queryBody
		// A missing field must not pass the merge or policy gates. Explicit
		// null is valid for no statuses, no required review and no stack.
		result.Repository.PullRequest.StatusCheckRollup = &rollup{}
		result.Repository.PullRequest.ReviewDecision = new(string)
		if s.stackUnavailable {
			q = strings.Replace(q, "stack { number baseRefName }", "", 1)
		} else {
			result.Repository.PullRequest.Stack = &stack{}
		}
		if err := client.GraphQL(ctx, q, vars, &result); err != nil {
			// Older GitHub installations lack stacks. Never fall back when a
			// rule might depend on this field to select the right reviewers.
			if !needsStack && s.Number == 0 && !s.stackUnavailable && strings.Contains(err.Error(), "Field 'stack' doesn't exist on type 'PullRequest'") {
				s.stackUnavailable = true
				continue
			}
			return snapshot{}, err
		}
		r := result.Repository
		p := r.PullRequest
		if (result.filesError || result.sizeError) && p.Number == 0 {
			// A failed non-null field can null the entire PR. Retry without the
			// advisory selection that failed, never trusting a missing gate.
			withFiles, withSize = withFiles && !result.filesError, withSize && !result.sizeError
			continue
		}
		if r.IsArchived == nil || p.Body == nil || p.IsDraft == nil ||
			!strings.EqualFold(r.NameWithOwner, repo) || p.Number != pr || !objectID.MatchString(p.HeadRefOID) ||
			!objectID.MatchString(p.BaseRefOID) || p.HeadRefName == "" || p.BaseRefName == "" || p.UpdatedAt.IsZero() {
			return snapshot{}, fmt.Errorf("incomplete or mismatched pull request")
		}
		r.archived, p.draft, p.body = *r.IsArchived, *p.IsDraft, *p.Body
		if p.ReviewDecision != nil {
			p.reviewDecision = cmp.Or(*p.ReviewDecision, "UNKNOWN")
		}
		if tip := p.Commits.Nodes; len(tip) != 0 && (len(tip) != 1 || tip[0].Commit.OID != p.HeadRefOID) {
			return snapshot{}, fmt.Errorf("commit tip does not match the observed head")
		}
		if p.Stack != nil {
			if p.Stack.Number <= 0 {
				return snapshot{}, fmt.Errorf("missing pull request stack number")
			}
			p.StackNumber, p.StackBase = p.Stack.Number, p.Stack.BaseRefName
			// GitHub can report CLEAN while baseRefOid still refers to
			// the old parent. Only native children require the live tip.
			if p.State == "OPEN" && !r.archived && p.BaseRefName != cmp.Or(p.StackBase, r.DefaultBranchRef.Name) {
				p.stackTip = p.BaseRef.Target.OID
				if !objectID.MatchString(p.stackTip) {
					return snapshot{}, fmt.Errorf("missing or invalid stack parent branch tip")
				}
			}
		}
		if s.Number != 0 && (s.pullInfo != p.pullInfo || s.repository != r.repository ||
			s.viewer != result.Viewer.Login || !slices.Equal(s.Commits.Nodes, p.Commits.Nodes)) {
			return snapshot{}, fmt.Errorf("pull request changed during observation")
		}
		if result.requestedFiles && !result.filesError {
			s.paths = changedPaths(p.ChangedFiles, p.Files)
		}
		if p.Additions != nil && p.Deletions != nil && p.ChangedFiles != nil {
			s.size = &v3.Size{Additions: *p.Additions, Deletions: *p.Deletions, Files: *p.ChangedFiles}
		}
		s.repository, s.pullInfo = r.repository, p.pullInfo
		s.viewer, s.Commits = result.Viewer.Login, p.Commits
		if p.State != "OPEN" && p.State != "CLOSED" && p.State != "MERGED" {
			return snapshot{}, fmt.Errorf("unknown pull request state %q", p.State)
		}
		if err := collect(vars, "Labels", &s.labels, p.Labels); err != nil {
			return snapshot{}, err
		}
		if err := collect(vars, "Reviews", &s.reviews, p.Reviews); err != nil {
			return snapshot{}, err
		}
		if err := collect(vars, "Comments", &s.comments, p.Comments); err != nil {
			return snapshot{}, err
		}
		if err := collect(vars, "Threads", &s.threads, p.ReviewThreads); err != nil {
			return snapshot{}, err
		}
		if vars["skipChecks"] != true {
			switch checks := p.StatusCheckRollup; {
			case checks == nil && vars["Checks"] == nil:
				vars["skipChecks"] = true
			case checks == nil || checks.Commit.OID != p.HeadRefOID:
				return snapshot{}, fmt.Errorf("checks do not match the observed head")
			default:
				if err := collect(vars, "Checks", &s.checks, checks.Contexts); err != nil {
					return snapshot{}, err
				}
			}
		}
		if vars["skipLabels"] == true && vars["skipReviews"] == true && vars["skipComments"] == true &&
			vars["skipThreads"] == true && vars["skipChecks"] == true {
			return s, nil
		}
	}
}
