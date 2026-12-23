package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

// A decline on another machine takes two legs. Neither may repeat it when the
// answer is lost, whichever one lost it.
func TestADeclineThroughTheGatewayIsPostedOnce(t *testing.T) {
	for _, leg := range []string{"none", "GitHub", "gateway"} {
		t.Run(leg, func(t *testing.T) {
			var posts, lost atomic.Int32
			github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(string(body), "addPullRequestReviewThreadReply") {
					if posts.Add(1); leg == "GitHub" && lost.Add(1) == 1 {
						panic(http.ErrAbortHandler)
					}
					fmt.Fprint(w, `{"data":{"addPullRequestReviewThreadReply":{"comment":{"url":"u1"}}}}`)
					return
				}
				comments := []any{}
				if posts.Load() > 0 {
					comments = append(comments, map[string]any{"author": map[string]string{"login": "alex"}, "body": "intended", "url": "u1", "replyTo": map[string]string{"id": "c0"}})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"viewer": map[string]string{"login": "alex"},
					"node": map[string]any{"repository": map[string]any{"viewerCanAdminister": true}, "comments": map[string]any{"nodes": comments}}}})
			}))
			defer github.Close()
			mux := http.NewServeMux()
			gateway.New(gateway.Options{GitHub: githubGateway{gh.NewTestClient(github.URL, github.Client())}}).Register(mux)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-CRQ-Once") == "1" && leg == "gateway" && lost.Add(1) == 1 {
					mux.ServeHTTP(httptest.NewRecorder(), r) // GitHub has it, and nobody hears
					panic(http.ErrAbortHandler)
				}
				mux.ServeHTTP(w, r)
			}))
			defer server.Close()
			client, err := gh.NewGitHubViaServer(server.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			done, err := gh.DeclineThreads(t.Context(), client, []string{"a"}, "intended", false)
			if err != nil || len(done) != 1 || done[0].URL != "u1" || posts.Load() != 1 {
				t.Fatalf("%+v, %v, posted %d times", done, err, posts.Load())
			}
		})
	}
}
