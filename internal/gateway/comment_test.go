package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type testCommentGateway struct {
	recordingGateway
	client *gh.GitHub
}

func (g *testCommentGateway) PostIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (Response, error) {
	r, err := g.client.ForwardIssueCommentOnce(gh.WithCaller(ctx, CallerOf(ctx)), repo, pr, body)
	return Response{Status: r.Status, Body: r.Body}, err
}

func commentClient(t *testing.T, opts Options, token string) *gh.GitHub {
	t.Helper()
	opts.Addr, opts.Token = "127.0.0.1:7777", "test"
	s := httptest.NewServer(New(opts).Handler())
	t.Cleanup(s.Close)
	client, err := gh.NewGitHubViaServer(s.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// The process that owns the GitHub client posts without the HTTP hop. Both
// paths must send once and tell a refusal from a lost reply.
func TestCommentGatewaySingleAttempt(t *testing.T) {
	for _, hop := range []bool{true, false} {
		for _, status := range []int{201, 307, 401, 403, 408, 422, 429, 503, 0} {
			t.Run(fmt.Sprintf("gateway=%t/%d", hop, status), func(t *testing.T) { testCommentOnce(t, status, hop) })
		}
	}
}

func testCommentOnce(t *testing.T, status int, hop bool) {
	var calls atomic.Int32
	reset := time.Now().UTC().Truncate(time.Second).Add(2 * time.Minute)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var data map[string]string
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/repos/o/r/issues/42/comments" ||
			r.Header.Get("Authorization") != "Bearer test-token" ||
			json.NewDecoder(r.Body).Decode(&data) != nil || len(data) != 1 || data["body"] != "review" {
			t.Errorf("incorrect credential, command or endpoint: %s %s", r.Method, r.URL)
		}
		switch status {
		case 0:
			// Lose the reply after receiving the full body.
			panic(http.ErrAbortHandler)
		case 307:
			w.Header().Set("Location", "/redirect")
		case 403:
			w.Header().Set("Retry-After", reset.Format(http.TimeFormat))
		case 429:
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"id":35,"body":"review","user":{"login":"operator"}}`))
	}))
	defer upstream.Close()
	raw := gh.NewTestClient(upstream.URL, upstream.Client())
	raw.EnableRequestLog("test")
	g := &testCommentGateway{client: raw}
	client := raw
	if hop {
		client = commentClient(t, Options{GitHub: g}, "test")
	}
	if err := client.CheckCommentGateway(t.Context()); err != nil || calls.Load() != 0 {
		t.Fatalf("probe made a request or failed: %v", err)
	}
	got, err := client.PostIssueCommentOnce(t.Context(), "o/r", 42, "review")
	if status == 201 {
		if err != nil || got.ID != 35 || got.User.Login != "operator" || raw.Requests(0).Counted != 1 {
			t.Fatalf("receipt = %+v, err = %v, accounting = %+v", got, err, raw.Requests(0))
		}
	} else if err == nil || strings.Contains(err.Error(), "operator") {
		t.Fatalf("unexpected error: %v", err)
	}
	refusal, definite := err.(*gh.CommentRefusal)
	if definite != (status == 401 || status == 403 || status == 422 || status == 429) || definite && (refusal.Status != status || refusal.Local) {
		t.Fatalf("unexpected refusal for HTTP %d: %#v", status, err)
	}
	if (status == 429 || status == 403) && !refusal.RetryAt.Equal(reset) {
		t.Fatalf("lost upstream cooldown: %+v", refusal)
	}
	if status == 429 {
		_, err := client.PostIssueCommentOnce(t.Context(), "o/r", 42, "review")
		if local, ok := err.(*gh.CommentRefusal); !ok || !local.Local || !local.RetryAt.Equal(reset) || raw.Requests(0).Local != 1 {
			t.Fatalf("forgot throttle: %v, %+v", err, raw.Requests(0))
		}
	}
	if calls.Load() != 1 || g.calls != 0 {
		t.Fatalf("sent %d times, ordinary proxy called %d times", calls.Load(), g.calls)
	}
}

func TestCommentClientRejectsAmbiguousRefusals(t *testing.T) {
	for _, tc := range []struct {
		status        int
		outcome, body string
	}{
		{403, "", `{"status":403}`},
		{403, "refused", `{"status":422}`},
		{403, "refused", `{"status":403,"id":1}`},
		{429, "refused", `{"status":429}`},
		{502, "refused", `{"status":502}`},
	} {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-CRQ-Comment-Once", "1")
			w.Header().Set("X-CRQ-Comment-Outcome", tc.outcome)
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		t.Cleanup(proxy.Close)
		client, err := gh.NewGitHubViaServer(proxy.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.PostIssueCommentOnce(t.Context(), "o/r", 42, "review")
		if _, ok := err.(*gh.CommentRefusal); ok || err == nil {
			t.Fatalf("treated ambiguous reply as conclusive: %+v, err=%v", tc, err)
		}
	}
}

func TestCommentGatewayRefusesUnsupportedOrUntrustedRequests(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request %s", r.URL)
	}))
	defer upstream.Close()
	direct := gh.NewTestClient(upstream.URL, upstream.Client())
	g := &testCommentGateway{client: direct}
	for _, c := range []*gh.GitHub{
		commentClient(t, Options{GitHub: g}, "wrong"),
		commentClient(t, Options{GitHub: g, ReadOnly: true}, "test"),
		commentClient(t, Options{GitHub: &recordingGateway{}}, "test"),
	} {
		if c.CheckCommentGateway(t.Context()) == nil {
			t.Fatal("reported an unsupported gateway as enabled")
		}
		if _, err := c.PostIssueCommentOnce(t.Context(), "o/r", 42, "review"); err == nil {
			t.Fatal("allowed a post to an unsupported gateway")
		}
	}
	for _, client := range []*gh.GitHub{direct, commentClient(t, Options{GitHub: g}, "test")} {
		for _, repo := range []string{"o/..", "o/r?query", "o/r/../admin", "o/%2e"} {
			if _, err := client.PostIssueCommentOnce(t.Context(), repo, 42, "review"); err == nil {
				t.Fatalf("allowed invalid target %q", repo)
			}
		}
	}
}

func TestCommentClientNeverReplaysAnAmbiguousGatewayRequest(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/gateway/comment" {
			t.Errorf("gateway redirect followed: %s", r.URL.Path)
			return
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNoContent) // no capability header
			return
		}
		if calls.Add(1) == 1 {
			http.Redirect(w, r, "/redirect", http.StatusFound)
			return
		}
		panic(http.ErrAbortHandler)
	}))
	defer proxy.Close()
	client, err := gh.NewGitHubViaServer(proxy.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if client.CheckCommentGateway(t.Context()) == nil {
		t.Fatal("old gateway was treated as write-capable")
	}
	for i := int32(1); i <= 2; i++ {
		if _, err := client.PostIssueCommentOnce(t.Context(), "o/r", 42, "review"); err == nil || calls.Load() != i {
			t.Fatalf("ambiguous write: calls=%d, err=%v", calls.Load(), err)
		}
	}
}
