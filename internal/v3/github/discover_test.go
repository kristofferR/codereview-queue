package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type fakeDiscovery struct {
	lookups  int
	cycle    bool
	pages    int
	pageErr  error
	lastPage *gh.RepoState
}

func (c *fakeDiscovery) DiscoverRepos(_ context.Context, repos []string) (map[string]gh.RepoState, error) {
	c.lookups++
	if len(repos) != 3 {
		return nil, fmt.Errorf("unexpected lookup %v", repos)
	}
	return map[string]gh.RepoState{
		"org/current": {Name: "Org/Current", OpenCount: 1090, PRs: []gh.SearchPR{{Number: 1}}, Next: "2", Signals: gh.RepoSignals{Visibility: "PUBLIC", Stars: 42}},
		"org/old":     {Name: "Org/Renamed"},
		"org/missing": {Missing: true},
		"org/other":   {Name: "Org/Other", OpenCount: 1, PRs: []gh.SearchPR{{Number: 2}}},
	}, nil
}

func (c *fakeDiscovery) MoreDiscoveredPRs(_ context.Context, repo, cursor string) gh.RepoState {
	c.pages++
	if c.lastPage != nil {
		return *c.lastPage
	}
	if c.pageErr != nil {
		return gh.RepoState{Err: c.pageErr}
	}
	if c.pages > 12 {
		return gh.RepoState{Err: errors.New("runaway pagination")}
	}
	if repo != "org/current" {
		return gh.RepoState{Err: fmt.Errorf("unexpected continuation %q", repo)}
	}
	n, err := strconv.Atoi(cursor)
	if err != nil {
		return gh.RepoState{Err: err}
	}
	out := []gh.SearchPR{{Number: n - 1}}
	for i := n; i < n+99; i++ {
		out = append(out, gh.SearchPR{Number: i})
	}
	if !c.cycle {
		cursor = ""
		if n+99 <= 1000 {
			cursor = strconv.Itoa(n + 99)
		}
	}
	return gh.RepoState{Name: repo, OpenCount: 1090, PRs: out, Next: cursor}
}

func TestDiscoverChangedRepositoryOnEmptyLastPage(t *testing.T) {
	for _, page := range []gh.RepoState{{Name: "org/current", Archived: true}, {Name: "Org/New"}, {Name: "Org/New", Err: errors.New("incomplete pull connection")}} {
		c := &fakeDiscovery{lastPage: &page}
		coverage, _ := Discover(t.Context(), c, []string{"org/current", "org/other", "org/old"}, func(string, int, string) {})
		got := coverage["org/current"]
		if got.Signals.Visibility != "" || got.Archived != page.Archived || page.Err != nil && !errors.Is(got.Err, page.Err) ||
			!page.Archived && (got.RenamedTo != "org/new" || got.Err == nil) {
			t.Fatalf("unexpected final page status: %+v", got)
		}
	}
}

func TestDiscoverBeyondSearchCap(t *testing.T) {
	client := &fakeDiscovery{}
	got := map[string][]int{}
	coverage, err := Discover(t.Context(), client, []string{"org/missing", "org/current", "org/other"}, func(repo string, pr int, _ string) {
		got[repo] = append(got[repo], pr)
	})
	want := make([]int, 1090)
	for i := range want {
		want[i] = i + 1
	}
	if coverage["org/current"].Open != 1090 || coverage["org/current"].Signals.Stars != 42 || coverage["org/other"].Open != 1 || !errors.Is(coverage["org/missing"].Err, gh.ErrNotFound) {
		t.Fatalf("mixed coverage: %+v", coverage)
	}
	if !errors.Is(err, gh.ErrNotFound) || !slices.Equal(got["org/current"], want) || !slices.Equal(got["org/other"], []int{2}) || len(got) != 2 || client.lookups != 1 {
		t.Fatalf("visits %v, lookup calls %d, error %v", got, client.lookups, err)
	}
}

func TestDiscoverRejectsRenameAndRepeatedCursor(t *testing.T) {
	client := &fakeDiscovery{cycle: true}
	got := map[string][]int{}
	coverage, err := Discover(t.Context(), client, []string{"org/current", "org/other", "org/other", "org/old"}, func(repo string, pr int, _ string) {
		got[repo] = append(got[repo], pr)
	})
	want := make([]int, 100)
	if coverage["org/current"].Signals.Visibility != "" {
		t.Fatal("retained signals from an incomplete listing")
	}
	for i := range want {
		want[i] = i + 1
	}
	if err == nil || !strings.Contains(err.Error(), "org/renamed") || !strings.Contains(err.Error(), "repeated") || !slices.Equal(got["org/current"], want) || !slices.Equal(got["org/other"], []int{2}) || len(got) != 2 || client.pages != 1 {
		t.Fatalf("visits %v, error %v", got, err)
	}
}

func TestDiscoverStopsOnSharedThrottle(t *testing.T) {
	client := &fakeDiscovery{pageErr: &gh.RateLimitError{Kind: "graphql"}}
	got := map[string][]int{}
	coverage, err := Discover(t.Context(), client, []string{"org/missing", "org/current", "org/other"}, func(repo string, pr int, _ string) {
		got[repo] = append(got[repo], pr)
	})
	if len(coverage) != 2 || !gh.IsThrottled(coverage["org/current"].Err) {
		t.Fatalf("unexpected throttle coverage: %+v", coverage)
	}
	if !gh.IsThrottled(err) || !slices.Equal(got["org/current"], []int{1}) || len(got) != 1 {
		t.Fatalf("visits %v, error %v", got, err)
	}
}

type stalledDiscovery struct{ page bool }

func (c stalledDiscovery) DiscoverRepos(ctx context.Context, _ []string) (map[string]gh.RepoState, error) {
	if c.page {
		return map[string]gh.RepoState{"org/repo": {Name: "org/repo", PRs: []gh.SearchPR{{Number: 1}}, Next: "next"}}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c stalledDiscovery) MoreDiscoveredPRs(ctx context.Context, _, _ string) gh.RepoState {
	<-ctx.Done()
	return gh.RepoState{Err: ctx.Err()}
}

func TestDiscoveryBoundsEachExchange(t *testing.T) {
	for _, page := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			_, err := Discover(t.Context(), stalledDiscovery{page: page}, []string{"org/repo"}, func(string, int, string) {
				// Queue backpressure must not use up the next exchange's deadline.
				time.Sleep(3 * time.Minute)
			})
			want := 2 * time.Minute
			if page {
				want += 3 * time.Minute
			}
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != want {
				t.Fatalf("page=%t: elapsed %s, error %v", page, time.Since(started), err)
			}
		})
	}
}
