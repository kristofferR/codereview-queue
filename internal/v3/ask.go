package v3

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Ask is a person's wish for one more answer from one reviewer on this commit.
// What it said so far no longer counts, and a request it left unanswered is
// given up. crq then asks it like any other, once, when its turn comes.
type Ask struct {
	Request
}

// Asked is when a person last asked one reviewer for another answer.
type Asked struct {
	At time.Time `json:"at"`
	// Alone says that nobody owed an answer then. The others stay out of it.
	Alone bool `json:"alone,omitempty"`
}

// owed reports a required reviewer that has yet to answer, which is when the
// optional ones are asked as well.
func (r *Round) owed(reviewers []ReviewerStatus) bool {
	return slices.ContainsFunc(reviewers, func(v ReviewerStatus) bool {
		return v.Mode == "required" && v.AnsweredHead == "" && !r.askedAlone(v.Name)
	})
}

// closed reports a round that was over, and only goes on for whoever a person
// asked again. Nobody else takes part, whatever that one says.
func (r *Round) closed(reviewers []ReviewerStatus) bool {
	return !r.owed(reviewers) && slices.ContainsFunc(reviewers, func(v ReviewerStatus) bool { return r.askedAlone(v.Name) })
}

func (r *Round) askedAlone(name string) bool {
	asked := r.again[name]
	return asked.Alone && asked.At.After(r.ConfirmationAfter)
}

// askPatience is how long a request is given before a person may repeat it.
const askPatience = 15 * time.Minute

// CanAsk explains why a reviewer cannot be asked again, and says whether it
// was asked on this commit before.
func (s *State) CanAsk(req Request, now time.Time) (again bool, err error) {
	j, name := s.Jobs[req.Key()], ReviewerTitle(req.Reviewer)
	if j == nil || j.Pull.Target != req.Target {
		return false, errors.New("the pull request has another commit now")
	}
	settled := *j.Rounds[req.Head]
	settled.repeatedDismissal = false // asking somebody again is a decision about that
	open := *j
	open.Rounds = map[string]*Round{req.Head: &settled}
	a := settled.attempts[req.Reviewer]
	if settled.isCancelled() {
		return false, errors.New(roundCancelled + ", restart it first")
	}
	if !s.mayAsk(&open) {
		return false, errors.New("nobody can be asked about it now, see what it waits for")
	}
	if cfg := s.Policy.Reviewers[req.Reviewer]; cfg.Command == "" && cfg.Model == "" {
		return false, fmt.Errorf("crq cannot ask %s", cmp.Or(name, "nobody"))
	}
	d := s.reviewDecision(j, now, s.occupied(now))
	i := slices.IndexFunc(d.Reviewers, func(r ReviewerStatus) bool { return r.Name == req.Reviewer })
	if i < 0 {
		return false, fmt.Errorf("%s does not review this pull request", name)
	}
	if s.AccountOut(req.Reviewer, req.Repo) {
		return false, fmt.Errorf("%s's account is out", name)
	}
	r := d.Reviewers[i]
	for id, pending := range s.pending {
		if c, ok := s.commands[id]; ok && pending == req && c.Unconfirmed() {
			return false, ErrSending
		}
	}
	again = !r.RequestedAt.IsZero() || r.AnsweredHead == req.Head
	_, held := s.ReviewSlot(req, now)
	switch { // whatever became of its limit meanwhile
	case a.current.result == "running", held && s.Policy.Reviewers[req.Reviewer].Model != "":
		return again, fmt.Errorf("%s is reviewing it right now", name)
	case !a.requested.IsZero() && a.current.answered.IsZero() && a.current.result != "retry" && now.Before(a.requested.Add(askPatience)):
		return again, fmt.Errorf("%s was asked a moment ago", name)
	}
	switch r.Status {
	case "budget":
		return again, errors.New("the review limit is reached")
	case "summary_only":
		return again, fmt.Errorf("%s only posts summaries here", name)
	case "ready", "cooldown", "capacity", "waiting":
		if settled.owed(d.Reviewers) || settled.named(req.Reviewer) {
			return again, fmt.Errorf("%s is already in the queue", name)
		}
	}
	return again, nil
}

func (s *State) acceptAsk(req Request) {
	j := s.Jobs[req.Key()]
	r := j.Rounds[req.Head]
	alone := !r.owed(s.reviewDecision(j, s.Now, s.occupied(s.Now)).Reviewers)
	j.Revision, r.repeatedDismissal = s.Seq, false
	if r.again == nil {
		r.again = map[string]Asked{}
	}
	r.again[req.Reviewer] = Asked{s.Now, alone}
	r.restart(req.Reviewer, s.Now)
	for id, pending := range s.pending {
		if pending == req {
			delete(s.pending, id)
		}
	}
	delete(s.inFlight, req)
	// Only what GitHub shows from now on answers it.
	next := attempt{updates: slices.DeleteFunc(slices.Clone(r.attempts[req.Reviewer].updates), func(u reviewUpdate) bool { return !u.github })}
	s.reduce(req, &next)
	r.attempts[req.Reviewer] = next
	s.activate(j)
}
