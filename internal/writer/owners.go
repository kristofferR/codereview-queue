package writer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

type ownerLister interface {
	ListOwnerRepos(ctx context.Context, owner string, limit int) ([]gh.Repo, error)
}

// How often to look for new and renamed repositories, and how many one
// owner may have.
const (
	followInterval = 10 * time.Minute
	ownerRepoLimit = 10_000
)

// followRepos keeps a native journal's repositories in line with GitHub: it
// follows renames and adds what an "owner/*" record covers.
func (c *control) followRepos(ctx context.Context) {
	for ctx.Err() == nil {
		err := errors.Join(c.followRenames(), c.adoptRepos(ctx, c.owners))
		err = errors.Join(err, c.dropReplaced(err == nil))
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "crq: following repositories: %v\n", err)
		}
		select {
		case <-ctx.Done():
		case <-c.adopt:
		case <-time.After(followInterval):
		}
	}
}

// adoptRepos adds each repository an owner has that the token user may
// administer. One that was removed by hand stays removed, also under a new
// name.
func (c *control) adoptRepos(ctx context.Context, from ownerLister) error {
	var owners []v3.RepoRecord
	c.store.Read(func(s *v3.State) { owners = s.Owners() })
	var errs []error
	changed := false
	for _, owner := range owners {
		name := strings.TrimSuffix(owner.Repo, "/*")
		repos, err := from.ListOwnerRepos(ctx, name, ownerRepoLimit)
		if err != nil {
			errs = append(errs, fmt.Errorf("list %s: %w", owner.Repo, err))
			continue
		}
		for _, repo := range repos {
			full := strings.ToLower(repo.FullName)
			if !v3.ValidRepo(full) || !strings.HasPrefix(full, name+"/") {
				continue
			}
			err := c.whenSent(func(s *v3.State, _ time.Time) (v3.Event, error) {
				if !slices.ContainsFunc(s.Owners(), func(r v3.RepoRecord) bool { return r.Repo == owner.Repo }) {
					return v3.Event{}, errUnchanged
				}
				return adoption(s, full, repo)
			})
			if changed = changed || err == nil; err != nil && !errors.Is(err, errUnchanged) {
				errs = append(errs, fmt.Errorf("add %s: %w", full, err))
			}
		}
	}
	if changed {
		errs = append(errs, c.applySettings())
	}
	return errors.Join(errs...)
}

// adoption is the next step for one of an owner's repositories, if any.
func adoption(s *v3.State, name string, repo gh.Repo) (v3.Event, error) {
	cur, known := s.RepoRecord(name)
	switch old := s.RepoWithID(repo.ID); {
	case old != "" && old != name:
		return v3.Event{Rename: &v3.Rename{From: old, To: name}}, nil
	case known && cur.ID == 0 && repo.ID != 0:
		cur.ID = repo.ID
		return v3.Event{Repo: &cur}, nil
	case known:
		return v3.Event{}, errUnchanged
	case repo.Archived || !repo.Permissions.Admin:
		return v3.Event{}, errUnchanged
	}
	return v3.Event{Repo: &v3.RepoRecord{Repo: name, ID: repo.ID}}, nil // its options come from the owner's record
}

// followRenames uses what scans of the watched names showed. They also give
// each repository its ID, so that a later rename or removal can follow it.
func (c *control) followRenames() error {
	if c.intake == nil {
		return nil
	}
	var errs []error
	for old, scan := range c.intake.Status().Repositories {
		if scan.RenamedTo == "" {
			errs = append(errs, c.learnID(old, scan.ID))
			continue
		}
		if err := c.renameRepo(old, scan.RenamedTo); err != nil {
			errs = append(errs, fmt.Errorf("follow %s to %s: %w", old, scan.RenamedTo, err))
		}
	}
	return errors.Join(errs...)
}

// dropReplaced stops at a name that another repository has taken. Nobody
// asked for that one to be reviewed. Under an "owner/*" record it waits for a
// complete listing, which may still show where the first one went.
func (c *control) dropReplaced(listed bool) error {
	if c.intake == nil {
		return nil
	}
	var errs []error
	for repo, scan := range c.intake.Status().Repositories {
		err := c.setting(func(s *v3.State, _ time.Time) (v3.Event, error) {
			cur, _ := s.RepoRecord(repo)
			owner, _, _ := strings.Cut(repo, "/")
			if !listed && slices.ContainsFunc(s.Owners(), func(r v3.RepoRecord) bool { return r.Repo == owner+"/*" }) {
				return v3.Event{}, errUnchanged
			}
			if !s.Owns(repo) || scan.ID == 0 || cur.ID == 0 || cur.ID == scan.ID || scan.RenamedTo != "" {
				return v3.Event{}, errUnchanged
			}
			cur.Removed, cur.Reason = true, "another repository has this name now"
			return v3.Event{Repo: &cur}, nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("stop reviewing %s: %w", repo, err))
		}
	}
	return errors.Join(errs...)
}

// checkID ties a name to the first repository read there. Later reads have
// to come from the same one.
func (c *control) checkID(repo string, id int64) error {
	if err := c.learnID(repo, id); err != nil {
		return err
	}
	var known int64
	c.store.Read(func(s *v3.State) {
		set, _ := s.RepoSettings(repo)
		known = set.ID
	})
	if known != 0 && known != id {
		return fmt.Errorf("another repository has the name %s now", repo)
	}
	return nil
}

func (c *control) learnID(repo string, id int64) error {
	err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
		cur, known := s.RepoRecord(repo)
		if id == 0 || !known || cur.ID != 0 || s.RepoWithID(id) != "" {
			return v3.Event{}, errUnchanged
		}
		cur.ID = id
		return v3.Event{Repo: &cur}, nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

func (c *control) renameRepo(from, to string) error {
	return c.setting(func(s *v3.State, _ time.Time) (v3.Event, error) {
		if !s.Owns(from) { // removed by hand, or already followed
			return v3.Event{}, errUnchanged
		}
		return v3.Event{Rename: &v3.Rename{From: from, To: to}}, nil
	})
}
