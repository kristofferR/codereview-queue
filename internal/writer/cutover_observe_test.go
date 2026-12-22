package writer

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
	raw     string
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
	if g.raw != "" {
		return json.Unmarshal([]byte(g.raw), out)
	}
	if g.closed {
		return json.Unmarshal([]byte(strings.Replace(pullResponse(true), `"OPEN"`, `"CLOSED"`, 1)), out)
	}
	return g.pilotGateway.GraphQL(ctx, query, vars, out)
}

func TestCutoverFixScreen(t *testing.T) {
	f, gw, baseline := pilotFleet(t)
	client := &previewGateway{pilotGateway: gw, listing: gh.RepoState{Name: "o/r", OpenCount: 1, PRs: []gh.SearchPR{{Number: 1}}}}
	const threads = `"reviewThreads":{"totalCount":1,"pageInfo":{"hasNextPage":false},"nodes":[{"id":"root","comments":{"nodes":[{
		"author":{"__typename":"Bot","login":"chatgpt-codex-connector"},"body":"private evidence","path":"private/file.go","line":4,
		"createdAt":"2025-10-02T00:00:00Z","pullRequestReview":{"fullDatabaseId":"91","commit":{"oid":"1234567890123456789012345678901234567890"}}
	}]}}]},`
	client.raw = strings.Replace(pullResponse(false), `"repository":{`, `"repository":{"defaultBranchRef":{"name":"main"},`, 1)
	client.raw = strings.Replace(client.raw, `"reviewThreads":{"nodes":[],"totalCount":0,"pageInfo":{"hasNextPage":false}},`, threads, 1)
	const report = `{"host":"host","concurrency":1,"host_checks_passed":false,"repos":[
		{"repo":"o/r","runner":"codex","publish":true,"prs":[2],"problems":["private error"],
		"allowed_paths":["private/"],"validator_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}`
	scan := &cutoverScan{client: client}
	dir := filepath.Join(t.TempDir(), "absent")
	check := func() fixScreen {
		t.Helper()
		status, err := f.takeScoped(t.Context(), dir, true, baseline, "", crq.V3Transfer{Repos: []string{"o/r"}}, scan)
		if err != nil || status.Observation == nil || len(status.Observation.Fixes) != 1 {
			t.Fatal("expected a fix decision", err, status.Observation)
		}
		if data, err := json.Marshal(status); err != nil || strings.Contains(string(data), "private") {
			t.Fatal("screening exported private evidence or host configuration", string(data), err)
		}
		return status.Observation.Fixes[0]
	}
	if row := check(); row.Findings != 1 || row.AutomaticBlocked || row.CodexProblem != "" || row.InScope != nil || row.Runner != "" {
		t.Fatalf("screen without report: %+v", row)
	}
	var err error
	scan.host, err = parseFixerReport([]byte(report))
	if err != nil {
		t.Fatal(err)
	}
	if row := check(); row.PR != 1 || !row.ExcludedPR || row.HostProblems != 1 || row.InScope == nil || *row.InScope != 1 || len(row.ValidatorSHA256) != 64 {
		t.Fatalf("file match must stay distinct from host permissions: %+v", row)
	}
	client.raw = strings.Replace(client.raw, `"id":"root"`, `"id":"root","isOutdated":true`, 1)
	client.raw = strings.Replace(client.raw, "private/file.go", "other/file.go", 1)
	if row := check(); row.InScope == nil || *row.InScope != 0 || !strings.Contains(row.CodexProblem, "verified location") {
		t.Fatalf("outdated source outside scope: %+v", row)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) || client.reads != 3 {
		t.Fatal("unexpected writer directory or additional reads", err, client.reads)
	}
	for _, args := range [][]string{
		{"take", "--fixer-report", "file"},
		{"check", "--fixer-report", "file"},
		{"check", "--observe", "--fixer-report", "-"},
	} {
		err := cutoverCommand(t.Context(), dir, append(args, "--repos", "o/r", "-"), nil, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "fixer-report") {
			t.Fatal("accepted a report outside a read-only preview with distinct inputs", args, err)
		}
	}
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
		return f.takeScoped(ctx, dir, true, baseline, "", transfer, &cutoverScan{client: client})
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
	if _, err := f.takeScoped(ctx, dir, false, baseline, "", transfer, &cutoverScan{client: client}); err == nil {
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
