package v3

import (
	"errors"
	"fmt"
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

func (s *State) checkRuleEdit(edit RuleEdit, at time.Time) error {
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
	if err := s.Policy.edited(edit).Validate(); err != nil {
		return err
	}
	m := s.Imported
	if m == nil || m.FenceID == "" {
		return nil
	}
	if m.Policy.ruleIndex(edit.ID) >= 0 {
		return fmt.Errorf("imported rule %q is fixed for this transfer, choose a new id", edit.ID)
	}
	if r != nil {
		if i >= 0 && s.Policy.Rules[i].Scope.Repo != r.Scope.Repo {
			return errors.New("a live rule cannot move between repositories")
		}
		if err := m.checkRule(*r); err != nil {
			return err
		}
	}
	// The revision is writer-wide. Never orphan a grant that checks the
	// original policy on completion, even if this edit names another PR.
	for _, key := range s.Keys() {
		if w := s.Jobs[key].Work; w != nil && !w.Acknowledged {
			return fmt.Errorf("settle work receipt %d on %s before changing policy", w.Receipt, key)
		}
		if s.PendingReport(key) != nil {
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
