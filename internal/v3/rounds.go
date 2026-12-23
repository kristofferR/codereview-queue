package v3

import (
	"slices"
	"strings"
	"time"
)

// RoundRecord is what happened on one commit, for a person to read.
type RoundRecord struct {
	Head      string
	Came      time.Time // when crq first saw the commit, zero if nobody wrote that down
	Started   time.Time
	Cancelled time.Time // zero unless somebody cancelled it
	Reviews   []ReviewRecord
}

type ReviewRecord struct {
	Request
	Asked    time.Time // zero when it began by itself
	Began    time.Time // zero when nobody saw it begin
	Answered time.Time
	Seen     time.Time // of the latest word from it, whatever that was
	Result   string    // of Review, or empty while it has not said anything
	Findings int
	URL      string
}

// Rounds lists the reviewed commits of a pull request, newest first.
func (s *State) Rounds(key string) []RoundRecord {
	j := s.Jobs[key]
	heads := make([]string, 0, len(j.Rounds))
	for head := range j.Rounds {
		heads = append(heads, head)
	}
	slices.SortFunc(heads, func(a, b string) int {
		if x, y := j.Rounds[a].Sequence, j.Rounds[b].Sequence; x != y {
			return int(y) - int(x)
		}
		return strings.Compare(a, b)
	})
	out := make([]RoundRecord, 0, len(heads))
	for _, head := range heads {
		r := j.Rounds[head]
		round := RoundRecord{Head: head, Came: r.came, Started: r.Started, Cancelled: r.cancelled}
		target := j.Pull.Target
		target.Head = head
		for name, a := range r.attempts {
			if a.requested.IsZero() && a.current.result == "" {
				continue
			}
			round.Reviews = append(round.Reviews, j.reviewRecord(Request{target, name}, a))
		}
		slices.SortFunc(round.Reviews, func(a, b ReviewRecord) int { return strings.Compare(a.Reviewer, b.Reviewer) })
		out = append(out, round)
	}
	return out
}

func (j *Job) reviewRecord(req Request, a attempt) ReviewRecord {
	r := ReviewRecord{Request: req, Asked: a.requested, Answered: a.current.answered, Seen: a.current.observed, Result: a.current.result}
	found := map[string]bool{}
	for _, h := range j.History {
		if h.Request != req || h.Unbound || h.Observed.Before(a.requested) {
			continue
		}
		began := h.Observed
		if h.Result != "running" {
			began = h.CheckStartedAt
		}
		// A check that ran before the request does not answer it.
		if !began.IsZero() && !began.Before(a.requested) && (r.Began.IsZero() || began.Before(r.Began)) {
			r.Began = began
		}
		for _, f := range h.Findings {
			found[f.ID] = true
		}
		if h.Observed.Equal(r.Answered) {
			r.URL = h.URL
		}
	}
	r.Findings = len(found)
	return r
}
