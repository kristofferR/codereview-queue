package writer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// The fleet record is the one place reviewer requirements and reviewer
// account outages live. A transferred writer follows it: each pass journals
// a fleet rule for any repository whose requirements changed, and an outage
// for any account that went out or came back, so replay stays exact.

// fleetSelections are the reviewer selections the fleet record gives repo,
// in this writer's reviewer names. The transfer's grant still bounds the
// metered primary: the fleet cannot turn it on where the writer may not post.
func fleetSelections(policy v3.Policy, m *v3.Import, cfg crq.Config, repo string) map[string]v3.Selection {
	want := map[string]v3.Selection{}
	for _, r := range cfg.Reviewers {
		login := botLogin(r.Login)
		for name, bot := range policy.Reviewers {
			if !strings.EqualFold(bot.Login, login) {
				continue
			}
			if name == m.Primary && !m.Grants(repo, name) {
				break
			}
			sel := v3.Selection{Mode: "optional"}
			if r.Required {
				sel.Mode, sel.MustAnswer = "required", true
			}
			sel.Once = slices.ContainsFunc(cfg.OnceBots, func(bot string) bool { return botLogin(bot) == login })
			if !r.Metered() && slices.ContainsFunc(cfg.BlockWhenOut, func(bot string) bool { return botLogin(bot) == login }) {
				sel.IfOut = "block"
			}
			want[name] = sel
			break
		}
	}
	return want
}

// fleetAccounts are the accounts of this writer's reviewers under the owners
// of its repositories that are out, or have been and are back. They are keyed
// as the journal keys them.
func fleetAccounts(policy v3.Policy, m *v3.Import, st crq.State) map[string]v3.Outage {
	owners := map[string]bool{}
	for _, repo := range m.Repos {
		owner, _, _ := strings.Cut(repo, "/")
		owners[owner] = true
	}
	accounts := map[string]v3.Outage{}
	add := func(login, owner string, o v3.Outage) {
		if !owners[owner] {
			return
		}
		for name, bot := range policy.Reviewers {
			if bot.Login != "" && dialect.NormalizeBotName(strings.ToLower(bot.Login)) == dialect.NormalizeBotName(strings.ToLower(login)) {
				o.Reviewer, o.Owner = name, owner
				accounts[o.Key()] = o
			}
		}
	}
	for _, back := range crq.AccountReturns(st) {
		add(back.Login, back.Account, v3.Outage{Back: back.At})
	}
	for _, account := range crq.Accounts(st) {
		o := v3.Outage{Since: account.Since.UTC(), Means: account.Means}
		if account.Source == "manual" {
			o.Manual = true
		} else {
			o.Evidence = account.Evidence
		}
		add(account.Login, account.Account, o)
	}
	return accounts
}

// followFleet brings the journal in line with the fleet record. Each change
// is rechecked under the journal lock and recorded as its own event.
func (c *control) followFleet(ctx context.Context) error {
	a := c.active
	if a.fleet == nil {
		return nil // an offline rehearsal has no fleet record to follow
	}
	st, err := a.fleet.load(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, repo := range a.scope.Repos {
		cfg := a.fleet.service.ConfigIn(st, repo)
		err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
			rule := s.FleetRule(repo, fleetSelections(s.Policy, a.scope, cfg, repo))
			if rule == nil {
				return v3.Event{}, errUnchanged
			}
			return v3.Event{RuleEdit: &v3.RuleEdit{ID: rule.ID, Set: rule}}, nil
		})
		if errors.Is(err, errUnchanged) {
			err = nil
		}
		c.noteFollowed(repo, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s requirements: %w", repo, err))
		}
	}
	var keys []string
	c.store.Read(func(s *v3.State) {
		for key := range s.Outages() {
			keys = append(keys, key)
		}
		for key := range fleetAccounts(s.Policy, a.scope, st) {
			keys = append(keys, key)
		}
	})
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		err := c.write(func(s *v3.State, now time.Time) (v3.Event, error) {
			want, known := fleetAccounts(s.Policy, a.scope, st)[key]
			cur, was := s.Outages()[key]
			owned := want.Owner + "/x"
			switch {
			case known && want.Back.IsZero():
				if was && sameOutage(cur, want) {
					return v3.Event{}, errUnchanged
				}
				return v3.Event{Outage: &want}, nil
			case known && want.Back.After(s.AccountBack(want.Reviewer, owned)):
				if want.Back.After(now) {
					return v3.Event{}, errUnchanged // GitHub's clock is ahead
				}
				return v3.Event{Outage: &want}, nil
			case was: // the fleet record no longer knows this account
				return v3.Event{Outage: &v3.Outage{Reviewer: cur.Reviewer, Owner: cur.Owner, Back: now}}, nil
			}
			return v3.Event{}, errUnchanged
		})
		if err != nil && !errors.Is(err, errUnchanged) {
			errs = append(errs, fmt.Errorf("account %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

func sameOutage(a, b v3.Outage) bool {
	a.Since, b.Since = a.Since.UTC().Round(0), b.Since.UTC().Round(0)
	return a.Since.Equal(b.Since) && a == b
}

// noteAccounts feeds the fleet record what one observation says about
// reviewer accounts: a notice that one cannot review at all marks it out,
// and an answer brings it back. Both are idempotent, so rereading an old
// notice or answer changes nothing.
func (c *control) noteAccounts(ctx context.Context, policy v3.Policy, pull v3.Pull, reviews []v3.Review) {
	type note struct {
		login string
		at    time.Time
		out   bool
	}
	var notes []note
	for _, r := range reviews {
		login := strings.ToLower(policy.Reviewers[r.Reviewer].Login)
		switch {
		case login == "" || r.Observed.IsZero():
		case r.AccountOut || r.Result == "notice" && dialect.V3AccountOut(login, r.Body):
			notes = append(notes, note{login, r.Observed, true})
		case !r.Unbound && (r.Result == "clean" || r.Result == "findings"):
			notes = append(notes, note{login, r.Observed, false})
		}
	}
	// An answer first seen after a push is kept as a prior-head witness.
	for name, w := range pull.Prior {
		if login := strings.ToLower(policy.Reviewers[name].Login); login != "" && !w.Observed.IsZero() {
			notes = append(notes, note{login, w.Observed, false})
		}
	}
	for _, c := range pull.PriorSummaries {
		if login := strings.ToLower(policy.Reviewers[c.Reviewer].Login); login != "" && !c.Completed.IsZero() {
			notes = append(notes, note{login, c.Completed, false})
		}
	}
	if len(notes) == 0 {
		return
	}
	_, err := c.active.fleet.store.Update(ctx, func(st *crq.State) error {
		changed := false
		for _, n := range notes {
			if n.out {
				changed = st.NoteCoUnable(n.login, pull.Repo, pull.PR, n.at) || changed
			} else {
				changed = st.NoteCoAnswerSeen(n.login, pull.Repo, pull.PR, n.at) || changed
			}
		}
		if !changed {
			return crq.ErrNoChange
		}
		return nil
	})
	if err != nil && !errors.Is(err, crq.ErrNoChange) && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "crq-v3: recording reviewer accounts for %s: %v\n", pull.Key(), err)
	}
}
