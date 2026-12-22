package writer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// A native writer needs nothing but its own journal. The journal says what
// it may do, so its authority is read there right before every action.

func (c *control) activateNative(ctx context.Context, dir string, takeOver bool, client *gh.GitHub) error {
	var used bool
	c.store.Read(func(s *v3.State) { used = s.Native() })
	if err := claimDirectory(dir, used, takeOver); err != nil {
		return err
	}
	if err := client.CheckWrites(); err != nil {
		return err
	}
	c.actNatively(&authority{client: client})
	c.owners = client
	return nil
}

// actNatively fills in an authority that asks the journal every time.
func (c *control) actNatively(a *authority) {
	owned := &atomic.Pointer[map[string]bool]{}
	c.reload = func() {
		c.store.Read(func(s *v3.State) {
			repos := map[string]bool{}
			for _, r := range s.Repos() {
				repos[r.Repo] = true
			}
			owned.Store(&repos)
		})
	}
	c.reload()
	a.owned = func(repo string) bool { return (*owned.Load())[repo] }
	a.skip = func(author, body string, labels []string) string {
		var f v3.Filters
		c.store.Read(func(s *v3.State) { f = s.Filters() })
		return f.Excludes(author, body, labels)
	}
	a.check = func(ctx context.Context, t v3.Target, autofix bool) (err error) {
		c.store.Read(func(s *v3.State) {
			r, _ := s.RepoSettings(t.Repo)
			switch {
			case !s.Owns(t.Repo):
				err = fmt.Errorf("%s is not in this queue", t.Repo)
			case autofix && !r.Autofix:
				err = errors.New("autofix is disabled for this repository")
			}
		})
		return errors.Join(err, ctx.Err())
	}
	a.reviewer = func(ctx context.Context, cmd v3.Command) error {
		if err := a.check(ctx, cmd.Target, false); err != nil {
			return err
		}
		var err error
		c.store.Read(func(s *v3.State) {
			r := s.Policy.Reviewers[cmd.Reviewer]
			if r.Command == "" || r.Command != cmd.ReviewerConfig.Command || !strings.EqualFold(r.Login, cmd.ReviewerConfig.Login) {
				err = errors.New("the reviewer changed since this request was chosen")
				return
			}
			if s.AccountOut(cmd.Reviewer, cmd.Repo) {
				err = errors.New("the reviewer's account is out")
			}
		})
		return err
	}
	c.active = a
}

// learnReviewers adds the bots this version knows and the journal does not.
// The journal keeps its own copy of the catalog, with the changes made there.
func (c *control) learnReviewers(known map[string]v3.Reviewer) error {
	for _, name := range slices.Sorted(maps.Keys(known)) {
		err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
			if !s.Native() {
				return v3.Event{}, errUnchanged
			}
			for have, r := range s.Policy.Reviewers {
				if have == name || r.Login != "" && strings.EqualFold(r.Login, known[name].Login) {
					return v3.Event{}, errUnchanged
				}
			}
			return v3.Event{ReviewerEdit: &v3.ReviewerEdit{Name: name, Set: known[name]}}, nil
		})
		if err != nil && !errors.Is(err, errUnchanged) {
			return fmt.Errorf("add reviewer %s: %w", name, err)
		}
	}
	return nil
}

// repoList is what `repos` shows: what applies to each repository, and which
// of it was set for that repository itself.
type repoList struct {
	Everywhere v3.Options      `json:"everywhere"`
	Repos      []repoLine      `json:"repos"`
	Owners     []v3.RepoRecord `json:"owners,omitempty"`
	Removed    []v3.RepoRecord `json:"removed,omitempty"`
}

type repoLine struct {
	v3.RepoSettings
	Own []string `json:"own,omitempty"`
}

func listRepos(s *v3.State) repoList {
	all, _ := s.RepoRecord(v3.Everywhere)
	out := repoList{Everywhere: all.Options, Repos: []repoLine{}, Owners: s.Owners(), Removed: s.RemovedRepos()}
	for _, r := range s.Repos() {
		record, _ := s.RepoRecord(r.Repo)
		out.Repos = append(out.Repos, repoLine{r, record.Set()})
	}
	return out
}

// reviewerView is what `reviewers` shows: who reviews here, the rules that
// say so, whose account is out, and everyone that could be asked.
type reviewerView struct {
	Repo     string                 `json:"repo,omitempty"`
	Selected []v3.Choice            `json:"selected"`
	Rules    []v3.Rule              `json:"rules"`
	Out      []v3.Outage            `json:"accounts_out,omitempty"`
	Known    map[string]v3.Reviewer `json:"known"`
	// Until is when a reviewer that reported a cooldown can be asked again.
	Until  map[string]time.Time `json:"until,omitempty"`
	Owners []string             `json:"owners,omitempty"`
}

// settingsRoutes serves a native journal's settings on the private socket.
// Every write takes the revision of the settings somebody looked at, as
// ?revision=N, and is refused if they have changed since.
func (c *control) settingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/repos", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) { return listRepos(s), nil })
	})
	mux.HandleFunc("PUT /api/repos", saving(c, func(in repoPatch) settingsChange { return settingsChange{Repo: &in} }))
	mux.HandleFunc("GET /api/filters", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) { return s.Filters(), nil })
	})
	mux.HandleFunc("PUT /api/filters", saving(c, func(in v3.Filters) settingsChange { return settingsChange{Filters: &in} }))
	mux.HandleFunc("GET /api/reviewers", func(w http.ResponseWriter, r *http.Request) {
		repo := strings.ToLower(r.URL.Query().Get("repo"))
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			view := reviewerView{Repo: repo, Selected: s.Policy.Choices(v3.Pull{Target: v3.Target{Repo: repo}}, now), Known: s.Policy.Reviewers}
			for _, key := range slices.Sorted(maps.Keys(s.Outages())) {
				view.Out = append(view.Out, s.Outages()[key])
			}
			view.Until = maps.Clone(s.Until)
			maps.DeleteFunc(view.Until, func(_ string, until time.Time) bool { return !until.After(now) })
			for _, r := range s.Repos() {
				if owner, _, _ := strings.Cut(r.Repo, "/"); !slices.Contains(view.Owners, owner) {
					view.Owners = append(view.Owners, owner)
				}
			}
			for _, rule := range s.Policy.Rules {
				if len(rule.Reviewers) > 0 && (repo == "" || rule.Scope.Repo == "" || rule.Scope.Repo == repo) {
					view.Rules = append(view.Rules, rule)
				}
			}
			return view, nil
		})
	})
	mux.HandleFunc("PUT /api/reviewers", saving(c, func(in reviewerPatch) settingsChange { return settingsChange{Reviewer: &in} }))
	mux.HandleFunc("POST /api/reviewers", saving(c, func(in reviewerList) settingsChange {
		in.keepDeadline = true
		return settingsChange{Reviewers: &in}
	}))
	mux.HandleFunc("DELETE /api/reviewers", func(w http.ResponseWriter, r *http.Request) {
		repo := cmp.Or(strings.ToLower(r.URL.Query().Get("repo")), v3.Everywhere)
		_, err := c.save(revisionOf(r), settingsChange{ClearReviewers: repo})
		ack(w, err)
	})
	mux.HandleFunc("PUT /api/accounts", saving(c, func(in accountChange) settingsChange { return settingsChange{Account: &in} }))
	mux.HandleFunc("PUT /api/rule", saving(c, func(in v3.Rule) settingsChange { return settingsChange{Rule: &in} }))
	mux.HandleFunc("DELETE /api/rule", func(w http.ResponseWriter, r *http.Request) {
		_, err := c.save(revisionOf(r), settingsChange{RemoveRule: r.URL.Query().Get("id")})
		ack(w, err)
	})
	mux.HandleFunc("POST /api/settings/preview", func(w http.ResponseWriter, r *http.Request) {
		var in settingsChanges
		if !decodeRequest(w, r, &in) {
			return
		}
		var view previewView
		var err error
		c.store.Read(func(s *v3.State) { view, err = c.preview(s, time.Now().UTC(), revisionOf(r), in.Changes) })
		respond(w, view, err)
	})
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var in settingsChanges
		if !decodeRequest(w, r, &in) {
			return
		}
		revision, err := c.save(revisionOf(r), in.Changes...)
		respond(w, map[string]any{"accepted": err == nil, "revision": revision}, err)
	})
}

// setting journals one change and applies it to everything already running.
func (c *control) setting(change func(*v3.State, time.Time) (v3.Event, error)) error {
	err := c.whenSent(change)
	if errors.Is(err, errUnchanged) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.applySettings()
}

// whenSent writes a change, giving a request that is being sent right now a
// moment to finish. A lost reply takes longer, and then the caller is told.
func (c *control) whenSent(change func(*v3.State, time.Time) (v3.Event, error)) error {
	for end := time.After(15 * time.Second); ; {
		c.mu.Lock()
		changed := c.changed
		c.mu.Unlock()
		err := c.write(change)
		if !errors.Is(err, v3.ErrSending) {
			return err
		}
		select {
		case <-changed:
		case <-end:
			return err
		}
	}
}

// applySettings brings a native writer in line with its journal.
func (c *control) applySettings() error {
	if c.reload == nil {
		return nil
	}
	c.applying.Lock()
	defer c.applying.Unlock()
	c.reload()
	if c.intake == nil {
		return nil
	}
	var repos []string
	c.store.Read(func(s *v3.State) {
		for _, r := range s.Repos() {
			repos = append(repos, r.Repo)
		}
	})
	return c.intake.SetRepos(repos)
}
