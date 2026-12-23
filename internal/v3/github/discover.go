// Package github reads pull requests through crq's shared GitHub transport.
// It does not need state or a client capable of posting reviews.
package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

type DiscoveryClient interface {
	DiscoverRepos(context.Context, []string) (map[string]gh.RepoState, error)
	MoreDiscoveredPRs(context.Context, string, string) gh.RepoState
}

type Listing struct {
	ID        int64
	Open      int
	RenamedTo string
	Archived  bool
	Signals   gh.RepoSignals
	Err       error
}

// Discover reports coverage separately for every requested repository. A
// partial listing still contributes work. A shared throttle stops the sweep.
func Discover(ctx context.Context, client DiscoveryClient, repos []string, visit func(repo string, pr int, stamp string)) (map[string]Listing, error) {
	seen := map[string]bool{}
	targets := make([]string, 0, len(repos))
	for _, repo := range repos {
		if !v3.ValidRepo(repo) {
			return nil, fmt.Errorf("invalid repository %q", repo)
		}
		if !seen[repo] {
			seen[repo] = true
			targets = append(targets, repo)
		}
	}
	if len(targets) == 0 || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Bound each exchange, not the sweep: visiting a page can wait on queue space.
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	listed, err := client.DiscoverRepos(requestCtx, targets)
	cancel()
	if err != nil {
		return nil, err
	}
	coverage := make(map[string]Listing, len(targets))
	var errs []error
	for _, repo := range targets {
		found, ok := listed[repo]
		if !ok {
			found.Missing = true
		}
		result := visitPages(ctx, client, repo, found, visit)
		coverage[repo] = result
		if result.Err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", repo, result.Err))
			if gh.IsThrottled(result.Err) || gh.IsServerUnreachable(result.Err) || ctx.Err() != nil {
				break
			}
		}
	}
	return coverage, errors.Join(errs...)
}

func visitPages(ctx context.Context, client DiscoveryClient, repo string, page gh.RepoState, visit func(string, int, string)) Listing {
	cursors := map[string]bool{}
	visited := map[int]bool{}
	signals := page.Signals
	total := page.OpenCount
	result := Listing{ID: page.ID}
	for {
		if name := strings.ToLower(page.Name); !strings.EqualFold(page.Name, repo) && v3.ValidRepo(name) {
			result.RenamedTo = name
		}
		switch {
		case page.Err != nil:
			result.Err = page.Err
			return result
		case page.Missing:
			result.Err = gh.ErrNotFound
			return result
		case !strings.EqualFold(page.Name, repo):
			result.Err = fmt.Errorf("repository is now %q, check its allowlist and policy", result.RenamedTo)
			return result
		case page.Archived:
			result.Archived = true
			return result
		}
		if page.OpenCount != total {
			result.Err = errors.New("open pull count changed during discovery")
		}
		for _, pr := range page.PRs {
			if ctx.Err() != nil {
				result.Err = ctx.Err()
				return result
			}
			// A PR edited while paging can appear twice.
			if pr.Number < 1 || pr.Repo != "" && !strings.EqualFold(pr.Repo, repo) {
				result.Err = errors.New("invalid or mismatched pull in listing")
				continue
			}
			if !visited[pr.Number] {
				visit(repo, pr.Number, pr.Stamp)
				visited[pr.Number] = true
				result.Open++
			}
		}
		if page.Next == "" {
			// UPDATED_AT can move an open PR across the cursor without
			// changing totalCount. Duplicates cannot fill the missing slot.
			if result.Err == nil && result.Open != total {
				result.Err = fmt.Errorf("discovered %d of %d open pull requests", result.Open, total)
			}
			if result.Err == nil {
				result.Signals = signals
			}
			return result
		}
		if cursors[page.Next] {
			result.Err = errors.New("repeated open pull cursor")
			return result
		}
		cursors[page.Next] = true
		requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		page = client.MoreDiscoveredPRs(requestCtx, repo, page.Next)
		cancel()
	}
}

// ErrManyPulls means a branch name alone does not settle which one is meant.
var ErrManyPulls = errors.New("multiple open PRs on the branch, specify REPO PR")

// OpenPull finds the open pull request that repo has for one of its own
// branches, or zero. Two of them are ambiguous.
func OpenPull(ctx context.Context, client Observer, repo, branch string) (int, error) {
	owner, name, _ := strings.Cut(repo, "/")
	var out struct {
		Repository *struct {
			PullRequests struct {
				PageInfo struct{ HasNextPage bool }
				Nodes    []struct {
					Number         int
					HeadRepository *struct{ NameWithOwner string }
				}
			}
		}
	}
	const query = `query OpenPull($owner:String!, $name:String!, $branch:String!) {
  repository(owner:$owner, name:$name) {
    pullRequests(states:OPEN, headRefName:$branch, first:20) { pageInfo { hasNextPage } nodes { number headRepository { nameWithOwner } } }
  }
}`
	if err := client.GraphQL(ctx, query, map[string]any{"owner": owner, "name": name, "branch": branch}, &out); err != nil {
		return 0, err
	}
	if out.Repository == nil {
		return 0, errors.New("repository not found")
	}
	pulls, pr := out.Repository.PullRequests, 0
	if pulls.PageInfo.HasNextPage {
		return 0, ErrManyPulls
	}
	for _, n := range pulls.Nodes {
		if n.HeadRepository == nil || !strings.EqualFold(n.HeadRepository.NameWithOwner, repo) {
			continue
		}
		if pr != 0 {
			return 0, ErrManyPulls
		}
		pr = n.Number
	}
	return pr, nil
}
