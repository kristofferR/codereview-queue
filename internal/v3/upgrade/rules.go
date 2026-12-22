package upgrade

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// builtinWindow and builtinRounds apply where no rule says otherwise.
const (
	builtinWindow = v3.Duration(30 * time.Minute)
	builtinRounds = 10
)

// A transferred journal lets the latest rule win. A native one lets the
// narrowest win. repoPolicy is one repository's rules after that change.
type repoPolicy struct {
	reviewers map[string]v3.Selection // complete, also those switched off
	window    v3.Duration
	onTimeout v3.TimeoutAction
	rounds    int
	onePass   bool
	extra     []v3.Rule // repository-wide, for what one rule cannot hold
	narrow    []v3.Rule
}

// wide reports a permanent rule for a whole repository.
func wide(r v3.Rule) bool {
	return r.Expires == nil && v3.CompareScopes(r.Scope, v3.Scope{Repo: r.Scope.Repo}) == 0
}

func empty(r v3.Rule) bool {
	return len(r.Reviewers) == 0 && r.Deadline == nil && r.BudgetCents == nil && r.MaxReviewRounds == nil &&
		r.OnePass == nil && len(r.RetryChecks) == 0 && len(r.SuggestChecks) == 0
}

func withoutWindow(r v3.Rule) v3.Rule {
	r.Deadline, r.DeadlineFor, r.OnTimeout = nil, "", ""
	return r
}

// collapse folds a transferred repository's rules, oldest first.
func collapse(rules []v3.Rule) (repoPolicy, error) {
	p := repoPolicy{reviewers: map[string]v3.Selection{}, window: builtinWindow, rounds: builtinRounds}
	windows := []v3.Rule{} // one per reviewer
	kept := []v3.Rule{}
	for _, r := range rules {
		if !wide(r) {
			for _, old := range p.narrow {
				if v3.CompareScopes(old.Scope, r.Scope) > 0 && overlaps(old, r) {
					return p, fmt.Errorf("rule %s overrides the narrower rule %s today and would not in 3.0, remove one of them first", r.ID, old.ID)
				}
			}
			r.Reviewers = maps.Clone(r.Reviewers)
			p.narrow = append(p.narrow, r)
			continue
		}
		// What r overrides in an earlier, narrower rule must stay overridden.
		var again []v3.Rule
		for i := range p.narrow {
			n := &p.narrow[i]
			if r.Only {
				n.Reviewers, n.Only = nil, false
			}
			for name, sel := range r.Reviewers {
				if n.Only {
					n.Reviewers[name] = sel // it will drop the wide rule's
				} else {
					delete(n.Reviewers, name)
				}
			}
			if r.OnePass != nil {
				n.OnePass = nil
			}
			if r.MaxReviewRounds != nil {
				n.MaxReviewRounds = nil
			}
			switch {
			case r.Deadline == nil || n.Deadline == nil:
			case r.DeadlineFor == "" || r.DeadlineFor == n.DeadlineFor:
				*n = withoutWindow(*n)
			case n.DeadlineFor == "":
				again = append(again, v3.Rule{ID: r.ID, Scope: n.Scope, Expires: n.Expires, Deadline: r.Deadline, DeadlineFor: r.DeadlineFor, OnTimeout: r.OnTimeout})
			}
		}
		p.narrow = append(p.narrow, again...)

		if r.Only {
			clear(p.reviewers)
		}
		maps.Copy(p.reviewers, r.Reviewers)
		if r.OnePass != nil {
			p.onePass = *r.OnePass
		}
		if r.MaxReviewRounds != nil {
			p.rounds = *r.MaxReviewRounds
		}
		split := r.BudgetCents != nil || len(r.RetryChecks) > 0 || len(r.SuggestChecks) > 0
		if r.Deadline != nil {
			windows = slices.DeleteFunc(windows, func(w v3.Rule) bool { return r.DeadlineFor == "" || w.DeadlineFor == r.DeadlineFor })
			if r.DeadlineFor == "" {
				p.window, p.onTimeout = *r.Deadline, r.OnTimeout
			} else {
				id := r.ID
				if split {
					id += "-deadline" // the budget keeps the name it was spent under
				}
				windows = append(windows, v3.Rule{ID: id, Scope: r.Scope, Deadline: r.Deadline, DeadlineFor: r.DeadlineFor, OnTimeout: r.OnTimeout})
			}
		}
		if split {
			kept = append(kept, v3.Rule{ID: r.ID, Scope: r.Scope, BudgetCents: r.BudgetCents, RetryChecks: r.RetryChecks, SuggestChecks: r.SuggestChecks})
		}
	}
	p.narrow = slices.DeleteFunc(p.narrow, empty)
	p.extra = append(windows, kept...)
	return p, nil
}

func overlaps(a, b v3.Rule) bool {
	for name := range a.Reviewers {
		if _, both := b.Reviewers[name]; both {
			return true
		}
	}
	return a.Only && len(b.Reviewers) > 0 || b.Only && len(a.Reviewers) > 0 ||
		a.Deadline != nil && b.Deadline != nil && (a.DeadlineFor == "" || b.DeadlineFor == "" || a.DeadlineFor == b.DeadlineFor) ||
		a.OnePass != nil && b.OnePass != nil || a.MaxReviewRounds != nil && b.MaxReviewRounds != nil
}

// mergeRules writes one default and, per repository, only what differs.
func mergeRules(set *Settings, transferred map[string][]v3.Rule) ([]v3.Rule, error) {
	repos := map[string]repoPolicy{}
	for repo, rules := range transferred {
		p, err := collapse(rules)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", repo, err)
		}
		repos[repo] = p
	}
	def := set.Default
	// Repositories that were never transferred follow the settings alone.
	own := map[string]v3.Rule{}
	for _, r := range set.Repos {
		own[r.Repo] = v3.Rule{}
	}
	for _, r := range set.Rules {
		own[r.Scope.Repo] = r
	}
	for repo, r := range own {
		if _, moved := repos[repo]; moved {
			continue
		}
		p := repoPolicy{reviewers: maps.Clone(def.Reviewers), window: *def.Deadline, onTimeout: def.OnTimeout, rounds: *def.MaxReviewRounds}
		maps.Copy(p.reviewers, r.Reviewers)
		if r.MaxReviewRounds != nil {
			p.rounds = *r.MaxReviewRounds
		}
		repos[repo] = p
	}

	// The commonest window becomes the default, the longest if tied. Zero is
	// no deadline at all, and wraps around to the longest. Repositories that
	// are reviewed without being listed keep what 2.x did for them.
	type window struct {
		duration v3.Duration
		action   v3.TimeoutAction
	}
	uses := map[window]int{}
	for _, p := range repos {
		uses[window{p.window, p.onTimeout}]++
	}
	if len(uses) > 0 && len(set.Owners) == 0 {
		common := slices.MaxFunc(slices.Collect(maps.Keys(uses)), func(a, b window) int {
			return cmp.Or(cmp.Compare(uses[a], uses[b]), cmp.Compare(uint64(a.duration)-1, uint64(b.duration)-1), strings.Compare(string(a.action), string(b.action)))
		})
		def.Deadline, def.OnTimeout = &common.duration, common.action
	}

	// crq reviewers set replaces the rule with this name, so the choice of
	// reviewers stands alone in it.
	rules := []v3.Rule{
		{ID: v3.ReviewersRuleID(""), Reviewers: def.Reviewers, Only: true},
		{ID: limitsRuleID(""), Deadline: def.Deadline, OnTimeout: def.OnTimeout, MaxReviewRounds: def.MaxReviewRounds},
	}
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		p, scope := repos[repo], v3.Scope{Repo: repo}
		if !maps.Equal(p.reviewers, def.Reviewers) {
			rules = append(rules, v3.Rule{ID: v3.ReviewersRuleID(repo), Scope: scope, Reviewers: p.reviewers, Only: true})
		}
		limits := v3.Rule{ID: limitsRuleID(repo), Scope: scope}
		if p.window != *def.Deadline || p.onTimeout != def.OnTimeout {
			limits.Deadline, limits.OnTimeout = &p.window, p.onTimeout
		}
		if p.rounds != *def.MaxReviewRounds {
			limits.MaxReviewRounds = &p.rounds
		}
		if p.onePass {
			limits.OnePass = &p.onePass
		}
		if !empty(limits) {
			rules = append(rules, limits)
		}
		rules = append(append(rules, p.extra...), p.narrow...)
	}
	slices.SortStableFunc(rules, func(a, b v3.Rule) int { return v3.CompareScopes(a.Scope, b.Scope) })
	taken := map[string]bool{}
	for i := range rules {
		id := rules[i].ID
		for n := 2; taken[rules[i].ID]; n++ {
			if rules[i].BudgetCents != nil {
				return nil, fmt.Errorf("two budgets are called %q, rename one first", id)
			}
			rules[i].ID = fmt.Sprintf("%s-%d", id, n)
		}
		taken[rules[i].ID] = true
	}
	return rules, nil
}

func limitsRuleID(repo string) string {
	return "limits" + strings.TrimPrefix(v3.ReviewersRuleID(repo), "reviewers")
}
