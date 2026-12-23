package v3

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// A RuleEdit cannot replace the catalog or move the other rules. A nil
// Set removes this ID. Replacements keep their original precedence.
type RuleEdit struct {
	ID  string `json:"id"`
	Set *Rule  `json:"set,omitempty"`
}

func (p Policy) ruleIndex(id string) int {
	return slices.IndexFunc(p.Rules, func(r Rule) bool { return r.ID == id })
}

func (p Policy) edited(edit RuleEdit) Policy {
	i := p.ruleIndex(edit.ID)
	p.Rules = slices.Clone(p.Rules)
	switch {
	case edit.Set == nil:
		p.Rules = slices.Delete(p.Rules, i, i+1)
	case i < 0:
		p.Rules = append(p.Rules, *edit.Set)
	default:
		p.Rules[i] = *edit.Set
	}
	return p
}

func (s *State) checkRuleEdit(edit RuleEdit, at time.Time, version uint8) error {
	i := s.Policy.ruleIndex(edit.ID)
	r := edit.Set
	switch {
	case r == nil && i < 0:
		return fmt.Errorf("unknown rule %q", edit.ID)
	case r != nil && r.ID != edit.ID:
		return errors.New("rule id does not match the edit")
	case r != nil && r.Expires != nil && !r.Expires.After(at):
		return errors.New("rule already expired")
	}
	if s.Native() {
		if err := s.Policy.place(edit, version).Validate(); err != nil {
			return err
		}
		repos := s.ruleRepos(edit)
		if repos[""] {
			return s.checkSettledAnywhere()
		}
		return s.checkSettled(slices.Collect(maps.Keys(repos))...)
	}
	if err := s.Policy.edited(edit).Validate(); err != nil {
		return err
	}
	m := s.Imported
	if m == nil || m.FenceID == "" {
		if version >= 19 && IsFleetRule(edit.ID) && r != nil {
			return errors.New("fleet rules belong to a transferred writer")
		}
		return nil
	}
	if m.Policy.ruleIndex(edit.ID) >= 0 {
		return fmt.Errorf("imported rule %q is fixed for this transfer, choose a new id", edit.ID)
	}
	if r != nil && r.Only {
		return errors.New("a transferred writer takes its reviewers from the fleet record")
	}
	fleet := version >= 19 && IsFleetRule(edit.ID)
	if r != nil {
		if i >= 0 && s.Policy.Rules[i].Scope.Repo != r.Scope.Repo {
			return errors.New("a live rule cannot move between repositories")
		}
		var err error
		switch {
		case fleet && i >= 0 && !s.fleetRules[edit.ID]:
			err = fmt.Errorf("rule %q was added before version 19 and is not a fleet rule", edit.ID)
		case fleet:
			err = m.checkFleetRule(*r)
		case version >= 19 && len(r.Reviewers) != 0:
			// The fleet record owns requirements. A second place to set
			// them is how a writer and crq reviewers came to disagree.
			err = errors.New("reviewer requirements come from the fleet record, change them with crq reviewers set")
		default:
			err = m.checkRule(*r)
		}
		if err != nil {
			return err
		}
	} else if fleet && s.fleetRules[edit.ID] {
		return errors.New("a fleet rule follows the fleet record and cannot be removed")
	}
	// The revision is writer-wide. Never orphan an existing grant, even
	// when the proposed rule names another PR.
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		if w := j.Work; w != nil && !w.Acknowledged {
			owned := Pull{Target: w.Target, Branch: w.Branch, Stack: w.Stack}
			if version < 15 || i >= 0 || w.Runner != "manual" || w.PolicyRevision != s.PolicyRevision ||
				version == 15 && r != nil && r.Deadline != nil && *r.Deadline == 0 ||
				!s.Policy.preservesManualDeadline(r, owned, at) {
				return fmt.Errorf("settle work receipt %d on %s before changing policy", w.Receipt, key)
			}
		}
		if s.reportFence(key) != nil {
			return fmt.Errorf("settle the report on %s before changing policy", key)
		}
	}
	for id := range s.pending {
		if c, ok := s.commands[id]; ok && c.Unconfirmed() {
			return errors.New("settle unconfirmed review dispatch before changing policy")
		}
	}
	return nil
}

// A manual owner has no unattended publication grant. It will verify
// the current decision again before pushing. Allow only an added, fixed
// repository or PR deadline that cannot shorten this owner's window.
func (p Policy) preservesManualDeadline(r *Rule, pull Pull, at time.Time) bool {
	if r == nil || r.Deadline == nil || *r.Deadline < 0 || r.Expires != nil ||
		r.BudgetCents != nil || r.MaxReviewRounds != nil || r.OnePass != nil ||
		len(r.Reviewers) != 0 || len(r.SuggestChecks) != 0 || len(r.RetryChecks) != 0 ||
		r.Scope.Label != "" || r.Scope.Branch != "" || r.Scope.Author != "" || r.Scope.Stack != "" {
		return false
	}
	if !r.Matches(pull, at) || *r.Deadline == 0 {
		return true
	}
	// A claim pins its branch and stack. Labels and author logins can
	// change. Any winning deadline still wins if we keep only its own
	// author and label selectors, or neither for the default.
	type selectors struct{ author, label string }
	cases := map[selectors]bool{{}: true}
	for _, old := range p.Rules {
		if old.Deadline != nil && (*old.Deadline == 0 || *old.Deadline > *r.Deadline) {
			cases[selectors{old.Scope.Author, old.Scope.Label}] = true
		}
	}
	for c := range cases {
		pull.Author, pull.Labels = c.author, []string{c.label}
		for when := at; ; {
			old := p.resolve(pull, when)
			for name := range p.Reviewers {
				if r.DeadlineFor != "" && name != r.DeadlineFor {
					continue
				}
				if d := old.windowFor(name).duration; d == 0 || d > *r.Deadline {
					return false
				}
			}
			if old.expires == nil {
				break
			}
			when = *old.expires
		}
	}
	return true
}

// The frozen transfer is a floor for every possible match, including PRs
// not discovered yet and combinations of labels that can change tomorrow.
func (m *Import) checkRule(rule Rule) error {
	repo := rule.Scope.Repo
	if !m.Contains(repo) {
		return errors.New("live rules need one repository in the active transfer")
	}
	if len(rule.RetryChecks) != 0 {
		return errors.New("workflow reruns must be configured at transfer")
	}
	for _, fixed := range m.Policy.Rules {
		if fixed.Scope.Repo == repo && (fixed.Expires != nil || len(fixed.Scope.PRs) != 0 || fixed.Scope.Stack != "" ||
			fixed.Scope.Label != "" || fixed.Scope.Branch != "" || fixed.Scope.Author != "") {
			return errors.New("live edits require a permanent repository-wide import")
		}
	}
	base := m.Policy.resolve(Pull{Target: Target{Repo: repo}}, time.Time{})
	if rule.OnePass != nil && *rule.OnePass && !base.onePass {
		return errors.New("live rules cannot turn off confirmation")
	}
	limit := defaultReviewRounds
	if base.maxReviewRounds != nil {
		limit = *base.maxReviewRounds
	}
	if n := rule.MaxReviewRounds; n != nil && limit > 0 && (*n == 0 || *n > limit) {
		return fmt.Errorf("live rules cannot raise the transferred review limit of %d", limit)
	}
	for name, sel := range rule.Reviewers {
		original := base.reviewers[name]
		if original.Mode == "required" && (sel.Mode != "required" || original.MustAnswer && !sel.MustAnswer) {
			return fmt.Errorf("keep %s required and preserve its must-answer setting", name)
		}
		if sel.Mode == "off" {
			continue
		}
		cfg := m.Policy.Reviewers[name]
		if original.Mode == "off" || original.Mode == "" && (cfg.Login == "" || cfg.Command != "" || name == m.Primary) {
			return fmt.Errorf("reviewer %s is outside the transferred dispatch permissions", name)
		}
		if original.Mode != "" && original.Once != sel.Once {
			return fmt.Errorf("preserve the transferred review frequency for %s", name)
		}
	}
	return nil
}
