package gh

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrNotAdministered refuses a comment on somebody else's project. crq speaks
// as the token's user, so it only does that where that user is in charge.
var ErrNotAdministered = errors.New("crq posts only on repositories you administer")

type graphQL interface {
	GraphQL(ctx context.Context, query string, variables map[string]any, out any) error
}

// graphQLWriter can also post something that must not be there twice.
type graphQLWriter interface {
	graphQL
	GraphQLOnce(ctx context.Context, query string, variables map[string]any, out any) error
}

type ResolvedThread struct {
	ThreadID string `json:"thread_id"`
	Resolved bool   `json:"resolved"`
}

type DeclinedThread struct {
	ThreadID string `json:"thread_id"`
	URL      string `json:"url,omitempty"`
	Resolved bool   `json:"resolved"`
}

// ResolveThreads closes review threads. It returns those already closed along
// with the error that stopped it.
func ResolveThreads(ctx context.Context, g graphQL, ids []string) ([]ResolvedThread, error) {
	var out []ResolvedThread
	for _, id := range given(ids) {
		var result struct {
			ResolveReviewThread struct {
				Thread struct {
					ID         string `json:"id"`
					IsResolved bool   `json:"isResolved"`
				} `json:"thread"`
			} `json:"resolveReviewThread"`
		}
		if err := g.GraphQL(ctx, `mutation($id:ID!){
  resolveReviewThread(input:{threadId:$id}) { thread { id isResolved } }
}`, map[string]any{"id": id}, &result); err != nil {
			return out, err
		}
		t := result.ResolveReviewThread.Thread
		out = append(out, ResolvedThread{t.ID, t.IsResolved})
	}
	return out, nil
}

// DeclineThreads replies with the reason a finding is not addressed, and
// closes the thread if resolve is set.
func DeclineThreads(ctx context.Context, g graphQLWriter, ids []string, reason string, resolve bool) ([]DeclinedThread, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, errors.New("a decline reason is required (--reason)")
	}
	var out []DeclinedThread
	for _, id := range given(ids) {
		if err := administeredThread(ctx, g, id); err != nil {
			return out, err
		}
		var reply struct {
			AddPullRequestReviewThreadReply struct {
				Comment struct {
					URL string `json:"url"`
				} `json:"comment"`
			} `json:"addPullRequestReviewThreadReply"`
		}
		if err := g.GraphQLOnce(ctx, `mutation($threadId:ID!,$body:String!){
  addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$threadId, body:$body}) { comment { url } }
}`, map[string]any{"threadId": id, "body": reason}, &reply); err != nil {
			return out, err
		}
		declined := DeclinedThread{ThreadID: id, URL: reply.AddPullRequestReviewThreadReply.Comment.URL}
		if resolve {
			resolved, err := ResolveThreads(ctx, g, []string{id})
			if err != nil {
				return append(out, declined), err // the reply is there
			}
			declined.Resolved = resolved[0].Resolved
		}
		out = append(out, declined)
	}
	return out, nil
}

// given leaves out what a shell expanded to nothing.
func given(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func administeredThread(ctx context.Context, g graphQL, id string) error {
	var thread struct {
		Node struct {
			Repository struct {
				NameWithOwner       string `json:"nameWithOwner"`
				ViewerCanAdminister bool   `json:"viewerCanAdminister"`
			} `json:"repository"`
		} `json:"node"`
	}
	if err := g.GraphQL(ctx, `query($id:ID!){
  node(id:$id) { ... on PullRequestReviewThread { repository { nameWithOwner viewerCanAdminister } } }
}`, map[string]any{"id": id}, &thread); err != nil {
		return err
	}
	if repo := thread.Node.Repository; !repo.ViewerCanAdminister {
		return fmt.Errorf("thread %s is on %s: %w", id, repo.NameWithOwner, ErrNotAdministered)
	}
	return nil
}
