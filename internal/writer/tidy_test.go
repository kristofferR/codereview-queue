//go:build linux || darwin

package writer

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

// tidyWriter stands in for GitHub with the comments of one pull request.
type tidyWriter struct {
	pilotGateway
	comments []map[string]any
	deleted  []int64
	reply    error
	denied   bool
}

func (g *tidyWriter) GraphQL(_ context.Context, q string, _ map[string]any, out any) error {
	if !strings.HasPrefix(q, "query RecoverReviewCommand(") {
		return errors.New("unexpected query")
	}
	nodes := append([]map[string]any{}, g.comments...) // GitHub sends [], never null
	raw, err := json.Marshal(map[string]any{"viewer": map[string]any{"login": "operator"}, "repository": map[string]any{"nameWithOwner": "o/r",
		"pullRequest": map[string]any{"number": 1, "updatedAt": time.Now().UTC(), "comments": map[string]any{
			"totalCount": len(g.comments), "nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}}}})
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (g *tidyWriter) DeleteRequestOnce(_ context.Context, d gh.CommentDeletion) error {
	g.deleted = append(g.deleted, d.CommentID)
	if g.reply != nil {
		return g.reply
	}
	g.comments = nil
	return nil
}

func (g *tidyWriter) open(t *testing.T, dir string) *control {
	t.Helper()
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	scope := v3.Import{SHA256: strings.Repeat("1", 64), Repos: []string{"o/r"}, Primary: "coderabbit", FenceID: "test", WriterHost: "local",
		Policy: v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "base", Scope: v3.Scope{Repo: "o/r"},
			Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}}
	c := newControl(store)
	c.active = &authority{owned: owns("o/r"), client: g, check: func(context.Context, v3.Target, bool) error {
		if g.denied {
			return errors.New("ownership moved")
		}
		return nil
	}}
	fresh := false
	store.Read(func(s *v3.State) { fresh = s.Seq == 0 })
	if !fresh {
		return c
	}
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: reportHead}, Branch: "feature", HeadRepo: "o/r", ManagedHead: true,
		BaseHead: strings.Repeat("a", 40), BaseBranch: "main", DefaultBranch: "main", Merge: "ready"}
	req := v3.Request{Target: pull.Target, Reviewer: "codex"}
	answer := []v3.Review{{Request: req, Result: "clean", Observed: at.Add(time.Minute)}}
	for _, e := range []v3.Event{{At: at, Import: &scope}, {At: at, Pull: &pull, Snapshot: true}, {At: at, Reserve: &req},
		{At: at.Add(time.Second), Delivery: &v3.Delivery{Handoff: 3, Status: "posted", CommentID: 501, CreatedAt: at.Add(time.Second), Actor: "operator"}},
		{At: at.Add(2 * time.Minute), Pull: &pull, Snapshot: true, Reviews: answer}} {
		if err := store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	body, ok := dispatch.RequestBody(g.command(c))
	if !ok {
		t.Fatal("no text for the posted request")
	}
	g.comments = []map[string]any{{"fullDatabaseId": "501", "author": map[string]any{"login": "operator", "__typename": "User"},
		"viewerDidAuthor": true, "body": body, "createdAt": at.Add(time.Second), "updatedAt": at.Add(time.Second)}}
	return c
}

func (g *tidyWriter) command(c *control) (cmd v3.Command) {
	c.store.Read(func(s *v3.State) { cmd = s.Commands()[0] })
	return cmd
}

func TestSpentRequestCommentIsDeletedOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		edit    func(*tidyWriter, *control)
		deletes int
		status  string // empty means untouched
	}{
		"answered":         {deletes: 1, status: v3.TidyDeleted},
		"already gone":     {edit: func(g *tidyWriter, _ *control) { g.comments = nil }, status: v3.TidySkipped},
		"turned into note": {edit: func(g *tidyWriter, _ *control) { g.comments[0]["body"] = "Codex was right, see #4" }, status: v3.TidySkipped},
		"someone else's":   {edit: func(g *tidyWriter, _ *control) { g.comments[0]["viewerDidAuthor"] = false }, status: v3.TidySkipped},
		"throttled": {edit: func(g *tidyWriter, _ *control) {
			g.reply = &gh.CommentRefusal{Status: 429, RetryAt: time.Now().Add(time.Hour)}
		}, deletes: 1, status: v3.TidyBlocked},
		"ownership moved": {edit: func(g *tidyWriter, _ *control) { g.denied = true }, status: v3.TidyBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			g := new(tidyWriter)
			c := g.open(t, filepath.Join(t.TempDir(), "writer"))
			if tc.edit != nil {
				tc.edit(g, c)
			}
			for range 2 {
				clear(c.tidyNext)
				c.tidyRequests(t.Context())
			}
			cmd := g.command(c)
			if len(g.deleted) != tc.deletes || (cmd.Tidy == nil) != (tc.status == "") || cmd.Tidy != nil && cmd.Tidy.Status != tc.status {
				t.Fatalf("deleted %v, recorded %+v", g.deleted, cmd.Tidy)
			}
		})
	}
}

func TestLostDeletionIsReadBack(t *testing.T) {
	for name, gone := range map[string]bool{"it went through": true, "it did not": false} {
		t.Run(name, func(t *testing.T) {
			g := &tidyWriter{reply: errors.New("connection lost")}
			dir := filepath.Join(t.TempDir(), "writer")
			c := g.open(t, dir)
			c.tidyRequests(t.Context())
			if cmd := g.command(c); cmd.Tidy == nil || cmd.Tidy.Status != v3.TidyReserved || !c.tidyNext["o/r#1"].After(time.Now()) {
				t.Fatalf("lost the reservation: %+v", cmd.Tidy)
			}
			c.store.Close()
			if gone {
				g.comments = nil
			}
			c = g.open(t, dir)
			c.tidyRequests(t.Context())
			want := v3.TidyBlocked
			if gone {
				want = v3.TidyDeleted
			}
			if cmd := g.command(c); len(g.deleted) != 1 || cmd.Tidy.Status != want {
				t.Fatalf("deleted %v, recorded %+v", g.deleted, cmd.Tidy)
			}
		})
	}
}
