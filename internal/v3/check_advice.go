package v3

import (
	"io/fs"
	"slices"
	"strings"
	"time"
)

// CheckSuggestion is a path filter for advice only. Only RetryChecks can
// nominate a failed job for an independently approved rerun.
type CheckSuggestion struct {
	CheckRef
	Paths []string `json:"paths"`
}

type SuggestedCheck struct {
	CheckRef
	Rule   string `json:"rule"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func validCheckPath(pattern string) bool {
	name := strings.TrimSuffix(pattern, "/")
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\*?\r\n\x00")
}

// ValidChangedPaths checks one bounded GitHub file listing. Treat a repeated
// entry as missing coverage, even if the connection's total looks right.
func ValidChangedPaths(paths []string) bool {
	if len(paths) > 100 {
		return false
	}
	seen := make(map[string]bool, len(paths))
	for _, name := range paths {
		if name == "." || !fs.ValidPath(name) || strings.ContainsRune(name, 0) || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func (c CheckSuggestion) matches(paths []string) bool {
	for _, pattern := range c.Paths {
		if strings.HasSuffix(pattern, "/") {
			if slices.ContainsFunc(paths, func(path string) bool { return strings.HasPrefix(path, pattern) }) {
				return true
			}
		} else if slices.Contains(paths, pattern) {
			return true
		}
	}
	return false
}

func (p Policy) suggestChecks(pr Pull, now time.Time) []SuggestedCheck {
	var out []SuggestedCheck
	seen := map[CheckRef]bool{}
	for _, r := range p.Rules {
		if len(r.SuggestChecks) == 0 || !r.Matches(pr, now) {
			continue
		}
		for _, c := range r.SuggestChecks {
			if seen[c.CheckRef] || pr.ChangedPaths != nil && !c.matches(pr.ChangedPaths) {
				continue
			}
			seen[c.CheckRef] = true
			item := SuggestedCheck{CheckRef: c.CheckRef, Rule: r.ID, State: "not_seen", Reason: "path_match"}
			if pr.ChangedPaths == nil {
				item.Reason = "incomplete_diff"
			}
			for _, check := range pr.Checks {
				if check.Name != c.Name || check.AppSlug != c.AppSlug {
					continue
				}
				if item.State != "not_seen" {
					item.State = "multiple"
					break
				}
				item.State = check.Outcome()
			}
			out = append(out, item)
		}
	}
	return out
}
