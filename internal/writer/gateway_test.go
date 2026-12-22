package writer

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

type pilotGateway struct {
	mu      sync.Mutex
	head    string // another commit than the usual one
	replies []map[string]any
	lose    bool
	rerule  func()
}

func (*pilotGateway) CheckWrites() error { return nil }

func (*pilotGateway) ListCommentReactions(context.Context, string, int64) ([]gh.Reaction, error) {
	return nil, nil
}

func (g *pilotGateway) GraphQL(_ context.Context, query string, _ map[string]any, out any) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.rerule != nil && strings.Contains(query, "viewerDidAuthor") {
		g.rerule()
		g.rerule = nil
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(pullResponse(true)), &data); err != nil {
		return err
	}
	data["viewer"] = map[string]string{"login": "operator"}
	repo := data["repository"].(map[string]any)
	repo["defaultBranchRef"] = map[string]string{"name": "main"}
	pull := repo["pullRequest"].(map[string]any)
	if g.head != "" {
		pull["headRefOid"] = g.head
	}
	pull["commits"] = map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": pull["headRefOid"], "committedDate": "2025-10-01T10:00:00Z"}}}}
	if len(g.replies) != 0 {
		comments := pull["comments"].(map[string]any)
		comments["nodes"], comments["totalCount"] = g.replies, len(g.replies)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (g *pilotGateway) PostIssueCommentOnce(_ context.Context, repo string, pr int, body string) (gh.IssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if repo != "o/r" || pr != 1 || !strings.HasPrefix(body, catalog.Reviewers()["codex"].Command+"\n\n") {
		return gh.IssueComment{}, errors.New("unexpected delivery")
	}
	c := gh.IssueComment{Body: body, CreatedAt: time.Now().UTC(), ID: 502}
	c.User.Login = "operator"
	g.replies = append(g.replies, map[string]any{"body": body, "fullDatabaseId": "502",
		"createdAt": c.CreatedAt, "updatedAt": c.CreatedAt, "viewerDidAuthor": true,
		"author": map[string]string{"__typename": "User", "login": c.User.Login}})
	if g.lose {
		return gh.IssueComment{}, errors.New("response lost")
	}
	return c, nil
}

func owns(repos ...string) func(string) bool {
	return func(repo string) bool { return slices.Contains(repos, repo) }
}

// newNative writes a journal that owns o/r and starts from what 2.x knew. Its
// reviewers are the catalog's, and codex is required.
func newNative(t *testing.T, dir string, at time.Time, prior map[string]v3.ImportedJob, change func(*v3.Policy)) {
	t.Helper()
	s := v3.New()
	p := v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "base", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}
	if change != nil {
		change(&p)
	}
	for _, e := range []v3.Event{{Policy: &p}, {Repo: &v3.RepoSettings{Repo: "o/r"}}} {
		e.At, e.Version = at, v3.JournalVersion
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Prior = prior
	store, err := journal.Create(dir, snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}
