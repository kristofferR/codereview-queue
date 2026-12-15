package v3

import "time"

// RefusedRun identifies the bot's own run, separate from the editable
// comment and from the current PR head at the time of a later read.
type RefusedRun struct {
	ID   string `json:"id"`
	Head string `json:"head"`
}

func (s *State) observeRefusal(j *Job, r Review) {
	if j.refusals == nil {
		j.refusals = map[string]bool{}
	}
	key := r.Reviewer + "/" + r.RefusedRun.ID
	if j.refusals[key] {
		return // a later edit cannot bind the same run to another command
	}
	j.refusals[key] = true
	req := r.Request
	req.Head = r.RefusedRun.Head
	c, ok := s.commands[s.latestCommand[req]]
	// The countdown can change on a later edit. Only the creation time
	// proves that the refusal was not already present before the request.
	if !ok || s.pending[c.Handoff] != req || !r.CommentCreatedAt.Truncate(time.Second).After(c.ReservedAt) ||
		!r.CommentCreatedAt.After(c.RefusedAt) {
		return
	}
	// A response can arrive while the POST is still in flight. Preserve
	// the observation until the command's creation time is confirmed.
	c.RefusedAt = r.CommentCreatedAt
	s.commands[c.Handoff] = c
	s.settleRefusal(j, c)
}

func (s *State) settleRefusal(j *Job, c Command) {
	if c.RefusedAt.IsZero() || c.Unconfirmed() || s.pending[c.Handoff] != c.Request ||
		!c.RefusedAt.Truncate(time.Second).After(c.Outcome.CreatedAt) {
		return
	}
	round := j.Rounds[c.Head]
	a := round.attempts[c.Reviewer]
	if a.handoff != c.Handoff || a.current.result == "running" || !a.current.answered.IsZero() {
		return
	}
	// A refusal settles one attempt. Like a worker-reported retry it
	// survives edits, can never supply an answer, and retains the charge.
	a.updates = append(a.updates, reviewUpdate{at: c.RefusedAt, result: "retry"})
	s.reduce(c.Request, &a)
	round.attempts[c.Reviewer] = a
}
