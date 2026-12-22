package crq

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	crqstate "github.com/kristofferR/codereview-queue/internal/state"
)

// AccountView is one reviewer account the fleet record says cannot review.
// Accounts are keyed by repository owner, the closest thing to an account
// GitHub shows.
type AccountView struct {
	Key      string    `json:"key"` // reviewer/account, e.g. greptile/kristofferr
	Reviewer string    `json:"reviewer"`
	Login    string    `json:"login"`
	Account  string    `json:"account"`
	State    string    `json:"state"` // out
	Since    time.Time `json:"since"`
	Source   string    `json:"source"` // notice or manual
	// Evidence is the pull request whose notice marked the account out.
	Evidence string `json:"evidence,omitempty"`
	// Means is what the reviewer's notice says, or a person's reason.
	Means   string `json:"means"`
	Restore string `json:"restore"`
}

// WaivedReviewer is a required reviewer a repository continues without
// because its account is out.
type WaivedReviewer struct {
	Reviewer string      `json:"reviewer"`
	Login    string      `json:"login"`
	Reason   string      `json:"reason"`
	Account  AccountView `json:"account"`
}

// AccountUpdate reports a lift or restore and the hosts too old to honour it.
type AccountUpdate struct {
	Account AccountView `json:"account"`
	Changed bool        `json:"changed"`
	// Repositories are the reviewed repositories under that account where
	// the reviewer runs, which is where the change takes effect.
	Repositories []string `json:"repositories"`
	Lagging      []string `json:"lagging_hosts,omitempty"`
}

func newAccountView(login, owner string, note CoUnableNote) AccountView {
	name := dialect.NormalizeBotName(login)
	if co, ok := dialect.CoReviewerByName(login); ok {
		name, login = co.Name, co.Login
	}
	v := AccountView{
		Key: name + "/" + owner, Reviewer: name, Login: login, Account: owner,
		State: "out", Since: note.At.UTC(), Source: "notice", Evidence: note.Evidence(),
		Means:   unableMeans(login),
		Restore: "crq reviewers restore " + name + " --account " + owner,
	}
	if note.Manual {
		v.Source, v.Means = "manual", "marked out by hand"
		if note.Reason != "" {
			v.Means += ": " + note.Reason
		}
	}
	return v
}

func unableMeans(login string) string {
	if co, ok := dialect.CoReviewerByName(login); ok && co.UnableMeans != "" {
		return co.UnableMeans
	}
	return "cannot review"
}

// Reason is the one line a decision shows for a reviewer waived because of
// this account.
func (v AccountView) Reason() string {
	return v.Means + " under " + v.Account + " since " + v.Since.Format(time.RFC3339)
}

// Accounts lists every reviewer account the fleet record says is out.
func Accounts(st State) []AccountView {
	var out []AccountView
	for _, login := range mapKeys(st.CoUnable) {
		notes := st.CoUnable[login]
		for _, owner := range mapKeys(notes) {
			if note := notes[owner]; note.Unable() {
				out = append(out, newAccountView(login, owner, note))
			}
		}
	}
	return out
}

// AccountReturn is a reviewer account that was out and can review again.
type AccountReturn struct {
	Login   string
	Account string
	At      time.Time
}

// AccountReturns lists every account that has been out and is back.
func AccountReturns(st State) []AccountReturn {
	var back []AccountReturn
	for _, login := range mapKeys(st.CoUnable) {
		for _, owner := range mapKeys(st.CoUnable[login]) {
			if at := st.CoUnable[login][owner].Back(); !at.IsZero() {
				back = append(back, AccountReturn{Login: login, Account: owner, At: at.UTC()})
			}
		}
	}
	return back
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// waivedReviewers lists the required reviewers cfg continues without.
func waivedReviewers(cfg Config, repo string) []WaivedReviewer {
	var out []WaivedReviewer
	for _, login := range cfg.Waived() {
		note := cfg.AccountsOut[dialect.NormalizeBotName(login)]
		account := newAccountView(login, repoOwner(repo), note)
		out = append(out, WaivedReviewer{
			Reviewer: account.Reviewer, Login: login, Account: account,
			Reason: account.Reason() + ", required again when it is back",
		})
	}
	return out
}

// outPending explains why a pending required reviewer cannot answer: its
// account is out and this repository has not waived it. A pending reviewer
// that is not required is one already reviewing this head, which may finish.
func outPending(cfg Config, repo string, pending []string) string {
	required := cfg.policy().RequiredBots
	for _, login := range pending {
		note, out := cfg.AccountsOut[dialect.NormalizeBotName(login)]
		if !out || !containsBot(required, login) {
			continue
		}
		account := newAccountView(login, repoOwner(repo), note)
		why := ", and no other required reviewer can review"
		if containsBot(cfg.BlockWhenOut, login) {
			why = ", and this repository waits for it"
		}
		return account.Reviewer + " is " + account.Reason() + why + "; restore it with " + account.Restore
	}
	return ""
}

func repoOwner(repo string) string {
	owner, _, _ := strings.Cut(NormalizeRepo(repo), "/")
	return owner
}

// accountReviewer resolves a reviewer a person named to its registry entry.
// The metered primary has its own quota record and is not an account here.
func accountReviewer(name string) (dialect.CoReviewer, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	co, ok := dialect.CoReviewerByName(name)
	if !ok {
		co, ok = dialect.CoReviewerByName(name + "[bot]")
	}
	if !ok {
		var names []string
		for _, c := range dialect.KnownCoReviewers() {
			names = append(names, c.Name)
		}
		return dialect.CoReviewer{}, fmt.Errorf("unknown reviewer %q (one of %s)", name, strings.Join(names, ", "))
	}
	return co, nil
}

// accountOwners are the owners of every repository the fleet knows, which
// is where an account can be.
func (s *Service) accountOwners(st State) []string {
	seen := map[string]bool{}
	add := func(repo string) {
		if owner := repoOwner(repo); owner != "" {
			seen[owner] = true
		}
	}
	for repo := range s.cfg.WithFleet(st.Fleet).AllowRepos {
		add(repo)
	}
	for repo := range st.Enrolled {
		add(repo)
	}
	for repo := range st.Repos {
		add(repo)
	}
	for _, r := range st.Rounds {
		add(r.Repo)
	}
	return mapKeys(seen)
}

// accountRepos are the reviewed repositories under owner where login runs,
// including those a v3 writer reviews.
func (s *Service) accountRepos(st State, login, owner string) []string {
	var out []string
	seen := map[string]bool{}
	allow := s.cfg.WithFleet(st.Fleet).AllowRepos
	for _, repo := range slices.Concat(mapKeys(allow), mapKeys(st.Enrolled), mapKeys(st.Repos)) {
		repo = NormalizeRepo(repo)
		if seen[repo] || repoOwner(repo) != owner {
			continue
		}
		seen[repo] = true
		if !s.enrollmentOf(st, repo).Enabled && !v3Fenced(&st, repo) {
			continue
		}
		for _, r := range s.cfgFor(st, repo).Reviewers {
			if sameBot(r.Login, login) {
				out = append(out, repo)
				break
			}
		}
	}
	return out
}

func (s *Service) chooseAccount(st State, login, owner string, out bool) (string, error) {
	if owner = strings.ToLower(strings.TrimSpace(owner)); owner != "" {
		return owner, nil
	}
	var candidates []string
	if out {
		for _, o := range mapKeys(st.CoUnable[dialect.NormalizeBotName(login)]) {
			if st.CoUnable[dialect.NormalizeBotName(login)][o].Unable() {
				candidates = append(candidates, o)
			}
		}
	} else {
		candidates = s.accountOwners(st)
	}
	switch len(candidates) {
	case 1:
		return candidates[0], nil
	case 0:
		if out {
			return "", fmt.Errorf("%s is not marked out under any account", dialect.NormalizeBotName(login))
		}
		return "", errors.New("no repository owner known yet, name the account with --account")
	default:
		return "", fmt.Errorf("name the account with --account (one of %s)", strings.Join(candidates, ", "))
	}
}

// MarkAccountOut records that reviewer's account under owner cannot review.
// Every repository under that account continues without it, except where a
// repository blocks while it is out, until an answer or RestoreAccount
// brings it back. An empty owner picks the only one the fleet knows.
func (s *Service) MarkAccountOut(ctx context.Context, reviewer, owner, reason string) (AccountUpdate, error) {
	return s.updateAccount(ctx, reviewer, owner, false, func(st *State, login, owner string, now time.Time) bool {
		return st.MarkAccountOut(login, owner, reason, now)
	})
}

// RestoreAccount records that reviewer's account under owner can review
// again, so every repository requires it as its policy says.
func (s *Service) RestoreAccount(ctx context.Context, reviewer, owner string) (AccountUpdate, error) {
	return s.updateAccount(ctx, reviewer, owner, true, func(st *State, login, owner string, now time.Time) bool {
		return st.RestoreAccount(login, owner, s.cfg.Host, now)
	})
}

func (s *Service) updateAccount(ctx context.Context, reviewer, owner string, restore bool,
	apply func(st *State, login, owner string, now time.Time) bool) (AccountUpdate, error) {
	co, err := accountReviewer(reviewer)
	if err != nil {
		return AccountUpdate{}, err
	}
	login := dialect.NormalizeBotName(co.Login)
	var result AccountUpdate
	updated, err := s.store.Update(ctx, func(st *State) error {
		chosen, err := s.chooseAccount(*st, login, owner, restore)
		if err != nil {
			return err
		}
		owner = chosen
		result.Changed = apply(st, login, owner, s.clock().UTC())
		if !result.Changed {
			return ErrNoChange
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrNoChange) {
		return AccountUpdate{}, err
	}
	st := updated
	if !result.Changed {
		if st, _, err = s.store.Load(ctx); err != nil {
			return AccountUpdate{}, err
		}
	}
	note := st.CoUnable[login][owner]
	result.Account = newAccountView(co.Login, owner, note)
	if !note.Unable() {
		result.Account.State = "ok"
	}
	result.Repositories = s.accountRepos(st, co.Login, owner)
	result.Lagging = st.LaggingWriters(crqstate.CapsAccountOut, s.clock().UTC())
	return result, nil
}

// CheckBlockWhenOut validates block-when-out names before any write, so a
// combined `crq reviewers set` cannot apply half of its flags.
func CheckBlockWhenOut(reviewers []string) error {
	for _, name := range reviewers {
		if _, err := accountReviewer(name); err != nil {
			return err
		}
	}
	return nil
}

// SetBlockWhenOut records which reviewers repo keeps waiting for while their
// account is out. Every other reviewer is waived there instead. An empty
// list waives them all.
func (s *Service) SetBlockWhenOut(ctx context.Context, repo string, reviewers []string) (ReviewerView, error) {
	repo = NormalizeRepo(repo)
	if err := checkRepoShape(repo); err != nil {
		return ReviewerView{}, err
	}
	var logins []string
	for _, name := range reviewers {
		co, err := accountReviewer(name)
		if err != nil {
			return ReviewerView{}, err
		}
		if !containsBot(logins, co.Login) {
			logins = append(logins, co.Login)
		}
	}
	return s.updateBlockWhenOut(ctx, repo, func([]string) []string { return logins })
}

// BlockWhenOut sets whether repo waits for one reviewer while its account
// is out, leaving the choices for every other reviewer as they are.
func (s *Service) BlockWhenOut(ctx context.Context, repo, reviewer string, block bool) (ReviewerView, error) {
	repo = NormalizeRepo(repo)
	if err := checkRepoShape(repo); err != nil {
		return ReviewerView{}, err
	}
	co, err := accountReviewer(reviewer)
	if err != nil {
		return ReviewerView{}, err
	}
	return s.updateBlockWhenOut(ctx, repo, func(cur []string) []string {
		out := slices.DeleteFunc(slices.Clone(cur), func(login string) bool { return sameBot(login, co.Login) })
		if block {
			out = append(out, co.Login)
		}
		return out
	})
}

func (s *Service) updateBlockWhenOut(ctx context.Context, repo string, next func([]string) []string) (ReviewerView, error) {
	now := s.clock().UTC()
	_, err := s.store.Update(ctx, func(st *State) error {
		ov, _ := st.RepoOverride(repo)
		logins := next(ov.BlockWhenOut)
		if sameLogins(ov.BlockWhenOut, logins) {
			return ErrNoChange
		}
		ov.BlockWhenOut = logins
		if repoOverrideEmpty(ov) {
			st.ClearRepoOverride(repo)
			return nil
		}
		ov.UpdatedAt, ov.By = &now, s.cfg.Host
		st.SetRepoOverride(repo, ov)
		return nil
	})
	if err != nil && !errors.Is(err, ErrNoChange) {
		return ReviewerView{}, err
	}
	return s.Reviewers(ctx, repo)
}
