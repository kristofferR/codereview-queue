package v3

import (
	"strings"
	"time"
)

// Older snapshots could not identify a resolved thread's original commit.
// Keep the evidence needed to undo a false confirmation, without changing
// the decisions or admissions made by the old writer.
type carriedPass struct {
	threads   map[string]string
	started   time.Time
	attempts  map[string]attempt
	dismissed bool // newly resolved submission in or after the cutoff second
}

// Multiple reads can close a batch. An explicit dismissal or previously
// unattributed resolution disqualifies the whole batch.
func (j *Job) carriedPass(p Pull) *carriedPass {
	r := j.Rounds[p.Head]
	if r.confirmationSeq != 0 || r.confirmPending && r.legacyPass == nil || j.observedHead != p.Head {
		return nil
	}
	pass := r.legacyPass
	if pass == nil {
		pass = &carriedPass{threads: map[string]string{}}
	}
	for id, resolved := range p.Threads {
		if !resolved {
			continue
		}
		if _, open := j.open[findingKey{id: id}]; open {
			pass.threads[id] = ""
		}
		// A disputed reply can survive a push if the thread was
		// absent from the first read of the new head.
		if reply, disputed := j.open[findingKey{id: "thread-reply:" + strings.TrimPrefix(id, "thread:")}]; disputed {
			inputs, _ := j.manualInputs()
			source := inputs.findings[reply]
			if source.Head == "" || source.Head == p.Head || source.Reviewer == "" {
				return nil
			}
			pass.threads[id] = source.Reviewer
		}
	}
	for _, review := range j.observed {
		for _, f := range review.Findings {
			if name, tracked := pass.threads[f.ID]; tracked {
				if !review.Unbound || name != "" && name != review.Reviewer {
					return nil
				}
				pass.threads[f.ID] = review.Reviewer
			}
		}
	}
	return pass
}

// Back up requests and worker results only. Rebuild GitHub verdicts from
// the fresh read so withdrawn reviews can never be restored.
func (pass *carriedPass) save(r *Round) {
	pass.started = r.Started
	pass.attempts = make(map[string]attempt, len(r.attempts))
	for name, a := range r.attempts {
		old := attempt{handoff: a.handoff, requested: a.requested}
		for _, u := range a.updates {
			if !u.github {
				old.updates = append(old.updates, u)
			}
		}
		pass.attempts[name] = old
	}
}

// Require live proof from the same reviewers for every original thread.
func (r *Round) carriedOnly(p Pull) bool {
	if r == nil || r.legacyPass == nil || r.repeatedDismissal || p.Closed {
		return false
	}
	for id, name := range r.legacyPass.threads {
		if name == "" || p.PriorResolutions[id] != name {
			return false
		}
	}
	return len(r.legacyPass.threads) > 0
}

func (j *Job) restoreCarried(p Pull) {
	r := j.Rounds[p.Head]
	if !r.carriedOnly(p) {
		return
	}
	pass := r.legacyPass
	r.legacyPass, r.confirmPending = nil, false
	if r.confirmationSeq == 0 {
		return // earlier threads closed while another finding stayed open
	}
	for name, old := range pass.attempts {
		a := r.attempts[name]
		if old.handoff == a.handoff {
			a.requested = old.requested
			a.updates = append(a.updates, old.updates...)
			r.attempts[name] = a
		}
	}
	// The assignment still covers the same inputs. Keep its checkpoint,
	// lease and publication state intact.
	if w := j.Work; w != nil && w.Target == p.Target && w.assignment != nil && w.assignment.confirmation == r.confirmationSeq {
		w.assignment.confirmation = 0
	}
	r.Started, r.ConfirmationAfter, r.confirmationSeq = pass.started, time.Time{}, 0
}
