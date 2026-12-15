package v3

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// A reservation is durable before the one possible network write. An unanswered
// reservation is reconciled by reading the signed-in actor's comments only.
type Command struct {
	Receipt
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
	budgets           []Budget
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

// A definite refusal costs no money. A GitHub throttle applies across
// reviews and survives observation changes. Lost replies have no expiry.
func (s *State) commandBlocked(j *Job, name string, now time.Time) *Delivery {
	if now.Before(s.commentRetryAt) && s.Policy.Reviewers[name].Command != "" {
		return &Delivery{Status: "blocked", RetryAt: &s.commentRetryAt, Reason: "GitHub comment writes throttled", GatewayThrottle: true}
	}
	req := Request{j.Pull.Target, name}
	c, ok := s.commands[s.latestCommand[req]]
	if !ok || c.Outcome == nil || c.Outcome.Status != "blocked" ||
		c.JobRevision != j.Revision ||
		j.Rounds[req.Head].ConfirmationAfter.After(c.ConfirmationAfter) {
		return nil
	}
	if retry := c.Outcome.RetryAt; retry != nil && !now.Before(*retry) {
		return nil
	}
	return c.Outcome
}

// A required stage may still need dispatch while another reviewer's
// findings await a fix. Optional commands never start a round by themselves.
func (s *State) nextCommand(name string, now time.Time, except uint64) *Command {
	m := s.Imported
	cfg := s.Policy.Reviewers[name]
	if m == nil || m.FenceID == "" || cfg.Command == "" || name == m.Primary && m.PrimaryEpoch == 0 && !m.SharedPrimary || now.Before(s.availableAt(name)) {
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
		if !m.Contains(p.Repo) || p.Closed || p.Draft || p.ObservationOnly || p.SkipReason != "" || p.Behind ||
			j.Unverified || j.observedHead != p.Head || j.Hold != "" || !commitRE.MatchString(p.Head) || p.HeadRepo == "" ||
			j.Rounds[p.Head].repeatedDismissal || s.PendingReport(p.Key()) != nil || first != nil && !s.ahead(j, first.Target) {
			continue
		}
		if owner := s.workOwner(p); owner != nil && (owner.Runner != "manual" || owner.Target != p.Target) {
			continue
		}
		d := s.evaluate(j, now, used)
		if d.Unverified || d.Action != "review" && d.Action != "fix" {
			continue
		}
		var need, once, eligible bool
		start, deadline := d.StartedAt, d.Deadline
		if early := j.Rounds[p.Head].early; name == m.Primary && early != nil {
			start = early.primary
		}
		for _, r := range d.Reviewers {
			if r.Mode == "required" && r.AnsweredHead == "" {
				need = true
			}
			if r.Name == name && r.Status == "ready" {
				eligible, once = true, r.Once
				deadline = r.Due(d.Deadline)
			}
		}
		if !eligible || !need {
			continue
		}
		a := j.Rounds[p.Head].attempts[name]
		active := slices.Contains(m.Jobs[p.Key()].KnownActive, name) || s.priorAnswer(j, name).Head != ""
		if !active {
			for _, r := range j.History {
				if r.Reviewer == name && !r.Unbound && (r.Result == "clean" || r.Result == "findings" || r.Result == "running") {
					active = true
					break
				}
			}
		}
		first = &Command{Receipt: Receipt{Offer: Offer{Request: Request{p.Target, name}, ReviewerConfig: cfg}},
			ReservedAt: now, JobRevision: j.Revision, PolicyRevision: s.PolicyRevision, StartedAt: start, After: m.Jobs[p.Key()].AfterCommand(name, a.current.observed),
			ConfirmationAfter: d.ConfirmationAfter, Deadline: deadline, Once: once, SeenActive: active, budgets: d.Budgets}
	}
	return first
}

func (s *State) NextCommand(name string, now time.Time) *Command { return s.nextCommand(name, now, 0) }

// Check immediately before POST after refreshing GitHub and the v2 fence.
// Only the goroutine that created the reservation is allowed to send it.
func (s *State) CanDeliver(id uint64, now time.Time) error {
	c, ok := s.commands[id]
	if !ok || c.Outcome != nil || c.PolicyRevision != s.PolicyRevision || s.Jobs[c.Key()].Revision != c.JobRevision {
		return errors.New("command reservation is no longer current")
	}
	next := s.nextCommand(c.Reviewer, now, id)
	if next == nil || next.Request != c.Request || next.ConfirmationAfter != c.ConfirmationAfter || next.Once != c.Once {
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
		if s.Imported.Jobs[c.Key()].HasCommand(r.CommentID) {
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
	c := s.NextCommand(req.Reviewer, s.Now)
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
	round := j.Rounds[req.Head]
	var deadline time.Time
	if c.Deadline != nil {
		deadline = *c.Deadline
	}
	// The metered slot guards a sent command, even after a push or close.
	// Having a finite slot does not prove the request has finished.
	if m := s.Imported; req.Reviewer == m.Primary && m.InflightTimeout > 0 {
		until := r.CreatedAt.Add(time.Duration(m.InflightTimeout))
		if deadline.IsZero() || until.Before(deadline) {
			deadline = until
		}
	}
	s.inFlight[req] = deadline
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
