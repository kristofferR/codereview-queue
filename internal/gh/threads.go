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
		url, err := ReplyOnce(ctx, g, id, reason)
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

// Thread is one review thread as it is now.
type Thread struct {
	Repo     string
	PR       int
	Head     string
	Closed   bool // the pull request
	Resolved bool
	Total    int
	Comments []ThreadComment // the first hundred
}

type ThreadComment struct {
	Login string
	Bot   bool
	Mine  bool // by this token's user
	Body  string
}

// Is reports whether the thread is on this pull request.
func (t Thread) Is(repo string, pr int) bool { return strings.EqualFold(t.Repo, repo) && t.PR == pr }

// ErrNoThread says that GitHub answered, and does not have the thread.
var ErrNoThread = errors.New("GitHub does not have this thread any more")

type threadNode struct {
	Node *struct {
		IsResolved  bool `json:"isResolved"`
		PullRequest struct {
			Number     int    `json:"number"`
			HeadRefOid string `json:"headRefOid"`
			Closed     bool   `json:"closed"`
		} `json:"pullRequest"`
		Repository struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
		Comments struct {
			TotalCount int `json:"totalCount"`
			Nodes      []struct {
				Author struct {
					Login string `json:"login"`
					Type  string `json:"__typename"`
				} `json:"author"`
				ViewerDidAuthor bool   `json:"viewerDidAuthor"`
				Body            string `json:"body"`
			} `json:"nodes"`
		} `json:"comments"`
	} `json:"node"`
}

// ReadThread reads a thread with everybody who wrote in it.
func ReadThread(ctx context.Context, g graphQL, id string) (Thread, error) {
	var found threadNode
	if err := g.GraphQL(ctx, `query($id:ID!){
  node(id:$id) { ... on PullRequestReviewThread {
    isResolved
    pullRequest { number headRefOid closed }
    repository { nameWithOwner }
    comments(first:100) { totalCount nodes { author { login __typename } viewerDidAuthor body } }
  } }
}`, map[string]any{"id": id}, &found); err != nil {
		var answer *graphQLError
		if errors.As(err, &answer) && answer.kind == "NOT_FOUND" && len(answer.path) == 1 && answer.path[0] == "node" {
			return Thread{}, ErrNoThread
		}
		return Thread{}, err
	}
	n := found.Node
	if n == nil {
		return Thread{}, ErrNoThread
	}
	if n.PullRequest.Number == 0 {
		return Thread{}, fmt.Errorf("GitHub's answer about the thread %s is not complete", id)
	}
	t := Thread{Repo: n.Repository.NameWithOwner, PR: n.PullRequest.Number, Head: n.PullRequest.HeadRefOid, Closed: n.PullRequest.Closed,
		Resolved: n.IsResolved, Total: n.Comments.TotalCount}
	for _, c := range n.Comments.Nodes {
		t.Comments = append(t.Comments, ThreadComment{Login: c.Author.Login, Bot: c.Author.Type == "Bot", Mine: c.ViewerDidAuthor, Body: c.Body})
	}
	return t, nil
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

// ReplyOnce posts one reply and returns its address, or that of the same reply
// if it was posted before.
func ReplyOnce(ctx context.Context, g graphQL, id, body string) (string, error) {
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
