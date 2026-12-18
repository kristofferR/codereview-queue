package v3

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// A hold follows the PR across pushes. Both directions pin the head the
// operator inspected, so an old client cannot silently lift a newer hold.
type Hold struct {
	Target
	Reason  string `json:"reason,omitempty"`
	Release bool   `json:"release,omitempty"`
}

// Only the private writer endpoint admits work events. No credentials,
// prompts, local paths or agent replies belong in the shared journal.
type WorkEvent struct {
	Target
	Action    string `json:"action"`
	Host      string `json:"host"`
	Receipt   uint64 `json:"receipt,omitempty"`
	Runner    string `json:"runner,omitempty"`
	Retry     bool   `json:"retry,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	ThreadID  string `json:"thread_id,omitempty"`
	Commit    string `json:"commit,omitempty"`
	Dirty     *bool  `json:"dirty,omitempty"` // absent means no new checkout inspection
	Reason    string `json:"reason,omitempty"`
}

const WorkLease = 2 * time.Minute

type Work struct {
	Target
	Host            string    `json:"host"`
	Receipt         uint64    `json:"receipt"`
	Runner          string    `json:"runner"`
	Phase           string    `json:"phase"`
	Updated         time.Time `json:"updated"`
	ProjectID       string    `json:"project_id,omitempty"`
	ThreadID        string    `json:"thread_id,omitempty"`
	Commit          string    `json:"commit,omitempty"`
	Stack           string    `json:"stack,omitempty"`
	BaseHead        string    `json:"base_head,omitempty"`
	Dirty           bool      `json:"dirty,omitempty"`
	Pushed          bool      `json:"pushed,omitempty"`
	CancelRequested bool      `json:"cancel_requested,omitempty"`
	Acknowledged    bool      `json:"acknowledged,omitempty"`
	Attempts        int       `json:"attempts"`
}

type WorkStatus struct {
	Work
	MayStart   bool      `json:"may_start,omitempty"`
	LeaseUntil time.Time `json:"lease_until,omitzero"`
	Expired    bool      `json:"expired,omitempty"`
	Next       string    `json:"next"`
}

func (w Work) terminal() bool {
	return w.Phase == "finished" || w.Phase == "failed" || w.Phase == "canceled"
}

func (w Work) expired(now time.Time) bool {
	return !w.terminal() && !now.Before(w.Updated.Add(WorkLease))
}

func (w Work) needsAttention(now time.Time) bool {
	return w.terminal() || w.expired(now) || w.CancelRequested || w.Phase == "question" || w.Phase == "draining" || w.Phase == "recovery"
}

// A heartbeat timeout means the coordinator is missing. The T3 thread
// may still be working. Never grant a second lease based on time alone.
func (s *State) workOwner(p Pull) *Work {
	if w := s.Jobs[p.Key()].Work; w != nil && !w.Acknowledged {
		return w
	}
	var first *Work
	if p.Stack != "" {
		for _, j := range s.Jobs {
			if w := j.Work; w != nil && !w.Acknowledged && w.Repo == p.Repo && (w.Stack == p.Stack || j.Pull.Stack == p.Stack) &&
				(first == nil || w.Receipt < first.Receipt) {
				first = w
			}
		}
	}
	return first
}

func (s *State) explainWork(j *Job, d *Decision, now time.Time) {
	owner := s.workOwner(j.Pull)
	if w := j.Work; w != nil {
		st := &WorkStatus{Work: *w, Expired: w.expired(now)}
		d.Work = st
		st.MayStart = w.Phase == "starting" && !st.Expired && !w.CancelRequested && w.Target == j.Pull.Target &&
			w.BaseHead == j.Pull.BaseHead && w.Stack == j.Pull.Stack && d.Action == "fix" && d.AutofixBlocked == ""
		if !w.terminal() {
			st.LeaseUntil = w.Updated.Add(WorkLease)
			d.recheck(st.LeaseUntil, now)
		}
		switch {
		case w.Acknowledged:
			st.Next = "result acknowledged"
		case w.Pushed && !w.Dirty:
			st.Next = "commit observed on GitHub, reconcile the worker and acknowledge"
		case w.terminal() && (w.Dirty || w.Commit != ""):
			st.Next = "inspect the retained checkout and reconcile unpublished work"
		case w.terminal():
			st.Next = "inspect and acknowledge the worker result"
		case w.Phase == "recovery":
			st.Next = "T3 may resume this failed thread automatically, wait for recovery or settle it in T3 and resume the receipt"
		case w.CancelRequested:
			st.Next = "confirm the worker stopped before releasing ownership"
		case st.Expired:
			st.Next = "heartbeat overdue, recover this receipt on its owner host"
		case w.Phase == "question":
			st.Next = "answer in T3 and resume this receipt"
		case w.Phase == "draining":
			st.Next = "a process still uses the checkout, stop it on the owner host and resume"
		case w.Head != j.Pull.Head || j.Pull.Closed || j.Hold != "" || d.Unverified:
			st.Next = "recheck the changed PR before continuing"
		case w.Phase == "starting":
			st.Next = "recover the existing T3 thread if launch acknowledgement is lost"
		default:
			st.Next = "wait for the owner to report progress"
		}
	}
	if owner == nil {
		return
	}
	d.RestackOnto, d.RetryChecks = nil, nil
	if owner.Key() != j.Pull.Key() {
		if !j.Pull.Closed && j.Hold == "" {
			d.Action, d.Reason = "wait", fmt.Sprintf("waiting for stack work on %s", owner.Key())
			if owner.needsAttention(now) {
				d.Action = "blocked"
			} else {
				d.recheck(owner.Updated.Add(WorkLease), now)
			}
		}
		return
	}
	d.Action = "wait"
	if owner.needsAttention(now) ||
		owner.Head != j.Pull.Head || j.Pull.Closed || j.Hold != "" || d.Unverified || owner.Pushed {
		d.Action = "blocked"
	}
	d.Reason = d.Work.Next
}

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (s *State) canFix(j *Job, d Decision, target Target, runner string) error {
	if j.Pull.Target != target {
		return errors.New("fix requires the current head")
	}
	if d.Action != "fix" || d.Pull.Behind {
		return errors.New("fix unavailable, " + d.Reason)
	}
	if runner == "t3" {
		if d.roundLimit() {
			return errors.New("reviewed-head limit reached, inspect the PR before starting another fix")
		}
		if j.observedHead != target.Head || d.Pull.ObservationOnly || !d.Pull.ManagedHead || !commitRE.MatchString(target.Head) || (d.Pull.Merge != "ready" && d.Pull.Merge != "fix") {
			return errors.New("T3 needs an administered same-repository head with a complete merge check")
		}
		for _, check := range d.Pull.Checks {
			if check.State == "pending" {
				return errors.New("wait for pending CI before dispatch")
			}
		}
	}
	required := false
	for _, r := range d.Reviewers {
		if r.Mode != "required" {
			continue
		}
		required = true
		if s.legacy && !r.InFlight && r.Status != "running" && r.Status != "requested" {
			continue // an old fix could start when the deadline masked an active reviewer
		}
		if r.InFlight || j.Rounds[target.Head].attempts[r.Name].current.result == "running" || r.Status == "requested" {
			return fmt.Errorf("wait for the active %s review before fixing", r.Name)
		}
		for _, req := range s.pending {
			if req.Target == target && req.Reviewer == r.Name {
				return fmt.Errorf("reconcile outstanding %s receipts before fixing", r.Name)
			}
		}
	}
	if runner == "t3" && !required {
		return errors.New("no required reviewer selected for this head")
	}
	return nil
}

func (s *State) checkWork(e WorkEvent, now time.Time) error {
	j := s.Jobs[e.Key()]
	if j == nil || !nameRE.MatchString(e.Host) {
		return errors.New("work requires a known PR and host")
	}
	w := j.Work
	if e.Action != "claim" && (e.Runner != "" || e.Retry) ||
		e.Action != "start" && e.ProjectID != "" || e.Action != "bind" && e.ThreadID != "" ||
		e.Action != "checkpoint" && e.Action != "finished" && e.Action != "failed" && e.Action != "canceled" && (e.Commit != "" || e.Dirty != nil) ||
		e.Action != "ack" && e.Action != "abandon" && e.Reason != "" {
		return errors.New("unexpected fields for this work action")
	}
	if e.Action == "claim" {
		if e.Receipt != 0 || (e.Runner != "t3" && e.Runner != "manual") {
			return errors.New("a new claim needs a runner and no receipt")
		}
		if owner := s.workOwner(j.Pull); owner != nil {
			return fmt.Errorf("work already owned by %s using receipt %d", owner.Host, owner.Receipt)
		}
		if e.Runner == "t3" && w != nil && w.Head == e.Head && w.Attempts != 0 && !e.Retry {
			return errors.New("this head already had a fix attempt, use an explicit retry")
		}
		return s.canFix(j, s.evaluate(j, now, s.occupied(now)), e.Target, e.Runner)
	}
	if w == nil || w.Receipt != e.Receipt || w.Target != e.Target || w.Host != e.Host || w.Acknowledged {
		return errors.New("work needs the original host, head and active receipt")
	}
	if e.Commit != "" && (!commitRE.MatchString(e.Commit) || e.Commit == w.Head) {
		return errors.New("expected a new full commit SHA")
	}
	if w.terminal() {
		if e.Action != "ack" || (!w.Pushed && w.Commit != "" || w.Dirty) && strings.TrimSpace(e.Reason) == "" {
			return errors.New("acknowledge the result with a disposition for any retained work")
		}
		return nil
	}
	switch e.Action {
	case "prepare":
		if w.Runner != "t3" || w.Phase != "claimed" || w.expired(now) {
			return errors.New("preparation heartbeat needs an active T3 claim")
		}
	case "start":
		if w.Runner != "t3" || w.Phase != "claimed" || w.expired(now) || !nameRE.MatchString(e.ProjectID) {
			return errors.New("launch needs a fresh T3 claim and its detached project")
		}
		if w.Stack != j.Pull.Stack || w.BaseHead != j.Pull.BaseHead {
			return errors.New("stack or base changed while preparing the checkout")
		}
		return s.canFix(j, s.evaluate(j, now, s.occupied(now)), e.Target, w.Runner)
	case "bind":
		if w.Phase != "starting" || !nameRE.MatchString(e.ThreadID) {
			return errors.New("only a starting worker can bind its T3 thread")
		}
	case "heartbeat", "question", "draining", "recovery", "checkpoint", "finished", "failed", "canceled":
		if w.Runner == "t3" && w.ThreadID == "" && !(w.Phase == "claimed" && (e.Action == "failed" || e.Action == "canceled")) {
			return errors.New("reconcile the T3 launch before reporting a result")
		}
		if e.Action == "checkpoint" && e.Commit == "" {
			return errors.New("a checkpoint needs the saved commit")
		}
		if (e.Action == "question" || e.Action == "draining" || e.Action == "recovery") && w.Runner != "t3" {
			return errors.New("this worker state requires T3")
		}
	case "cancel":
		// A cancellation request alone cannot release a still-running worker.
	case "abandon":
		if w.Phase == "recovery" {
			return errors.New("confirm recovery or settlement in T3 and resume before releasing ownership")
		}
		if !w.expired(now) || strings.TrimSpace(e.Reason) == "" {
			return errors.New("abandon needs an overdue heartbeat and a verified recovery reason")
		}
	default:
		return errors.New("invalid work transition")
	}
	return nil
}

func (s *State) acceptWork(e WorkEvent) {
	j := s.Jobs[e.Key()]
	if e.Action == "claim" {
		attempts := 0
		if j.Work != nil && j.Work.Head == e.Head {
			attempts = j.Work.Attempts
		}
		j.Work = &Work{Target: e.Target, Host: e.Host, Runner: e.Runner, Receipt: s.Seq, Stack: j.Pull.Stack, BaseHead: j.Pull.BaseHead,
			Phase: "claimed", Updated: s.Now, Attempts: attempts}
		return
	}
	w := j.Work
	if e.Action != "cancel" {
		w.Updated = s.Now
	}
	switch e.Action {
	case "start":
		w.Phase, w.ProjectID = "starting", e.ProjectID
	case "bind":
		w.Phase, w.ThreadID = "running", e.ThreadID
		w.Attempts++
	case "heartbeat":
		w.Phase = "running"
	case "question", "draining", "recovery":
		w.Phase = e.Action
	case "checkpoint", "finished", "failed", "canceled":
		if e.Commit != "" && w.Commit != e.Commit {
			w.Commit, w.Pushed = e.Commit, !j.Unverified && j.observedHead == e.Commit
		}
		if e.Dirty != nil {
			w.Dirty = *e.Dirty
		}
		if e.Action != "checkpoint" {
			w.Phase = e.Action
		}
	case "cancel":
		w.CancelRequested = true
		if w.Phase == "claimed" && w.Runner == "t3" {
			w.Phase = "canceled"
		}
	case "abandon":
		w.Phase, w.Dirty = "failed", true
	case "ack":
		w.Acknowledged = true
	}
}
