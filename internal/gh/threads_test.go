package gh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

func (g *threadGitHub) GraphQLOnce(ctx context.Context, query string, vars map[string]any, out any) error {
	return g.GraphQL(ctx, query, vars, out)
}

// GitHub may have saved a reply whose answer never came.
func TestAReplyIsSentOnce(t *testing.T) {
	var replies atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "addPullRequestReviewThreadReply") {
			replies.Add(1)
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"node":{"repository":{"nameWithOwner":"o/r","viewerCanAdminister":true}}}}`))
	}))
	defer upstream.Close()
	done, err := DeclineThreads(t.Context(), NewTestClient(upstream.URL, upstream.Client()), []string{"a"}, "intended", true)
	if !errors.Is(err, ErrReplyUnconfirmed) || len(done) != 0 || replies.Load() != 1 {
		t.Fatalf("%v after %d replies", err, replies.Load())
	}
}

// What a gateway's client has is the gateway's token, which GitHub must not see.
func TestAReplyThroughAGatewayStaysThere(t *testing.T) {
	var replies atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reply := `{"data":{"node":{"repository":{"nameWithOwner":"o/r","viewerCanAdminister":true}}}}`
		if strings.Contains(string(body), "addPullRequestReviewThreadReply") {
			replies.Add(1)
			reply = `{"data":{"addPullRequestReviewThreadReply":{"comment":{"url":"u"}}}}`
		}
		w.Header().Set("X-CRQ-Gateway", "1")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(reply))
	}))
	defer server.Close()
	client, err := NewGitHubViaServer(server.URL, "server-token")
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient = &http.Client{Transport: onlyHost(strings.TrimPrefix(server.URL, "http://"))}
	if _, err := DeclineThreads(t.Context(), client, []string{"a"}, "intended", false); err != nil || replies.Load() != 1 {
		t.Fatalf("%v, %d replies through the gateway", err, replies.Load())
	}
}

type onlyHost string

func (host onlyHost) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != string(host) {
		return nil, errors.New("would have gone to " + r.URL.Host)
	}
	return http.DefaultTransport.RoundTrip(r)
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
