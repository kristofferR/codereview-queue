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
	LookupRepos(context.Context, []string, []string, bool) (map[string]gh.RepoState, error)
	MoreOpenPRs(context.Context, string, string, bool) ([]gh.SearchPR, string, error)
}

type Listing struct {
	Open      int
	RenamedTo string
	Archived  bool
	Err       error
}

// Discover reports coverage separately for every requested repository. A
// partial listing still contributes work. A shared throttle stops the sweep.
func Discover(ctx context.Context, client DiscoveryClient, repos []string, visit func(repo string, pr int)) (map[string]Listing, error) {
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
	listed, err := client.LookupRepos(requestCtx, targets, nil, false)
	cancel()
	if err != nil {
		return nil, err
	}
	coverage := make(map[string]Listing, len(targets))
	var errs []error
	for _, repo := range targets {
		found, ok := listed[repo]
		var result Listing
		switch {
		case found.Err != nil:
			result.Err = found.Err
		case !ok || found.Missing:
			result.Err = gh.ErrNotFound
		case !strings.EqualFold(found.Name, repo):
			if name := strings.ToLower(found.Name); v3.ValidRepo(name) {
				result.RenamedTo = name
			}
			result.Err = fmt.Errorf("repository is now %q, check its allowlist and policy", result.RenamedTo)
		case found.Archived:
			result.Archived = true
		default:
			result.Open, result.Err = visitPages(ctx, client, repo, found, visit)
		}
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

func visitPages(ctx context.Context, client DiscoveryClient, repo string, found gh.RepoState, visit func(string, int)) (int, error) {
	cursors := map[string]bool{}
	visited := map[int]bool{}
	page, cursor := found.PRs, found.Next
	var invalid error
	for {
		for _, pr := range page {
			if ctx.Err() != nil {
				return len(visited), ctx.Err()
			}
			// A PR edited while paging can appear twice.
			if pr.Number < 1 || pr.Repo != "" && !strings.EqualFold(pr.Repo, repo) {
				invalid = errors.New("invalid or mismatched pull in listing")
				continue
			}
			if !visited[pr.Number] {
				visit(repo, pr.Number)
				visited[pr.Number] = true
			}
		}
		if cursor == "" {
			return len(visited), invalid
		}
		if cursors[cursor] {
			return len(visited), errors.New("repeated open pull cursor")
		}
		cursors[cursor] = true
		requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		var err error
		page, cursor, err = client.MoreOpenPRs(requestCtx, repo, cursor, false)
		cancel()
		if err != nil {
			return len(visited), err
		}
	}
}
