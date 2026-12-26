package v3

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// A reservation is durable before the one possible network write. An unanswered
// reservation is reconciled by reading the signed-in actor's comments only.
type Command struct {
	Receipt
	RetryOf uint64      `json:"retry_of,omitempty"`
	Ack     *CommandAck `json:"ack,omitempty"`

	ChargedAt         time.Time  `json:"charged_at,omitzero"`
	ReservedAt        time.Time  `json:"reserved_at"`
	PolicyRevision    uint64     `json:"policy_revision"`
	JobRevision       uint64     `json:"job_revision"`
	StartedAt         time.Time  `json:"started_at,omitzero"`
	After             time.Time  `json:"after,omitzero"`
	ConfirmationAfter time.Time  `json:"confirmation_after,omitzero"`
	Deadline          *time.Time `json:"deadline,omitempty"`
	Once              bool       `json:"once,omitempty"`
	SeenActive        bool       `json:"seen_active,omitempty"`
	Outcome           *Delivery  `json:"outcome,omitempty"`
	RefusedAt         time.Time  `json:"refused_at,omitzero"`
	Tidy              *Tidy      `json:"tidy,omitempty"`
	budgets           []Budget
}

// CommandAck records a completed check of both commands for a reaction.
// A zero comment ID means neither was acknowledged. Neither result is a review.
type CommandAck struct {
	Handoff   uint64 `json:"handoff"`
	CommentID int64  `json:"comment_id,omitempty"`
}

type Delivery struct {
	Handoff         uint64     `json:"handoff"`
	Status          string     `json:"status"` // posted, adopted, uncertain or definitively blocked
	Reason          string     `json:"reason,omitempty"`
	CommentID       int64      `json:"comment_id,omitempty"`
	Actor           string     `json:"actor,omitempty"`
	CreatedAt       time.Time  `json:"created_at,omitzero"`
	RetryAt         *time.Time `json:"retry_at,omitempty"`
	GatewayThrottle bool       `json:"gateway_throttle,omitempty"`
	ReviewerUntil   time.Time  `json:"reviewer_until,omitzero"`
}

func (c Command) Unconfirmed() bool {
	return c.Outcome == nil || c.Outcome.Status == "uncertain"
}

func (s *State) Commands() []Command {
	list := make([]Command, 0, len(s.commands))
	for _, c := range s.commands {
		list = append(list, c)
	}
	slices.SortFunc(list, func(a, b Command) int {
		if a.Handoff < b.Handoff {
			return -1
		}
		if a.Handoff > b.Handoff {
			return 1
		}
		return 0
	})
	return list
}

// awaitCommand waits for a request without a known result. After a cancelled
// round that changes nothing any more.
func (s *State) awaitCommand(j *Job, d *Decision) {
	if s.busyCommand(j.Pull.Target) && !j.Pull.Closed && j.Hold == "" && d.CancelledAt.IsZero() {
		d.Action, d.Reason = "wait", "reconciling a reserved GitHub command"
	}
}

func (s *State) busyCommand(t Target) bool {
	for id, req := range s.pending {
		if req.Target == t {
			if c, ok := s.commands[id]; ok && c.Unconfirmed() {
				return true
			}
		}
	}
	return false
}

// RetryForCheck selects the second comment when both still need a reaction
// check. A later observation can supply an acknowledgement missed at expiry.
func (s *State) RetryForCheck(req Request, at time.Time) (Command, bool) {
	last := s.commands[s.latestCommand[req]]
	if last.RetryOf == 0 || last.Unconfirmed() || last.Outcome.Status == "blocked" ||
		last.Ack != nil && last.Ack.CommentID != 0 || s.pending[last.RetryOf] != req ||
		at.Before(last.Outcome.CreatedAt.Add(dialect.V3AckWindow(last.ReviewerConfig.Login))) {
		return Command{}, false
	}
	j := s.Jobs[req.Key()]
	if j.Pull.Target != req.Target || j.Pull.Closed || j.Pull.Draft || j.Pull.SkipReason != "" || j.Hold != "" ||
		!j.Rounds[req.Head].confirmedAfter(req.Reviewer).Equal(last.ConfirmationAfter) || s.commands[last.RetryOf].hasActivity(j) {
		return Command{}, false
	}
	e := s.Policy.resolve(j.Pull, at)
	w := e.windowFor(req.Reviewer)
	return last, e.reviewers[req.Reviewer].Mode == "required" &&
		(w.duration == 0 || at.Before(s.reviewDeadline(j, e, req.Reviewer, "")))
}

func (c Command) hasActivity(j *Job) bool {
	// A dated completion without a witnessed start cannot authorize
	// a push, but it makes an automatic repeat unsafe.
	for _, seen := range j.History {
		if seen.Request == c.Request && !seen.Unbound && !seen.Observed.Before(c.Outcome.CreatedAt) {
			return true
		}
	}
	return false
}

// A confirmed comment with no sign of work can earn one new reservation.
func (s *State) checkSilence(j *Job, d *Decision, r *ReviewerStatus, e effective, now time.Time, used occupancy) {
	c, ok := s.commands[r.Handoff]
	if !ok || c.Unconfirmed() || s.pending[r.Handoff] != c.Request || s.metered(c.Reviewer) ||
		d.Unverified || d.Pull.Closed || d.Pull.Draft || d.Pull.SkipReason != "" || j.Hold != "" ||
		c.Request != (Request{d.Pull.Target, r.Name}) || !c.ConfirmationAfter.Equal(j.Rounds[d.Pull.Head].confirmedAfter(r.Name)) {
		return
	}
	window := dialect.V3AckWindow(c.ReviewerConfig.Login)
	if window == 0 || c.hasActivity(j) {
		return
	}
	last := s.commands[s.latestCommand[c.Request]]
	if last.RetryOf == c.Handoff && last.Outcome != nil && last.Outcome.Status != "blocked" {
		if last.Unconfirmed() {
			r.Reason = "reconciling an uncertain retry"
			return
		}
		at := last.Outcome.CreatedAt.Add(window)
		r.Reason = "one retry sent, awaiting acknowledgement"
		switch {
		case now.Before(at):
			d.recheck(at, now)
		case last.Ack == nil:
			r.Reason = "checking both requests for acknowledgement"
		case last.Ack.CommentID != 0:
			r.Reason = "reviewer acknowledged the request, awaiting a review"
		default:
			r.Status, r.Reason = "stalled", "no acknowledgement after one retry"
		}
		return
	}
	if !r.InFlight || d.Pull.Behind || !j.Rounds[d.Pull.Head].again[r.Name].At.IsZero() {
		return // a person asked for this one, and can do so again
	}
	// The original request keeps its slot. A second send must still
	// pass the normal budget, pacing, ownership and capacity checks.
	at := r.RequestedAt.Add(window)
	retry := *r
	s.admit(d, &retry, e, now, used)
	switch retry.Status {
	case "ready":
	case "cooldown":
		if retry.RetryAfter.After(at) {
			at = retry.RetryAfter
		}
	case "budget":
		r.Reason = "insufficient budget for a retry, awaiting acknowledgement"
		return
	default:
		r.Reason = "automatic retry withheld, inspect the outstanding request"
		return
	}
	if end := r.Due(d.Deadline); end == nil || at.Before(*end) {
		r.RetryAfter = at
		d.recheck(at, now)
	}
}

// A definite refusal costs no money. A GitHub throttle applies across
// reviews and survives observation changes. Lost replies have no expiry.
func (s *State) commandBlocked(j *Job, name string, now time.Time) *Delivery {
	if now.Before(s.commentRetryAt) && s.Policy.Reviewers[name].Command != "" {
		return &Delivery{Status: "blocked", RetryAt: &s.commentRetryAt, Reason: "GitHub comment writes throttled", GatewayThrottle: true}
	}
	req := Request{j.Pull.Target, name}
	c, ok := s.commands[s.latestCommand[req]]
	if !ok || c.Outcome == nil || c.Outcome.Status != "blocked" ||
		c.JobRevision != j.Revision || s.Native() && c.PolicyRevision != s.PolicyFor(req.Repo) ||
		j.Rounds[req.Head].confirmedAfter(name).After(c.ConfirmationAfter) {
		return nil
	}
	if retry := c.Outcome.RetryAt; retry != nil && !now.Before(*retry) {
		return nil
	}
	return c.Outcome
}

// mayAsk reports a pull request whose current commit can be sent to a
// reviewer now: verified, open to review, and not reserved by an unattended
// fix or a report. A person fixing it does not stop a review.
func (s *State) mayAsk(j *Job) bool {
	p := j.Pull
	if !s.Owns(p.Repo) || p.Closed || p.Draft || p.ObservationOnly || p.SkipReason != "" || p.Behind ||
		j.Unverified || j.observedHead != p.Head || j.Hold != "" || !commitRE.MatchString(p.Head) || p.HeadRepo == "" ||
		j.Rounds[p.Head].repeatedDismissal || j.Rounds[p.Head].isCancelled() || s.reportFence(p.Key()) != nil || j.mergedHead() {
		return false
	}
	owner := s.workOwner(p)
	return owner == nil || !owner.holdsBack(p)
}

// holdsBack reports a claim that keeps reviewers from being asked about p.
func (w *Work) holdsBack(p Pull) bool { return w.Runner != "manual" || w.Target != p.Target }

// A required stage may still need dispatch while another reviewer's
// findings await a fix. Optional commands never start a round by themselves,
// unless a person asked for that one reviewer again.
func (s *State) nextCommand(name string, now time.Time, except uint64, allowRetry bool) *Command {
	cfg := s.Policy.Reviewers[name]
	if !s.live() || cfg.Command == "" || now.Before(s.availableAt(name)) {
		return nil
	}
	if m := s.Imported; !s.Native() && name == m.Primary && m.PrimaryEpoch == 0 && !m.SharedPrimary {
		return nil
	}
	// Policy keys are local aliases. Keep the receipt's GitHub login in
	// canonical form for v2's case-sensitive command index on rollback.
	cfg.Login = strings.ToLower(cfg.Login)
	for id, req := range s.pending {
		if c, ok := s.commands[id]; ok && id != except && c.Unconfirmed() && (c.Outcome == nil || req.Reviewer == name) {
			return nil
		}
	}
	used := s.occupied(now)
	var first *Command
	for _, j := range s.Jobs {
		p := j.Pull
		if !s.mayAsk(j) || first != nil && !s.ahead(j, first.Target) {
			continue
		}
		d := s.reviewDecision(j, now, used)
		named := j.Rounds[p.Head].named(name)
		if d.Unverified || !named && d.Action != "review" && d.Action != "fix" && !(allowRetry && d.Action == "wait") {
			continue
		}
		var once, eligible bool
		var retryOf uint64
		start, deadline := d.StartedAt, d.Deadline
		if early := j.Rounds[p.Head].early; early != nil && s.metered(name) {
			start = early.primary
		}
		for _, r := range d.Reviewers {
			if r.Name != name {
				continue
			}
			if allowRetry && r.Status == "requested" && !r.RetryAfter.IsZero() && !now.Before(r.RetryAfter) {
				retryOf = r.Handoff
			}
			if r.Status == "ready" || retryOf != 0 {
				eligible, once = true, r.Once
				deadline = r.Due(d.Deadline)
			}
		}
		if !eligible || !named && !j.Rounds[p.Head].owed(d.Reviewers) {
			continue
		}
		a := j.Rounds[p.Head].attempts[name]
		first = &Command{Receipt: Receipt{Offer: Offer{Request: Request{p.Target, name}, ReviewerConfig: cfg}},
			ReservedAt: now, JobRevision: j.Revision, PolicyRevision: s.PolicyFor(p.Repo), StartedAt: start, After: s.prior(p.Key()).AfterCommand(name, a.current.observed),
			ConfirmationAfter: j.Rounds[p.Head].confirmedAfter(name), Deadline: deadline, Once: once, SeenActive: s.takesPart(j, name), budgets: d.Budgets}
		if retryOf != 0 {
			first.RetryOf, first.After = retryOf, a.requested
		}
	}
	return first
}

// takesPart reports a reviewer that has reviewed this pull request before.
func (s *State) takesPart(j *Job, name string) bool {
	return slices.Contains(s.prior(j.Pull.Key()).KnownActive, name) || s.priorAnswer(j, name).Head != "" ||
		slices.ContainsFunc(j.History, func(r Review) bool {
			return r.Reviewer == name && !r.Unbound && (r.Result == "clean" || r.Result == "findings" || r.Result == "running")
		})
}

func (s *State) NextCommand(name string, now time.Time) *Command {
	return s.nextCommand(name, now, 0, true)
}

// Check immediately before POST after refreshing GitHub and the v2 fence.
// Only the goroutine that created the reservation is allowed to send it.
func (s *State) CanDeliver(id uint64, now time.Time) error {
	c, ok := s.commands[id]
	if !ok || c.Outcome != nil || c.PolicyRevision != s.PolicyFor(c.Repo) || s.Jobs[c.Key()].Revision != c.JobRevision {
		return errors.New("command reservation is no longer current")
	}
	next := s.nextCommand(c.Reviewer, now, id, true)
	if next == nil || next.Request != c.Request || next.RetryOf != c.RetryOf || next.ConfirmationAfter != c.ConfirmationAfter || next.Once != c.Once {
		return errors.New("review command no longer eligible")
	}
	return nil
}

func (s *State) checkDelivery(r Delivery, now time.Time) error {
	c, ok := s.commands[r.Handoff]
	if !ok || !c.Unconfirmed() || c.Outcome != nil && r.Status != "adopted" {
		return errors.New("expected an outstanding command reservation")
	}
	if r.GatewayThrottle && (r.Status != "blocked" || r.RetryAt == nil) {
		return errors.New("a gateway throttle needs a refused command and a retry time")
	}
	if !r.ReviewerUntil.IsZero() && (r.Status == "posted" || r.GatewayThrottle || !r.ReviewerUntil.After(now)) {
		return errors.New("invalid reviewer cooldown on delivery")
	}
	switch r.Status {
	case "posted", "adopted":
		if r.CommentID <= 0 || r.CreatedAt.IsZero() || r.CreatedAt.After(now.Add(time.Minute)) ||
			!r.CreatedAt.After(c.After) || !r.CreatedAt.After(c.ConfirmationAfter) || strings.TrimSpace(r.Actor) == "" ||
			r.Reason != "" || r.RetryAt != nil {
			return errors.New("delivery needs a fresh authenticated comment")
		}
		if s.prior(c.Key()).HasCommand(r.CommentID) {
			return errors.New("comment already recorded by v2")
		}
		for _, prior := range s.commands {
			if prior.Outcome != nil && prior.Outcome.CommentID == r.CommentID {
				return errors.New("comment already bound to a reservation")
			}
		}
	case "blocked", "uncertain":
		if r.CommentID != 0 || !r.CreatedAt.IsZero() || r.Actor != "" || strings.TrimSpace(r.Reason) == "" ||
			r.RetryAt != nil && (r.Status != "blocked" || !r.RetryAt.After(now)) {
			return errors.New("invalid undelivered command")
		}
	default:
		return errors.New("unknown delivery status")
	}
	return nil
}

func (s *State) reserveCommand(req Request) {
	c := s.nextCommand(req.Reviewer, s.Now, 0, s.version >= 17)
	if s.version >= 16 && c.Deadline == nil {
		j := s.Jobs[req.Key()]
		if until := s.reviewLease(j, req.Reviewer, s.Policy.resolve(j.Pull, s.Now)); !until.IsZero() {
			c.Deadline = &until
		}
	}
	c.Handoff = s.Seq
	s.commands[c.Handoff] = *c
	s.latestCommand[req] = c.Handoff
	s.pending[c.Handoff] = req
}

func (s *State) acceptDelivery(r *Delivery) {
	c := s.commands[r.Handoff]
	first := c.Outcome == nil
	if first && r.Status != "blocked" {
		c.ChargedAt = s.Now
	}
	c.Outcome = r
	s.commands[c.Handoff] = c
	req := c.Request
	s.extendCooldown(c.Reviewer, r.ReviewerUntil)
	if r.Status == "blocked" {
		if r.GatewayThrottle && r.RetryAt.After(s.commentRetryAt) {
			s.commentRetryAt = *r.RetryAt
		}
		delete(s.pending, c.Handoff)
		s.settleReturned(s.Jobs[req.Key()], c)
		return
	}
	if first {
		// Charge a lost reply exactly once and pace from when the network
		// call finished. Recovery is read-only and cannot spend twice.
		s.Last[c.Reviewer] = s.Now
		s.noteImportedFire(req)
		for _, b := range c.budgets {
			s.Usage[b.Rule] += *c.ReviewerConfig.EstimateCents
		}
	}
	if c.Unconfirmed() {
		return
	}
	j := s.Jobs[req.Key()]
	if c.RetryOf != 0 {
		// The two comments ask for one review. Keep the original slot,
		// answer cutoff and any evidence that raced this delivery.
		delete(s.pending, c.Handoff)
		s.settleReturned(j, c)
		j.Revision = s.Seq
		return
	}
	round := j.Rounds[req.Head]
	var deadline time.Time
	if c.Deadline != nil {
		deadline = *c.Deadline
	}
	// The metered slot guards a sent command, even after a push or close.
	// Having a finite slot does not prove the request has finished.
	if lease := s.slotLease(req.Reviewer); lease > 0 {
		until := r.CreatedAt.Add(lease)
		if deadline.IsZero() || until.Before(deadline) {
			deadline = until
		}
	}
	if s.Native() {
		e := s.Policy.resolve(j.Pull, s.Now)
		deadline = s.nativeLease(req.Reviewer, r.CreatedAt, e.windowFor(req.Reviewer).duration)
	}
	if c.Handoff > round.freed { // or it was on its way then, and holds nobody up now
		s.inFlight[req] = deadline
	}
	a := attempt{handoff: c.Handoff, requested: r.CreatedAt}
	// A snapshot can arrive while the POST is in flight. Associate only
	// same-head activity after the command, never manufacture an answer.
	for _, u := range round.attempts[req.Reviewer].updates {
		if u.github && u.after(r.CreatedAt) {
			a.updates = append(a.updates, u)
		}
	}
	s.reduce(req, &a)
	round.attempts[req.Reviewer] = a
	s.settlePrior(j)
	s.settleDeliveredRefusal(j, c)
	s.settleReturned(j, c)
	j.Revision = s.Seq
}

// A reply can arrive after the PR advances, or while a lost POST is being
// recovered. Only retire a command with a later witness for its exact head.
func (s *State) settlePrior(j *Job) {
	settle := func(name, head string, u reviewUpdate) {
		round := j.Rounds[head]
		if round == nil {
			return
		}
		a := round.attempts[name]
		c, ok := s.commands[a.handoff]
		if a.handoff != 0 && (!ok || c.Unconfirmed() || !u.after(c.Outcome.CreatedAt)) {
			return
		}
		if !u.at.After(a.current.observed) || !u.since.IsZero() && a.current.result == "running" && a.current.observed.After(u.since) {
			return
		}
		if ok {
			delete(s.inFlight, c.Request)
			delete(s.pending, a.handoff)
		}
		if a.current.result == "running" {
			// Prior is a live witness, never a permanent verdict on this round.
			a.current = verdict{}
			round.attempts[name] = a
		}
	}
	for name, witness := range j.Pull.Prior {
		settle(name, witness.Head, reviewUpdate{at: witness.Observed})
		for head, at := range witness.OtherHeads {
			settle(name, head, reviewUpdate{at: at})
		}
	}
	for _, summary := range j.Pull.PriorSummaries {
		settle(summary.Reviewer, summary.Head, j.datedUpdate(summary))
	}
}
