package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type testTidyGateway struct {
	recordingGateway
	g *gh.GitHub
}

func (g *testTidyGateway) DeleteRequestOnce(ctx context.Context, d gh.CommentDeletion) error {
	return g.g.ForwardDeleteRequestOnce(ctx, d)
}

func spentRequest() gh.CommentDeletion {
	return gh.CommentDeletion{Repo: "o/r", PR: 7, CommentID: 31, Author: "owner",
		Body: "@codex review\n\n<!-- crq:v3-review " + strings.Repeat("a", 40) + " codex 12 99 -->"}
}

// tidyFixture serves one issue comment. edit changes what GitHub shows.
func tidyFixture(t *testing.T, hop bool, edit func(map[string]any), status int) (*gh.GitHub, *atomic.Int32) {
	t.Helper()
	var deletes atomic.Int32
	d := spentRequest()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/issues/comments/31" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if r.Method == http.MethodGet {
			live := map[string]any{"id": 31, "body": d.Body, "issue_url": "https://api.github.com/repos/O/R/issues/7", "user": map[string]any{"login": "Owner", "type": "User"}}
			if edit != nil {
				edit(live)
			}
			_ = json.NewEncoder(w).Encode(live)
			return
		}
		deletes.Add(1)
		switch {
		case r.Method != http.MethodDelete:
			t.Errorf("unexpected write %s", r.Method)
		case status == 0:
			panic(http.ErrAbortHandler)
		case status == 429:
			w.Header().Set("Retry-After", "60")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(upstream.Close)
	client := gh.NewTestClient(upstream.URL, upstream.Client())
	if hop {
		client = commentClient(t, Options{GitHub: &testTidyGateway{g: client}}, "test")
	}
	return client, &deletes
}

func TestTidyGatewayDeletesOnlyTheExactRequest(t *testing.T) {
	bothPaths(t, testTidyGatewayDeletesOnlyTheExactRequest)
}

func testTidyGatewayDeletesOnlyTheExactRequest(t *testing.T, hop bool) {
	client, deletes := tidyFixture(t, hop, nil, http.StatusNoContent)
	if err := client.DeleteRequestOnce(t.Context(), spentRequest()); err != nil || deletes.Load() != 1 {
		t.Fatalf("deletes %d, err %v", deletes.Load(), err)
	}
	for name, edit := range map[string]func(map[string]any){
		"edited":     func(c map[string]any) { c["body"] = spentRequest().Body + "\nKeep this note" },
		"other user": func(c map[string]any) { c["user"] = map[string]any{"login": "teammate", "type": "User"} },
		"bot":        func(c map[string]any) { c["user"] = map[string]any{"login": "owner", "type": "Bot"} },
		"other PR":   func(c map[string]any) { c["issue_url"] = "https://api.github.com/repos/o/r/issues/77" },
		"other repo": func(c map[string]any) { c["issue_url"] = "https://api.github.com/repos/x/r/issues/7" },
	} {
		t.Run(name, func(t *testing.T) {
			client, deletes := tidyFixture(t, hop, edit, http.StatusNoContent)
			err := client.DeleteRequestOnce(t.Context(), spentRequest())
			if refusal, ok := err.(*gh.CommentRefusal); !ok || refusal.Status != http.StatusConflict || deletes.Load() != 0 {
				t.Fatalf("deletes %d, err %v", deletes.Load(), err)
			}
		})
	}
	for name, change := range map[string]func(*gh.CommentDeletion){
		"a person's request": func(d *gh.CommentDeletion) { d.Body = "@codex review" },
		"a quoted marker":    func(d *gh.CommentDeletion) { d.Body += "\nwhat does this mean?" },
		"a longer request":   func(d *gh.CommentDeletion) { d.Body = "Please look at the parser too.\n" + d.Body },
		"no author":          func(d *gh.CommentDeletion) { d.Author = "" },
	} {
		t.Run(name, func(t *testing.T) {
			client, deletes := tidyFixture(t, hop, nil, http.StatusNoContent)
			d := spentRequest()
			change(&d)
			err := client.DeleteRequestOnce(t.Context(), d)
			if refusal, ok := err.(*gh.CommentRefusal); !ok || refusal.Status != http.StatusBadRequest || deletes.Load() != 0 {
				t.Fatalf("deletes %d, err %v", deletes.Load(), err)
			}
		})
	}
}

func TestTidyGatewaySeparatesRefusalFromDoubt(t *testing.T) {
	bothPaths(t, testTidyGatewaySeparatesRefusalFromDoubt)
	// A gateway without this route cannot have deleted anything.
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	client, err := gh.NewGitHubViaServer(old.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := client.DeleteRequestOnce(t.Context(), spentRequest()).(*gh.CommentRefusal); !ok {
		t.Error("an older gateway left the deletion in doubt")
	}
}

func testTidyGatewaySeparatesRefusalFromDoubt(t *testing.T, hop bool) {
	for status, refused := range map[int]bool{403: true, 404: true, 429: true, 502: false, 307: false, 0: false} {
		client, deletes := tidyFixture(t, hop, nil, status)
		err := client.DeleteRequestOnce(t.Context(), spentRequest())
		refusal, ok := err.(*gh.CommentRefusal)
		if err == nil || ok != refused || deletes.Load() != 1 || status == 429 && !refusal.RetryAt.After(time.Now()) {
			t.Errorf("status %d: deletes %d, err %v", status, deletes.Load(), err)
		}
	}
}
