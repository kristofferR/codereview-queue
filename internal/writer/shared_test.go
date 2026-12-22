package writer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

type sharedGateway struct {
	*pilotGateway
	fleet  *fleet
	calls  int
	refuse bool
}

func (g *sharedGateway) PostIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (gh.IssueComment, error) {
	st, err := g.fleet.load(ctx)
	if err != nil || st.V3PrimaryHandoff == 0 || !st.SlotHeld(time.Now()) || !strings.HasPrefix(body, catalog.Reviewers()["coderabbit"].Command+"\n\n") {
		return gh.IssueComment{}, errors.New("metered post without a loan")
	}
	g.calls++
	if g.refuse {
		return gh.IssueComment{}, &gh.CommentRefusal{Status: 429, RetryAt: time.Now().Add(time.Minute)}
	}
	c := gh.IssueComment{ID: 705, Body: body, CreatedAt: time.Now().UTC()}
	c.User.Login = "operator"
	g.mu.Lock()
	g.replies = append(g.replies, map[string]any{"body": body, "fullDatabaseId": "705", "createdAt": c.CreatedAt, "updatedAt": c.CreatedAt, "viewerDidAuthor": true, "author": map[string]string{"__typename": "User", "login": "operator"}})
	g.mu.Unlock()
	if g.lose {
		return gh.IssueComment{}, errors.New("lost response")
	}
	return c, nil
}

func sharedFixture(t *testing.T, unwatched bool) (*fleet, *sharedGateway, string, rolloutStatus) {
	t.Helper()
	ctx := t.Context()
	f, g, policy := pilotFleet(t)
	transfer := crq.V3Transfer{SharedPrimary: true, Repos: []string{"o/r"}, CarryQueue: true}
	if unwatched {
		cfg, err := crq.BuildConfig(map[string]string{"CRQ_REPOS": "o/other", "CRQ_REQUIRED_BOTS": "coderabbitai[bot],chatgpt-codex-connector[bot]"})
		if err != nil {
			t.Fatal(err)
		}
		f.service = crq.NewService(cfg, nil, f.store, nil)
		transfer.NewRepos = []string{"o/r"}
	}
	_, err := f.store.Update(ctx, func(st *crq.State) error {
		delete(st.Repos, "o/r")
		if unwatched {
			return nil
		}
		_, err := st.NewRound("o/r", 1, "123456789", time.Now().UTC())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &sharedGateway{pilotGateway: g, fleet: f}
	f.client = client
	dir := filepath.Join(t.TempDir(), "pilot")
	status, err := f.takeScoped(ctx, dir, false, policy, "", transfer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !status.SharedPrimary || status.Metered || status.Epoch != 0 {
		t.Fatalf("wrong grant: %+v", status)
	}
	return f, client, dir, status
}

func openShared(t *testing.T, f *fleet, dir string, grant rolloutStatus) *control {
	t.Helper()
	ctx := t.Context()
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := newControl(store)
	c.intake, err = intake.New(intake.Config{Repos: grant.Repos, WebhookPerHour: 360000}, func(context.Context, []string, func(string, int)) error { return nil },
		func(ctx context.Context, repo string, pr int) error { return c.observe(ctx, f.client, repo, pr) })
	if err != nil {
		t.Fatal(err)
	}
	if err = c.activate(ctx, dir, grant.ID, grant.Repos, func() (*fleet, error) { return f, nil }); err != nil {
		t.Fatal(err)
	}
	return c
}

func reserveShared(t *testing.T, c *control) v3.Command {
	t.Helper()
	if err := c.observe(t.Context(), c.active.client, "o/r", 1); err != nil {
		t.Fatal(err)
	}
	var cmd v3.Command
	var err error
	cmd.Handoff, err = c.store.Update(func(s *v3.State, now time.Time) (v3.Event, error) {
		next := s.NextCommand("coderabbit", now)
		if next == nil {
			d, _ := s.Why("o/r", 1, now)
			t.Fatalf("expected shared command: %s %s %+v", d.Action, d.Reason, d.Reviewers)
		}
		cmd = *next
		return v3.Event{Reserve: &cmd.Request}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestSharedPrimaryDeliveryAndHandback(t *testing.T) {
	for _, test := range []string{"posted", "refused", "uncertain", "interrupted before loan", "interrupted after reply"} {
		t.Run(test, func(t *testing.T) {
			ctx := t.Context()
			f, g, dir, grant := sharedFixture(t, false)
			c := openShared(t, f, dir, grant)
			cmd := reserveShared(t, c)
			g.refuse, g.lose = test == "refused", test == "uncertain"
			switch test {
			case "interrupted before loan":
			case "interrupted after reply":
				if err := c.active.shared.borrow(ctx, cmd); err != nil {
					t.Fatal(err)
				}
				if err := c.store.Apply(v3.Event{Delivery: &v3.Delivery{Handoff: cmd.Handoff, Status: "posted", Actor: "operator", CreatedAt: time.Now().UTC(), CommentID: 705}}); err != nil {
					t.Fatal(err)
				}
			default:
				if err := c.executeCommand(ctx, cmd, false); err != nil && !g.lose {
					t.Fatal(err)
				}
				if g.calls != 1 {
					t.Fatalf("expected one POST, got %d", g.calls)
				}
			}
			if err := c.store.Close(); err != nil {
				t.Fatal(err)
			}
			c = openShared(t, f, dir, grant)
			if err := c.syncAccount(ctx); err != nil {
				t.Fatal(err)
			}
			c.store.Read(func(s *v3.State) { cmd = s.Commands()[0] })
			if cmd.Unconfirmed() {
				if err := c.executeCommand(ctx, cmd, true); err != nil && test != "interrupted before loan" {
					t.Fatal(err)
				}
			}
			st, err := f.load(ctx)
			if err != nil || st.V3PrimaryOwner != "" || st.V3PrimaryHandoff != 0 || !f.service.EnrollmentIn(st, "o/other").Enabled {
				t.Fatalf("scope not released: %v", err)
			}
			if g.refuse || test == "interrupted before loan" {
				if len(st.Account.Fires) != 0 || st.SlotHeld(time.Now()) {
					t.Fatal("refusal occupied the shared account")
				}
				c.store.Read(func(s *v3.State) {
					if cmd := s.Commands()[0]; cmd.Outcome == nil || cmd.Outcome.Status != "blocked" || cmd.Outcome.RetryAt == nil {
						t.Fatal("lost the no-send outcome")
					}
				})
				if err := c.store.Close(); err != nil {
					t.Fatal(err)
				}
				return
			}
			if len(st.Account.Fires) != 1 || !st.SlotHeld(time.Now()) || st.V3PrimaryShares[grant.ID] != 0 || !slices.Equal(st.V2PrimaryCharges, []int64{705}) {
				t.Fatalf("expected one durable charge and slot, got %d, %v", len(st.Account.Fires), st.SlotHeld(time.Now()))
			}
			var p v3.Pull
			c.store.Read(func(s *v3.State) { p = s.Jobs[cmd.Key()].Pull })
			if err := c.store.Apply(v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{Request: cmd.Request, Result: "clean", Observed: time.Now().UTC()}}}); err != nil {
				t.Fatal(err)
			}
			if err := c.syncAccount(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.store.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := f.restore(ctx, dir, false); err != nil {
				t.Fatal(err)
			}
			st, err = f.load(ctx)
			if err != nil || st.SlotHeld(time.Now()) || len(st.Account.Fires) != 1 || st.LastFired == nil || !f.service.EnrollmentIn(st, "o/r").Enabled || g.calls > 1 {
				t.Fatalf("handback lost pacing, duplicated a command or stranded the slot: %v", err)
			}
		})
	}
}

func TestNewReviewOnlyRepositoryReturnsToUnwatched(t *testing.T) {
	f, _, dir, grant := sharedFixture(t, true)
	c := openShared(t, f, dir, grant)
	if !slices.Contains(c.active.scope.AutofixDisabled, "o/r") || c.active.check(t.Context(), v3.Target{Repo: "o/r", PR: 1, Head: strings.Repeat("b", 40)}, true) == nil {
		t.Fatal("new watch implicitly enabled autofix")
	}
	if err := c.store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.restore(t.Context(), dir, false); err != nil {
		t.Fatal(err)
	}
	st, err := f.load(t.Context())
	if err != nil || f.service.EnrollmentIn(st, "o/r").Source != "off" {
		t.Fatal("rollback accidentally enrolled a new repo in v2")
	}
}

func TestSharedCooldownFirstSeenOnFinalRead(t *testing.T) {
	for _, adopt := range []bool{false, true} {
		f, g, dir, grant := sharedFixture(t, false)
		c := openShared(t, f, dir, grant)
		defer c.store.Close()
		cmd := reserveShared(t, c)
		body, err := os.ReadFile("../../internal/dialect/testdata/coderabbit/rate-limit-no-window.md")
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC().Truncate(time.Second)
		g.replies = []map[string]any{{"body": string(body), "fullDatabaseId": "99", "createdAt": at, "updatedAt": at,
			"author": map[string]string{"__typename": "Bot", "login": "coderabbitai"}}}
		if adopt {
			created := time.Now().UTC()
			g.replies = append(g.replies, map[string]any{"body": cmd.ReviewerConfig.Command, "fullDatabaseId": "100", "createdAt": created, "updatedAt": created, "viewerDidAuthor": true,
				"author": map[string]string{"__typename": "User", "login": "operator"}})
		}
		if err := c.executeCommand(t.Context(), cmd, false); err != nil {
			t.Fatal(err)
		}
		st, err := f.load(t.Context())
		if err != nil || g.calls != 0 || st.V3PrimaryOwner != "" || st.Account.BlockedUntil == nil || !st.Account.BlockedUntil.Equal(at.Add(time.Hour)) {
			t.Fatalf("lost final cooldown: %v %+v", err, st.Account)
		}
		if adopt && (len(st.Account.Fires) != 1 || !slices.Equal(st.V2PrimaryCharges, []int64{100})) || !adopt && len(st.Account.Fires) != 0 {
			t.Fatalf("wrong charges with adoption=%v: %+v", adopt, st.Account)
		}
	}
}

type lateGrantStore struct {
	crq.StateStore
	grant *crq.State
}

func (d *lateGrantStore) Update(ctx context.Context, update func(*crq.State) error) (crq.State, error) {
	if d.grant != nil {
		return d.StateStore.Update(ctx, update)
	}
	st, _, err := d.Load(ctx)
	if err != nil {
		return crq.State{}, err
	}
	if err = update(&st); err != nil {
		return crq.State{}, err
	}
	d.grant = &st
	return crq.State{}, context.DeadlineExceeded
}

func TestSharedAccountFindsLateReservationWithoutMoreJobs(t *testing.T) {
	ctx := t.Context()
	f, g, dir, grant := sharedFixture(t, false)
	c := openShared(t, f, dir, grant)
	defer c.store.Close()
	cmd := reserveShared(t, c)
	st, err := f.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	delayed := &lateGrantStore{StateStore: f.store}
	f.service = crq.NewService(f.service.ConfigIn(st, cmd.Repo), nil, delayed, nil)
	if err := c.executeCommand(ctx, cmd, false); !errors.Is(err, context.DeadlineExceeded) || delayed.grant == nil || delayed.grant.V3PrimaryHandoff != cmd.Handoff {
		t.Fatalf("did not stage the interrupted CAS: %v", err)
	}
	if _, err := f.store.Update(ctx, func(st *crq.State) error { *st = *delayed.grant; return nil }); err != nil {
		t.Fatal(err)
	}
	c.active.shared.recheck = time.Time{}
	if err := c.syncAccount(ctx); err != nil {
		t.Fatal(err)
	}
	st, err = f.load(ctx)
	if err != nil || g.calls != 0 || st.V3PrimaryOwner != "" || st.SlotHeld(time.Now()) || len(st.Account.Fires) != 0 {
		t.Fatalf("late reservation not released safely: %v", err)
	}
}
