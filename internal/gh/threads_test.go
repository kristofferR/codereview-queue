package gh

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// threadGitHub remembers what was sent to it, and one thread is somebody else's.
type threadGitHub struct{ sent []string }

func (g *threadGitHub) GraphQL(_ context.Context, query string, vars map[string]any, out any) error {
	id, _ := vars["id"].(string)
	reply := `{"node":{"repository":{"nameWithOwner":"o/r","viewerCanAdminister":true}}}`
	switch {
	case strings.Contains(query, "addPullRequestReviewThreadReply"):
		g.sent = append(g.sent, "reply "+vars["threadId"].(string)+": "+vars["body"].(string))
		reply = `{"addPullRequestReviewThreadReply":{"comment":{"url":"https://github.com/o/r/pull/1#r2"}}}`
	case strings.Contains(query, "resolveReviewThread"):
		g.sent = append(g.sent, "resolve "+id)
		reply = `{"resolveReviewThread":{"thread":{"id":"` + id + `","isResolved":true}}}`
	case id == "elsewhere":
		reply = `{"node":{"repository":{"nameWithOwner":"p/q","viewerCanAdminister":false}}}`
	}
	return json.Unmarshal([]byte(reply), out)
}

func TestDeclineAnswersThenCloses(t *testing.T) {
	g := new(threadGitHub)
	done, err := DeclineThreads(t.Context(), g, []string{" a", "", "elsewhere", "b"}, " it is intended ", true)
	if !errors.Is(err, ErrNotAdministered) || len(done) != 1 || !done[0].Resolved || done[0].URL == "" {
		t.Fatalf("%+v, %v", done, err)
	}
	if got := strings.Join(g.sent, ", "); got != "reply a: it is intended, resolve a" {
		t.Fatalf("sent %s", got)
	}
	g.sent = nil
	if done, err = DeclineThreads(t.Context(), g, []string{"a"}, "open question", false); err != nil || done[0].Resolved || len(g.sent) != 1 {
		t.Fatalf("%+v, %v, sent %v", done, err, g.sent)
	}
	if _, err = DeclineThreads(t.Context(), g, []string{"a"}, " ", true); err == nil {
		t.Fatal("declined without a reason")
	}
}
