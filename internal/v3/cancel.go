package v3

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// Cancel ends the review round of one commit. Nobody else is asked about it and
// nobody is waited for, but nothing is approved either. A push starts a new
// round, and Undo goes on with this one.
type Cancel struct {
	Target
	Undo bool `json:"undo,omitempty"`
}

const roundCancelled = "the review round of this commit was cancelled"

func (r *Round) isCancelled() bool { return !r.cancelled.IsZero() }

// inReview reports a required reviewer that is at work, was asked, or will be.
func (s *State) inReview(j *Job, now time.Time) bool {
	if p := j.Pull; p.Closed || p.Draft || p.SkipReason != "" {
		return false
	}
	return slices.ContainsFunc(s.reviewDecision(j, now, s.occupied(now)).Reviewers, func(r ReviewerStatus) bool {
		if r.Mode != "required" || r.AnsweredHead != "" {
			return false
		}
		if slices.Contains([]string{"requested", "ready", "cooldown", "capacity", "waiting", "observing", "stalled"}, r.Status) {
			return true
		}
		// Its limit may have passed, and it was asked or is still at work.
		return slices.Contains(slices.Collect(maps.Values(s.pending)), Request{j.Pull.Target, r.Name}) ||
			j.Rounds[j.Pull.Head].attempts[r.Name].current.result == "running"
	})
}

// CanCancel explains why the round of this commit cannot be cancelled, or with
// Undo not be taken up again.
func (s *State) CanCancel(c Cancel, now time.Time) error {
	j := s.Jobs[c.Key()]
	if j == nil || j.Pull.Target != c.Target || j.Pull.Closed {
		return errors.New("the pull request is closed, or has another commit now")
	}
	owner := s.workOwner(j.Pull)
	switch {
	case !s.Native():
		return errors.New("this journal still follows 2.x")
	case c.Undo && !j.Rounds[c.Head].isCancelled():
		return errors.New("its review round was not cancelled")
	case c.Undo:
		return nil
	case j.Rounds[c.Head].isCancelled():
		return errors.New("its review round is cancelled already")
	case j.mergedHead():
		return errors.New("this commit is being merged")
	case owner != nil && owner.publishing(now): // the round would be that of the next commit
		return fmt.Errorf("publication already in progress on %s, recheck after the push", owner.Key())
	case !s.inReview(j, now):
		return errors.New("no review round is open on this commit")
	}
	return nil
}

func (s *State) acceptCancel(c Cancel) {
	j := s.Jobs[c.Key()]
	r := j.Rounds[c.Head]
	j.Revision = s.Seq // a request that is about to be sent sees it
	if !c.Undo {
		// The slots are free for the next ones, also those of a request whose
		// comment is only found later. What was sent stays on record, so its
		// answer counts, and it is never sent again.
		r.cancelled, r.freed = s.Now, s.Seq
		for req := range s.inFlight {
			if req.Target == c.Target {
				delete(s.inFlight, req)
			}
		}
		return
	}
	r.cancelled = time.Time{}
	for name := range s.Policy.resolve(j.Pull, s.Now).reviewers {
		r.restart(name, s.Now) // nobody waited meanwhile, so nobody is late
	}
}
