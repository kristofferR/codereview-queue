package gh

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ErrNotAdministered refuses a comment on somebody else's project. crq speaks
// as the token's user, so it only does that where that user is in charge.
var ErrNotAdministered = errors.New("crq posts only on repositories you administer")

type graphQL interface {
	GraphQL(ctx context.Context, query string, variables map[string]any, out any) error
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
// closes the thread if resolve is set. A thread that has that reply already does
// not get it again.
func DeclineThreads(ctx context.Context, g graphQL, ids []string, reason string, resolve bool) ([]DeclinedThread, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, errors.New("a decline reason is required (--reason)")
	}
	var out []DeclinedThread
	for _, id := range given(ids) {
		url, err := replyOnce(ctx, g, id, reason)
		if err != nil {
			return out, err
		}
		declined := DeclinedThread{ThreadID: id, URL: url}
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

// replyLooks is how often, and replyLook how far apart, to look for a reply whose
// answer was lost. GitHub can take a moment to show it.
const replyLooks = 3

var replyLook = 2 * time.Second

// replies are the ones this process posts or has just posted. A double click is
// two requests at once, and GitHub can take a moment to show the first reply.
var replies = struct {
	sync.Mutex
	known map[replyTo]*posting
}{known: map[replyTo]*posting{}}

type replyTo struct {
	via      graphQL
	id, body string
}

type posting struct {
	done chan struct{}
	url  string
	err  error
}

const replyKept = 10 * time.Minute

// replyOnce posts one reply and returns its address, or that of the same reply
// if it was posted before.
func replyOnce(ctx context.Context, g graphQL, id, body string) (string, error) {
	key := replyTo{g, id, body}
	forget := func() {
		replies.Lock()
		defer replies.Unlock()
		delete(replies.known, key)
	}
	replies.Lock()
	p := replies.known[key]
	if p != nil {
		replies.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-p.done:
			return p.url, p.err
		}
	}
	p = &posting{done: make(chan struct{})}
	replies.known[key] = p
	replies.Unlock()
	if p.url, p.err = findOrPost(ctx, g, id, body); p.err != nil {
		forget() // the next try looks for it again
	} else {
		time.AfterFunc(replyKept, forget)
	}
	close(p.done)
	return p.url, p.err
}

// findOrPost looks for the reply before it posts, because an earlier try may have
// ended without an answer, and again if this one does.
func findOrPost(ctx context.Context, g graphQL, id, body string) (string, error) {
	url, err := findReply(ctx, g, id, body)
	if err != nil || url != "" {
		return url, err
	}
	var reply struct {
		AddPullRequestReviewThreadReply struct {
			Comment struct {
				URL string `json:"url"`
			} `json:"comment"`
		} `json:"addPullRequestReviewThreadReply"`
	}
	err = g.GraphQL(Once(ctx), `mutation($threadId:ID!,$body:String!){
  addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$threadId, body:$body}) { comment { url } }
}`, map[string]any{"threadId": id, "body": body}, &reply)
	if url := reply.AddPullRequestReviewThreadReply.Comment.URL; url != "" {
		return url, nil
	}
	if err == nil {
		err = fmt.Errorf("%w: it names no reply", ErrUnconfirmed)
	}
	if !errors.Is(err, ErrUnconfirmed) {
		return "", err
	}
	for range replyLooks {
		if SleepCtx(ctx, replyLook) != nil {
			break
		}
		if url, lost := findReply(ctx, g, id, body); lost == nil && url != "" {
			return url, nil
		}
	}
	return "", fmt.Errorf("the reply to thread %s may be posted, run the same command again to find out: %w", id, err)
}

// findReply looks for a comment by this user that says exactly body, and refuses
// a thread that is not theirs to answer.
func findReply(ctx context.Context, g graphQL, id, body string) (string, error) {
	var found struct {
		Viewer struct {
			Login string `json:"login"`
		} `json:"viewer"`
		Node struct {
			Repository struct {
				NameWithOwner       string `json:"nameWithOwner"`
				ViewerCanAdminister bool   `json:"viewerCanAdminister"`
			} `json:"repository"`
			Comments struct {
				Nodes []struct {
					Author struct {
						Login string `json:"login"`
					} `json:"author"`
					Body    string    `json:"body"`
					URL     string    `json:"url"`
					ReplyTo *struct{} `json:"replyTo"` // nil for the comment that began it
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"node"`
	}
	if err := g.GraphQL(ctx, `query($id:ID!){
  viewer { login }
  node(id:$id) { ... on PullRequestReviewThread {
    repository { nameWithOwner viewerCanAdminister }
    comments(last:100) { nodes { author { login } body url replyTo { id } } }
  } }
}`, map[string]any{"id": id}, &found); err != nil {
		return "", err
	}
	if repo := found.Node.Repository; !repo.ViewerCanAdminister {
		return "", fmt.Errorf("thread %s is on %s: %w", id, repo.NameWithOwner, ErrNotAdministered)
	}
	same := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	for _, c := range found.Node.Comments.Nodes {
		if c.ReplyTo != nil && strings.EqualFold(c.Author.Login, found.Viewer.Login) && same(c.Body) == same(body) {
			return c.URL, nil
		}
	}
	return "", nil
}
