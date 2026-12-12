package v3

import (
	"cmp"
	"fmt"
	"slices"
	"time"
)

type ReviewerStatus struct {
	Name string `json:"name"`
	Selection
	Rule          string    `json:"rule"`
	Status        string    `json:"status"`
	Reason        string    `json:"reason,omitempty"`
	EstimateCents *int64    `json:"estimate_cents,omitempty"`
	RequestedAt   time.Time `json:"requested_at,omitzero"`
	ObservedAt    time.Time `json:"observed_at,omitzero"`
	Handoff       uint64    `json:"handoff,omitempty"`
}

type Decision struct {
	Pull          Pull              `json:"pull"`
	Action        string            `json:"action"`
	Reason        string            `json:"reason"`
	StartedAt     time.Time         `json:"started_at,omitzero"`
	PullUpdatedAt time.Time         `json:"pull_updated_at"`
	Unverified    bool              `json:"unverified,omitempty"`
	Priority      uint64            `json:"priority,omitempty"`
	Deadline      *time.Time        `json:"deadline,omitempty"`
	RecheckAt     *time.Time        `json:"recheck_at,omitempty"`
	MatchedRules  []string          `json:"matched_rules"`
	DeadlineRule  string            `json:"deadline_rule,omitempty"`
	Disabled      map[string]string `json:"disabled,omitempty"`
	Budgets       []Budget          `json:"budgets,omitempty"`
	Reviewers     []ReviewerStatus  `json:"reviewers"`
	Findings      []Finding         `json:"findings"`
	Suggestions   []string          `json:"suggestions,omitempty"`
	RetryChecks   []RetryCheck      `json:"retry_checks,omitempty"`
	RestackOnto   *Target           `json:"restack_onto,omitempty"`
}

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
	Handoff        uint64   `json:"handoff,omitempty"`
	ReviewerConfig Reviewer `json:"config"`
}

type occupancy struct {
	count int
	until time.Time
}

func (s *State) activeSlot(req Request, now time.Time) (time.Time, bool) {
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

func (s *State) Why(repo string, pr int, now time.Time) (Decision, error) {
	j := s.Jobs[Key(repo, pr)]
	if j == nil {
		return Decision{}, fmt.Errorf("unknown job %s", Key(repo, pr))
	}
	return s.decide(j, now, s.occupied(now)), nil
}

func (s *State) Decisions(now time.Time) []Decision {
	used := s.occupied(now)
	out := make([]Decision, 0, len(s.Jobs))
	for _, key := range s.Keys() {
		out = append(out, s.decide(s.Jobs[key], now, used))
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
	var selected *Round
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
		if a, known := round.attempts[name]; known && a.current.result != "retry" {
			continue
		}
		if selected != nil && (round.Priority < selected.Priority ||
			round.Priority == selected.Priority && round.Sequence >= selected.Sequence) {
			continue
		}
		d := s.decide(j, now, used)
		if d.Action != "review" {
			continue
		}
		for _, r := range d.Reviewers {
			if r.Name == name && r.Status == "ready" {
				first = &Offer{Request: Request{Target: j.Pull.Target, Reviewer: name}, Handoff: s.Seq + 1, ReviewerConfig: cfg}
				selected = round
				break
			}
		}
	}
	return first
}

func (s *State) decide(j *Job, now time.Time, used map[string]occupancy) Decision {
	p := j.Pull
	r := j.Rounds[p.Head]
	e := s.Policy.resolve(p, now)
	d := Decision{Pull: p, PullUpdatedAt: j.Updated, Priority: r.Priority, Unverified: j.Unverified,
		DeadlineRule: e.deadlineRule, MatchedRules: e.matched, RecheckAt: e.expires,
		Reviewers: make([]ReviewerStatus, 0, len(e.reviewers)), Findings: []Finding{}}
	for _, rule := range e.budgets {
		d.Budgets = append(d.Budgets, Budget{Rule: rule.ID, LimitCents: *rule.BudgetCents, SpentCents: s.Usage[rule.ID]})
	}
	if !p.Closed && !p.Draft && !j.Unverified {
		if p.Behind {
			d.RestackOnto = s.stackParent(p)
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
		if e.deadline > 0 {
			end := r.Started.Add(time.Duration(e.deadline))
			d.Deadline = &end
			d.recheck(end, now)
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
		if !selected && cfg.eligible(p, name) {
			d.Suggestions = append(d.Suggestions, name)
		}
		if sel.Mode == "off" {
			if d.Disabled == nil {
				d.Disabled = map[string]string{}
			}
			d.Disabled[name] = e.source[name]
		}
		if !selected || sel.Mode == "off" {
			continue
		}
		a := r.attempts[name]
		d.Reviewers = append(d.Reviewers, ReviewerStatus{
			Name: name, Selection: sel, Rule: e.source[name], EstimateCents: cfg.EstimateCents,
			RequestedAt: a.requested, ObservedAt: a.current.observed, Handoff: a.handoff,
		})
	}
	slices.Sort(d.Suggestions)
	slices.SortFunc(d.Reviewers, func(a, b ReviewerStatus) int {
		return cmp.Or(cmp.Compare(a.Stage, b.Stage), cmp.Compare(a.Name, b.Name))
	})

	var required, pending, ready, expired, hard, denied bool
	pendingStage := -1
	for i := range d.Reviewers {
		status := &d.Reviewers[i]
		a := r.attempts[status.Name]
		review := a.current
		needs := status.Mode == "required"
		required = required || needs
		switch {
		case !review.answered.IsZero() && (d.Deadline == nil || review.answered.Before(*d.Deadline)):
			status.Status = review.result
			continue
		case d.Deadline != nil && !now.Before(*d.Deadline):
			status.Status, status.Reason = "timed_out", "no answer before the round deadline"
			expired = expired || needs
			hard = hard || status.MustAnswer
		case review.result == "unavailable":
			status.Status, status.Reason = "unavailable", "reviewer cannot review this head"
			denied = denied || needs
		case review.result == "running":
			status.Status = "running"
		case !status.RequestedAt.IsZero() && review.result != "retry":
			status.Status = "requested"
		case pendingStage >= 0 && pendingStage < status.Stage:
			status.Status, status.Reason = "waiting", "earlier stage has not cleared"
		default:
			s.admit(&d, status, e, now, used[status.Name])
			ready = ready || status.Status == "ready"
			denied = denied || needs && status.Status == "budget"
		}
		if needs {
			pending = true
			if pendingStage < 0 {
				pendingStage = status.Stage
			}
		}
	}
	switch {
	case j.Unverified:
		d.Action, d.Reason = "wait", "waiting for a complete GitHub observation"
	case p.Closed:
		d.Action, d.Reason = "closed", "pull request closed"
	case p.Draft:
		d.Action, d.Reason = "blocked", "pull request is a draft"
	case len(d.Findings) > 0:
		d.Action, d.Reason = "fix", "unresolved reviewer findings"
	case p.Behind:
		d.Action, d.Reason = "fix", "branch is behind its base"
	case !required:
		d.Action, d.Reason = "blocked", "no required reviewer selected"
	case hard:
		d.Action, d.Reason = "blocked", "a mandatory reviewer missed the deadline"
	case expired:
		d.Action, d.Reason = "advance", "deadline elapsed with missing reviews"
	case denied:
		d.Action, d.Reason = "blocked", "a required reviewer is unavailable or over budget"
	case ready && pending:
		d.Action, d.Reason = "review", "reviewer ready for handoff"
	case pending:
		d.Action, d.Reason = "wait", "awaiting required reviews"
	case p.Merge == "ready":
		d.Action, d.Reason = "done", "required reviews complete and merge gate passed"
	case p.Merge == "blocked" || p.Merge == "fix":
		d.Action, d.Reason = p.Merge, cmp.Or(p.Reason, "merge gate needs attention")
	default:
		d.Action, d.Reason = "wait", cmp.Or(p.Reason, "waiting for merge readiness")
	}
	return d
}

type RetryCheck struct {
	Check
	Rule string `json:"rule"`
}

// A branch name alone cannot prove parentage. Emit an advisory only
// when one open layer agrees with both the observed stack and base SHA.
func (s *State) stackParent(p Pull) *Target {
	if p.Stack == "" || p.BaseBranch == "" || p.BaseHead == "" {
		return nil
	}
	var parent *Target
	for _, j := range s.Jobs {
		q := j.Pull
		if q.Repo != p.Repo || q.Stack != p.Stack || q.PR == p.PR || q.Branch != p.BaseBranch ||
			q.Head != p.BaseHead || q.Closed || q.Draft || j.Unverified {
			continue
		}
		if parent != nil {
			return nil
		}
		parent = &q.Target
	}
	return parent
}

func (s *State) admit(d *Decision, status *ReviewerStatus, e effective, now time.Time, u occupancy) {
	name := status.Name
	// A GitHub retry can outlast the account cooldown while the worker
	// still owns this request. Spare slots are for other jobs.
	if end, held := s.activeSlot(Request{d.Pull.Target, name}, now); held {
		status.Status, status.Reason = "running", "the worker still owns this handoff"
		d.recheck(end, now)
		return
	}
	cfg := s.Policy.Reviewers[name]
	if cfg.Model == "" && cfg.Command == "" {
		status.Status, status.Reason = "observing", "automatic review only"
		return
	}
	for _, rule := range e.budgets {
		if cfg.EstimateCents == nil || *cfg.EstimateCents > *rule.BudgetCents-s.Usage[rule.ID] {
			status.Status, status.Reason = "budget", "unknown or excessive cost under "+rule.ID
			return
		}
	}
	until := s.availableAt(name)
	if now.Before(until) {
		status.Status, status.Reason = "cooldown", "reviewer available at "+until.UTC().Format(time.RFC3339)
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

func (s *State) availableAt(name string) time.Time {
	paced := s.Last[name].Add(time.Duration(s.Policy.Reviewers[name].Interval))
	if blocked := s.Until[name]; blocked.After(paced) {
		return blocked
	}
	return paced
}
