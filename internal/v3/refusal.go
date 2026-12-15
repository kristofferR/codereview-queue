package v3

import (
	"cmp"
	"time"
)

// RefusedRun identifies the bot's own run, separate from the editable
// comment and from the current PR head at the time of a later read.
type RefusedRun struct {
	ID           string    `json:"id"`
	Head         string    `json:"head"`
	IntroducedAt time.Time `json:"introduced_at,omitzero"` // first authenticated revision that introduced this run
}

type seenRefusal struct {
	handoff  uint64
	comment  int64
	observed time.Time
	at       time.Time
}

// PendingCommands returns confirmed deliveries still awaiting a reply,
// including requests on superseded heads.
func (s *State) PendingCommands(key string) []Command {
	var out []Command
	for id, req := range s.pending {
		if req.Key() == key {
			if c, ok := s.commands[id]; ok && !c.Unconfirmed() {
				out = append(out, c)
			}
		}
	}
	return out
}

func (s *State) observeRefusal(j *Job, r Review) {
	if j.refusals == nil {
		j.refusals = map[string]seenRefusal{}
	}
	key := r.Reviewer + "/" + r.RefusedRun.ID
	// Older journals settled the first occurrence in observation order.
	// Check for collisions before either comment can release a receipt.
	if s.version >= 5 {
		for _, other := range j.observed {
			if other.RefusedRun != nil && other.Reviewer == r.Reviewer && other.RefusedRun.ID == r.RefusedRun.ID && other.CommentID != r.CommentID {
				j.refusals[key] = seenRefusal{}
				return
			}
		}
	}
	req := r.Request
	req.Head = r.RefusedRun.Head
	c, ok := s.commands[s.latestCommand[req]]
	// An upgrade can recover edit history for a run the old observer
	// already saw. Never bind that run to a different command.
	previous, seen := j.refusals[key]
	if seen {
		if previous.comment != r.CommentID {
			j.refusals[key] = seenRefusal{}
			return
		}
		if previous.handoff == 0 || previous.handoff != c.Handoff ||
			r.RefusedRun.IntroducedAt.IsZero() || r.RefusedRun.IntroducedAt.After(previous.observed) {
			return
		}
	} else {
		previous = seenRefusal{handoff: c.Handoff, comment: r.CommentID, observed: r.Observed}
		j.refusals[key] = previous
	}
	// Do not cache a provisional edit across delivery recovery. A
	// subsequent read can reveal that the run ID was reused.
	if c.Unconfirmed() && !r.RefusedRun.IntroducedAt.IsZero() {
		return
	}
	at := cmp.Or(r.RefusedRun.IntroducedAt, r.CommentCreatedAt)
	if r.Result == "notice" {
		// Only the run's start establishes ordering against delivery.
		// The later cancellation closes the attempt without an answer.
		if c.Unconfirmed() || !at.Truncate(time.Second).After(c.ReservedAt) || !at.Truncate(time.Second).After(c.Outcome.CreatedAt) {
			return
		}
		at = r.Observed
	}
	if !ok || s.pending[c.Handoff] != req || !at.Truncate(time.Second).After(c.ReservedAt) || !at.After(previous.at) {
		return
	}
	previous.at = at
	j.refusals[key] = previous
	if !at.After(c.RefusedAt) {
		return
	}
	c.RefusedAt = at
	if s.version < 5 {
		s.commands[c.Handoff] = c
	}
	s.settleRefusal(j, c)
}

func (s *State) settleDeliveredRefusal(j *Job, c Command) {
	if s.version >= 5 {
		// A delivery reply can arrive after another observation disqualified
		// one run. Rebuild from the surviving witnesses at confirmation.
		c.RefusedAt = time.Time{}
		for _, f := range j.refusals {
			if f.handoff == c.Handoff && f.at.After(c.RefusedAt) {
				c.RefusedAt = f.at
			}
		}
	}
	s.settleRefusal(j, c)
}

func (s *State) settleRefusal(j *Job, c Command) {
	if c.Unconfirmed() || s.pending[c.Handoff] != c.Request || c.RefusedAt.IsZero() ||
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
	s.commands[c.Handoff] = c
	a.updates = append(a.updates, reviewUpdate{at: c.RefusedAt, result: "retry"})
	s.reduce(c.Request, &a)
	round.attempts[c.Reviewer] = a
}
