package writer

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
)

// A native writer needs nothing but its own journal. The journal says what
// it may do, so its authority is read there right before every action.

const ownerFile = "owner.json"

// claimDirectory binds a native journal to this machine and path. A copy must
// never act on GitHub beside the original. A used journal without its claim
// is a copy too. takeOver says a person knows the original is gone.
func claimDirectory(dir string, used, takeOver bool) error {
	path := filepath.Join(dir, ownerFile)
	const advice = "If the original is gone, start it once with --take-over"
	var owner struct {
		Nonce string `json:"nonce"`
		ID    string `json:"id"`
	}
	data, err := os.ReadFile(path)
	switch {
	case takeOver || errors.Is(err, os.ErrNotExist) && !used:
	case errors.Is(err, os.ErrNotExist):
		return errors.New("this journal was used before, but not from here. " + advice)
	case err != nil:
		return err
	default:
		if err := v3.Decode(data, &owner); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if id, _, err := ownershipID(dir, owner.Nonce); err != nil || id != owner.ID {
			return errors.New("this journal belongs to another machine or directory. " + advice)
		}
		return nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	owner.Nonce = fmt.Sprintf("%x", nonce)
	if owner.ID, _, err = ownershipID(dir, owner.Nonce); err != nil {
		return err
	}
	if data, err = json.Marshal(owner); err != nil {
		return err
	}
	if takeOver {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return saveOnce(dir, ownerFile, data)
}

func (c *control) activateNative(ctx context.Context, dir string, takeOver bool, connect gatewayFunc) error {
	var used bool
	c.store.Read(func(s *v3.State) { used = s.Native() })
	if err := claimDirectory(dir, used, takeOver); err != nil {
		return err
	}
	client, cfg, err := connect("crq-v3")
	if err != nil {
		return err
	}
	if cfg.DryRun {
		return errors.New("an active writer is unavailable in dry-run mode")
	}
	if err := client.CheckCommentGateway(ctx); err != nil {
		return err
	}
	c.actNatively(&authority{client: client})
	c.owners = client
	return nil
}

func exclusion(f v3.Filters) func(author, body string, labels []string) string {
	cfg := crq.Config{SkipAuthors: map[string]bool{}, SkipLabels: map[string]bool{}, SkipMarker: f.SkipMarker}
	for _, name := range f.SkipAuthors {
		cfg.SkipAuthors[dialect.NormalizeBotName(name)] = true
	}
	for _, name := range f.SkipLabels {
		cfg.SkipLabels[name] = true
	}
	return cfg.ReviewExclusion
}

// inactive reports a permission for a repository the journal no longer
// reviews. Removing one must not keep the writer from starting.
func (c *control) inactive(repo, flag string) bool {
	if c.owners == nil || !v3.ValidRepo(repo) || c.active.owns(repo) {
		return false
	}
	fmt.Fprintf(os.Stderr, "crq-v3: %s names %s, which this journal does not review\n", flag, repo)
	return true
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
		return exclusion(f)(author, body, labels)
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
	a.reviewer = func(ctx context.Context, cmd v3.Command) (trigger, error) {
		if err := a.check(ctx, cmd.Target, false); err != nil {
			return trigger{}, err
		}
		var t trigger
		var err error
		c.store.Read(func(s *v3.State) {
			r := s.Policy.Reviewers[cmd.Reviewer]
			if r.Command == "" || r.Command != cmd.ReviewerConfig.Command || !strings.EqualFold(r.Login, cmd.ReviewerConfig.Login) {
				err = errors.New("the reviewer changed since this request was chosen")
				return
			}
			if s.AccountOut(cmd.Reviewer, cmd.Repo) {
				err = errors.New("the reviewer's account is out")
				return
			}
			t.mode = "always" // the engine already waited for a self-start
		})
		return t, err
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

// repoList is what `repos` shows.
type repoList struct {
	Repos   []v3.RepoSettings `json:"repos"`
	Owners  []v3.RepoSettings `json:"owners,omitempty"`
	Removed []v3.RepoSettings `json:"removed,omitempty"`
}

// reviewerView is what `reviewers` shows: who reviews here, the rules that
// say so, whose account is out, and everyone that could be asked.
type reviewerView struct {
	Repo     string                 `json:"repo,omitempty"`
	Selected []v3.Choice            `json:"selected"`
	Rules    []v3.Rule              `json:"rules"`
	Out      []v3.Outage            `json:"accounts_out,omitempty"`
	Known    map[string]v3.Reviewer `json:"known"`
}

// repoPatch adds or removes a repository, or changes only the settings it
// names.
type repoPatch struct {
	Repo         string  `json:"repo"`
	Removed      bool    `json:"removed,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	Autofix      *bool   `json:"autofix,omitempty"`
	Merge        *string `json:"merge,omitempty"`
	KeepRequests *bool   `json:"keep_requests,omitempty"`
	Commands     *bool   `json:"commands,omitempty"`
	AutoReport   *bool   `json:"auto_report,omitempty"`
	AutoCleanup  *bool   `json:"auto_cleanup,omitempty"`
}

func (p repoPatch) apply(r v3.RepoSettings) v3.RepoSettings {
	switch {
	case p.Removed:
		return v3.RepoSettings{Repo: p.Repo, ID: r.ID, Removed: true, Reason: p.Reason}
	case r.Removed: // whatever has this name now is what the person means
		r = v3.RepoSettings{}
	}
	r.Repo = p.Repo
	replace(&r.Autofix, p.Autofix)
	replace(&r.Merge, p.Merge)
	replace(&r.KeepRequests, p.KeepRequests)
	replace(&r.Commands, p.Commands)
	replace(&r.AutoReport, p.AutoReport)
	replace(&r.AutoCleanup, p.AutoCleanup)
	return r
}

// reviewerList is everyone who reviews a repository, or the default.
type reviewerList struct {
	Repo      string                  `json:"repo,omitempty"`
	Reviewers map[string]v3.Selection `json:"reviewers"`
}

// reviewerPatch changes only the fields it names.
type reviewerPatch struct {
	Name      string       `json:"name"`
	Login     *string      `json:"login,omitempty"`
	Model     *string      `json:"model,omitempty"`
	Effort    *string      `json:"effort,omitempty"`
	Command   *string      `json:"command,omitempty"`
	Cents     *int64       `json:"cents,omitempty"`
	Slots     *int         `json:"slots,omitempty"`
	Interval  *v3.Duration `json:"interval,omitempty"`
	Lease     *v3.Duration `json:"lease,omitempty"`
	SelfStart *v3.Duration `json:"self_start,omitempty"`
	Cleanup   *string      `json:"cleanup,omitempty"`
}

func (p reviewerPatch) apply(r v3.Reviewer) v3.Reviewer {
	replace(&r.Login, p.Login)
	replace(&r.Model, p.Model)
	replace(&r.Effort, p.Effort)
	replace(&r.Command, p.Command)
	replace(&r.Slots, p.Slots)
	replace(&r.Interval, p.Interval)
	replace(&r.Lease, p.Lease)
	replace(&r.SelfStart, p.SelfStart)
	replace(&r.Cleanup, p.Cleanup)
	if p.Cents != nil {
		r.EstimateCents = p.Cents
	}
	return r
}

func replace[T any](field, value *T) {
	if value != nil {
		*field = *value
	}
}

type accountChange struct {
	Reviewer string `json:"reviewer"`
	Owner    string `json:"owner"`
	Out      bool   `json:"out"`
	Reason   string `json:"reason,omitempty"`
}

// settingsRoutes serves a native journal's settings on the private socket.
func (c *control) settingsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/repos", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) {
			return repoList{Repos: s.Repos(), Owners: s.Owners(), Removed: s.RemovedRepos()}, nil
		})
	})
	mux.HandleFunc("PUT /api/repos", func(w http.ResponseWriter, r *http.Request) {
		var in repoPatch
		if !decodeRequest(w, r, &in) {
			return
		}
		err := c.setRepo(in)
		if err == nil && strings.HasSuffix(in.Repo, "/*") && !in.Removed {
			select { // look for its repositories now, not at the next round
			case c.adopt <- struct{}{}:
			default:
			}
		}
		ack(w, err)
	})
	mux.HandleFunc("GET /api/filters", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) { return s.Filters(), nil })
	})
	mux.HandleFunc("PUT /api/filters", func(w http.ResponseWriter, r *http.Request) {
		var in v3.Filters
		if !decodeRequest(w, r, &in) {
			return
		}
		err := c.setting(func(*v3.State, time.Time) (v3.Event, error) { return v3.Event{Filters: &in}, nil })
		if err == nil && c.intake != nil {
			c.intake.Resweep()
		}
		ack(w, err)
	})
	mux.HandleFunc("GET /api/reviewers", func(w http.ResponseWriter, r *http.Request) {
		repo := strings.ToLower(r.URL.Query().Get("repo"))
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			view := reviewerView{Repo: repo, Selected: s.Policy.Choices(v3.Pull{Target: v3.Target{Repo: repo}}, now), Known: s.Policy.Reviewers}
			for _, key := range slices.Sorted(maps.Keys(s.Outages())) {
				view.Out = append(view.Out, s.Outages()[key])
			}
			for _, rule := range s.Policy.Rules {
				if len(rule.Reviewers) > 0 && (repo == "" || rule.Scope.Repo == "" || rule.Scope.Repo == repo) {
					view.Rules = append(view.Rules, rule)
				}
			}
			return view, nil
		})
	})
	mux.HandleFunc("PUT /api/reviewers", func(w http.ResponseWriter, r *http.Request) {
		var in reviewerPatch
		if decodeRequest(w, r, &in) {
			ack(w, c.setting(func(s *v3.State, _ time.Time) (v3.Event, error) {
				set := in.apply(s.Policy.Reviewers[in.Name])
				if set.Command != "" && !dispatch.SupportsCommand(set) {
					return v3.Event{}, fmt.Errorf("crq knows no such request for %s, and would never send it", in.Name)
				}
				return v3.Event{ReviewerEdit: &v3.ReviewerEdit{Name: in.Name, Set: set}}, nil
			}))
		}
	})
	mux.HandleFunc("POST /api/reviewers", func(w http.ResponseWriter, r *http.Request) {
		var in reviewerList
		if !decodeRequest(w, r, &in) {
			return
		}
		ack(w, c.setting(func(s *v3.State, _ time.Time) (v3.Event, error) {
			rule := v3.Rule{ID: v3.ReviewersRuleID(in.Repo), Scope: v3.Scope{Repo: in.Repo}}
			if i := slices.IndexFunc(s.Policy.Rules, func(r v3.Rule) bool { return r.ID == rule.ID }); i >= 0 {
				if !sameJSON(s.Policy.Rules[i].Scope, rule.Scope) {
					return v3.Event{}, fmt.Errorf("rule %s covers something else, remove it first", rule.ID)
				}
				rule = s.Policy.Rules[i] // a deadline someone put on it stays
			}
			rule.Reviewers, rule.Only = in.Reviewers, true
			return v3.Event{RuleEdit: &v3.RuleEdit{ID: rule.ID, Set: &rule}}, nil
		}))
	})
	mux.HandleFunc("DELETE /api/reviewers", func(w http.ResponseWriter, r *http.Request) {
		repo := strings.ToLower(r.URL.Query().Get("repo"))
		id := v3.ReviewersRuleID(repo)
		ack(w, c.setting(func(s *v3.State, _ time.Time) (v3.Event, error) {
			if !s.Native() && s.Imported != nil {
				return v3.Event{}, errors.New("this writer follows the fleet record, use crq reviewers")
			}
			i := slices.IndexFunc(s.Policy.Rules, func(r v3.Rule) bool { return r.ID == id && r.Only })
			if i < 0 {
				return v3.Event{}, errors.New("no reviewers are set there")
			}
			r := s.Policy.Rules[i]
			if !sameJSON(r, v3.Rule{ID: id, Scope: v3.Scope{Repo: repo}, Reviewers: r.Reviewers, Only: true}) {
				return v3.Event{}, fmt.Errorf("that list also holds other settings, use rule remove %s", id)
			}
			return v3.Event{RuleEdit: &v3.RuleEdit{ID: id}}, nil
		}))
	})
	mux.HandleFunc("PUT /api/accounts", func(w http.ResponseWriter, r *http.Request) {
		var in accountChange
		if decodeRequest(w, r, &in) {
			ack(w, c.setAccount(in))
		}
	})
}

func (c *control) setRepo(in repoPatch) error {
	return c.setting(func(s *v3.State, _ time.Time) (v3.Event, error) {
		cur, known := s.RepoSettings(in.Repo)
		set := in.apply(cur)
		if known && cur == set {
			return v3.Event{}, errUnchanged
		}
		if set.ID == 0 && !cur.Removed && c.intake != nil {
			set.ID = c.intake.Status().Repositories[in.Repo].ID // removing it drops the scan that knows
		}
		return v3.Event{Repo: &set}, nil
	})
}

// setting journals one change and applies it to everything already running.
func (c *control) setting(change func(*v3.State, time.Time) (v3.Event, error)) error {
	err := c.whenSent(func(s *v3.State, now time.Time) (v3.Event, error) {
		if c.reload == nil && s.Imported == nil {
			// Otherwise the journal would act for whoever starts it next.
			return v3.Event{}, errors.New("start this writer with serve --own first")
		}
		return change(s, now)
	})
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

// setAccount records a person's word that a reviewer's account is out, or
// works again. An answer from the reviewer brings it back as well.
func (c *control) setAccount(in accountChange) error {
	return c.setting(func(s *v3.State, now time.Time) (v3.Event, error) {
		if !s.Native() {
			return v3.Event{}, errors.New("this writer follows the fleet record, use crq reviewers lift or restore")
		}
		var owners []string
		for _, r := range s.Repos() {
			owner, _, _ := strings.Cut(r.Repo, "/")
			owners = append(owners, owner)
		}
		slices.Sort(owners)
		owners = slices.Compact(owners)
		if in.Owner == "" && len(owners) == 1 {
			in.Owner = owners[0]
		}
		if !slices.Contains(owners, in.Owner) {
			return v3.Event{}, fmt.Errorf("name the account with --account, one of %s", strings.Join(owners, ", "))
		}
		_, out := s.Outages()[in.Reviewer+"/"+in.Owner]
		switch {
		case out == in.Out:
			return v3.Event{}, errUnchanged
		case in.Out:
			means := "marked out by hand"
			if in.Reason != "" {
				means += ": " + in.Reason
			}
			return v3.Event{Outage: &v3.Outage{Reviewer: in.Reviewer, Owner: in.Owner, Since: now, Manual: true, Means: means}}, nil
		}
		return v3.Event{Outage: &v3.Outage{Reviewer: in.Reviewer, Owner: in.Owner, Back: now}}, nil
	})
}
