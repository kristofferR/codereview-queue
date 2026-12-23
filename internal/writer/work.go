package writer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

// Keep review bodies inside the writer while screening possible launches.
func proposalSources(s *v3.State, d v3.Decision) error {
	return autofix.CheckSources(withEvidence(s, d))
}

func withEvidence(s *v3.State, d v3.Decision) v3.Decision {
	if d.FixEvidence = s.Jobs[d.Pull.Key()].FixEvidence(); d.FixEvidence == nil {
		d.FixEvidence = []v3.Review{}
	}
	return d
}

// Path scope is a launch precondition, not a journal policy. Older writers
// reject the extra field rather than silently ignoring the restriction.
type workRequest struct {
	v3.WorkEvent
	Coverage autofix.Coverage `json:"allowed_paths,omitzero"`
}

func checkCoverage(coverage autofix.Coverage, d v3.Decision, runner string) error {
	if !coverage.Scoped() {
		return nil
	}
	findings := d.Findings
	if runner == "codex" {
		if located, _, err := autofix.Sources(d); err == nil {
			findings = located
		}
	}
	for _, f := range findings {
		if !coverage.Allows(f.Path) {
			return errors.New("finding outside the validator's allowed_paths or missing a file location, manual review required")
		}
	}
	return nil
}

// Preparation and launch are two different operations. The source checkout
// may take a while to materialize. Revalidate after it is ready, through the
// same serialized and budgeted observer that serves signed hints.
func (c *control) work(ctx context.Context, req workRequest) (v3.Decision, error) {
	e := req.WorkEvent
	if req.Coverage.Scoped() && e.Action != "auto_claim" && e.Action != "auto_start" {
		return v3.Decision{}, errors.New("allowed_paths applies only to automatic claim and start")
	}
	// A local bind still precedes execution. A T3 bind records a thread
	// already launched and must remain possible after authorization changes.
	localBind := e.Action == "bind" && e.ThreadID == ""
	if e.Action == "claim" || e.Action == "auto_claim" || e.Action == "start" || e.Action == "auto_start" || localBind {
		var fenced bool
		c.store.Read(func(s *v3.State) { fenced = s.Live() })
		if fenced && (!c.agentEnabled(e.Repo) || e.Runner == "manual") {
			return v3.Decision{}, errors.New("this journal needs an active writer, use next for manual claims")
		}
	}
	if e.Action == "auto_claim" || e.Action == "auto_start" {
		if !c.agentEnabled(e.Repo) || e.Action == "auto_claim" && !v3.AutomatedRunner(e.Runner) {
			return v3.Decision{}, errors.New("automatic fixes need an active writer")
		}
		e.Action = strings.TrimPrefix(e.Action, "auto_")
	}
	launch := e.Action == "start" || localBind
	runner := e.Runner
	if launch || e.Action == "claim" && v3.AutomatedRunner(e.Runner) || e.Action == "begin_publish" || e.Action == "verify_publish" {
		allowed := false
		c.store.Read(func(s *v3.State) {
			allowed = s.FixesUnattended(e.Repo)
			if j := s.Jobs[e.Key()]; e.Action != "claim" && j != nil && j.Work != nil {
				runner = j.Work.Runner
			}
		})
		if c.intake == nil || !c.intake.Watches(e.Repo) || !allowed || e.Host == "" || e.Host != c.host || !v3.AutomatedRunner(runner) {
			return v3.Decision{}, errors.New("unattended fixing is off for this repository, or this is not the machine crq serve runs on")
		}
	}
	if e.Action == "verify_publish" || e.Action == "begin_publish" {
		if !c.agentEnabled(e.Repo) {
			return v3.Decision{}, errors.New("publishing needs an active writer")
		}
		verified, err := c.verifyStack(ctx, e.Target, true, nil)
		if err != nil {
			return v3.Decision{}, err
		}
		if e.Action == "begin_publish" {
			verified, err = c.commit(func(s *v3.State, now time.Time) (v3.Event, error) {
				if err := ctx.Err(); err != nil {
					return v3.Event{}, err
				}
				if verified != s.Seq {
					return v3.Event{}, errors.New("writer changed while verifying publication")
				}
				if runner == "codex" {
					current, err := s.Why(e.Repo, e.PR, now)
					if err != nil {
						return v3.Event{}, err
					}
					// An assigned thread can become outdated without moving or
					// changing its text. A resolved thread needs no location.
					if len(current.Findings) > 0 {
						if err := proposalSources(s, current); err != nil {
							return v3.Event{}, err
						}
					}
				}
				return v3.Event{Work: &e}, nil
			})
			if err != nil {
				return v3.Decision{}, err
			}
		}
		var d v3.Decision
		c.store.Read(func(s *v3.State) {
			if verified != s.Seq {
				err = errors.New("writer changed during publication, verify the receipt before continuing")
				return
			}
			d, err = s.VerifyPublish(e, time.Now().UTC())
			c.dispatchStatus(s, &d)
		})
		return d, err
	}
	if e.Action == "verify_cleanup" {
		if c.intake == nil || !c.intake.Watches(e.Repo) {
			return v3.Decision{}, errors.New("need a live GitHub read before removing a committed checkout")
		}
		if err := c.intake.Refresh(ctx, e.Repo, e.PR); err != nil {
			return v3.Decision{}, err
		}
		d, err := c.decision(ctx, e.Repo, e.PR, false)
		if err != nil {
			return v3.Decision{}, err
		}
		if d.Unverified || d.Work == nil || d.Work.Receipt != e.Receipt || d.Work.Target != e.Target || d.Work.Host != e.Host ||
			!d.Work.Acknowledged || !d.Work.Pushed || d.Work.Commit != d.Pull.Head {
			return v3.Decision{}, errors.New("saved commit is not the verified GitHub head, keeping checkout")
		}
		return d, nil
	}
	var verified uint64
	if launch {
		var err error
		c.store.Read(func(s *v3.State) {
			err = s.Check(v3.Event{At: time.Now().UTC(), Version: v3.JournalVersion, Work: &e})
		})
		if err != nil {
			return v3.Decision{}, err
		}
		verified, err = c.verifyStack(ctx, e.Target, true, nil)
		if err != nil {
			return v3.Decision{}, err
		}
	} else if e.Action == "claim" && c.active != nil {
		if err := c.active.check(ctx, e.Target, v3.AutomatedRunner(e.Runner)); err != nil {
			return v3.Decision{}, fmt.Errorf("check writer ownership: %w", err)
		}
	}
	var d v3.Decision
	var readErr error
	seq, err := c.commitAndRead(func(s *v3.State, now time.Time) (v3.Event, error) {
		if err := ctx.Err(); err != nil {
			return v3.Event{}, err
		}
		if launch && verified != s.Seq {
			return v3.Event{}, errors.New("stack or policy changed during verification")
		}
		if localBind && !s.Jobs[e.Key()].ProposalCurrent() {
			return v3.Event{}, errors.New("local worker assignment changed before execution")
		}
		proposal := runner == "codex" && (e.Action == "claim" || launch)
		if proposal || req.Coverage.Scoped() {
			current, err := s.Why(e.Repo, e.PR, now)
			if err != nil {
				return v3.Event{}, err
			}
			if err := checkCoverage(req.Coverage, withEvidence(s, current), runner); err != nil {
				return v3.Event{}, err
			}
			if proposal {
				if err := proposalSources(s, current); err != nil {
					return v3.Event{}, err
				}
			}
		}
		if e.Action == "claim" && v3.AutomatedRunner(e.Runner) && !e.Retry {
			current, err := s.Why(e.Repo, e.PR, now)
			if err != nil {
				return v3.Event{}, err
			}
			// The journal keeps to what cannot change with a later version. What
			// the reviewers wrote and this machine's own file count only here.
			if c.statusWith(s, &current, nil); current.Action == "fix" && current.AutofixBlocked != "" {
				return v3.Event{}, errors.New(current.AutofixBlocked)
			}
		}
		if j := s.Jobs[e.Key()]; e.Outcome != "" && j != nil && j.Work != nil && j.Work.CancelRequested {
			e.Outcome = "" // a person stopped it, whatever else happened
		}
		return v3.Event{Work: &e}, nil
	}, func(s *v3.State) {
		// The prompt and the publication assignment must describe the
		// same observation, even if another refresh is already waiting.
		d, readErr = s.Why(e.Repo, e.PR, s.Now)
		c.dispatchStatus(s, &d)
		if launch && d.Work != nil && d.Work.MayStart {
			d.FixEvidence = s.Jobs[d.Pull.Key()].FixEvidence()
		}
	})
	if err != nil {
		return v3.Decision{}, err
	}
	if readErr != nil {
		return v3.Decision{}, readErr
	}
	want := e.Receipt
	if e.Action == "claim" {
		want = seq
	}
	if d.Work == nil || d.Work.Receipt != want {
		return v3.Decision{}, errors.New("owner changed after the event was recorded, check status")
	}
	return d, nil
}
