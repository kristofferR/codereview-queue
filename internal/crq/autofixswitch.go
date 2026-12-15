package crq

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
)

// AutofixSetting is one repository's autofix answer, as the CLI reports it.
type AutofixSetting struct {
	Repo              string     `json:"repo"`
	Enabled           bool       `json:"enabled"`
	V3Owner           bool       `json:"v3_owner,omitempty"`
	ConfiguredEnabled *bool      `json:"configured_enabled,omitempty"`
	Default           bool       `json:"default"`
	Reason            string     `json:"reason,omitempty"`
	By                string     `json:"by,omitempty"`
	UpdatedAt         *time.Time `json:"updated_at,omitempty"`
}

// SetAutofixEnabled records whether crq may run fix sessions for repo.
//
// Recorded rather than defaulted, so "on" after an "off" is a real answer and
// not just the absence of one — the dashboard and `crq autofix` can then show that
// somebody made the call, and when.
func (s *Service) SetAutofixEnabled(ctx context.Context, repo string, enabled bool, reason string) (AutofixSetting, error) {
	repo = NormalizeRepo(repo)
	if !validRepoSlug(repo) {
		return AutofixSetting{}, fmt.Errorf("repo must be owner/name")
	}
	now := s.clock().UTC()
	sw := RepoAutofixSwitch{Enabled: enabled, UpdatedAt: &now, By: s.cfg.Host, Reason: reason}
	st, err := s.store.Update(ctx, func(st *State) error {
		st.SetAutofixSwitch(st.ResolveRepo(repo), sw)
		return nil
	})
	if err != nil {
		return AutofixSetting{}, err
	}
	return AutofixSetting{Repo: st.ResolveRepo(repo), Enabled: enabled, Reason: reason, By: sw.By, UpdatedAt: sw.UpdatedAt}, nil
}

// ClearAutofixEnabled returns repo to the fleet default, reporting the setting
// that results and whether a record was there to remove.
//
// The resulting setting is READ BACK rather than assumed. The default is
// whatever the fleet records, so clearing an explicit "on" under a fleet default
// of off leaves the repository off — and a caller told "enabled: true" would
// have the exact opposite of the policy now in force.
func (s *Service) ClearAutofixEnabled(ctx context.Context, repo string) (AutofixSetting, bool, error) {
	repo = NormalizeRepo(repo)
	if !validRepoSlug(repo) {
		return AutofixSetting{}, false, fmt.Errorf("repo must be owner/name")
	}
	snapshot, _, err := s.store.Load(ctx)
	if err != nil {
		return AutofixSetting{}, false, err
	}
	key := snapshot.ResolveRepo(repo)
	switches := func(st *State) map[string]RepoAutofixSwitch {
		out := make(map[string]RepoAutofixSwitch)
		for name, sw := range st.RepoAutofix {
			if st.ResolveRepo(name) == key {
				out[name] = sw
			}
		}
		return out
	}
	before := switches(&snapshot)
	redirects, err := s.autofixRedirects(ctx, before, key)
	if err != nil {
		return AutofixSetting{}, false, err
	}
	if current, checked := redirects[repo]; checked && !current {
		return AutofixSetting{}, false, fmt.Errorf("%s no longer redirects to %s, reconcile repository names before resetting", repo, key)
	}
	cleared := false
	st, err := s.store.Update(ctx, func(st *State) error {
		if st.ResolveRepo(repo) != key || !reflect.DeepEqual(before, switches(st)) {
			return fmt.Errorf("repository or autofix setting changed during reset, retry")
		}
		cleared = st.ClearAutofixSwitch(key)
		for alias, redirect := range redirects {
			if redirect && st.ClearAutofixSwitch(alias) {
				cleared = true
			}
		}
		if !cleared {
			return ErrNoChange
		}
		return nil
	})
	if err != nil {
		return AutofixSetting{}, false, err
	}
	// The state the write landed on, which is also the state Update hands back
	// when nothing changed.
	repo = st.ResolveRepo(repo)
	return AutofixSetting{Repo: repo, Enabled: st.AutofixEnabled(repo), Default: true}, cleared, nil
}

// Older clients could write switches under a former name. Reconciliation
// would restore them after a reset, unless GitHub has since reused the name.
func (s *Service) autofixRedirects(ctx context.Context, switches map[string]RepoAutofixSwitch, repo string) (map[string]bool, error) {
	var names []string
	for alias := range switches {
		if alias != repo {
			names = append(names, alias)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	seen, err := s.gh.LookupRepos(ctx, nil, append(names, repo), false)
	if err != nil {
		return nil, err
	}
	if target := seen[repo]; target.Err != nil || target.Missing || NormalizeRepo(target.Name) != repo {
		return nil, fmt.Errorf("cannot confirm current name %s, reconcile repository names before resetting", repo)
	}
	redirects := make(map[string]bool, len(names))
	for _, name := range names {
		found := seen[name]
		if found.Err != nil || found.Missing || !validRepoSlug(found.Name) {
			return nil, fmt.Errorf("cannot verify the autofix switch under former repository name %s", name)
		}
		redirects[name] = NormalizeRepo(found.Name) == repo
	}
	return redirects, nil
}

// AutofixSettings reports the autofix answer for every repository in scope, so the
// listing shows what WILL happen rather than only what was written down.
func (s *Service) AutofixSettings(ctx context.Context) ([]AutofixSetting, error) {
	st, _, err := s.store.Load(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []AutofixSetting
	add := func(repo string) {
		key := st.ResolveRepo(NormalizeRepo(repo))
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		setting := AutofixSetting{Repo: key, Enabled: st.AutofixEnabled(key), Default: true}
		if sw, ok := st.AutofixSwitch(key); ok {
			setting.Default = false
			setting.Reason, setting.By, setting.UpdatedAt = sw.Reason, sw.By, sw.UpdatedAt
		}
		// The shared switch is still a prerequisite for a v3 worker.
		// A v2 watcher never dispatches into a transferred repository.
		if v3Fenced(&st, key) {
			configured := setting.Enabled
			setting.Enabled, setting.V3Owner, setting.ConfiguredEnabled = false, true, &configured
		}
		out = append(out, setting)
	}
	cfg := s.cfg.WithFleet(st.Fleet)
	watched := make([]string, 0, len(cfg.AllowRepos))
	for repo := range cfg.AllowRepos {
		watched = append(watched, repo)
	}
	sort.Strings(watched)
	for _, repo := range watched {
		add(repo)
	}
	// A repository enrolled from shared state is watched here whether or not
	// this host's CRQ_REPOS lists it — watchPass builds its targets from both —
	// so one with no explicit switch is being fixed under the fleet default
	// while a listing built from env alone never mentioned it.
	for _, repo := range st.EnrolledRepos() {
		add(repo)
	}
	// A repository ruled on but no longer watched still shows: an "off" nobody
	// can see is how a repository quietly stops being fixed.
	for _, repo := range st.AutofixSwitches() {
		add(repo)
	}
	return out, nil
}

// validRepoSlug reports whether repo is exactly "owner/name". The workspace
// package has its own copy for path safety; this one guards a state key, where
// the hazard is a setting recorded under a name nothing will ever match.
func validRepoSlug(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && validOwnerLogin(owner) && validNameSegment(name)
}

const maxOwnerLogin = 39

func validOwnerLogin(login string) bool {
	if login == "" || len(login) > maxOwnerLogin ||
		strings.HasPrefix(login, "-") || strings.HasSuffix(login, "-") ||
		strings.Contains(login, "--") {
		return false
	}
	for _, r := range login {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
		default:
			return false
		}
	}
	return true
}

func validNameSegment(part string) bool {
	if part == "" || part == "." || part == ".." {
		return false
	}
	for _, r := range part {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}
