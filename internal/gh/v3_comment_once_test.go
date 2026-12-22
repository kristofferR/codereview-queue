package gh

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommentIsSentOnce(t *testing.T) {
	for _, status := range []int{201, 307, 401, 403, 408, 422, 429, 503, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) { testCommentOnce(t, status) })
	}
}

func testCommentOnce(t *testing.T, status int) {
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
	client := NewTestClient(upstream.URL, upstream.Client())
	client.EnableRequestLog("test")
	if err := client.CheckWrites(); err != nil {
		t.Fatal(err)
	}
	got, err := client.PostIssueCommentOnce(t.Context(), "o/r", 42, "review")
	if status == 201 {
		if err != nil || got.ID != 35 || got.User.Login != "operator" || client.Requests(0).Counted != 1 {
			t.Fatalf("receipt = %+v, err = %v, accounting = %+v", got, err, client.Requests(0))
		}
	} else if err == nil || strings.Contains(err.Error(), "operator") {
		t.Fatalf("unexpected error: %v", err)
	}
	refusal, definite := err.(*CommentRefusal)
	if definite != (status == 401 || status == 403 || status == 422 || status == 429) || definite && (refusal.Status != status || refusal.Local) {
		t.Fatalf("unexpected refusal for HTTP %d: %#v", status, err)
	}
	if (status == 429 || status == 403) && !refusal.RetryAt.Equal(reset) {
		t.Fatalf("lost upstream cooldown: %+v", refusal)
	}
	if status == 429 {
		_, err := client.PostIssueCommentOnce(t.Context(), "o/r", 42, "review")
		if local, ok := err.(*CommentRefusal); !ok || !local.Local || !local.RetryAt.Equal(reset) || client.Requests(0).Local != 1 {
			t.Fatalf("forgot throttle: %v, %+v", err, client.Requests(0))
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("sent %d times", calls.Load())
	}
}

func TestWritesNeedTheCredentialAndAPlainTarget(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	for _, repo := range []string{"o/..", "o/r?query", "o/r/../admin", "o/%2e"} {
		if _, err := NewTestClient(upstream.URL, upstream.Client()).PostIssueCommentOnce(t.Context(), repo, 42, "review"); err == nil {
			t.Errorf("allowed the target %q", repo)
		}
	}
	// A client of another crq serve could not tell a refusal from a lost reply.
	remote, err := NewGitHubViaServer(upstream.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, comment := remote.PostIssueCommentOnce(t.Context(), "o/r", 42, "review")
	_, report := remote.ApplyReportOnce(t.Context(), reportOp("create"))
	_, merge := remote.MergeOnce(t.Context(), mergeOp())
	for what, err := range map[string]error{"check": remote.CheckWrites(), "comment": comment, "report": report, "merge": merge,
		"deletion": remote.DeleteRequestOnce(t.Context(), spentRequest()), "reaction": remote.ReactOnce(t.Context(), "o/r", 42, "+1")} {
		if err == nil {
			t.Errorf("%s went through another server", what)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("%d requests", calls.Load())
	}
}
