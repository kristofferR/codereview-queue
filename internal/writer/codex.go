package writer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

func (c coordinator) localLock() string {
	return filepath.Join(filepath.Dir(c.socket), fmt.Sprintf("proposal-%d.lock", c.owner.Receipt))
}

// Local execution belongs to this one process. Inspecting its receipt cannot
// resume a lost inference, reapply a patch or certify an unreported result.
func (c coordinator) inspectLocal(ctx context.Context, d v3.Decision, out io.Writer) error {
	if d.Work.Expired {
		if err := c.requireStopped(ctx); err != nil {
			return err
		}
		return fmt.Errorf("local worker exited without a result, inspect %s and use --abandon %d --reason TEXT", c.checkout.Path, c.owner.Receipt)
	}
	return printJSON(out, struct {
		v3.Decision
		Checkout string `json:"checkout"`
	}{d, c.checkout.Path})
}

func (c coordinator) runCodex(ctx context.Context, d v3.Decision, m autofix.Model, prompt string) (v3.Decision, error) {
	if d.Work == nil || !d.Work.MayStart || d.Work.Expired || d.Work.CancelRequested || d.Work.Runner != "codex" ||
		d.Work.Phase != "starting" || d.Work.ProjectID != "" || d.Work.ThreadID != "" || d.Pull.Target != c.owner.Target ||
		d.Unverified || d.AutofixHost != c.owner.Host {
		return v3.Decision{}, errors.New("proposal launch no longer authorized")
	}
	if err := autofix.CheckSources(d); err != nil {
		return v3.Decision{}, ended{v3.OutcomeOutdated, errors.Join(err, c.failed(ctx, autofix.Result{}))}
	}
	// Count the attempt before launching the child. A lost reply must never
	// cause a second attempt, even when the first child did not start.
	started, err := c.send(ctx, v3.WorkEvent{Action: "bind"})
	if err != nil && !serverAway(err) { // it was refused, so nothing runs
		return v3.Decision{}, ended{v3.OutcomeOutdated, err}
	}
	if err != nil {
		return v3.Decision{}, err
	}
	if !c.activeProposal(started) {
		return v3.Decision{}, errors.New("writer did not bind a live local worker")
	}
	return c.proposal(ctx, func(ctx context.Context) (autofix.Proposal, error) {
		return c.checkout.Propose(ctx, d, m, prompt)
	}, v3.WorkLease/6)
}

// A server that just restarted reads every pull request again. That stops no
// worker, because nothing is pushed before the read.
func (c coordinator) activeProposal(d v3.Decision) bool {
	w := d.Work
	return w != nil && w.Runner == "codex" && w.Phase == "running" && !w.CancelRequested && !w.Acknowledged && !w.Expired &&
		w.Receipt == c.owner.Receipt && w.Host == c.owner.Host && w.Target == c.owner.Target &&
		!d.Pull.Draft && d.Hold == "" && d.AutofixHost == w.Host && unchanged(d, w.Work)
}

func (c coordinator) proposal(ctx context.Context, get func(context.Context) (autofix.Proposal, error), interval time.Duration) (v3.Decision, error) {
	run, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	heard := time.Now()
	heartbeat := func() error {
		sent := time.Now()
		ping, done := context.WithTimeout(run, v3.WorkLease/5)
		defer done()
		current, err := c.send(ping, v3.WorkEvent{Action: "heartbeat"})
		switch {
		case err == nil && c.activeProposal(current):
			heard = sent
			return nil
		case err != nil && run.Err() == nil && serverAway(err) && time.Since(heard) < v3.WorkLease*3/4:
			return nil // the claim is still this one's, and nothing is pushed without the server
		case err != nil && serverAway(err):
			return ended{v3.OutcomeWorker, err}
		}
		return ended{v3.OutcomeOutdated, errors.Join(errors.New("lost authorization for the local worker"), err)}
	}
	done := make(chan error, 1)
	var edits autofix.Proposal
	go func() {
		var err error
		edits, err = get(run)
		done <- err
	}()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var err error
waiting:
	for {
		select {
		case <-run.Done():
			err = errors.Join(run.Err(), <-done)
			break waiting
		case <-tick.C:
			if err = heartbeat(); err != nil {
				cancel()
				err = errors.Join(err, <-done)
				break waiting
			}
		case err = <-done:
			break waiting
		}
	}
	if err == nil {
		err = heartbeat()
	}
	if err != nil && outcomeOf(err) == "" {
		err = ended{v3.OutcomeWorker, err}
	}
	if err == nil {
		if err = c.checkout.ApplyProposal(run, c.owner, edits); err != nil && outcomeOf(err) == "" {
			err = ended{v3.OutcomeUnusable, err}
		}
	}
	// Inspect only after the child has exited. Keep the receipt on a
	// disconnected writer or on any ambiguity about the local checkout.
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), v3.WorkLease/2)
	defer stop()
	result, inspectErr := c.checkout.Inspect(finish, c.owner.Head)
	if inspectErr != nil {
		return v3.Decision{}, errors.Join(err, inspectErr)
	}
	if err == nil && (result.Dirty || result.Commit == "") {
		err = ended{v3.OutcomeUnusable, errors.New("proposal did not produce a clean local commit")}
	}
	if err != nil {
		return v3.Decision{}, errors.Join(err, c.failed(finish, result))
	}
	d, err := c.send(finish, v3.WorkEvent{Action: "finished", Commit: result.Commit, Dirty: &result.Dirty})
	if err != nil && !serverAway(err) {
		// Somebody stopped it during the last local Git operation. If the
		// writer already recorded completion it rejects this event.
		return d, errors.Join(ended{v3.OutcomeOutdated, err}, c.failed(finish, result))
	}
	return d, err
}
