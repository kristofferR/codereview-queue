package main

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

var errStaleReport = errors.New("report approval is stale or unavailable, preview again")

// A plan borrows no journal state. Network calls happen outside the lock.
// Check the rendered decision too, since a deadline can pass without a write.
type reportPlan struct {
	live              report.Snapshot
	proposal          report.Proposal
	model             string
	revision          uint64
	previous          uint64
	rerunsUnavailable bool
}

// Intake continues for unrelated repositories and PRs during GitHub reads.
// A changed observation anywhere on this chain invalidates the approval.
func (p reportPlan) verified(s *v3.State) bool {
	j := s.Jobs[p.live.Key()]
	if j == nil || !j.VerifiedHead() || j.Pull.Target != p.live.Target || j.Revision > p.revision ||
		s.PolicyRevision > p.revision || j.Work != nil && !j.Work.Acknowledged {
		return false
	}
	parents, stale := s.StackParents(j.Pull)
	if stale {
		return false
	}
	for _, parent := range parents {
		if a := s.Jobs[parent.Key()]; !a.VerifiedHead() || a.Revision > p.revision {
			return false
		}
	}
	return true
}

func (p reportPlan) current(s *v3.State, now time.Time, receipt uint64) error {
	if !p.verified(s) || s.LastReport(p.live.Key()) != receipt {
		return errStaleReport
	}
	next, err := report.PlanAs(s, p.live, now, p.model)
	if err != nil || !reflect.DeepEqual(next, p.proposal) {
		return errStaleReport
	}
	return nil
}

func (c *control) prepareReport(ctx context.Context, client github.ReportClient, target v3.Target, model string) (reportPlan, []report.Action, error) {
	seq, err := c.verifyStack(ctx, target, false, nil)
	if err != nil {
		return reportPlan{}, nil, errors.New("report requires fresh stack verification and active ownership")
	}
	live, err := github.ReadReport(ctx, client, target)
	if err != nil {
		return reportPlan{}, nil, errors.New("could not verify the current PR, repository admin and complete issue comments")
	}
	p := reportPlan{live: live, model: model, revision: seq}
	c.store.Read(func(s *v3.State) {
		if !p.verified(s) || s.LastReport(target.Key()) > seq {
			err = errStaleReport
			return
		}
		p.previous = s.LastReport(target.Key())
		p.live.SummaryID = s.ReportSummaryID(target.Key())
		p.proposal, err = report.PlanAs(s, p.live, time.Now().UTC(), model)
	})
	if err != nil {
		return reportPlan{}, nil, err
	}
	actions, err := github.PreviewReport(ctx, client, p.live, p.proposal)
	if err != nil {
		return reportPlan{}, nil, errors.New("could not verify the planned comment or named Actions job")
	}
	reruns := 0
	for i := range actions {
		if actions[i].Kind == report.Rerun {
			reruns++
		}
		actions[i].Previous = p.previous
		actions[i] = actions[i].Seal()
	}
	p.rerunsUnavailable = reruns < len(p.proposal.RetryChecks)
	return p, actions, nil
}

func (c *control) processReport(ctx context.Context, q reportRequest) (reportView, error) {
	if !c.agentEnabled(q.Repo) || c.active.check == nil {
		return reportView{}, errors.New("reports require an active writer and a watched repository")
	}
	client, ok := c.active.client.(github.ReportClient)
	if !ok {
		return reportView{}, errors.New("report gateway unavailable")
	}
	key := v3.Key(q.Repo, q.PR)
	// The effect can become visible while its request is still in flight.
	// Never let a racing confirmation release a live sender's reservation.
	if q.Apply != "" || q.Confirm != "" {
		if _, busy := c.reporting.LoadOrStore(key, struct{}{}); busy {
			return reportView{}, errors.New("report operation in progress, wait for its outcome before reconciliation")
		}
		defer c.reporting.Delete(key)
	}
	if q.Confirm != "" {
		return c.confirmReport(ctx, client, q)
	}
	var view reportView
	c.store.Read(func(s *v3.State) {
		if pending := s.PendingReport(key); pending != nil {
			view = reportView{Target: pending.Target, Actor: pending.Actor, Pending: pending, Digest: pending.Digest, Receipt: s.ReportReceipt(pending.Digest)}
		} else if j := s.Jobs[key]; j != nil {
			view.Target = j.Pull.Target
		}
	})
	if view.Pending != nil {
		if q.Apply != "" {
			return reportView{}, errors.New("a report is reserved, use --confirm with its digest before any further action")
		}
		return view, nil
	}
	if view.Head == "" {
		return reportView{}, errors.New("no observed pull request for this report")
	}
	p, actions, err := c.prepareReport(ctx, client, view.Target, q.Model)
	if err != nil {
		return reportView{}, err
	}
	view.Actor = p.live.Actor
	view.Summary, view.SummaryID = p.proposal.Action, p.proposal.SummaryID
	view.RerunsUnavailable = p.rerunsUnavailable
	if q.Apply != "" {
		for _, a := range actions {
			if a.Digest == q.Apply {
				return c.applyReport(ctx, client, p, a)
			}
		}
		return reportView{}, errStaleReport
	}
	c.store.Read(func(s *v3.State) {
		now := time.Now().UTC()
		if p.current(s, now, p.previous) != nil {
			err = errStaleReport
			return
		}
		for _, a := range actions {
			if s.Check(v3.Event{At: now, Version: v3.JournalVersion, Report: &a.ReportGrant}) != nil {
				continue
			}
			opt := reportOption{ReportGrant: a.ReportGrant, Enabled: c.reports.allows(a.Repo, a.Kind), BotBody: a.BotBody}
			if a.Kind == report.Create || a.Kind == report.Update {
				opt.Body = a.Body
				opt.RequiresModel = q.Model == ""
				opt.Enabled = opt.Enabled && !opt.RequiresModel
			}
			view.Actions = append(view.Actions, opt)
		}
	})
	return view, err
}

func (c *control) applyReport(ctx context.Context, client github.ReportClient, p reportPlan, a report.Action) (reportView, error) {
	if !c.reports.allows(a.Repo, a.Kind) {
		return reportView{}, errors.New("writer has not enabled this report action for the repository")
	}
	if (a.Kind == report.Create || a.Kind == report.Update) && p.model == "" {
		return reportView{}, errors.New("preview and apply summaries with --model and the full model name")
	}
	receipt, err := c.commit(func(s *v3.State, now time.Time) (v3.Event, error) {
		if ctx.Err() != nil || p.current(s, now, p.previous) != nil {
			return v3.Event{}, errStaleReport
		}
		return v3.Event{Report: &a.ReportGrant}, nil
	})
	if err != nil {
		return reportView{}, errors.New("report reservation refused, check current eligibility and preview again")
	}
	result, _ := github.ApplyReport(ctx, client, a, func() error {
		if err := c.active.check(ctx, a.Target, false); err != nil {
			return err
		}
		var stale error
		c.store.Read(func(s *v3.State) {
			now := time.Now().UTC()
			if s.ReportReceipt(a.Digest) != receipt || s.CanReport(a.Digest, now) != nil || p.current(s, now, receipt) != nil {
				stale = errStaleReport
			}
		})
		return stale
	})
	return c.recordReport(a.ReportGrant, receipt, result)
}

// Persist only fixed diagnostics. Neither remote responses nor local
// authorization errors belong in the journal or on a pull request.
func (c *control) recordReport(g v3.ReportGrant, receipt uint64, r report.Result) (reportView, error) {
	switch r.Status {
	case report.Confirmed:
		r.Reason = ""
	case report.Blocked:
		r = report.Result{Status: report.Blocked, Reason: "writer or gateway declined the operation"}
	default:
		r = report.Result{Status: report.Uncertain, Reason: "report outcome unconfirmed, keep the reservation"}
	}
	outcome := v3.ReportOutcome{Receipt: receipt, Digest: g.Digest, Status: r.Status, Reason: r.Reason, SummaryID: r.SummaryID, CommentID: r.CommentID, JobID: r.JobID, RunID: r.RunID, Attempt: r.Attempt}
	if err := c.write(func(*v3.State, time.Time) (v3.Event, error) { return v3.Event{Reported: &outcome}, nil }); err != nil {
		return reportView{}, errors.New("could not record report outcome, use --confirm before any further action")
	}
	if r.Status == report.Confirmed {
		c.intake.Hint(g.Repo, g.PR)
	}
	return reportView{Target: g.Target, Actor: g.Actor, Digest: g.Digest, Receipt: receipt, Result: &r}, nil
}

// Recovery may race a push, closure or removal of a write permission. It
// can only observe the reserved operation, never send or release on absence.
func (c *control) confirmReport(ctx context.Context, client github.ReportClient, q reportRequest) (reportView, error) {
	var grant v3.ReportGrant
	var receipt uint64
	var old *v3.ReportOutcome
	c.store.Read(func(s *v3.State) {
		grant, old, _ = s.Report(q.Confirm)
		receipt = s.ReportReceipt(q.Confirm)
	})
	if receipt == 0 || grant.Repo != q.Repo || grant.PR != q.PR {
		return reportView{}, errors.New("unknown report receipt for this PR")
	}
	view := reportView{Target: grant.Target, Actor: grant.Actor, Digest: grant.Digest, Receipt: receipt}
	if old != nil && old.Status != report.Uncertain {
		view.Result = &report.Result{Status: old.Status, Reason: old.Reason, SummaryID: old.SummaryID, CommentID: old.CommentID, JobID: old.JobID, RunID: old.RunID, Attempt: old.Attempt}
		return view, nil
	}
	r, _ := github.ConfirmReport(ctx, client, report.Action{ReportGrant: grant})
	if r.Status != report.Confirmed {
		view.Pending = &grant
		view.Result = &report.Result{Status: report.Uncertain, Reason: "no conclusive receipt yet, keep the reservation"}
		return view, nil
	}
	return c.recordReport(grant, receipt, r)
}
