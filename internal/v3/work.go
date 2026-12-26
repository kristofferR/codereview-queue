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
	Reason       string `json:"reason,omitempty"`
	Release      bool   `json:"release,omitempty"`
	ReconciledV2 bool   `json:"reconciled_v2,omitempty"`
	CancelPrior  string `json:"cancel_prior,omitempty"`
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
	FixBase   string `json:"fix_base,omitempty"` // checkout HEAD when presenting manual feedback
	Dirty     *bool  `json:"dirty,omitempty"`    // absent means no new checkout inspection
	Reason    string `json:"reason,omitempty"`

	// Older claims omit the lease and keep their original WorkLease.
	Lease Duration `json:"lease,omitempty"`

	// Machine and Agent name a manual claim for people. Host identifies its
	// checkout, and nothing else may depend on these.
	Machine string `json:"machine,omitempty"`
	Agent   string `json:"agent,omitempty"`

	// Model and Effort are what an automatic claim runs with. Outcome says
	// how one ended that did not push.
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Outcome string `json:"outcome,omitempty"`

	// NeedsChecks asks for a grant to push what nobody tested, because the
	// pull request's own checks on GitHub do that.
	NeedsChecks bool `json:"needs_checks,omitempty"`
}

// AutomatedRunner identifies runners that must pass the full unattended
// eligibility and publication gates. Unknown values never grant access.
func AutomatedRunner(name string) bool {
	return name == "t3" || name == "codex"
}

const WorkLease = 2 * time.Minute

var threadRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,79}$`)

// ValidThread reports whether id can be a T3 thread, such as "mcp:" and a UUID
// for one that its command line started.
func ValidThread(id string) bool { return threadRE.MatchString(id) }

// An interactive editor has no background heartbeat while fixing and testing.
const ManualLease = 2 * time.Hour

// The publisher must finish its single conditional push inside this window.
// Expiry permits operator intervention, never a second grant.
const PublishLease = 6 * time.Minute

type Work struct {
	Target
	Host            string      `json:"host"`
	Receipt         uint64      `json:"receipt"`
	Runner          string      `json:"runner"`
	Machine         string      `json:"machine,omitempty"`
	Agent           string      `json:"agent,omitempty"`
	Model           string      `json:"model,omitempty"`
	Effort          string      `json:"effort,omitempty"`
	Outcome         string      `json:"outcome,omitempty"`
	Phase           string      `json:"phase"`
	Updated         time.Time   `json:"updated"`
	Claimed         time.Time   `json:"claimed_at,omitzero"`
	Ended           time.Time   `json:"ended_at,omitzero"` // finished, or given up
	ProjectID       string      `json:"project_id,omitempty"`
	ThreadID        string      `json:"thread_id,omitempty"`
	Commit          string      `json:"commit,omitempty"`
	Stack           string      `json:"stack,omitempty"`
	BaseHead        string      `json:"base_head,omitempty"`
	Branch          string      `json:"branch,omitempty"`
	BaseBranch      string      `json:"base_branch,omitempty"`
	PolicyRevision  uint64      `json:"policy_revision"`
	Dirty           bool        `json:"dirty,omitempty"`
	Pushed          bool        `json:"pushed,omitempty"`
	PublishUntil    time.Time   `json:"publish_until,omitzero"`
	CancelRequested bool        `json:"cancel_requested,omitempty"`
	Acknowledged    bool        `json:"acknowledged,omitempty"`
	Attempts        int         `json:"attempts"`
	Propagation     *StackGrant `json:"propagation,omitempty"`
	stackConfirmed  bool        // an operator disposition cannot authorize another layer
	lease           time.Duration
	assignment      *manualAssignment
	coveredCommit   string
}

type WorkStatus struct {
	Work
	MayStart       bool      `json:"may_start,omitempty"`
	LeaseUntil     time.Time `json:"lease_until,omitzero"`
	Expired        bool      `json:"expired,omitempty"`
	Next           string    `json:"next"`
	Assigned       bool      `json:"-"`
	CoversFindings bool      `json:"covers_findings,omitempty"`
}

// Terminal reports a worker that is done, one way or another.
func (w Work) Terminal() bool { return w.terminal() }

func (w Work) terminal() bool {
	return w.Phase == "finished" || w.Phase == "failed" || w.Phase == "canceled"
}

func (w Work) expired(now time.Time) bool {
	return !w.terminal() && !now.Before(w.LeaseEnd())
}

// LeaseEnd is when a claim runs out unless its owner reports again.
func (w Work) LeaseEnd() time.Time {
	if w.lease == 0 {
		return w.Updated.Add(WorkLease)
	}
	return w.Updated.Add(w.lease)
}

func (w Work) publishing(now time.Time) bool {
	return !w.Pushed && now.Before(w.PublishUntil)
}

func (w Work) needsAttention(now time.Time) bool {
	return w.terminal() || w.expired(now) || w.CancelRequested || w.Phase == "question" || w.Phase == "draining" || w.Phase == "recovery"
}

// A heartbeat timeout means the coordinator is missing. The T3 thread
// may still be working. Never grant a second lease based on time alone.
func (s *State) workOwner(p Pull) *Work {
	job := s.Jobs[p.Key()]
	if w := job.Work; w != nil && !w.Acknowledged {
		return w
	}
	if job.childGrant != nil {
		return job.childGrant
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
			w.BaseHead == j.Pull.BaseHead && w.Stack == j.Pull.Stack && d.Action == "fix" && d.AutofixBlocked == "" &&
			(w.Runner != "codex" || j.ProposalCurrent())
		if !w.terminal() {
			st.LeaseUntil = w.LeaseEnd()
			d.recheck(st.LeaseUntil, now)
		}
		switch {
		case w.Acknowledged:
			st.Next = "result acknowledged"
		case w.Runner == "stack":
			st.Next = "verify the exact parent and child before confirming stack propagation"
		case w.Runner == "manual" && w.lease != 0: // not one that somebody recorded with crq work
			st.Next = w.manualNext(j, d.Unverified, st.Expired)
		case w.Pushed && !w.Dirty:
			st.Next = "commit observed on GitHub, reconcile the worker and acknowledge"
		case w.publishing(now):
			st.Next = "publication in progress, wait for the exact commit on GitHub"
			d.recheck(w.PublishUntil, now)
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
			if w.Runner == "codex" {
				st.Next = "inspect the original local worker before reconciling the receipt"
			}
		default:
			st.Next = "wait for the owner to report progress"
		}
	}
	if owner == nil {
		return
	}
	d.RestackOnto, d.RetryChecks = nil, nil
	if owner.Key() != j.Pull.Key() {
		cancelled := !d.CancelledAt.IsZero() && len(d.Findings) == 0 // also while it is being read again
		if !j.Pull.Closed && j.Hold == "" && !cancelled {
			d.Action, d.Reason = "wait", fmt.Sprintf("waiting for stack work on %s", owner.Key())
			if owner.needsAttention(now) {
				d.Action = "blocked"
			} else {
				d.recheck(owner.LeaseEnd(), now)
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

// manualNext is for whoever reads about a claim. The session that has it gets
// its own next step from crq next, which also notices what it pushed.
func (w *Work) manualNext(j *Job, unverified, expired bool) string {
	switch {
	case w.CancelRequested:
		return "somebody asked for this claim to end. Stop the agent that has it, then run crq unclaim in its checkout"
	case w.Pushed:
		return "its commit is on GitHub. Run crq next in the checkout that pushed it, which ends the claim"
	case w.terminal():
		return "finished but not released. Run crq unclaim in its checkout"
	case j.Pull.Closed:
		return "the pull request was closed during this claim. Run crq unclaim in its checkout"
	case w.Head != j.Pull.Head:
		return fmt.Sprintf("the pull request moved on from %.10s, which this claim is for. Run crq next in its checkout", w.Head)
	case expired:
		return fmt.Sprintf("the claim ran out. In its clean checkout, crq next %s %d --receipt %d --renew goes on with it, and crq unclaim ends it", w.Repo, w.PR, w.Receipt)
	case j.Hold != "":
		return fmt.Sprintf("the pull request is on hold. crq unhold %s %d lifts it", w.Repo, w.PR)
	case unverified:
		return "crq has to read the pull request again before this claim can go on"
	}
	return "wait for the owner to report progress"
}

// ReviewerRed begins the reason of a pull request that waits only because a
// reviewer reported its findings as a failed check of its own.
const ReviewerRed = "a reviewer's own check has not passed: "

// MayBeFixed reports whether GitHub's word on merging leaves room for an
// unattended fix. A reviewer's check goes with its findings, so it does.
func (p Pull) MayBeFixed() bool {
	return p.Merge == "ready" || p.Merge == "fix" || p.Merge == "wait" && strings.HasPrefix(p.Reason, ReviewerRed)
}

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (s *State) canFix(j *Job, d Decision, target Target, runner string, version uint8) error {
	if s.reportFence(target.Key()) != nil {
		return errors.New("reconcile the outstanding report action before fixing this PR")
	}
	if j.mergedHead() {
		return errors.New("this commit is being merged automatically")
	}
	if j.Pull.Target != target {
		return errors.New("fix requires the current head")
	}
	if d.Action != "fix" || d.Pull.Behind {
		return errors.New("fix unavailable, " + d.Reason)
	}
	if AutomatedRunner(runner) {
		if j.Rounds[target.Head].isCancelled() {
			return errors.New(roundCancelled + ", so only a person or their agent fixes it")
		}
		if s.live() {
			if !s.mayAutofix(target.Repo) ||
				d.Pull.HeadRepo != target.Repo || d.Pull.Branch == "" || d.Pull.BaseBranch == "" ||
				d.Pull.DefaultBranch == "" || !commitRE.MatchString(d.Pull.BaseHead) || s.busyCommand(target) {
				return errors.New("autofix needs a verified and enabled repository, branch and base")
			}
			for _, r := range d.Reviewers {
				if r.Mode == "required" && r.AnsweredHead == "" {
					if r.Status == "timed_out" {
						return fmt.Errorf("required %s review missed its deadline", r.Name)
					}
					return fmt.Errorf("wait for the required %s review", r.Name)
				}
			}
		}
		for _, f := range d.Findings {
			if strings.HasPrefix(f.ID, "thread-reply:") {
				return errors.New("a disputed finding needs manual review")
			}
		}
		if w := j.Work; w != nil && w.Acknowledged && w.Pushed && w.Commit == target.Head && AutomatedRunner(w.Runner) && w.assignment != nil {
			// A push can change a thread's title and line without resolving it.
			// A clean review elsewhere does not establish that this fix worked.
			// Its reviewer has to look again first. Then crq resolves it, or
			// that reviewer still finds something, which is a new try.
			for old, source := range w.given() {
				if resolved, present := j.threads[old.ID]; present && !resolved {
					if answered, content := j.looked(d, source.Reviewer); version < 31 || !answered || content {
						return errors.New("verify the published fix and resolve its outstanding thread before another automatic fix")
					}
				}
			}
		}
		if d.roundLimit() {
			return errors.New("reviewed-head limit reached, inspect the PR before starting another fix")
		}
		if j.observedHead != target.Head || d.Pull.ObservationOnly || d.Pull.ReviewBlocked || d.Pull.SkipReason != "" ||
			!d.Pull.ManagedHead || !commitRE.MatchString(target.Head) || !d.Pull.MayBeFixed() {
			return errors.New("autofix needs an administered same-repository head with a complete merge check")
		}
		for _, check := range d.Pull.Checks {
			if check.State == "pending" {
				return errors.New("wait for pending CI before dispatch")
			}
		}
	}
	required, err := s.reviewActivity(j, d, target, runner == "manual" && version >= 18)
	if err != nil {
		return err
	}
	if AutomatedRunner(runner) && !required {
		return errors.New("no required reviewer selected for this head")
	}
	return nil
}

// VerifyPublish is a read, never a grant stored for reuse. A post-push
// verification can acknowledge the exact new head while its CI is pending.
func (s *State) VerifyPublish(e WorkEvent, now time.Time) (Decision, error) {
	return s.verifyPublish(e, now, JournalVersion)
}

func (s *State) verifyPublish(e WorkEvent, now time.Time, version uint8) (Decision, error) {
	d, err := s.Why(e.Repo, e.PR, now)
	if err != nil {
		return Decision{}, err
	}
	j, p, w := s.Jobs[e.Key()], d.Pull, d.Work
	if e.Action != "verify_publish" && e.Action != "begin_publish" || !commitRE.MatchString(e.Commit) || w == nil || w.Receipt != e.Receipt ||
		w.Target != e.Target || w.Host != e.Host || !AutomatedRunner(w.Runner) ||
		w.Runner == "t3" && w.ThreadID == "" || w.Runner == "codex" && w.Attempts == 0 ||
		w.Phase != "finished" || w.Commit != e.Commit || w.Dirty || w.Acknowledged || w.CancelRequested {
		return Decision{}, errors.New("publication needs the clean finished worker receipt and its saved commit")
	}
	if j.Hold != "" || j.Unverified || p.Closed || p.Draft || p.ObservationOnly || !p.ManagedHead ||
		p.HeadRepo != p.Repo || j.observedHead != p.Head || p.Branch == "" || p.BaseBranch == "" || p.DefaultBranch == "" ||
		!commitRE.MatchString(p.BaseHead) || w.Branch != p.Branch || w.BaseBranch != p.BaseBranch ||
		w.BaseHead != p.BaseHead || w.Stack != p.Stack || w.PolicyRevision != s.PolicyFor(p.Repo) ||
		p.SkipReason != "" || p.ReviewBlocked || p.Behind {
		return Decision{}, errors.New("ownership, policy or pull request changed before publication")
	}
	if _, stale := s.StackParents(p); stale {
		return Decision{}, errors.New("stack must be verified before publication")
	}
	if w.Pushed {
		if p.Head != w.Commit {
			return Decision{}, errors.New("published commit is no longer the GitHub head")
		}
		return d, nil
	}
	if err := s.canFix(j, s.evaluate(j, now, s.occupied(now)), w.Target, w.Runner, version); err != nil {
		return Decision{}, err
	}
	if w.assignment == nil && version >= 6 {
		return Decision{}, errors.New("worker predates assignment tracking, inspect the saved commit before publishing manually")
	}
	if w.assignment != nil {
		if current, _ := j.manualInputs(); !w.assignment.covers(current) {
			return Decision{}, errors.New("review findings or checks changed since this worker started")
		}
	}
	return d, nil
}

func (s *State) checkWork(e WorkEvent, now time.Time, version uint8) error {
	j := s.Jobs[e.Key()]
	if j == nil || !nameRE.MatchString(e.Host) {
		return errors.New("work requires a known PR and host")
	}
	w := j.Work
	if w != nil && w.Runner == "stack" && !w.Acknowledged {
		return errors.New("pending stack publication requires its own confirmation")
	}
	if e.Lease != 0 && (e.Action != "claim" || e.Runner != "manual" || time.Duration(e.Lease) != ManualLease) {
		return errors.New("only a new manual claim may request the interactive lease")
	}
	if e.Machine != "" || e.Agent != "" {
		if version < 22 || e.Action != "claim" || e.Runner != "manual" || e.Machine != "" && !nameRE.MatchString(e.Machine) || e.Agent != "" && !nameRE.MatchString(e.Agent) {
			return errors.New("only a new manual claim names its machine and agent, in one word each")
		}
	}
	if e.Model != "" || e.Effort != "" {
		if version < 28 || e.Action != "claim" || !AutomatedRunner(e.Runner) || !modelRE.MatchString(e.Model) || e.Effort != "" && !nameRE.MatchString(strings.Replace(e.Effort, "=", "-", 1)) {
			return errors.New("only a new automatic claim names its model")
		}
	}
	if e.Outcome != "" {
		if version < 28 || e.Action != "failed" && e.Action != "abandon" && e.Action != "ack" || w == nil || !AutomatedRunner(w.Runner) || outcomes[e.Outcome] == "" || w.Pushed {
			return errors.New("only an automatic fix that did not push ends with an outcome")
		}
	}
	if e.NeedsChecks && (version < 30 || e.Action != "begin_publish") {
		return errors.New("only a grant to push depends on the checks on GitHub")
	}
	if e.NeedsChecks && !j.Pull.Tested() {
		return errors.New("the pull request has no checks on GitHub that could tell whether a fix is right")
	}
	if e.FixBase != "" {
		manual := e.Action == "claim" && e.Runner == "manual" ||
			w != nil && w.Runner == "manual" && (e.Action == "heartbeat" || e.Action == "checkpoint" && e.Commit == e.FixBase)
		if !manual || !commitRE.MatchString(e.FixBase) {
			return errors.New("a manual assignment needs its exact checkout commit")
		}
	}
	if e.Action != "claim" && (e.Runner != "" || e.Retry) ||
		e.Action != "start" && e.ProjectID != "" || e.Action != "bind" && e.ThreadID != "" ||
		e.Action != "checkpoint" && e.Action != "finished" && e.Action != "failed" && e.Action != "canceled" && (e.Action != "begin_publish" && e.Commit != "" || e.Dirty != nil) ||
		e.Action != "ack" && e.Action != "abandon" && e.Reason != "" {
		return errors.New("unexpected fields for this work action")
	}
	if e.Action == "claim" {
		if e.Runner == "codex" && version < 6 {
			return errors.New("local worker claims require assignment tracking")
		}
		if e.Receipt != 0 || (!AutomatedRunner(e.Runner) && e.Runner != "manual") {
			return errors.New("a new claim needs a runner and no receipt")
		}
		if owner := s.workOwner(j.Pull); owner != nil {
			return fmt.Errorf("work already owned by %s using receipt %d", owner.Host, owner.Receipt)
		}
		d := s.evaluate(j, now, s.occupied(now))
		if AutomatedRunner(e.Runner) && !e.Retry {
			if plan := s.fixPlan(j); version >= 28 && plan != nil {
				if why := plan.GaveUp(); why != "" {
					return errors.New(why)
				}
			} else if w != nil && w.Head == e.Head && w.Attempts != 0 {
				return errors.New("this head already had a fix attempt, use an explicit retry")
			}
		}
		return s.canFix(j, d, e.Target, e.Runner, version)
	}
	if w == nil || w.Receipt != e.Receipt || w.Target != e.Target || w.Host != e.Host || w.Acknowledged {
		return errors.New("work needs the original host, head and active receipt")
	}
	if e.Commit != "" && (!commitRE.MatchString(e.Commit) || e.Commit == w.Head) {
		return errors.New("expected a new full commit SHA")
	}
	if e.Action == "begin_publish" {
		if !s.live() || !w.PublishUntil.IsZero() || w.Pushed {
			return errors.New("publication requires a fenced receipt with no previous push attempt")
		}
		_, err := s.verifyPublish(e, now, version)
		return err
	}
	if w.terminal() {
		if w.publishing(now) {
			return errors.New("publication in progress, check GitHub before releasing ownership")
		}
		if e.Action != "ack" || (!w.Pushed && w.Commit != "" || w.Dirty) && strings.TrimSpace(e.Reason) == "" {
			return errors.New("acknowledge the result with a disposition for any retained work")
		}
		return nil
	}
	switch e.Action {
	case "prepare":
		if !AutomatedRunner(w.Runner) || w.Phase != "claimed" || w.expired(now) {
			return errors.New("preparation heartbeat needs an active worker claim")
		}
	case "start":
		if !AutomatedRunner(w.Runner) || w.Phase != "claimed" || w.expired(now) ||
			w.Runner == "t3" && !nameRE.MatchString(e.ProjectID) || w.Runner == "codex" && e.ProjectID != "" {
			return errors.New("launch needs a fresh worker claim and matching project")
		}
		if w.Stack != j.Pull.Stack || w.BaseHead != j.Pull.BaseHead || w.Branch != j.Pull.Branch ||
			w.BaseBranch != j.Pull.BaseBranch || w.PolicyRevision != s.PolicyFor(e.Repo) {
			return errors.New("stack or base changed while preparing the checkout, or the branch or policy changed")
		}
		return s.canFix(j, s.evaluate(j, now, s.occupied(now)), e.Target, w.Runner, version)
	case "bind":
		if w.Phase != "starting" || w.Runner == "t3" && (!ValidThread(e.ThreadID) || version < 32 && !nameRE.MatchString(e.ThreadID)) ||
			w.Runner == "codex" && (e.ThreadID != "" || w.CancelRequested || w.expired(now)) {
			return errors.New("only a starting worker can bind its execution")
		}
		if w.Runner == "codex" {
			if err := s.canFix(j, s.evaluate(j, now, s.occupied(now)), w.Target, w.Runner, version); err != nil {
				return err
			}
			if current, _ := j.manualInputs(); !w.assignment.covers(current) || w.Stack != j.Pull.Stack ||
				w.BaseHead != j.Pull.BaseHead || w.Branch != j.Pull.Branch || w.BaseBranch != j.Pull.BaseBranch || w.PolicyRevision != s.PolicyFor(e.Repo) {
				return errors.New("local worker assignment changed before execution")
			}
		}
	case "heartbeat", "question", "draining", "recovery", "checkpoint", "finished", "failed", "canceled":
		if w.Runner == "codex" && (w.Phase != "running" || w.expired(now) || w.CancelRequested || e.Action == "checkpoint") && e.Action != "failed" && e.Action != "canceled" {
			return errors.New("local worker has no active execution")
		}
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

// returnWindows gives a reviewer its whole window if that ran out during the
// claim that ends now. Nobody could be asked about the claimed pull request and
// its stack, so nobody is late. A rule that says what happens at a deadline
// means the whole wait, and keeps to it.
func (s *State) returnWindows(j *Job) {
	w := j.Work
	for _, o := range s.Jobs {
		p := o.Pull
		if o != j && (p.Repo != w.Repo || p.Stack == "" || p.Stack != w.Stack && p.Stack != j.Pull.Stack) {
			continue
		}
		r, e := o.Rounds[p.Head], s.Policy.resolve(p, s.Now)
		if r == nil || r.Started.IsZero() {
			continue
		}
		for name := range e.reviewers {
			a, window := r.attempts[name], e.windowFor(name)
			if window.duration == 0 || window.action != "" || !a.requested.IsZero() || reviewEvidence(a.current) {
				continue
			}
			if end := s.reviewDeadline(o, e, name, ""); end.After(w.Claimed) && !end.After(s.Now) {
				r.restart(name, s.Now)
			}
		}
	}
}

func (s *State) acceptWork(e WorkEvent) {
	j := s.Jobs[e.Key()]
	if e.Action == "claim" {
		attempts := 0
		if j.Work != nil && j.Work.Head == e.Head {
			attempts = j.Work.Attempts
		}
		s.retire(j)
		j.Work = &Work{Target: e.Target, Host: e.Host, Runner: e.Runner, Machine: e.Machine, Agent: e.Agent, Model: e.Model, Effort: e.Effort, Receipt: s.Seq, Stack: j.Pull.Stack, BaseHead: j.Pull.BaseHead,
			Branch: j.Pull.Branch, BaseBranch: j.Pull.BaseBranch, PolicyRevision: s.PolicyFor(j.Pull.Repo),
			Phase: "claimed", Updated: s.Now, Claimed: s.Now, Attempts: attempts, lease: time.Duration(e.Lease)}
		j.recordAssignment(e)
		return
	}
	w := j.Work
	if w.Ended.IsZero() && w.terminal() { // by a program that did not write that down
		w.Ended = w.Updated
	}
	j.recordAssignment(e)
	if e.Action != "cancel" {
		w.Updated = s.Now
	}
	if e.Outcome != "" {
		w.Outcome = e.Outcome
	}
	switch e.Action {
	case "begin_publish":
		w.PublishUntil = s.Now.Add(PublishLease)
		if e.NeedsChecks {
			s.grantUntested(e.Commit)
		}
	case "start":
		w.Phase, w.ProjectID = "starting", e.ProjectID
		if s.version >= 6 {
			w.assignment, _ = j.manualInputs()
		}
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
		if w.Phase == "claimed" && AutomatedRunner(w.Runner) {
			w.Phase = "canceled"
		}
	case "abandon":
		w.Phase, w.Dirty = "failed", true
	case "ack":
		w.Acknowledged = true
		if s.version >= 33 {
			s.returnWindows(j)
		}
	}
	if w.Ended.IsZero() && (w.terminal() || w.Acknowledged) {
		w.Ended = s.Now
	}
}
