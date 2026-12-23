package v3

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// FixedThread resolves a review thread that one of crq's own fixes was made for,
// once its reviewer has looked at that fix and does not report it any more. Many
// reviewers never resolve their threads, and the pull request would wait forever.
type FixedThread struct {
	Target             // the commit the reviewer looked at
	Thread   string    `json:"thread"` // the finding's ID
	Reviewer string    `json:"reviewer"`
	Commit   string    `json:"commit"`  // that fixed it
	Receipt  uint64    `json:"receipt"` // of that fix
	Title    string    `json:"title,omitempty"`
	Said     bool      `json:"said,omitempty"` // crq's line may be in the thread
	Status   string    `json:"status"`
	Reason   string    `json:"reason,omitempty"`
	RetryAt  time.Time `json:"retry_at,omitzero"`
}

// EarlierHead begins the title of a finding that is about an earlier commit.
const EarlierHead = "Earlier head · "

const (
	ThreadReserved = "reserved" // it may already be answered or resolved
	ThreadResolved = "resolved"
	ThreadLeft     = "left"    // somebody else has a say in it, so crq has none
	ThreadBlocked  = "blocked" // GitHub refused, try again later
)

// ourPushes are crq's fixes that lead up to the current commit without anybody
// else's commit in between, the latest first.
func (j *Job) ourPushes() []Fix {
	var out []Fix
	head := j.Pull.Head
	for _, f := range j.Fixes() {
		switch {
		case f.Result == "pushed" && f.Commit == head:
			out = append(out, f)
			head = f.Head
		case f.Head != head:
			return out
		}
	}
	return out
}

// looked reports whether reviewer answered for the current commit, and whether it is
// content: nothing that it says about this commit is open. A finding in other words,
// or in another file, can be the old one again, and nobody can tell for sure.
//
// d is the decision for j. An answer for an earlier commit, a missed deadline and an
// account that is out say nothing. A reviewer that no rule names can still review
// every push, and then its own review counts.
func (j *Job) looked(d Decision, reviewer string) (answered, content bool) {
	result := j.Rounds[j.Pull.Head].attempts[reviewer].current.result
	if i := slices.IndexFunc(d.Reviewers, func(r ReviewerStatus) bool { return r.Name == reviewer }); i >= 0 {
		if result = d.Reviewers[i].Status; d.Reviewers[i].AnsweredHead != j.Pull.Head {
			return false, false
		}
	}
	if result != "clean" && result != "findings" {
		return false, false
	}
	for _, r := range j.observed {
		if r.Reviewer != reviewer || r.Head != j.Pull.Head {
			continue
		}
		for _, f := range r.Findings {
			// What cannot count as a review can still say that it is there again.
			if _, open := j.open[findingKey{f.Head, f.ID}]; open && !strings.HasPrefix(f.Title, EarlierHead) {
				return true, false
			}
		}
	}
	return true, true
}

// fixedThreads are the open threads that crq may resolve now.
func (s *State) fixedThreads(j *Job, now time.Time) []FixedThread {
	p := j.Pull
	round := j.Rounds[p.Head]
	pushes := j.ourPushes()
	if len(pushes) == 0 || !s.Native() || !s.mayAutofix(p.Repo) || !j.VerifiedHead() || p.Closed || p.Draft || p.SkipReason != "" || p.ObservationOnly || !p.ManagedHead ||
		j.Hold != "" || round == nil || round.isCancelled() || s.workOwner(p) != nil {
		return nil
	}
	d := s.evaluate(j, now, s.occupied(now))
	var out []FixedThread
	seen := map[string]bool{}
	for _, f := range pushes {
		for _, id := range slices.Sorted(maps.Keys(f.Threads)) {
			finding, open := j.open[findingKey{id: id}]
			_, disputed := j.open[findingKey{id: "thread-reply:" + strings.TrimPrefix(id, "thread:")}]
			resolved, known := j.threads[id]
			if seen[id] || !open || disputed || !known || resolved || j.reopened[id] > f.Receipt { // somebody opened it again since
				continue
			}
			seen[id] = true
			if _, content := j.looked(d, f.Threads[id]); content {
				out = append(out, FixedThread{Target: p.Target, Thread: id, Reviewer: f.Threads[id], Commit: f.Commit, Receipt: f.Receipt,
					Title: strings.TrimPrefix(finding.Title, EarlierHead)})
			}
		}
	}
	return out
}

// NextFixed returns what is to be resolved on one pull request. A reservation comes
// back as it was made, whatever changed since, because only GitHub knows how it ended.
func (s *State) NextFixed(skip func(keyOrThread string) bool, now time.Time) []FixedThread {
	for _, key := range slices.Sorted(maps.Keys(s.Jobs)) {
		if skip(key) {
			continue
		}
		j := s.Jobs[key]
		var out []FixedThread
		for _, id := range slices.Sorted(maps.Keys(j.fixed)) {
			if j.fixed[id].Status == ThreadReserved {
				out = append(out, j.fixed[id])
			}
		}
		for _, f := range s.fixedThreads(j, now) {
			if was := j.fixed[f.Thread]; was.Status == "" || was.Status == ThreadBlocked && !now.Before(was.RetryAt) {
				f.Said = was.Said
				out = append(out, f)
			}
		}
		if out = slices.DeleteFunc(out, func(f FixedThread) bool { return skip(f.Thread) }); len(out) > 0 {
			return out
		}
	}
	return nil
}

// CanResolve is the writer's last check of a reserved thread.
func (s *State) CanResolve(f FixedThread, now time.Time) error {
	j := s.Jobs[f.Key()]
	if j == nil || j.fixed[f.Thread].Status != ThreadReserved || !f.same(j.fixed[f.Thread]) || !slices.ContainsFunc(s.fixedThreads(j, now), f.same) {
		return errors.New("the pull request changed since this thread was reserved")
	}
	return nil
}

func (f FixedThread) same(o FixedThread) bool {
	return f.Target == o.Target && f.Thread == o.Thread && f.Reviewer == o.Reviewer && f.Commit == o.Commit && f.Receipt == o.Receipt
}

func (s *State) checkFixed(f FixedThread, now time.Time, version uint8) error {
	j := s.Jobs[f.Key()]
	if version < 31 || j == nil {
		return errors.New("resolving the threads of a fix requires journal version 31 and a known pull request")
	}
	was := j.fixed[f.Thread]
	reserved := was.Status == ThreadReserved && f.same(was)
	reason := strings.TrimSpace(f.Reason) != "" && len(f.Reason) <= 256 && utf8.ValidString(f.Reason) && !strings.ContainsAny(f.Reason, "\r\n\x00")
	switch {
	case f.Status == ThreadReserved && f.Reason == "" && f.RetryAt.IsZero():
	case f.Status == ThreadResolved && reserved && f.Reason == "" && f.RetryAt.IsZero():
		return nil // it happened, whatever else did since
	case f.Status == ThreadBlocked && reserved && reason && f.RetryAt.After(now):
		return nil
	case f.Status == ThreadLeft && reason && f.RetryAt.IsZero():
		if reserved {
			return nil
		}
	default:
		return errors.New("invalid result for the thread of a fix")
	}
	if was.Status != "" && was.Status != ThreadBlocked || !slices.ContainsFunc(s.fixedThreads(j, now), f.same) {
		return errors.New("this thread is not one that crq may resolve now")
	}
	return nil
}

func (s *State) acceptFixed(f FixedThread) {
	j := s.Jobs[f.Key()]
	if j.fixed == nil {
		j.fixed = map[string]FixedThread{}
	}
	j.fixed[f.Thread] = f
	if f.Status == ThreadResolved {
		s.happened("thread_resolved", Activity{Key: f.Key(), Who: f.Reviewer, Note: f.Title})
	}
}

// settledByFix reports a thread that needs no other look once it is closed, whoever
// closed it: crq resolved it after a fix, or was about to on this commit. Then its
// reviewer has looked at the change and does not report it any more.
func (j *Job) settledByFix(id string) bool {
	f := j.fixed[id]
	return f.Status == ThreadResolved || (f.Status == ThreadReserved || f.Status == ThreadBlocked) && f.Head == j.Pull.Head
}
