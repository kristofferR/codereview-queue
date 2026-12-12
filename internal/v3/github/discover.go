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

// Discover traverses each repository's open pull connection. GitHub's search
// API stops after 1,000 results, even when more pages exist. A broken listing
// for one repository should not hide work in healthy repositories.
func Discover(ctx context.Context, client DiscoveryClient, repos []string, visit func(repo string, pr int)) error {
	seen := map[string]bool{}
	targets := make([]string, 0, len(repos))
	for _, repo := range repos {
		if !v3.ValidRepo(repo) {
			return fmt.Errorf("invalid repository %q", repo)
		}
		if !seen[repo] {
			seen[repo] = true
			targets = append(targets, repo)
		}
	}
	if len(targets) == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	// Bound each exchange, not the sweep: visiting a page can wait on queue space.
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	listed, err := client.LookupRepos(requestCtx, targets, nil, false)
	cancel()
	if err != nil {
		return err
	}
	var errs []error
	for _, repo := range targets {
		found, ok := listed[repo]
		switch {
		case found.Err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", repo, found.Err))
			continue
		case !ok || found.Missing:
			errs = append(errs, fmt.Errorf("%s: %w", repo, gh.ErrNotFound))
			continue
		case found.Archived:
			continue
		}
		name := strings.ToLower(found.Name)
		if name != repo {
			errs = append(errs, fmt.Errorf("%s: repository is now %q, check its allowlist and policy", repo, name))
			continue
		}
		cursors := map[string]bool{}
		visited := map[int]bool{}
		page, cursor := found.PRs, found.Next
		for {
			for _, pr := range page {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// A PR edited while paging can appear twice.
				if pr.Number < 1 || pr.Repo != "" && !strings.EqualFold(pr.Repo, name) {
					errs = append(errs, fmt.Errorf("%s: invalid or mismatched pull in listing", name))
					continue
				}
				if !visited[pr.Number] {
					visit(name, pr.Number)
					visited[pr.Number] = true
				}
			}
			if cursor == "" {
				break
			}
			if cursors[cursor] {
				errs = append(errs, fmt.Errorf("%s: repeated open pull cursor", name))
				break
			}
			cursors[cursor] = true
			requestCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			page, cursor, err = client.MoreOpenPRs(requestCtx, name, cursor, false)
			cancel()
			if err != nil {
				if gh.IsThrottled(err) || gh.IsServerUnreachable(err) || ctx.Err() != nil {
					return err
				}
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				break
			}
		}
	}
	return errors.Join(errs...)
}
