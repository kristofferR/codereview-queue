package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

type pilotGateway struct {
	mu      sync.Mutex
	replies []map[string]any
	lose    bool
	rerule  func()
}

func (*pilotGateway) CheckCommentGateway(context.Context) error { return nil }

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

func pilotFleet(t *testing.T) (*fleet, *pilotGateway, v3.Policy) {
	t.Helper()
	cfg, err := crq.BuildConfig(map[string]string{"CRQ_REPOS": "o/r,o/other", "CRQ_COBOT_CODEX_TRIGGER": "always", "CRQ_REQUIRED_BOTS": "coderabbitai[bot],chatgpt-codex-connector[bot]"})
	if err != nil {
		t.Fatal(err)
	}
	store := crq.NewMemoryStore(cfg)
	_, err = store.Update(t.Context(), func(st *crq.State) error {
		st.Repos = map[string]crq.RepoReviewers{"o/r": {
			PrimaryOff: true, SetRequired: true, Required: []string{catalog.Reviewers()["codex"].Login},
			SetCoBots: true, CoBots: []string{catalog.Reviewers()["codex"].Login},
		}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	gw := new(pilotGateway)
	f := &fleet{client: gw, store: store, service: crq.NewService(cfg, nil, store, nil)}
	baseline := v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "base", Reviewers: map[string]v3.Selection{
		"coderabbit": {Mode: "required", MustAnswer: true}, "codex": {Mode: "required", MustAnswer: true},
	}}}}
	return f, gw, baseline
}

func TestCutoverTransfersScopeAndRecoversLostPost(t *testing.T) {
	ctx := t.Context()
	f, gw, baseline := pilotFleet(t)
	gw.lose = true
	dir := filepath.Join(t.TempDir(), "pilot")
	repos := []string{"o/r"}
	if _, err := f.take(ctx, dir, true, baseline, "", repos, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preflight wrote a journal")
	}
	result, err := f.take(ctx, dir, false, baseline, "", repos, false)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := f.load(ctx)
	if err != nil || result.ID == "" || frozen.V3PrimaryOwner != "" || f.service.EnrollmentIn(frozen, "o/r").Enabled || !f.service.EnrollmentIn(frozen, "o/other").Enabled {
		t.Fatalf("wrong fence scope: %+v, %v", result, err)
	}
	start := func() (*control, func()) {
		t.Helper()
		store, err := journal.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		c := newControl(store)
		c.intake, err = intake.New(intake.Config{Repos: repos, WebhookPerHour: 360000}, func(context.Context, []string, func(string, int)) error { return nil },
			func(ctx context.Context, repo string, pr int) error { return c.observe(ctx, gw, repo, pr) })
		if err != nil {
			t.Fatal(err)
		}
		connect := func() (*fleet, error) { return f, nil }
		if c.activate(ctx, dir, result.ID, []string{"o/other"}, connect) == nil || c.active != nil {
			t.Fatal("activated a different watch list")
		}
		if err := c.activate(ctx, dir, result.ID, repos, connect); err != nil {
			t.Fatal(err)
		}
		run, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); c.intake.Run(run) }()
		return c, func() {
			cancel()
			<-done
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	c, stop := start()
	func() {
		defer stop()
		if err := c.intake.Refresh(ctx, "o/r", 1); err != nil {
			t.Fatal(err)
		}
		if err := c.dispatchOne(ctx, "coderabbit"); err != nil {
			t.Fatal(err)
		}
		if err := c.dispatchOne(ctx, "codex"); err == nil {
			t.Fatal("lost response was considered successful")
		}
		c.store.Read(func(s *v3.State) {
			commands := s.Commands()
			if len(commands) != 1 || !commands[0].Unconfirmed() || commands[0].Reviewer != "codex" || s.NextCommand("codex", s.Now.Add(time.Hour)) != nil {
				t.Fatalf("unsafe ambiguous dispatch: %+v", commands)
			}
		})
		if _, err := f.restore(ctx, dir, false); err == nil {
			t.Fatal("restored v2 with a live journal writer")
		}
	}()
	c, stop = start()
	func() {
		defer stop()
		var lost v3.Command
		c.store.Read(func(s *v3.State) { lost = s.Commands()[0] })
		if err := c.executeCommand(ctx, lost, true); err != nil {
			t.Fatal(err)
		}
		c.store.Read(func(s *v3.State) {
			d := s.Commands()[0].Outcome
			if d.Status != "adopted" || d.CommentID != 502 || len(s.PendingReviews()) != 1 {
				t.Fatalf("missing recovered command: %+v", d)
			}
		})
		if err := c.dispatchOne(ctx, "codex"); err != nil {
			t.Fatal(err)
		}
	}()
	if len(gw.replies) != 1 {
		t.Fatal("a replay sent a second command")
	}
	if _, err := f.restore(ctx, dir, true); err == nil {
		t.Fatal("rollback forgot an unanswered command")
	}
}

func TestMeteredTransferRollsBackAtomically(t *testing.T) {
	ctx := t.Context()
	f, _, baseline := pilotFleet(t)
	dir := filepath.Join(t.TempDir(), "fleet")
	repos := []string{"o/other", "o/r"}
	if _, err := f.take(ctx, dir, false, baseline, "", repos, false); err == nil {
		t.Fatal("account takeover silently enabled")
	}
	result, err := f.take(ctx, dir, false, baseline, "", repos, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Epoch != 1 {
		t.Fatal("missing epoch")
	}
	if _, err := f.restore(ctx, dir, true); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.load(ctx)
	if err != nil || !snapshot.HasV3PrimaryGrant(result.ID, result.Epoch, repos, time.Now()) {
		t.Fatalf("preview disturbed ownership: %v", err)
	}
	if _, err := f.restore(ctx, dir, false); err != nil {
		t.Fatal(err)
	}
	restored, err := f.load(ctx)
	if err != nil || restored.V3PrimaryOwner != "" || restored.FireSlotHoldUntil != nil || len(restored.Enrolled) != 0 {
		t.Fatalf("partial restoration: %v", err)
	}
	if _, err := f.restore(ctx, dir, false); err == nil {
		t.Fatal("an older writer released a restored fleet")
	}
}
