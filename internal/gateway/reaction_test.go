package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type testReactionGateway struct {
	recordingGateway
	client *gh.GitHub
}

func (g *testReactionGateway) ReactOnce(ctx context.Context, repo string, id int64, content string) error {
	return g.client.ForwardReactionOnce(gh.WithCaller(ctx, CallerOf(ctx)), repo, id, content)
}

func TestReactionGatewaySingleAttempt(t *testing.T) { bothPaths(t, testReactionGatewaySingleAttempt) }

func testReactionGatewaySingleAttempt(t *testing.T, hop bool) {
	for _, status := range []int{201, 200, 307, 403, 404, 503, 0} {
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			body, _ := io.ReadAll(r.Body)
			if r.Method != http.MethodPost || r.URL.RequestURI() != "/repos/o/r/issues/comments/42/reactions" || string(body) != `{"content":"+1"}` {
				t.Errorf("unexpected request %s %s %s", r.Method, r.URL, body)
			}
			if status == 0 {
				panic(http.ErrAbortHandler) // lose the reply after GitHub had the request
			}
			w.WriteHeader(status)
		}))
		defer upstream.Close()
		g := &testReactionGateway{client: gh.NewTestClient(upstream.URL, upstream.Client())}
		client := g.client
		if hop {
			client = commentClient(t, Options{GitHub: g}, "test")
		}
		if err := client.CheckReactionGateway(t.Context()); err != nil || calls.Load() != 0 {
			t.Fatalf("probe made a request or failed: %v", err)
		}
		err := client.ReactOnce(t.Context(), "o/r", 42, "+1")
		if _, definite := err.(*gh.CommentRefusal); (err == nil) != (status == 200 || status == 201) || definite != (status == 403 || status == 404) {
			t.Errorf("HTTP %d: %v", status, err)
		}
		if calls.Load() != 1 || g.calls != 0 {
			t.Errorf("HTTP %d: sent %d times, ordinary proxy called %d times", status, calls.Load(), g.calls)
		}
	}
}

func TestReactionGatewayRefusesOtherRequests(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request %s", r.URL)
	}))
	defer upstream.Close()
	g := &testReactionGateway{client: gh.NewTestClient(upstream.URL, upstream.Client())}
	for name, client := range map[string]*gh.GitHub{
		"wrong token":   commentClient(t, Options{GitHub: g}, "wrong"),
		"read-only":     commentClient(t, Options{GitHub: g, ReadOnly: true}, "test"),
		"older gateway": commentClient(t, Options{GitHub: &recordingGateway{}}, "test"),
	} {
		if client.CheckReactionGateway(t.Context()) == nil || client.ReactOnce(t.Context(), "o/r", 42, "+1") == nil {
			t.Errorf("%s: reaction allowed", name)
		}
	}
	for _, bad := range []struct {
		repo, content string
		id            int64
	}{{"o/r", "heart", 42}, {"o/r", "+1", 0}, {"o/..", "+1", 42}, {"o/r/issues/1", "+1", 42}} {
		for _, client := range []*gh.GitHub{g.client, commentClient(t, Options{GitHub: g}, "test")} {
			if _, ok := client.ReactOnce(t.Context(), bad.repo, bad.id, bad.content).(*gh.CommentRefusal); !ok {
				t.Errorf("sent %+v", bad)
			}
		}
	}
}
