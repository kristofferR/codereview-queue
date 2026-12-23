package v3

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

const defaultReviewRounds = 10

type ReviewerStatus struct {
	Name string `json:"name"`
	Selection
	Rule          string        `json:"rule"`
	Status        string        `json:"status"`
	Reason        string        `json:"reason,omitempty"`
	EstimateCents *int64        `json:"estimate_cents,omitempty"`
	RequestedAt   time.Time     `json:"requested_at,omitzero"`
	ObservedAt    time.Time     `json:"observed_at,omitzero"`
	Notice        *Notice       `json:"notice,omitempty"`
	RetryAfter    time.Time     `json:"retry_after,omitzero"`
	Deadline      *time.Time    `json:"deadline,omitempty"` // reviewer-specific override of the round deadline
	DeadlineRule  string        `json:"deadline_rule,omitempty"`
	NoDeadline    bool          `json:"no_deadline,omitempty"`
	OnTimeout     TimeoutAction `json:"on_timeout,omitempty"`
	Window        string        `json:"window,omitempty"`
	AnsweredHead  string        `json:"answered_head,omitempty"`
	Handoff       uint64        `json:"handoff,omitempty"`
	InFlight      bool          `json:"in_flight,omitempty"`
	// Start is the command that somebody has to run before this review can
	// happen. Only a model reviewer has one, because crq has neither its source
	// nor the permission to send that anywhere. After is the pull request it
	// reviews with that command, if another one is first.
	Start string `json:"start,omitempty"`
	After string `json:"after,omitempty"`
	// Account is set while this reviewer's account is out (Outage).
	Account *AccountStatus `json:"account,omitempty"`
}

// Due returns this reviewer's effective deadline, including a permanent
// exemption or a later start after an account cooldown.
func (r ReviewerStatus) Due(round *time.Time) *time.Time {
	if r.NoDeadline || r.Deadline != nil {
		return r.Deadline
	}
	return round
}

type Notice struct {
	Observed time.Time `json:"observed"`
	Message  string    `json:"message"`
	URL      string    `json:"url,omitempty"`
}

type Decision struct {
	Advice
	Sequence          uint64            `json:"sequence"`
	PolicyRevision    uint64            `json:"policy_revision"`
	Pull              Pull              `json:"pull"`
	Action            string            `json:"action"`
	Hold              string            `json:"hold,omitempty"`
	Work              *WorkStatus       `json:"work,omitempty"`
	AutofixBlocked    string            `json:"autofix_blocked,omitempty"`
	FixPlan           *FixPlan          `json:"fix_plan,omitempty"`     // where it may be fixed unattended
	AutofixHost       string            `json:"autofix_host,omitempty"` // supplied by the live writer
	AutoMerge         string            `json:"auto_merge,omitempty"`   // supplied by the live writer
	Whose             *Turn             `json:"whose_turn,omitempty"`   // supplied by the live writer
	Blame             Blame             `json:"-"`                      // why a person has to act
	ProposalBlocked   string            `json:"proposal_blocked,omitempty"`
	Reason            string            `json:"reason"`
	StartedAt         time.Time         `json:"started_at,omitzero"`
	ConfirmationAfter time.Time         `json:"confirmation_after,omitzero"`
	OnePass           bool              `json:"one_pass,omitempty"`
	ReviewedHeads     int               `json:"reviewed_heads"`
	CancelledAt       time.Time         `json:"cancelled_at,omitzero"` // the review round of this commit
	MaxReviewRounds   int               `json:"max_review_rounds"`
	Resolutions       []Resolution      `json:"resolutions,omitempty"`
	PullUpdatedAt     time.Time         `json:"pull_updated_at"`
	Unverified        bool              `json:"unverified,omitempty"`
	Priority          uint64            `json:"priority,omitempty"`
	Deadline          *time.Time        `json:"deadline,omitempty"`
	RecheckAt         *time.Time        `json:"recheck_at,omitempty"`
	MatchedRules      []string          `json:"matched_rules"`
	DeadlineRule      string            `json:"deadline_rule,omitempty"`
	Disabled          map[string]string `json:"disabled,omitempty"`
	Budgets           []Budget          `json:"budgets,omitempty"`
	Reviewers         []ReviewerStatus  `json:"reviewers"`
	OnlyToStart       bool              `json:"only_to_start,omitempty"` // no required answer comes before somebody runs a Start
	Findings          []Finding         `json:"findings"`
	FixEvidence       []Review          `json:"fix_evidence,omitempty"` // only on a private launch
	Suggestions       []string          `json:"suggestions,omitempty"`
	RetryChecks       []RetryCheck      `json:"retry_checks,omitempty"`
	RestackOnto       *Target           `json:"restack_onto,omitempty"`
	StackPlan         *StackPlan        `json:"stack_plan,omitempty"`
}

// Blame is the cause of a decision only a person can move on from: a reviewer
// and what is wrong with it, or one of the other reasons in Turn.Code.
type Blame struct{ Reviewer, Code string }

type Budget struct {
	Rule       string `json:"rule"`
	LimitCents int64  `json:"limit_cents"`
	SpentCents int64  `json:"spent_cents"`
}

func (d *Decision) recheck(t, now time.Time) {
	if t.After(now) && (d.RecheckAt == nil || d.RecheckAt.After(t)) {
		d.RecheckAt = &t
	}
}

type Offer struct {
	Request
	ReviewerConfig Reviewer `json:"config"`
}

type occupancy struct {
	count int
	until time.Time
}

// ReviewSlot reports the original capacity lease. An open-ended lease
// has a zero end. A released slot does not imply that the worker stopped.
func (s *State) ReviewSlot(req Request, now time.Time) (time.Time, bool) {
	end, held := s.inFlight[req]
	return end, held && (end.IsZero() || now.Before(end))
}

// Outstanding handoffs survive a push, a close or the removal of a rule.
// Otherwise a change to the job would release capacity while a worker was
// still performing the old request.
func (s *State) occupied(now time.Time) map[string]occupancy {
	used := map[string]occupancy{}
	for req, end := range s.inFlight {
		if !end.IsZero() && !now.Before(end) {
			continue
		}
		u := used[req.Reviewer]
		u.count++
		if u.until.IsZero() || !end.IsZero() && end.Before(u.until) {
			u.until = end
		}
		used[req.Reviewer] = u
	}
	return used
}

// Busy counts the requests that hold one of reviewer's slots.
func (s *State) Busy(reviewer string, now time.Time) int { return s.occupied(now)[reviewer].count }

func (s *State) Why(repo string, pr int, now time.Time) (Decision, error) {
	j := s.Jobs[Key(repo, pr)]
	if j == nil {
		return Decision{}, fmt.Errorf("unknown job %s", Key(repo, pr))
	}
	return s.describe(j, now, s.occupied(now)), nil
}

func (s *State) Decisions(now time.Time) []Decision {
	used := s.occupied(now)
	out := make([]Decision, 0, len(s.Jobs))
	for _, key := range s.Keys() {
		out = append(out, s.describe(s.Jobs[key], now, used))
	}
	return out
}

// Next is per reviewer. Independent reviewers can work in parallel. A retry
// retains the round's original sequence even after a quota window.
func (s *State) Next(name string, now time.Time) *Offer {
	cfg := s.Policy.Reviewers[name]
	if cfg.Model == "" && cfg.Command == "" || now.Before(s.availableAt(name)) {
		return nil
	}
	var first *Offer
	used := s.occupied(now)
	if cfg.Slots > 0 && used[name].count >= cfg.Slots {
		return nil
	}
	for _, j := range s.Jobs {
		if j.Pull.Closed || j.Pull.Draft || j.Unverified {
			continue
		}
		round := j.Rounds[j.Pull.Head]
		// Only an explicit retry makes a known attempt eligible again.
		// Avoid resolving a whole policy for every already reviewed head.
		a := round.attempts[name]
		if (!s.legacy || round.confirmationSeq == 0) && a.current.result != "retry" && (a.current.result != "" && a.current.result != "failed" || !a.requested.IsZero()) {
			continue
		}
		if first != nil && !s.ahead(j, first.Target) {
			continue
		}
		if s.Native() {
			// As for a command, a reviewer still owed an answer can work
			// while another one's findings wait for a fix.
			if !s.mayAsk(j) || cfg.local() && j.Pull.HeadRepo != j.Pull.Repo { // the writer refuses a fork
				continue
			}
			named := round.named(name)
			if d := s.reviewDecision(j, now, used); d.Unverified || !named && (d.Action != "review" && d.Action != "fix" || round.closed(d.Reviewers)) || !d.ready(name) {
				continue
			}
			first = &Offer{Request: Request{Target: j.Pull.Target, Reviewer: name}, ReviewerConfig: cfg}
			continue
		}
		d := s.decide(j, now, used)
		if d.Action != "review" {
			continue
		}
		for _, r := range d.Reviewers {
			if r.Name == name && r.Status == "ready" {
				first = &Offer{Request: Request{Target: j.Pull.Target, Reviewer: name}, ReviewerConfig: cfg}
				break
			}
		}
	}
	return first
}

func (d Decision) ready(name string) bool {
	return slices.ContainsFunc(d.Reviewers, func(r ReviewerStatus) bool { return r.Name == name && r.Status == "ready" })
}

func (s *State) decide(j *Job, now time.Time, used map[string]occupancy) Decision {
	d := s.evaluate(j, now, used)
	s.awaitCommand(j, &d)
	if j.mergedHead() && !j.Pull.Closed {
		d.Action, d.Reason = "wait", "merging this commit automatically"
	}
	if d.Action == "fix" || j.Unverified { // then Turn asks what it was before
		d.FixPlan = s.fixPlan(j)
	}
	if d.Action == "fix" {
		if err := s.canFix(j, d, j.Pull.Target, "t3", JournalVersion); err != nil {
			d.AutofixBlocked = err.Error()
		}
		// One that runs already began under what was set then.
		if d.FixPlan != nil && s.workOwner(j.Pull) == nil {
			if why := d.FixPlan.GaveUp(); why != "" {
				d.AutofixBlocked = why
			} else if d.AutofixBlocked == "" && !s.seriousEnough(j, d, d.FixPlan.From) {
				d.AutofixBlocked = "no open finding is " + d.FixPlan.From + " or more serious, which is what a fix starts for here"
			}
		}
	}
	s.explainWork(j, &d, now)
	return d
}

func (s *State) evaluate(j *Job, now time.Time, used map[string]occupancy) Decision {
	d := s.reviewDecision(j, now, used)
	// Ask for intervention without stopping independent reviewers that
	// the same stage still needs. Dispatch uses reviewDecision directly.
	for _, r := range d.Reviewers {
		if r.Status == "stalled" {
			d.Action, d.Reason, d.Blame = "blocked", r.Name+" has not acknowledged either request, inspect the outstanding review", Blame{Reviewer: r.Name}
			break
		}
	}
	s.explainModels(j, &d, now)
	return d
}

// explainModels says who has to act when a model reviewer is due, which crq
// cannot start. Dispatch never sees this and goes on asking the others.
func (s *State) explainModels(j *Job, d *Decision, now time.Time) {
	p := j.Pull
	if !s.Native() || !s.mayAsk(j) || d.Action != "review" && d.Action != "fix" {
		return
	}
	moving, refused := false, "" // moving means without anybody starting anything
	for i := range d.Reviewers {
		r := &d.Reviewers[i]
		local := s.Policy.Reviewers[r.Name].local()
		switch {
		case local && r.Status == "ready" && p.HeadRepo != p.Repo:
			r.Status, r.Reason = "unavailable", "a model only reviews branches of the repository itself"
			if r.Mode == "required" {
				refused = r.Name
			}
		case local && r.Status == "ready":
			first := p.Target
			// There is none right after a restart, until all are read again.
			if next := s.Next(r.Name, now); next != nil && next.Target != first {
				first, r.After = next.Target, next.Key()
			}
			r.Start = fmt.Sprintf("crq review %s %s %d", r.Name, first.Repo, first.PR)
		case r.Mode == "required":
			moving = moving || r.Status == "running" || r.Status == "requested" ||
				!local && slices.Contains([]string{"ready", "capacity", "cooldown", "observing"}, r.Status)
		}
	}
	var who, why string
	if start := d.ToStart(); start != nil {
		who, why = start.Name, start.Name+" is a model reviewer, "+start.byHand()
		d.OnlyToStart = !moving
	} else if refused != "" {
		who, why = refused, refused+" cannot review a pull request from a fork"
	}
	if who == "" || d.Action != "review" {
		return
	}
	d.Reason = why
	if !moving {
		d.Action, d.Blame = "blocked", Blame{Reviewer: who}
	}
}

// ToStart is the required reviewer that somebody has to start, this pull
// request's own review before that of another one.
func (d Decision) ToStart() (start *ReviewerStatus) {
	for i := range d.Reviewers {
		if r := &d.Reviewers[i]; r.Mode == "required" && r.Start != "" && (start == nil || start.After != "" && r.After == "") {
			start = r
		}
	}
	return start
}

func (r ReviewerStatus) byHand() string {
	text := "somebody has to run " + r.Start + " where crq serve runs"
	if r.After != "" {
		text = "it reviews " + r.After + " first, and " + text
	}
	return text
}

func (s *State) reviewDecision(j *Job, now time.Time, used map[string]occupancy) Decision {
	p := j.Pull
	// The diff is private journal input. Only the selected checks leave it.
	p.ChangedPaths = nil
	r := j.Rounds[p.Head]
	e := s.Policy.resolve(p, now)
	d := Decision{Sequence: s.Seq, PolicyRevision: s.PolicyFor(p.Repo), Pull: p, Hold: j.Hold, PullUpdatedAt: j.Updated, Priority: r.Priority, Unverified: j.Unverified,
		ConfirmationAfter: r.ConfirmationAfter, OnePass: e.onePass, Resolutions: j.Resolutions,
		ReviewedHeads: j.ReviewedHeads, CancelledAt: r.cancelled,
		DeadlineRule: e.window.rule, MatchedRules: e.matched, RecheckAt: e.expires,
		Reviewers: make([]ReviewerStatus, 0, len(e.reviewers)), Findings: []Finding{}}
	for _, rule := range e.budgets {
		d.Budgets = append(d.Budgets, Budget{Rule: rule.ID, LimitCents: *rule.BudgetCents, SpentCents: s.Usage[rule.ID]})
	}
	parents, stale, heldParent := s.stackParents(p)
	if e.maxReviewRounds != nil {
		d.MaxReviewRounds = *e.maxReviewRounds
	} else if !s.legacy {
		d.MaxReviewRounds = defaultReviewRounds
	}
	d.Unverified = d.Unverified || stale
	if !p.Closed && !p.Draft && p.SkipReason == "" && !d.Unverified && j.Hold == "" && !p.ObservationOnly {
		if p.Behind {
			if len(parents) > 0 {
				d.RestackOnto = &parents[0]
			}
		} else if p.Merge == "fix" {
			for _, check := range p.Checks {
				rule := e.retries[CheckRef{AppSlug: check.AppSlug, Name: check.Name}]
				if rule != "" && check.State == "fail" && check.ID != "" {
					d.RetryChecks = append(d.RetryChecks, RetryCheck{Check: check, Rule: rule})
				}
			}
		}
	}
	if !r.Started.IsZero() && !r.Started.After(now) {
		d.StartedAt = r.Started
		if e.window.duration > 0 && !s.Native() {
			end := r.Started.Add(time.Duration(e.window.duration))
			d.Deadline = &end
		}
	}
	for _, f := range j.open {
		if f.Head == "" || f.Head == p.Head {
			d.Findings = append(d.Findings, f)
		}
	}
	slices.SortFunc(d.Findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(b.Head, a.Head))
	})
	for name, cfg := range s.Policy.Reviewers {
		sel, selected := e.reviewers[name]
		if !selected && cfg.OSS.Matches(p, name, time.Time{}, now) {
			d.Suggestions = append(d.Suggestions, name)
		}
		if sel.Mode == "off" {
			if d.Disabled == nil {
				d.Disabled = map[string]string{}
			}
			d.Disabled[name] = e.reviewerRule(name)
		}
		if !selected || sel.Mode == "off" {
			continue
		}
		a := r.attempts[name]
		if a.requested.IsZero() {
			a.handoff = 0
		}
		_, live := s.ReviewSlot(Request{p.Target, name}, now)
		d.Reviewers = append(d.Reviewers, ReviewerStatus{
			Name: name, Selection: sel, Rule: e.reviewerRule(name), EstimateCents: cfg.EstimateCents,
			RequestedAt: a.requested, ObservedAt: a.current.observed, Handoff: a.handoff, InFlight: live,
		})
	}
	slices.Sort(d.Suggestions)
	slices.SortFunc(d.Reviewers, func(a, b ReviewerStatus) int {
		return cmp.Or(cmp.Compare(a.Stage, b.Stage), cmp.Compare(a.Name, b.Name))
	})

	var required, pending, ready, expired, owed, refused, hard, denied, skipped bool
	summaryOnly, _ := s.summaryOnlyPrimary(j, e, now)
	waive, outBlocked := s.waivers(j, d.Reviewers, summaryOnly)
	var waived []string
	answeredGate := false
	pendingStage := -1
	for i := range d.Reviewers {
		status := &d.Reviewers[i]
		a := r.attempts[status.Name]
		review := a.current
		behind := pendingStage >= 0 && pendingStage < status.Stage
		if s.legacy && review.result == "running" && !review.observed.After(r.ConfirmationAfter) {
			review = verdict{} // the previous writer dropped activity at confirmation
		}
		if status.Name == summaryOnly {
			status.Mode, status.MustAnswer = "optional", false
			status.Status, status.Reason = "summary_only", "plan provides summaries only, a required co-reviewer must review this commit"
			continue
		}
		needs := status.Mode == "required"
		required = required || needs
		w := e.windowFor(status.Name)
		status.OnTimeout = w.action
		status.MustAnswer = w.mustAnswer(status.Selection)
		deadline := d.Deadline
		if w.rule != e.window.rule {
			status.DeadlineRule = w.rule
		}
		if w.duration == 0 {
			deadline, status.NoDeadline = nil, true
		} else if s.Native() && !d.StartedAt.IsZero() {
			deadline = nil // it has none while it waits for an earlier stage
			if _, kept := r.opened[status.Name]; !behind || kept || !a.requested.IsZero() {
				end := s.reviewDeadline(j, e, status.Name, summaryOnly)
				deadline, status.Deadline = &end, &end
			}
		} else if !d.StartedAt.IsZero() && (r.early != nil || status.DeadlineRule != "" || !r.returned[status.Name].IsZero()) {
			if end := s.reviewDeadline(j, e, status.Name, ""); deadline == nil || !end.Equal(*deadline) || status.DeadlineRule != "" {
				deadline, status.Deadline = &end, &end
			}
		}
		if r.isCancelled() { // nobody waits, so nobody is late
			deadline, status.Deadline, status.NoDeadline = nil, nil, true
		}
		if status.Once && r.confirmedAfter(status.Name).IsZero() && a.requested.IsZero() && (review.result == "" || review.result == "failed") {
			if prior := s.priorAnswer(j, status.Name); prior.Head != "" {
				status.Status, status.Reason = "answered_once", "once per PR, answered at "+prior.Head
				status.AnsweredHead, status.ObservedAt = prior.Head, prior.Observed
				answeredGate = answeredGate || needs
				continue
			}
		}
		// An account that is out is never asked. A real answer still counts,
		// and the writer restores the account from it.
		if o := s.outage(status.Name, p.Repo); o != nil && !reviewEvidence(review) {
			status.Account = o.status(s.Policy.Reviewers[status.Name].Login)
			switch {
			case waive[status.Name]:
				status.Mode, status.MustAnswer = "optional", false
				status.Status, status.Reason = "waived", o.reason()+", continuing without it"
				if needs {
					waived = append(waived, status.Name)
				}
				continue
			case needs:
				status.Status, status.Reason = "unavailable", o.reason()+outBlocked
				denied, pending = true, true
				if pendingStage < 0 {
					pendingStage = status.Stage
				}
				continue
			}
		}
		switch {
		case !review.answered.IsZero() && (deadline == nil || review.answered.Before(*deadline) || w.action == TimeoutSkip):
			status.Status = review.result
			status.AnsweredHead = p.Head
			answeredGate = answeredGate || needs
			continue
		case needs && w.action == TimeoutSkip && deadline != nil && !now.Before(*deadline):
			// Retain any handoff and its charge. Only this round's gate is waived.
			status.Mode = "optional"
			status.Status, status.Reason = "skipped", "review deadline passed, continuing without this answer"
			skipped = true
			continue
		case deadline != nil && !now.Before(*deadline):
			status.Status, status.Reason = "timed_out", "no answer before the round deadline"
			if cfg := s.Policy.Reviewers[status.Name]; a.requested.IsZero() && (cfg.Command != "" || cfg.Model != "") {
				status.Reason = "no request recorded before the round deadline"
			}
			expired = expired || needs
			hard = hard || status.MustAnswer
		case review.result == "unavailable" || review.result == "failed" && !a.requested.IsZero():
			status.Status, status.Reason = "unavailable", "reviewer cannot review this head"
			denied = denied || needs
		case review.result == "running":
			status.Status = "running"
		case !status.RequestedAt.IsZero() && review.result != "retry":
			status.Status, status.Reason = "requested", "handoff recorded, awaiting acknowledgement"
			if needs && review.result == "" && (pendingStage < 0 || pendingStage == status.Stage) && !r.isCancelled() {
				s.checkSilence(j, &d, status, e, now, used[status.Name])
			}
		case r.isCancelled():
			status.Status, status.Reason = "cancelled", roundCancelled
		case behind:
			status.Status, status.Reason = "waiting", "earlier stage has not cleared"
		default:
			s.admit(&d, status, e, now, used[status.Name])
			ready = ready || status.Status == "ready"
			denied = denied || needs && status.Status == "budget"
		}
		if needs {
			pending = true
			switch {
			case !s.Native() || status.Status == "timed_out":
			case status.Status == "unavailable" || status.Status == "budget":
				refused = refused || status.MustAnswer
			case behind && expired: // a stage that timed out never clears
				hard = hard || status.MustAnswer
			default:
				owed = true
			}
			if s.Native() && deadline != nil && (d.Deadline == nil || deadline.After(*d.Deadline)) {
				d.Deadline = deadline // the round lasts as long as its last window
			}
			if deadline != nil {
				d.recheck(*deadline, now)
			}
			if pendingStage < 0 {
				pendingStage = status.Stage
			}
		}
		// Notices have no commit witness. Display them only while the
		// reviewer still owes an answer, separate from its actual status.
		for _, obs := range j.observed {
			if obs.Reviewer == status.Name && obs.Notice != "" && !obs.Observed.Before(status.RequestedAt) &&
				(status.Notice == nil || obs.Observed.After(status.Notice.Observed)) {
				status.Notice = &Notice{obs.Observed, obs.Notice, obs.URL}
			}
		}
	}
	blame := func(guilty func(ReviewerStatus) bool) bool {
		i := slices.IndexFunc(d.Reviewers, func(r ReviewerStatus) bool { return r.Mode == "required" && guilty(r) })
		if i >= 0 {
			d.Blame.Reviewer = d.Reviewers[i].Name
		}
		return i >= 0
	}
	cannot := func(r ReviewerStatus) bool { return r.Status == "unavailable" || r.Status == "budget" }
	late := func(r ReviewerStatus) bool { return r.Status == "timed_out" }
	switch {
	case j.Unverified:
		d.Action, d.Reason = "wait", "waiting for a complete GitHub observation"
	case p.Closed:
		d.Action, d.Reason = "closed", "pull request closed"
	case j.Hold != "":
		d.Action, d.Reason = "blocked", "on hold: "+j.Hold
	case p.Draft:
		d.Action, d.Reason = "blocked", "pull request is a draft"
	case p.SkipReason != "":
		d.Action, d.Reason = "blocked", p.SkipReason
	case r.isCancelled() && len(d.Findings) == 0: // before an update of the branch or the stack, which starts a new round
		d.Action, d.Reason, d.Blame.Code = "blocked", roundCancelled, "round_cancelled"
	case stale:
		d.Action, d.Reason = "wait", s.stackWaitReason(p, parents)
		if heldParent != "" {
			d.Reason = "stack parent " + heldParent + " is on hold"
		}
	case len(d.Findings) > 0:
		d.Action, d.Reason = "fix", "unresolved reviewer findings"
	case r.repeatedDismissal:
		d.Action, d.Reason, d.Blame.Code = "blocked", "confirmation findings were dismissed again, push a new head or request a ruling", "disputed_findings"
	case p.Behind:
		d.Action, d.Reason = "fix", "branch is behind its base"
		if onto := d.RestackOnto; onto != nil {
			d.Reason = "restack onto " + onto.Key() + "@" + onto.Head
		}
	case !required:
		d.Action, d.Reason, d.Blame.Code = "blocked", "no required reviewer selected", "no_reviewer"
	case refused:
		d.Action, d.Reason = "blocked", "a mandatory reviewer is unavailable or over budget"
		blame(func(r ReviewerStatus) bool { return r.MustAnswer && r.Account == nil && cannot(r) })
	case hard && !owed: // one reviewer's window says nothing about another's
		d.Action, d.Reason = "blocked", "a mandatory reviewer missed the deadline"
		if !blame(func(r ReviewerStatus) bool { return r.MustAnswer && late(r) }) {
			blame(late) // its stage never cleared, so the mandatory one was not asked
		}
	case outBlocked != "" && denied:
		d.Action, d.Reason = "blocked", "a required reviewer's account is out"+outBlocked
		blame(func(r ReviewerStatus) bool { return r.Account != nil })
	case expired && !owed:
		d.Action, d.Reason = "advance", "deadline elapsed with missing reviews"
		blame(late)
	case denied:
		d.Action, d.Reason = "blocked", "a required reviewer is unavailable or over budget"
		blame(cannot)
	case ready && pending:
		d.Action, d.Reason = "review", "reviewer ready for handoff"
	case pending:
		d.Action, d.Reason = "wait", "awaiting required reviews"
	case len(waived) > 0 && !answeredGate:
		// The other gates were skipped at their deadline. A waiver must not
		// add up to a head nobody reviewed.
		d.Blame.Code = "reviewer_unavailable"
		d.Action, d.Reason = "blocked", "no required reviewer answered, and "+strings.Join(waived, ", ")+" is waived while its account is out"
	case (p.Merge == "ready" || p.Merge == "wait") && !s.untestedSince(p).IsZero():
		// Also while GitHub waits for a required check that never began.
		if until := s.untestedSince(p).Add(testWait); now.Before(until) {
			d.Action, d.Reason = "wait", "waiting for the checks on GitHub, nothing else tests this fix"
			d.recheck(until, now)
		} else {
			d.Action, d.Reason = "blocked", "no check on GitHub ran for this fix, and nothing else tested it"
		}
	case p.Merge == "ready":
		d.Action, d.Reason = "done", "required reviews complete and merge gate passed"
		if skipped {
			d.Reason = "merge gate passed with reviews skipped at the deadline"
		}
		if len(waived) > 0 {
			d.Reason = "merge gate passed without " + strings.Join(waived, ", ") + " while its account is out"
		}
	case p.Merge == "blocked" || p.Merge == "fix":
		d.Action, d.Reason = p.Merge, cmp.Or(p.Reason, "merge gate needs attention")
	default:
		d.Action, d.Reason = "wait", cmp.Or(p.Reason, "waiting for merge readiness")
	}
	return d
}

// reviewEvidence says the reviewer is visibly working on this head, which
// outweighs the fleet record's word that its account is out.
func reviewEvidence(v verdict) bool {
	return !v.answered.IsZero() || v.result == "running"
}

// waivers decides which reviewers with an out account the round continues
// without. A repository can keep waiting for one (if_out: block), and the
// last required reviewer is never waived, so a round never converges on
// nobody's review. The suffix explains a required reviewer left blocking.
func (s *State) waivers(j *Job, reviewers []ReviewerStatus, summaryOnly string) (map[string]bool, string) {
	if len(s.outages) == 0 {
		return nil, ""
	}
	r := j.Rounds[j.Pull.Head]
	waive := map[string]bool{}
	gates, out, block := 0, 0, false
	for _, status := range reviewers {
		if status.Name == summaryOnly {
			continue
		}
		required := status.Mode == "required"
		if required {
			gates++
		}
		a := r.attempts[status.Name]
		o := s.outage(status.Name, j.Pull.Repo)
		if o == nil || reviewEvidence(a.current) ||
			status.Once && r.confirmedAfter(status.Name).IsZero() && a.requested.IsZero() && s.priorAnswer(j, status.Name).Head != "" {
			continue
		}
		if status.IfOut == "block" && required {
			block = true
			continue
		}
		waive[status.Name] = true
		if required {
			out++
		}
	}
	if gates > 0 && out == gates {
		for _, status := range reviewers {
			if status.Mode == "required" {
				delete(waive, status.Name)
			}
		}
		return waive, ", and no other required reviewer can review"
	}
	if block {
		return waive, ", and this repository waits for it"
	}
	return waive, ""
}

// Preserve v2's plan exception only when a mandatory current-head review
// still gates this private PR. The policy and the primary's answer stay intact.
func (s *State) summaryOnlyPrimary(j *Job, e effective, now time.Time) (name string, waived bool) {
	if j.Pull.Public || !s.Owns(j.Pull.Repo) {
		return "", false
	}
	if s.Native() {
		i := slices.IndexFunc(j.observed, func(r Review) bool { return r.SummaryOnly })
		if i < 0 {
			return "", false
		}
		name = j.observed[i].Reviewer
	} else {
		name = s.Imported.Primary
	}
	mode := e.reviewers[name].Mode
	if mode != "required" && mode != "optional" || !slices.ContainsFunc(j.observed, func(r Review) bool { return r.Reviewer == name && r.SummaryOnly }) {
		return "", false
	}
	a := j.Rounds[j.Pull.Head].attempts[name]
	if _, live := s.ReviewSlot(Request{j.Pull.Target, name}, now); live || !a.requested.IsZero() || a.current.result != "" {
		return "", false
	}
	for _, req := range s.pending {
		if req.Target == j.Pull.Target && req.Reviewer == name {
			return "", false
		}
	}
	// A later rule can require an extra answer, but cannot turn it into
	// permission to waive the original review.
	round := j.Rounds[j.Pull.Head]
	standIns := e.reviewers
	if !s.Native() {
		standIns = s.Imported.Policy.resolve(j.Pull, now).reviewers
	}
	if i := s.fleetRule(j.Pull.Repo); i >= 0 {
		standIns = s.Policy.Rules[i].Reviewers // the fleet record owns requirements now
	}
	for other, sel := range standIns {
		if other == name || !sel.requiresCurrentAnswer() {
			continue
		}
		// Until the stand-in is actually skipped, keep its stage open.
		// A real answer still qualifies after a skip deadline.
		if w := e.windowFor(other); w.action == TimeoutSkip && !round.Started.IsZero() &&
			round.attempts[other].current.answered.IsZero() && !now.Before(s.reviewDeadline(j, e, other, name)) {
			continue
		}
		return name, mode == "required"
	}
	return "", false
}

// A timeout waiver can explain a missing gate in a shadow comparison.
// It cannot supply a review witness.
func (p Policy) TimeoutWaiver(d Decision, r ReviewerStatus, at time.Time) bool {
	if r.Mode != "optional" || r.Status != "skipped" || r.OnTimeout != TimeoutSkip || r.AnsweredHead != "" {
		return false
	}
	e := p.resolve(d.Pull, at)
	w := e.windowFor(r.Name)
	end := r.Due(d.Deadline)
	return e.reviewers[r.Name].Mode == "required" && e.reviewerRule(r.Name) == r.Rule &&
		w.action == TimeoutSkip && w.rule == cmp.Or(r.DeadlineRule, d.DeadlineRule) &&
		!d.StartedAt.IsZero() && end != nil && !end.Before(d.StartedAt.Add(time.Duration(w.duration))) && !at.Before(*end)
}

func (s Selection) requiresCurrentAnswer() bool {
	return s.Mode == "required" && s.MustAnswer && !s.Once
}

// SummaryWaiver distinguishes a runtime exception from a policy edit in
// saved decisions. Only the live projection can grant the exception.
func (p Policy) SummaryWaiver(d Decision, primary ReviewerStatus, at time.Time) bool {
	if d.Pull.Public || primary.Mode != "optional" || primary.Status != "summary_only" {
		return false
	}
	e := p.resolve(d.Pull, at)
	return e.reviewers[primary.Name].Mode == "required" && e.reviewerRule(primary.Name) == primary.Rule &&
		slices.ContainsFunc(d.Reviewers, func(other ReviewerStatus) bool {
			sel := e.reviewers[other.Name]
			if other.Name == primary.Name || !sel.requiresCurrentAnswer() {
				return false
			}
			sel.MustAnswer = e.windowFor(other.Name).mustAnswer(sel)
			return sel == other.Selection
		})
}

// SummaryAllowed applies the original round's evidence requirements even
// after a push or when the final dispatch read discovers the completion.
func (s *State) SummaryAllowed(key string, c ReviewSummary, after time.Time) bool {
	j := s.Jobs[key]
	if j == nil {
		return false
	}
	u := j.datedUpdate(c)
	r := j.Rounds[c.Head]
	if r == nil {
		// First discovery after import may already see a newer commit.
		// Apply the old command and confirmation without creating a round.
		r = s.newRound(j, c.Head)
	}
	if !u.after(r.confirmedAfter(c.Reviewer)) || !u.after(r.attempts[c.Reviewer].requested) {
		return false
	}
	if c.Head != j.Pull.Head {
		t := j.Pull.Target
		t.Head = c.Head
		last := s.commands[s.latestCommand[Request{t, c.Reviewer}]]
		_, original := s.pending[last.RetryOf]
		if _, pending := s.pending[last.Handoff]; original || pending {
			return false
		}
	}
	return u.after(after)
}

// Use a still-published GitHub submission or a worker's own completed
// receipt. Never promote reactions, commands, or an unavailable reviewer.
func (s *State) priorAnswer(j *Job, name string) Witness {
	best := j.Pull.Prior[name]
	if old := s.prior(j.Pull.Key()).Answered[name]; old.Observed.After(best.Observed) {
		best = old
	}
	for _, c := range j.Pull.PriorSummaries {
		if c.Reviewer == name && (c.Completed.After(best.Observed) || c.Completed.Equal(best.Observed) && c.Head < best.Head) &&
			s.SummaryAllowed(j.Pull.Key(), c, time.Time{}) {
			best = Witness{Head: c.Head, Observed: c.Completed}
		}
	}
	for head, r := range j.Rounds {
		a := r.attempts[name]
		if head == j.Pull.Head || a.handoff == 0 || a.current.answered.IsZero() {
			continue
		}
		for _, u := range a.updates {
			if u.github || u.result != "clean" && u.result != "findings" || u.at.Before(a.current.answered) {
				continue
			}
			if u.at.After(best.Observed) || u.at.Equal(best.Observed) && head < best.Head {
				best = Witness{Head: head, Observed: u.at}
			}
		}
	}
	return best
}

type RetryCheck struct {
	Check
	Rule string `json:"rule"`
}

func (s *State) stackWaitReason(p Pull, parents []Target) string {
	reason := "stack base changed or is unverified, refresh the dependent PR"
	// Name the outdated layer closest to the root only if every
	// observed base still agrees with the corresponding parent.
	for _, parent := range parents {
		j := s.Jobs[parent.Key()]
		if j.Unverified || parent.Head != p.BaseHead {
			return "refresh stack parent " + parent.Key() + " and its dependent PR"
		}
		if j.Pull.Behind {
			reason = "waiting for " + parent.Key() + " to be restacked first"
		}
		p = j.Pull
	}
	return reason
}

// StackParents returns direct parent first and whether the chain is stale.
// Keep the chain on unverified, mismatched or behind heads so a verifier
// can refresh the known PRs before checking again.
func (s *State) StackParents(p Pull) ([]Target, bool) {
	parents, stale, _ := s.stackParents(p)
	return parents, stale
}

// A known hold explains why refreshing the child cannot clear the gate.
// Do not expose an unverified ancestor or pass a held chain to a verifier.
func (s *State) stackParents(p Pull) ([]Target, bool, string) {
	var parents []Target
	var moved, behind bool
	for p.Stack != "" {
		if s.legacy && p.DefaultBranch == "" {
			break
		}
		if p.BaseBranch == "" || p.BaseHead == "" {
			return nil, true, ""
		}
		var parent *Job
		for _, j := range s.Jobs {
			q := j.Pull
			if q.Repo != p.Repo || q.Stack != p.Stack || q.Branch != p.BaseBranch {
				continue
			}
			if parent != nil || q.Closed || q.Draft ||
				p.StackBase != "" && p.StackBase != q.StackBase ||
				q.PR == p.PR || slices.Contains(parents, q.Target) {
				return nil, true, ""
			}
			moved = moved || j.Unverified || q.Head != p.BaseHead
			behind = behind || q.Behind
			parent = j
		}
		if parent == nil {
			// A native stack may target a release or integration branch.
			// Older snapshots only know the repository's default branch.
			if p.BaseBranch != cmp.Or(p.StackBase, p.DefaultBranch) {
				return nil, true, ""
			}
			break
		}
		if parent.Hold != "" {
			if moved {
				return nil, true, ""
			}
			return nil, true, parent.Pull.Key()
		}
		p = parent.Pull
		parents = append(parents, p.Target)
	}
	return parents, moved || behind, ""
}

func (s *State) admit(d *Decision, status *ReviewerStatus, e effective, now time.Time, u occupancy) {
	name := status.Name
	if stop := s.commandBlocked(s.Jobs[d.Pull.Key()], name, now); stop != nil {
		status.Status, status.Reason = "observing", stop.Reason
		if stop.RetryAt != nil {
			status.Status, status.RetryAfter = "cooldown", *stop.RetryAt
			d.recheck(*stop.RetryAt, now)
		}
		return
	}
	if s.importDenied(d, status, e, now) {
		return
	}
	// A GitHub retry can outlast the account cooldown while the worker
	// still owns this request. Spare slots are for other jobs.
	if end, held := s.ReviewSlot(Request{d.Pull.Target, name}, now); held && status.Status == "requested" {
		u.count-- // one retry of this same outstanding request
	} else if held {
		status.Status, status.Reason = "running", "the worker still owns this handoff"
		if status.RequestedAt.IsZero() {
			status.Status, status.Reason = "capacity", "a previous handoff is still outstanding"
		}
		d.recheck(end, now)
		return
	}
	cfg := s.Policy.Reviewers[name]
	if d.Pull.ObservationOnly && cfg.Command != "" {
		status.Status, status.Reason = "observing", "command disabled, the gateway viewer lacks repository admin permission"
		return
	}
	if cfg.Model == "" && cfg.Command == "" {
		status.Status, status.Reason = "observing", "automatic review only"
		return
	}
	if d.roundLimit() && !s.Jobs[d.Pull.Key()].Rounds[d.Pull.Head].reviewed {
		status.Status, status.Reason = "budget", "reviewed-head limit reached, inspect the PR before raising max_review_rounds"
		return
	}
	for _, rule := range e.budgets {
		if cfg.EstimateCents == nil || *cfg.EstimateCents > *rule.BudgetCents-s.Usage[rule.ID] {
			status.Status, status.Reason = "budget", "unknown or excessive cost under "+rule.ID
			return
		}
	}
	if j := s.Jobs[d.Pull.Key()]; s.Native() && cfg.SelfStart > 0 && status.Mode == "optional" && !s.takesPart(j, name) {
		// Nothing waits for it, and it may not be meant to review this one.
		status.Status, status.Reason = "observing", "optional and starts by itself, asked only where it has taken part"
		return
	}
	if s.Native() && cfg.SelfStart > 0 && status.RequestedAt.IsZero() {
		if until := s.askAfter(s.Jobs[d.Pull.Key()].Rounds[d.Pull.Head], name); now.Before(until) {
			status.Status, status.Window, status.RetryAfter = "cooldown", "time to start by itself", until
			status.Reason = "asked at " + until.UTC().Format(time.RFC3339) + " unless it starts by itself"
			d.recheck(until, now)
			return
		}
	}
	until := s.availableAt(name)
	if now.Before(until) {
		status.Status, status.Window, status.RetryAfter = "cooldown", "configured pacing", until
		if until.Equal(s.Until[name]) {
			status.Window = "reported cooldown"
		}
		status.Reason = status.Window + ", recheck at " + until.UTC().Format(time.RFC3339)
		d.recheck(until, now)
		return
	}
	if cfg.Slots > 0 && u.count >= cfg.Slots {
		status.Status, status.Reason = "capacity", "all reviewer slots are in use"
		d.recheck(u.until, now)
		return
	}
	status.Status = "ready"
}

func (d Decision) roundLimit() bool {
	return d.MaxReviewRounds > 0 && d.ReviewedHeads >= d.MaxReviewRounds
}

func (s *State) availableAt(name string) time.Time {
	paced := s.Last[name].Add(time.Duration(s.Policy.Reviewers[name].Interval))
	if blocked := s.Until[name]; blocked.After(paced) {
		return blocked
	}
	return paced
}
