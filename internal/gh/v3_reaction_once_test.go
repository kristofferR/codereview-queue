package gh

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestReactionIsSentOnce(t *testing.T) {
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
		err := NewTestClient(upstream.URL, upstream.Client()).ReactOnce(t.Context(), "o/r", 42, "+1")
		if _, definite := err.(*CommentRefusal); (err == nil) != (status == 200 || status == 201) || definite != (status == 403 || status == 404) {
			t.Errorf("HTTP %d: %v", status, err)
		}
		if calls.Load() != 1 {
			t.Errorf("HTTP %d: sent %d times", status, calls.Load())
		}
	}
}

func TestOnlyTheTwoReactionsAreSent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	}))
	defer upstream.Close()
	client := NewTestClient(upstream.URL, upstream.Client())
	for _, bad := range []struct {
		repo, content string
		id            int64
	}{{"o/r", "heart", 42}, {"o/r", "+1", 0}, {"o/..", "+1", 42}, {"o/r/issues/1", "+1", 42}} {
		if _, ok := client.ReactOnce(t.Context(), bad.repo, bad.id, bad.content).(*CommentRefusal); !ok {
			t.Errorf("sent %+v", bad)
		}
	}
}
