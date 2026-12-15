package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

type previewGateway struct {
	*pilotGateway
	listing gh.RepoState
	page    gh.RepoState
	closed  bool
	reads   int
}

func (g *previewGateway) DiscoverRepos(_ context.Context, names []string) (map[string]gh.RepoState, error) {
	if !slices.Equal(names, []string{"o/r"}) {
		return nil, errors.New("unexpected discovery scope")
	}
	return map[string]gh.RepoState{"o/r": g.listing}, nil
}

func (g *previewGateway) MoreDiscoveredPRs(context.Context, string, string) gh.RepoState {
	return g.page
}

func (g *previewGateway) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	g.reads++
	if g.closed {
		return json.Unmarshal([]byte(strings.Replace(pullResponse(true), `"OPEN"`, `"CLOSED"`, 1)), out)
	}
	return g.pilotGateway.GraphQL(ctx, query, vars, out)
}

func TestCutoverObserve(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "absent")
	f, gw, baseline := pilotFleet(t)
	client := &previewGateway{pilotGateway: gw, listing: gh.RepoState{Name: "o/r", OpenCount: 1, PRs: []gh.SearchPR{{Number: 1}}}}
	transfer := crq.V3Transfer{Repos: []string{"o/r"}, CarryQueue: true}
	_, err := f.store.Update(ctx, func(st *crq.State) error {
		r, err := st.NewRound("o/r", 1, "123456789", time.Now().UTC())
		if err != nil {
			return err
		}
		r.Title = "private queue title"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	check := func() (rolloutStatus, error) {
		return f.takeScoped(ctx, dir, true, baseline, "", transfer, client)
	}
	status, err := check()
	if err != nil {
		t.Fatal(err)
	}
	obs := status.Observation
	if status.ID != "" || status.Revision != before.Rev || obs == nil || len(obs.Reports) != 1 || len(obs.Offers) != 1 || obs.Offers[0].Key() != "o/r#1" || obs.Offers[0].Reviewer != "codex" {
		t.Fatalf("missing scoped forecast: %+v / %+v", status, obs)
	}
	r := obs.Reports[0]
	if r.Repo != "o/r" || r.Coverage.Open != 1 || r.Coverage.Observed != 1 || r.Coverage.Incomplete != 0 || len(r.Rows) != 1 || r.Rows[0].HeadMatch != "prefix" || slices.Contains(r.Rows[0].V2Work, "hold") || len(r.Alerts) != 0 {
		t.Fatalf("temporary transfer barrier leaked into comparison: %+v", r)
	}
	if data, err := json.Marshal(status); err != nil || strings.Contains(string(data), "private queue title") || strings.Contains(string(data), "@codex") {
		t.Fatalf("unexpected private data or command in forecast: %s, %v", data, err)
	}
	client.listing.Next = "page2"
	client.page = gh.RepoState{Err: errors.New("incomplete listing")}
	if _, err := check(); err == nil || !strings.Contains(err.Error(), "o/r") || strings.Contains(err.Error(), "incomplete listing") || client.reads != 1 {
		t.Fatalf("incomplete listing started PR reads: %v (%d)", err, client.reads)
	}
	for _, initial := range []int{2, 1} {
		client.listing.OpenCount = initial
		client.page = gh.RepoState{Name: "o/r", OpenCount: 2, PRs: []gh.SearchPR{{Number: 1}}}
		if _, err := check(); err == nil || client.reads != 1 {
			t.Fatalf("overlapping pages with totals %d and 2 emitted a forecast: %v", initial, err)
		}
	}
	client.listing.Next, client.listing.OpenCount = "", 1
	client.closed = true
	if _, err := check(); err == nil || !strings.Contains(err.Error(), "listing changed") {
		t.Fatalf("closed after discovery: %v", err)
	}
	client.listing.PRs = nil
	client.listing.OpenCount = 0
	status, err = check()
	if err != nil || status.Observation.Reports[0].Coverage.Open != 0 || len(status.Observation.Offers) != 0 {
		t.Fatalf("empty scan: %+v %v", status, err)
	}
	for n := 1; n <= 121; n++ {
		client.listing.PRs = append(client.listing.PRs, gh.SearchPR{Number: n})
	}
	client.listing.OpenCount = len(client.listing.PRs)
	if _, err := check(); err == nil || !strings.Contains(err.Error(), "120 open PRs") || client.reads != 2 {
		t.Fatalf("read past the preview budget: %v, %d reads", err, client.reads)
	}
	if _, err := f.takeScoped(ctx, dir, false, baseline, "", transfer, client); err == nil {
		t.Fatal("observer passed to live transfer")
	}
	if err := cutoverCommand(ctx, dir, []string{"take", "--observe=false", "--repos", "o/r", "missing"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "observe") {
		t.Fatalf("take accepted observation flag: %v", err)
	}
	after, err := f.load(ctx)
	if err != nil || before.Rev != after.Rev || !f.service.EnrollmentIn(after, "o/r").Enabled || len(after.Holds) != 0 || len(gw.replies) != 0 {
		t.Fatalf("preview changed ownership, queue or comments: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview created writer files")
	}
}
