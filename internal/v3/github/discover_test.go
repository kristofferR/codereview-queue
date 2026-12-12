package github

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type fakeDiscovery struct {
	lookups int
	cycle   bool
	pages   int
	pageErr error
}

func (c *fakeDiscovery) LookupRepos(_ context.Context, repos, names []string, labels bool) (map[string]gh.RepoState, error) {
	c.lookups++
	if len(repos) != 3 || len(names) != 0 || labels {
		return nil, fmt.Errorf("unexpected lookup %v %v %t", repos, names, labels)
	}
	return map[string]gh.RepoState{
		"org/current": {Name: "Org/Current", PRs: []gh.SearchPR{{Number: 1}}, Next: "2"},
		"org/old":     {Name: "Org/Renamed"},
		"org/missing": {Missing: true},
		"org/other":   {Name: "Org/Other", PRs: []gh.SearchPR{{Number: 2}}},
	}, nil
}

func (c *fakeDiscovery) MoreOpenPRs(_ context.Context, repo, cursor string, labels bool) ([]gh.SearchPR, string, error) {
	c.pages++
	if c.pageErr != nil {
		return nil, "", c.pageErr
	}
	if c.pages > 12 {
		return nil, "", errors.New("runaway pagination")
	}
	if repo != "org/current" || labels {
		return nil, "", fmt.Errorf("unexpected continuation %q %t", repo, labels)
	}
	n, err := strconv.Atoi(cursor)
	if err != nil {
		return nil, "", err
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
	return out, cursor, nil
}

func TestDiscoverBeyondSearchCap(t *testing.T) {
	client := &fakeDiscovery{}
	got := map[string]int{}
	err := Discover(t.Context(), client, []string{"org/missing", "org/current", "org/other"}, func(repo string, pr int) {
		got[repo]++
	})
	if !errors.Is(err, gh.ErrNotFound) || got["org/current"] != 1090 || got["org/other"] != 1 || client.lookups != 1 {
		t.Fatalf("visits %v, lookup calls %d, error %v", got, client.lookups, err)
	}
}

func TestDiscoverRejectsRenameAndRepeatedCursor(t *testing.T) {
	client := &fakeDiscovery{cycle: true}
	n := 0
	err := Discover(t.Context(), client, []string{"org/current", "org/other", "org/other", "org/old"}, func(string, int) {
		n++
	})
	if err == nil || !strings.Contains(err.Error(), "org/renamed") || !strings.Contains(err.Error(), "repeated") || n != 101 || client.pages != 1 {
		t.Fatalf("visits %v, error %v", n, err)
	}
}

func TestDiscoverStopsOnSharedThrottle(t *testing.T) {
	client := &fakeDiscovery{pageErr: &gh.RateLimitError{Kind: "graphql"}}
	n := 0
	err := Discover(t.Context(), client, []string{"org/missing", "org/current", "org/other"}, func(string, int) {
		n++
	})
	if !gh.IsThrottled(err) || n != 1 {
		t.Fatalf("visits %v, error %v", n, err)
	}
}

type stalledDiscovery struct{ page bool }

func (c stalledDiscovery) LookupRepos(ctx context.Context, _ []string, _ []string, _ bool) (map[string]gh.RepoState, error) {
	if c.page {
		return map[string]gh.RepoState{"org/repo": {Name: "org/repo", PRs: []gh.SearchPR{{Number: 1}}, Next: "next"}}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (c stalledDiscovery) MoreOpenPRs(ctx context.Context, _, _ string, _ bool) ([]gh.SearchPR, string, error) {
	<-ctx.Done()
	return nil, "", ctx.Err()
}

func TestDiscoveryBoundsEachExchange(t *testing.T) {
	for _, page := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			err := Discover(t.Context(), stalledDiscovery{page: page}, []string{"org/repo"}, func(string, int) {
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
