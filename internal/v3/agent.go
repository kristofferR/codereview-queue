package v3

import (
	"fmt"
	"slices"
	"time"
)

// The journal records when a fixer saw its assignment. Build
// this immutable comparison from the same evidence on live writes and replay.
type manualAssignment struct {
	base         string
	confirmation uint64
	findings     map[Finding]manualSource
	failures     map[Check]bool
	mergeFix     bool
	conflict     bool
	reason       string
}

type manualSource struct {
	Request
	handoff   uint64
	comment   int64
	url, body string
	// A finding reopened after a ruling needs a new assignment even
	// when its source and wording are identical.
	settled  time.Time
	reopened uint64
}

// FixEvidence uses the same current observations as publication checks.
// A reverted edit may have an older entry in the deduplicated history.
func (j *Job) FixEvidence() []Review {
	_, evidence := j.manualInputs()
	return evidence
}

func (j *Job) manualInputs() (*manualAssignment, []Review) {
	p := j.Pull
	current := &manualAssignment{confirmation: j.Rounds[p.Head].confirmationSeq, findings: make(map[Finding]manualSource),
		failures: make(map[Check]bool), mergeFix: p.Merge == "fix", reason: p.Reason, conflict: p.Conflict}
	for _, c := range p.Checks {
		if c.State == "fail" {
			current.failures[c] = true
		}
	}
	for key, f := range j.open {
		if f.Head == "" || f.Head == p.Head {
			current.findings[f] = manualSource{settled: j.settled[key], reopened: j.reopened[f.ID]}
		}
	}
	// History deduplicates redeliveries. An edit back to an earlier body
	// can therefore be newer than the last distinct entry in history.
	remaining := len(current.findings)
	var evidence []Review
	for _, rows := range [][]Review{j.observed, j.History} {
		for i := len(rows) - 1; i >= 0 && remaining > 0; i-- {
			r := rows[i]
			if j.staleComparison(r.Handoff) {
				continue
			}
			r.Findings = nil
			for _, f := range rows[i].Findings {
				if seen, ok := current.findings[f]; ok && seen.Reviewer == "" {
					seen.Request, seen.handoff, seen.comment = r.Request, r.Handoff, r.CommentID
					seen.url, seen.body = r.URL, r.Body
					current.findings[f] = seen
					r.Findings = append(r.Findings, f)
					remaining--
				}
			}
			if len(r.Findings) > 0 {
				evidence = append(evidence, r)
			}
		}
	}
	return current, evidence
}

func (a *manualAssignment) covers(current *manualAssignment) bool {
	if a == nil || a.confirmation != current.confirmation || current.conflict && !a.conflict ||
		current.mergeFix && (!a.mergeFix || a.reason != current.reason) {
		return false
	}
	for f, source := range current.findings {
		if old, ok := a.findings[f]; !ok || old != source {
			return false
		}
	}
	for c := range current.failures {
		if !a.failures[c] {
			return false
		}
	}
	return true
}

// ProposalCurrent checks the private start snapshot before launching a
// local worker. Unlike publication, launch cannot drop a resolved finding
// because the coordinator is about to send its original source excerpts.
func (j *Job) ProposalCurrent() bool {
	if j == nil || j.Work == nil || j.Work.assignment == nil || j.Pull.Target != j.Work.Target {
		return false
	}
	current, _ := j.manualInputs()
	return j.Work.assignment.covers(current) && current.covers(j.Work.assignment)
}

func (j *Job) recordAssignment(e WorkEvent) {
	w := j.Work
	if e.FixBase != "" {
		w.assignment, _ = j.manualInputs()
		w.assignment.base = e.FixBase
		w.coveredCommit = ""
	} else if e.Action == "checkpoint" && w.assignment != nil {
		w.coveredCommit = ""
		if e.Dirty != nil && !*e.Dirty && e.Commit != w.assignment.base {
			if current, _ := j.manualInputs(); w.assignment.covers(current) {
				w.coveredCommit = e.Commit
			}
		}
	}
}

// ManualDecision lets an interactive fixer see past its own reservation.
// It never grants ownership or refreshes a lease.
func (s *State) ManualDecision(repo string, pr int, now time.Time, host string, receipt uint64) (Decision, error) {
	d, err := s.manualDecision(repo, pr, now, host, receipt)
	if err != nil || d.Action != "fix" && len(d.Findings) == 0 {
		return d, err
	}
	current, evidence := s.Jobs[d.Pull.Key()].manualInputs()
	d.FixEvidence = evidence
	if w := d.Work; w != nil && w.Receipt == receipt && w.Host == host && w.Runner == "manual" && !w.Acknowledged {
		w.Assigned = w.assignment.covers(current)
		w.CoversFindings = w.Assigned && w.Commit != "" && w.Commit == w.coveredCommit && !w.Dirty
	}
	return d, nil
}

func (s *State) manualDecision(repo string, pr int, now time.Time, host string, receipt uint64) (Decision, error) {
	j := s.Jobs[Key(repo, pr)]
	if j == nil {
		return Decision{}, fmt.Errorf("unknown job %s", Key(repo, pr))
	}
	// Checkout-specific checks can replace the queue action. Keep advisory
	// labels and human questions on the read-only inspection path.
	d := s.decide(j, now, s.occupied(now))
	p := d.Pull
	if w := d.Work; w != nil && !w.Acknowledged {
		if w.Runner != "manual" || w.Host != host || w.Receipt != receipt ||
			w.needsAttention(now) || w.Target != p.Target || w.Pushed {
			return d, nil
		}
		if w.Stack != p.Stack || w.BaseHead != p.BaseHead || w.Branch != p.Branch ||
			w.BaseBranch != p.BaseBranch || w.PolicyRevision != s.PolicyFor(p.Repo) {
			d.Action, d.Reason = "blocked", fmt.Sprintf("the stack, base branch or policy changed since this claim. Keep your work, "+
				"run crq unclaim --receipt %d --reason \"how it is kept\", then next", w.Receipt)
			return d, nil
		}
		d = s.evaluate(j, now, s.occupied(now))
		d.Work = w
		s.awaitCommand(j, &d)
	}
	if d.Action == "advance" {
		if _, err := s.reviewActivity(j, d, p.Target, true); err != nil {
			d.Action, d.Reason = "wait", err.Error()
		}
	}
	if d.Action != "fix" && d.Action != "done" {
		return d, nil
	}
	switch {
	case p.ObservationOnly || !p.ManagedHead || p.ReviewBlocked || p.SkipReason != "" ||
		p.HeadRepo != p.Repo || p.Branch == "" || p.BaseBranch == "" || p.DefaultBranch == "" || !commitRE.MatchString(p.BaseHead) ||
		j.observedHead != p.Head || !commitRE.MatchString(p.Head):
		d.Action, d.Reason = "blocked", "agent work needs an eligible same-repository head verified by GitHub"
	case p.Behind:
		d.Action, d.Reason = "blocked", "branch is behind its base, restack manually and refresh"
	default:
		required, err := s.reviewActivity(j, d, p.Target, true)
		if err != nil {
			d.Action, d.Reason = "wait", err.Error()
		} else if !required {
			d.Action, d.Reason = "blocked", "no required reviewer selected"
		}
	}
	return d, nil
}

// A deadline or a concurrent GitHub answer can hide a running review
// in the presentation status. Neither releases a worker's receipt.
//
// A delivered command is different. GitHub shows its work, so a window
// that closed with no review running leaves nothing to wait for or
// reconcile. An interactive fixer may then start, and the timeout policy
// still decides whether the result can be published. Unattended work waits.
func (s *State) reviewActivity(j *Job, d Decision, target Target, interactive bool) (bool, error) {
	required := false
	cancelled := interactive && j.Rounds[target.Head].isCancelled()
	for _, r := range d.Reviewers {
		if r.Status == "skipped" {
			required = true // selected by policy, waived for this round only
			continue
		}
		if r.Mode != "required" {
			continue
		}
		required = true
		if cancelled {
			continue // nobody waits for it, not even to know whether it was asked
		}
		if s.legacy && !r.InFlight && r.Status != "running" && r.Status != "requested" {
			continue // old fix grants could outlive a deadline-masked review
		}
		if r.InFlight || j.Rounds[target.Head].attempts[r.Name].current.result == "running" || r.Status == "requested" {
			return true, fmt.Errorf("wait for the active %s review before fixing", r.Name)
		}
		for id, req := range s.pending {
			if req.Target != target || req.Reviewer != r.Name {
				continue
			}
			if interactive && r.Status == "timed_out" && s.silent(j, id) {
				continue
			}
			return true, fmt.Errorf("reconcile outstanding %s receipts before fixing", r.Name)
		}
	}
	return required, nil
}

// A review that began at or before its command cannot answer it, yet is
// plainly still at work. Any running review on the head breaks the silence.
func (s *State) silent(j *Job, handoff uint64) bool {
	c, sent := s.commands[handoff]
	return sent && !c.Unconfirmed() && !slices.ContainsFunc(j.observed, func(seen Review) bool {
		return seen.Request == c.Request && seen.Result == "running"
	})
}
