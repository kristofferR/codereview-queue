package shadow

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// Summary counts observations rather than deduplicating repeated alerts.
// UniqueHeads and MaxGapSeconds distinguish new evidence from repeated polls.
type Summary struct {
	Repo            string         `json:"repo,omitempty"`
	FirstAt         time.Time      `json:"first_at"`
	LastAt          time.Time      `json:"last_at"`
	MaxGapSeconds   int64          `json:"max_gap_seconds"`
	Samples         int            `json:"samples"`
	PartialSamples  int            `json:"partial_samples"`
	UniqueHeads     int            `json:"unique_heads"`
	ComparableHeads int            `json:"comparable_heads"`
	DoneHeads       int            `json:"done_heads"`
	Actions         map[string]int `json:"actions"`
	Counts          map[string]int `json:"counts"`
	AlertCounts     map[string]int `json:"alert_counts"`
	LatestCoverage  Coverage       `json:"latest_coverage"`
	LatestAlerts    []Alert        `json:"latest_alerts"`
	LatestV2Work    map[string]int `json:"latest_v2_work"`
	Reversals       []Reversal     `json:"reversals"`
}

type Reversal struct {
	Key              string    `json:"key"`
	Head             string    `json:"head"`
	DoneAt           time.Time `json:"done_at"`
	ChangedAt        time.Time `json:"changed_at"`
	Action           string    `json:"action"`
	Comparison       string    `json:"comparison"`
	PolicyChanged    bool      `json:"policy_changed,omitempty"`
	LostVerification bool      `json:"lost_verification,omitempty"`
}

// Summarize streams ordered reports. Losing done at the same head may be
// legitimate (new evidence, policy change, restart). Flag it for inspection.
func Summarize(r io.Reader) (Summary, error) {
	d := json.NewDecoder(r)
	s := Summary{Counts: map[string]int{}, Actions: map[string]int{}, AlertCounts: map[string]int{}, Reversals: []Reversal{}}
	type target struct{ key, head string }
	type observation struct {
		doneAt           time.Time
		policy           uint64
		comparable, done bool
	}
	seen := map[target]observation{}
	for {
		var sample Report
		err := d.Decode(&sample)
		if err == io.EOF {
			break
		}
		if err != nil || sample.At.IsZero() || sample.Rows == nil || sample.Alerts == nil || sample.Counts == nil {
			return Summary{}, fmt.Errorf("invalid shadow report %d", s.Samples+1)
		}
		if s.Samples == 0 {
			s.FirstAt, s.Repo = sample.At, sample.Repo
		} else {
			if sample.At.Before(s.LastAt) || sample.Repo != s.Repo {
				return Summary{}, errors.New("expected chronological reports with one repository scope")
			}
			s.MaxGapSeconds = max(s.MaxGapSeconds, int64(sample.At.Sub(s.LastAt)/time.Second))
		}
		s.Samples++
		c := sample.Coverage
		// Older logs emitted comparison alerts even when observations were
		// stale. Apply the same coverage checks when reading those reports.
		c.V2Newer = c.V2Newer || sample.V2Written != nil && sample.V2Written.After(sample.At)
		s.LastAt, s.LatestAlerts, s.LatestCoverage = sample.At, []Alert{}, c
		s.LatestV2Work = sample.V2Work
		if c.Repositories == 0 || c.Blocked || c.V2Newer || c.Unverified+c.Unobserved+c.ReadFailures+c.Incomplete > 0 {
			s.PartialSamples++
		}
		trusted := map[string]bool{}
		for _, row := range sample.Rows {
			verified := !row.ReadFailed && row.Comparison != "unverified" && row.Comparison != "read_failed"
			if verified && c.V2Newer {
				row.Comparison = "v2_newer"
			}
			trusted[row.Key] = verified && row.Comparison != "v2_newer"
			s.Counts[row.Comparison]++
			if row.V3Head == "" {
				continue
			}
			s.Actions[row.Action]++
			t := target{row.Key, row.V3Head}
			previous := seen[t]
			// A hold can take precedence over an exclusion. Older reports
			// recorded the exclusion only in the comparison label.
			eligible := !row.Excluded && row.Comparison != "excluded" && row.Action != "closed"
			if !previous.comparable && trusted[row.Key] && eligible && (row.HeadMatch == "exact" || row.HeadMatch == "prefix") {
				previous.comparable = true
				s.ComparableHeads++
			}
			if row.Action == "done" && verified {
				if !previous.done {
					s.DoneHeads++
					previous.done = true
				}
				previous.doneAt, previous.policy = sample.At, sample.PolicyRevision
			} else {
				if !previous.doneAt.IsZero() && row.Action != "closed" {
					s.Reversals = append(s.Reversals, Reversal{
						Key: row.Key, Head: row.V3Head, DoneAt: previous.doneAt, ChangedAt: sample.At,
						Action: row.Action, Comparison: row.Comparison, PolicyChanged: previous.policy != sample.PolicyRevision, LostVerification: !verified,
					})
				}
				previous.doneAt = time.Time{}
			}
			seen[t] = previous
		}
		for _, alert := range sample.Alerts {
			if trusted[alert.Key] {
				s.AlertCounts[alert.Code]++
				s.LatestAlerts = append(s.LatestAlerts, alert)
			}
		}
	}
	if s.Samples == 0 {
		return Summary{}, errors.New("expected one or more shadow reports")
	}
	s.UniqueHeads = len(seen)
	return s, nil
}
