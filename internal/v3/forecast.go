package v3

import (
	"cmp"
	"slices"
	"time"
)

// Pace is how long a reviewer takes to answer, from the answers this journal
// still holds. It is zero until there are enough of them to mean something.
type Pace struct {
	Median  time.Duration
	Slow    time.Duration // nine of ten were faster
	Samples int
}

const paceSamples = 5

func (s *State) Pace(name string) Pace {
	var took []time.Duration
	for _, j := range s.Jobs {
		for _, r := range j.Rounds {
			a := r.attempts[name]
			start := a.requested
			if start.IsZero() { // it began by itself
				for _, u := range a.updates {
					if u.at.Equal(a.current.answered) {
						start = u.since
					}
				}
			}
			if d := a.current.answered.Sub(start); !start.IsZero() && !a.current.answered.IsZero() && d > 0 {
				took = append(took, d)
			}
		}
	}
	if len(took) < paceSamples {
		return Pace{Samples: len(took)}
	}
	slices.Sort(took)
	return Pace{Median: took[len(took)/2], Slow: took[(len(took)*9+9)/10-1], Samples: len(took)}
}

// Planned is a request that will be made, if everything takes the median.
type Planned struct {
	Request
	Start time.Time // zero where it would be a guess
	End   time.Time // zero without a median

	from, before time.Time // when it may be asked at all
}

// Plan is what every reviewer is asked next, in order. It follows the same
// rules as NextCommand and Next.
func (s *State) Plan(now time.Time) map[string][]Planned {
	queue, used := map[string][]Planned{}, s.occupied(now)
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		if !s.mayAsk(j) {
			continue
		}
		d := s.reviewDecision(j, now, used)
		round := j.Rounds[j.Pull.Head]
		need := round.owed(d.Reviewers)
		for _, r := range d.Reviewers {
			named, cfg := round.named(r.Name), s.Policy.Reviewers[r.Name]
			waits := r.Status == "ready" || r.Status == "cooldown" || r.Status == "capacity"
			moves := named || d.Action == "review" || d.Action == "fix" || d.Action == "wait"
			if d.Unverified || !waits || !moves || cfg.Command != "" && !need && !named || cfg.Command == "" && (cfg.Model == "" || !named && round.closed(d.Reviewers)) {
				continue
			}
			p := Planned{Request: Request{j.Pull.Target, r.Name}, from: latest(now, r.RetryAfter)}
			due := r.Deadline // in a native journal each has its own
			if !s.Native() {
				due = r.Due(d.Deadline)
			}
			if due != nil {
				p.before = *due
			}
			queue[r.Name] = append(queue[r.Name], p)
		}
	}
	for name, list := range queue {
		slices.SortFunc(list, func(a, b Planned) int {
			switch {
			case s.ahead(s.Jobs[a.Key()], b.Target):
				return -1
			case s.ahead(s.Jobs[b.Key()], a.Target):
				return 1
			}
			return cmp.Compare(a.Key(), b.Key())
		})
		queue[name] = s.schedule(name, list, now)
	}
	return queue
}

// schedule gives list, which is in the order of the queue, its times. What has
// none comes last.
func (s *State) schedule(name string, list []Planned, now time.Time) []Planned {
	cfg, pace := s.Policy.Reviewers[name], s.Pace(name)
	stuck, _ := s.unconfirmed(func(c Command) bool { return c.Outcome == nil || c.Reviewer == name }, now)
	if stuck || cfg.Command == "" { // or a local model, which somebody has to start
		return list
	}
	// A slot is free once its request is answered, or when its lease ends.
	var ends []time.Time
	hold := func(answer, lease time.Time) {
		if answer.IsZero() || !lease.IsZero() && lease.Before(answer) {
			answer = lease
		}
		ends = append(ends, answer)
		slices.SortFunc(ends, func(a, b time.Time) int { // one that nobody knows is last
			if a.IsZero() != b.IsZero() {
				return cmp.Compare(b.Unix(), a.Unix())
			}
			return a.Compare(b)
		})
	}
	if cfg.Slots > 0 {
		for req, lease := range s.inFlight {
			if req.Reviewer == name && (lease.IsZero() || now.Before(lease)) {
				answer, _ := s.Expected(req, pace, now)
				hold(answer, lease)
			}
		}
	}
	var out, never []Planned
	for next := latest(now, s.availableAt(name)); len(list) > 0; {
		if cfg.Slots > 0 {
			// As many have to end first as are over the limit with one more.
			if n := len(ends) + 1 - cfg.Slots; n > 0 {
				if ends[n-1].IsZero() {
					break
				}
				next = latest(next, ends[n-1])
			}
		}
		// The first in the queue that may be asked by then, or else the one
		// that may be soonest.
		i := slices.IndexFunc(list, func(p Planned) bool { return !p.from.After(next) })
		if i < 0 {
			i = 0
			for n, p := range list {
				if p.from.Before(list[i].from) {
					i = n
				}
			}
		}
		p := list[i]
		at := latest(next, p.from)
		list = slices.Delete(list, i, i+1)
		if !p.before.IsZero() && !at.Before(p.before) {
			never = append(never, p) // its limit passes first
			continue
		}
		if p.Start = at; pace.Median > 0 {
			p.End = at.Add(pace.Median)
		}
		if cfg.Slots > 0 {
			ends = slices.DeleteFunc(ends, func(end time.Time) bool { return !end.IsZero() && !end.After(at) })
			var lease time.Time
			if d := s.slotLease(name); d > 0 {
				lease = at.Add(d)
			}
			hold(p.End, lease)
		}
		out, next = append(out, p), at.Add(time.Duration(cfg.Interval))
	}
	return append(append(out, never...), list...)
}

// Expected is when a request that was made usually gets its answer. It is
// zero when nobody knows, and late says it should have come already.
func (s *State) Expected(req Request, pace Pace, now time.Time) (at time.Time, late bool) {
	j := s.Jobs[req.Key()]
	if j == nil || j.Rounds[req.Head] == nil || pace.Median == 0 {
		return time.Time{}, false
	}
	a := j.Rounds[req.Head].attempts[req.Reviewer]
	start := a.requested
	if start.IsZero() && a.current.result == "running" {
		start = a.current.observed
	}
	if start.IsZero() {
		return time.Time{}, false
	}
	if at = start.Add(pace.Median); at.After(now) {
		return at, false
	}
	return time.Time{}, true
}

// Span is a stretch of time. One that is not over ends when that is expected.
type Span struct{ From, To time.Time }

// Blocked lists when crq could not ask a reviewer since then, for its
// allowance, its pace, or because every slot was taken.
func (s *State) Blocked(name string, since time.Time) []Span {
	var out []Span
	for _, b := range s.busy[name] {
		if !b.to.Before(since) && b.to.After(b.from) {
			out = append(out, Span{b.from, b.to})
		}
	}
	return out
}
