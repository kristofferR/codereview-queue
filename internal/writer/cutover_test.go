package writer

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
	head    string // another commit than the usual one
	replies []map[string]any
	lose    bool
	rerule  func()
}

func (*pilotGateway) CheckCommentGateway(context.Context) error { return nil }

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

func TestCutoverIndependentPilotsAndMeteredRollback(t *testing.T) {
	ctx := t.Context()
	f, _, baseline := pilotFleet(t)
	now := time.Now().UTC()
	first := now.Add(-2 * time.Hour)
	if _, err := f.store.Update(ctx, func(st *crq.State) error {
		st.SetEnrollment("o/free", crq.RepoEnrollment{Enabled: true, Reason: "explicit enrollment"})
		st.SetRepoOverride("o/free", st.Repos["o/r"])
		st.LastFired = &first
		st.NoteFire(first)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	take := func(name, repo string, metered bool) rolloutStatus {
		t.Helper()
		dir := filepath.Join(root, name)
		result, err := f.take(ctx, dir, false, baseline, "", []string{repo}, metered)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	one := take("first", "o/r", false)
	owner := take("account", "o/other", true)
	two := take("second", "o/free", false)
	check := func(wantOwner, wantFirst, wantSecond bool) crq.State {
		t.Helper()
		st, err := f.load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if st.HasV3PrimaryGrant(owner.ID, owner.Epoch, owner.Repos, now) != wantOwner ||
			(crq.CheckV3Fence(st, "o/r", one.ID, now) == nil) != wantFirst ||
			(crq.CheckV3Fence(st, "o/free", two.ID, now) == nil) != wantSecond {
			t.Fatalf("a transfer affected an independent writer: owner %q, enrollments %+v", st.V3PrimaryOwner, st.Enrolled)
		}
		return st
	}
	check(true, true, true)
	for _, preview := range []bool{true, false} {
		if _, err := f.restore(ctx, filepath.Join(root, "first"), preview); err != nil {
			t.Fatal(err)
		}
		check(true, preview, true)
	}
	dir := filepath.Join(root, "account")
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.Read(func(s *v3.State) {
		if !s.Last["coderabbit"].Equal(first) || len(s.Imported.Fires) != 1 || !s.Imported.Fires[0].Equal(first) {
			t.Fatal("lost the preexisting fire or pacing anchor")
		}
	})
	p := v3.Pull{Target: v3.Target{Repo: "o/other", PR: 9, Head: strings.Repeat("b", 40)}, HeadRepo: "o/other", ManagedHead: true, Merge: "ready"}
	apply := func(e v3.Event) {
		t.Helper()
		if err := store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	apply(v3.Event{Pull: &p, Snapshot: true})
	req := v3.Request{Target: p.Target, Reviewer: "coderabbit"}
	apply(v3.Event{Reserve: &req})
	var receipt uint64
	store.Read(func(s *v3.State) { receipt = s.Seq })
	apply(v3.Event{Delivery: &v3.Delivery{Handoff: receipt, Status: "posted", Actor: "operator", CommentID: 81, CreatedAt: time.Now().UTC()}})
	reset := time.Now().UTC().Add(90 * time.Minute)
	apply(v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{
		{Request: req, Result: "clean", Observed: time.Now().UTC()},
		{Request: req, Result: "retry", Observed: time.Now().UTC(), RetryAt: &reset, Unbound: true},
	}})
	var charged time.Time
	store.Read(func(s *v3.State) { charged = s.Commands()[0].ChargedAt })
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.restore(ctx, dir, true); err != nil {
		t.Fatal(err)
	}
	if st := check(true, false, true); len(st.Account.Fires) != 1 {
		t.Fatal("rollback preview charged the account")
	}
	if _, err := f.restore(ctx, dir, false); err != nil {
		t.Fatal(err)
	}
	st := check(false, false, true)
	if st.LastFired == nil || !st.LastFired.Equal(charged) || st.Account.BlockedUntil == nil ||
		!st.Account.BlockedUntil.Equal(reset) || st.WeeklyFires(time.Now()) != 2 || st.RecordPrimaryCharge(81) {
		t.Fatalf("duplicate or missing account spend, cooldown or charge receipt: %+v", st.Account)
	}
	if _, err := f.restore(ctx, filepath.Join(root, "second"), false); err != nil {
		t.Fatal(err)
	}
	st = check(false, false, false)
	if enrolled, ok := st.Enrollment("o/free"); !ok || !enrolled.Enabled || enrolled.Reason != "explicit enrollment" ||
		st.WeeklyFires(time.Now()) != 2 || st.Account.BlockedUntil == nil || !st.Account.BlockedUntil.Equal(reset) {
		t.Fatal("primary-off handback disturbed existing enrollment or account history")
	}
}
func (f *fleet) take(ctx context.Context, dir string, check bool, baseline v3.Policy, primary string, repos []string, metered bool) (rolloutStatus, error) {
	return f.takeScoped(ctx, dir, check, baseline, primary, crq.V3Transfer{Repos: repos, Metered: metered}, nil)
}
