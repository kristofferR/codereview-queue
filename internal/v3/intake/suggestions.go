package intake

import (
	"maps"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// A crossing is an observed change in eligibility between two consecutive
// scans under the same criteria. The first scan provides only a baseline.
type Suggestion struct {
	Reviewer      string          `json:"reviewer"`
	Criteria      v3.Eligibility  `json:"criteria"`
	NewlyEligible bool            `json:"newly_eligible,omitempty"`
	Previous      *gh.RepoSignals `json:"previous,omitempty"`
}

func matches(e *v3.Eligibility, signals gh.RepoSignals, at time.Time) bool {
	p := v3.Pull{Public: signals.Visibility == "PUBLIC", Stars: signals.Stars, License: signals.License}
	return e.Matches(p, "", signals.PushedAt, at)
}

// ReviewerStatus annotates a copy. Policy edits and suggestions cannot
// mutate discovery history or admit work.
func (s *Scheduler) ReviewerStatus(policy v3.Policy, now time.Time) Status {
	status := s.Status()
	for repo, c := range status.Repositories {
		if c.Signals.Visibility != "PUBLIC" {
			continue
		}
		candidates := policy.UnconfiguredOSS(repo, now)
		for _, name := range slices.Sorted(maps.Keys(candidates)) {
			e := candidates[name]
			if !matches(e, c.Signals, c.ScannedAt) || !matches(e, c.Signals, now) {
				continue
			}
			suggestion := Suggestion{Reviewer: name, Criteria: *e}
			if c.previous.Visibility != "" && !matches(e, c.previous, c.previousAt) &&
				(e.PushedWithin == 0 || !c.previous.PushedAt.IsZero() && !c.previous.PushedAt.After(c.previousAt)) {
				suggestion.NewlyEligible = true
				suggestion.Previous = &c.previous
			}
			c.Suggestions = append(c.Suggestions, suggestion)
		}
		status.Repositories[repo] = c
	}
	return status
}
