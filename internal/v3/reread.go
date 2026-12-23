package v3

import (
	"cmp"
	"time"
)

// How long what crq has read of a pull request is good for. A sweep notices
// what GitHub dates: pushes, comments, reviews, labels and a base that moved.
// It cannot see checks, mergeability or a conversation that somebody resolved.
const (
	RereadAll    = 20 * time.Minute // the longest, when nothing is expected
	rereadOpen   = 5 * time.Minute  // with a conversation that is still open
	rereadFailed = time.Minute
	rereadSoon   = 15 * time.Second
)

// NextRead is when to read a pull request again that was read at last, if
// GitHub does not say before that it changed. What is about to change by itself
// comes soon, and less often the longer it takes. It is zero for a closed one.
func (s *State) NextRead(key string, last time.Time) time.Time {
	j := s.Jobs[key]
	if j == nil || j.Unverified {
		return last.Add(rereadFailed)
	}
	p, wait := j.Pull, RereadAll
	if p.Closed {
		return time.Time{}
	}
	if p.Draft || p.SkipReason != "" {
		return last.Add(wait)
	}
	var expected []time.Time               // since when
	gate := cmp.Or(j.gateSince, j.Updated) // older journals do not have the first
	for _, resolved := range p.Threads {
		if !resolved {
			wait = rereadOpen
		}
	}
	switch {
	case j.mergedHead():
		expected = append(expected, j.merge.ReservedAt)
	case p.Merge == "wait" || len(p.checks("pending")) > 0:
		expected = append(expected, gate)
	case p.Merge == "blocked": // also for a moment after its base has moved
		wait = min(wait, max(rereadSoon, last.Sub(gate)/2))
	}
	for _, r := range s.reviewDecision(j, last, s.occupied(last)).Reviewers {
		switch {
		case j.Rounds[p.Head].isCancelled(): // an answer that still comes can take its time
		case r.Status == "requested":
			expected = append(expected, r.RequestedAt)
		case r.Status == "running":
			expected = append(expected, latest(r.RequestedAt, r.ObservedAt))
		case r.Status == "observing" && r.Mode == "required": // it comes by itself
			expected = append(expected, j.Rounds[p.Head].Started)
		}
	}
	for _, since := range expected {
		// The last one decides when the pull request is ready, so that is the
		// one to catch. Something slow is caught within a twentieth of the time
		// it has taken.
		most, age := 30*time.Second*time.Duration(min(len(expected), 2)), last.Sub(since)
		wait = min(wait, max(rereadSoon, min(age/2, max(most, age/20))))
	}
	return last.Add(wait)
}
