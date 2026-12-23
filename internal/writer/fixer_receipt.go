package writer

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

// fixerReceipt is this machine's own record of a claim. Only a claim that has
// one is resumed or settled without a person.
type fixerReceipt struct {
	Target    v3.Target
	Host      string
	Receipt   uint64
	Validator string
	Runner    string
}

func (f fixer) markerPath(receipt uint64) string {
	return filepath.Join(f.dir, fmt.Sprintf("fixer-%d", receipt))
}

// marker is nil for a claim that somebody else made.
func (f fixer) marker(w v3.Work) (*fixerReceipt, error) {
	var m fixerReceipt
	if present, err := fixRecord(f.markerPath(w.Receipt), &m); !present || err != nil {
		return nil, err
	}
	if m.Target != w.Target || m.Host != w.Host || m.Receipt != w.Receipt || m.Runner != w.Runner {
		return nil, errors.New("inconsistent automatic fix record, reconcile the original receipt")
	}
	return &m, nil
}

func fixRecord(path string, dst any) (bool, error) { return privateRecord(path, 64<<10, dst) }

func privateRecord(path string, limit int64, dst any) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > limit {
		return false, errors.New("expected a private regular fix record")
	}
	if dst != nil {
		b, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		if json.Unmarshal(b, dst) != nil {
			return false, errors.New("incomplete automatic fix record, reconcile the original receipt")
		}
	}
	return true, nil
}

// Never truncate an earlier attempt, including a partial record after a
// crash. Missing acknowledgement is a recovery case, not permission to retry.
func reserveFix(path string, value any) error {
	file, err := os.OpenFile(path, os.O_EXCL|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(file).Encode(value)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func sameFix(d v3.Decision, w v3.Work) bool {
	return d.Work != nil && !d.Work.Acknowledged && !d.Work.CancelRequested && d.Work.Host == w.Host && d.Work.Receipt == w.Receipt &&
		v3.AutomatedRunner(w.Runner) && d.Work.Runner == w.Runner &&
		d.AutofixHost == w.Host && unchanged(d, w) && eligibleFix(d)
}

// unchanged reports that the pull request and its rules are still those that w
// was claimed for.
func unchanged(d v3.Decision, w v3.Work) bool {
	p := d.Pull
	return !p.Closed && p.Target == w.Target && d.PolicyRevision == w.PolicyRevision && p.Stack == w.Stack &&
		p.Branch == w.Branch && p.BaseHead == w.BaseHead && p.BaseBranch == w.BaseBranch
}

// process works on one pull request until its fix is published, waits for
// somebody, or is over. A fix that is over without a push is settled, so the
// next try or a person can go on. What this cannot settle, a later scan does.
func (f fixer) process(ctx context.Context, d v3.Decision, r *fixResult) error {
	c := coordinator{socket: filepath.Join(f.dir, "control.sock"), automatic: true}
	var err error
	over := false
	if d.Work != nil && !d.Work.Acknowledged {
		c.owner = d.Work.Work
		if c.checkout, err = autofix.Local(f.dir, c.owner.Receipt); err != nil {
			return err
		}
		if _, over, err = f.over(d); err != nil {
			return err
		}
	}
	if over {
		c.checkout.Log = f.log(c.owner.Receipt)
	} else {
		err = f.attempt(ctx, &c, d, r)
	}
	defer func() { c.checkout.Log.Close() }()
	if c.owner.Receipt == 0 || r.Phase == published {
		return err
	}
	// Also when the fixer is asked to stop. Its own worker has ended by then.
	last, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	outcome := outcomeOf(err)
	if ctx.Err() != nil && outcome != "" && outcome != v3.OutcomeKept && outcome != v3.OutcomeNothing {
		outcome = v3.OutcomeRestarted // it failed because it was stopped
	}
	return errors.Join(err, f.settle(last, c, outcome, err, r))
}

// log is nil if it cannot be written. A fix does not depend on it.
func (f fixer) log(receipt uint64) *autofix.Log {
	log, err := autofix.OpenLog(f.dir, receipt)
	if err != nil {
		return nil
	}
	return log
}

// over reports a claim that came to its end without a push, though nobody has
// settled it, and what became of it. What a fixer did not live to say counts
// once its claim has run out.
func (f fixer) over(d v3.Decision) (string, bool, error) {
	w := d.Work
	m, err := f.marker(w.Work)
	if m == nil || err != nil {
		return "", false, err
	}
	path := f.markerPath(w.Receipt)
	switch {
	case w.Pushed: // and nobody can confirm it any more
		return "", w.CancelRequested || !d.Unverified && d.Pull.Head != w.Commit, nil
	case !w.PublishUntil.IsZero():
		return "", false, nil // only a new look at GitHub tells, see publish
	case w.CancelRequested && w.Terminal():
		return "", true, nil
	case w.Phase == "failed":
		return cmp.Or(w.Outcome, v3.OutcomeWorker), true, nil
	case w.Phase == "canceled": // in T3, where it can go on
		return "", false, nil
	case w.Phase != "finished":
		return v3.OutcomeRestarted, w.Expired && (w.Runner == "codex" || w.Phase == "claimed"), nil
	case w.Commit == "" && !w.Dirty:
		return v3.OutcomeNothing, true, nil
	case w.Dirty:
		return v3.OutcomeUnusable, true, nil
	case !f.pushes(d):
		return v3.OutcomeKept, true, nil
	case !d.Unverified && !unchanged(d, w.Work):
		return v3.OutcomeOutdated, true, nil
	}
	spent, err := fixRecord(path+".publish", nil)
	return v3.OutcomeRestarted, spent || m.Validator != f.validatorID, err
}

// due reports a claim that this fixer can go on with now.
func (f fixer) due(d v3.Decision) (bool, error) {
	if _, over, err := f.over(d); over || err != nil {
		return over, err
	}
	m, err := f.marker(d.Work.Work)
	if m == nil || err != nil || d.Work.Runner != f.Runner() {
		return false, err
	}
	switch d.Work.Phase {
	case "finished":
		return f.canReconcile(d, *m)
	case "claimed", "failed", "canceled":
		return false, nil
	}
	return d.Work.Runner == "t3", nil // a local worker ended with its fixer
}

// settle ends a claim that is over. It never does while a worker may still run
// or a push may still arrive, and the writer checks that too. Without an outcome
// it was stopped by a person, or its push was seen but is not the latest any more.
func (f fixer) settle(ctx context.Context, c coordinator, outcome string, cause error, r *fixResult) error {
	d, err := c.read(ctx, "why", c.owner.Repo, strconv.Itoa(c.owner.PR))
	if err != nil || d.Work == nil || d.Work.Receipt != c.owner.Receipt || d.Work.Acknowledged || time.Now().Before(d.Work.PublishUntil) {
		return err
	}
	if outcome == "" || d.Work.Pushed {
		over := false
		if outcome, over, err = f.over(d); err != nil || !over {
			return err
		}
	}
	c.owner = d.Work.Work
	if err := c.requireStopped(ctx); err != nil {
		return err
	}
	if c.owner.CancelRequested {
		outcome = "" // a person stopped it
	}
	if !c.owner.Terminal() {
		e := v3.WorkEvent{Action: "failed", Outcome: outcome}
		if left, err := c.checkout.Inspect(ctx, c.owner.Head); err == nil {
			e.Commit, e.Dirty = left.Commit, &left.Dirty
		}
		if c.owner.Runner == "t3" && c.owner.Phase != "claimed" && c.owner.ThreadID == "" {
			e = v3.WorkEvent{Action: "abandon", Outcome: outcome, Reason: "T3 has no thread for it"}
		}
		if d, err = c.send(ctx, e); err != nil {
			return err
		}
	}
	if d, err = c.send(ctx, v3.WorkEvent{Action: "ack", Outcome: outcome, Reason: "settled by the fixer"}); err != nil {
		return err
	}
	r.Receipt, r.Phase, r.Next = c.owner.Receipt, cmp.Or(outcome, "canceled"), ""
	text := cmp.Or(v3.OutcomeText(outcome), "Somebody stopped it.")
	if d.Work.Pushed {
		r.Phase, text = published, "GitHub has it."
	}
	c.checkout.Log.Say("%s", text)
	if cause != nil {
		c.checkout.Log.Show(cause.Error())
	}
	f.logDone(c.owner.Receipt, fixEnd{r.Phase, !d.Work.Pushed && (d.Work.Commit != "" || d.Work.Dirty)})
	if w := d.Work.Work; w.Commit == "" && !w.Dirty {
		_ = c.checkout.Cleanup(ctx, w) // it keeps whatever is left in there
	}
	return nil
}

func (f fixer) attempt(ctx context.Context, c *coordinator, d v3.Decision, r *fixResult) error {
	launch := d.Work == nil || d.Work.Acknowledged
	var source autofix.FixSource
	var err error
	model := f.model
	if launch {
		if err := checkCoverage(f.coverage, d, f.Runner()); err != nil {
			return err
		}
		if model, err = f.choose(d); err != nil {
			return err
		}
		validator := autofix.Validator{Path: f.validator, ID: f.validatorID}
		source, err = validator.CheckSource(ctx, f.dir, d.Pull)
		if err != nil {
			if errors.Is(err, autofix.ErrDependencyInputs) {
				r.Phase, r.skippedHead = "manual_review", d.Pull.Head
			}
			return err
		}
		defer source.Close()
		c.coverage = f.coverage
		revision := d.PolicyRevision
		d, err = c.send(ctx, claim(d.Pull.Target, f.host, f.Runner(), model))
		if err != nil {
			return err
		}
		c.owner = d.Work.Work
		r.Receipt, r.Phase = c.owner.Receipt, c.owner.Phase
		if c.checkout, err = autofix.Local(f.dir, c.owner.Receipt); err != nil {
			return err
		}
		if err := reserveFix(f.markerPath(c.owner.Receipt), fixerReceipt{c.owner.Target, f.host, c.owner.Receipt, validator.ID, f.Runner()}); err != nil {
			return ended{v3.OutcomeSetup, fmt.Errorf("cannot record this attempt: %w", err)}
		}
		if now, err := f.choose(d); err != nil || now != model || c.owner.Phase != "claimed" || c.owner.Runner != f.Runner() ||
			d.PolicyRevision != revision || !sameFix(d, c.owner) {
			return ended{v3.OutcomeOutdated, errors.New("the pull request or its settings changed with the claim")}
		}
		c.checkout.Log = f.log(c.owner.Receipt)
		c.checkout.Log.Say("Fixing %s at %.10s with %s. This is try %d of %d.", c.owner.Key(), c.owner.Head,
			strings.TrimSuffix(model.Name+", "+model.Effort, ", "), d.FixPlan.Tries, d.FixPlan.Attempts)
		p := d.Pull
		instructions := f.instructions
		if c.owner.Runner == "t3" {
			instructions = strings.TrimSpace("Leave a clean local commit on the assigned head after testing. If a finding is disputed or you need input, ask in this thread.\n" + instructions)
		}
		d, err = c.launch(ctx, func(ctx context.Context) error { return source.Prepare(ctx, c.checkout, p) }, model, instructions)
	} else if r.Receipt, r.Phase, c.checkout.Log = c.owner.Receipt, c.owner.Phase, f.log(c.owner.Receipt); c.owner.Phase == "starting" {
		id, recoverErr := c.checkout.Recover(ctx, c.owner)
		if errors.Is(recoverErr, autofix.ErrNoThread) && d.Work.Expired {
			return ended{v3.OutcomeSetup, recoverErr}
		}
		if recoverErr != nil {
			return fmt.Errorf("launch unconfirmed, keep the receipt for recovery: %w", recoverErr)
		}
		d, err = c.send(ctx, v3.WorkEvent{Action: "bind", ThreadID: id})
	}
	if err != nil {
		r.Phase = "needs_recovery"
		return fmt.Errorf("receipt %d: %w", c.owner.Receipt, err)
	}
	switch d.Work.Phase {
	case "running", "question", "draining", "recovery":
		if c.owner.ThreadID == "" {
			c.checkout.Log.Say("It works in the T3 thread %s.", d.Work.ThreadID)
		}
		was := d.Work.Phase
		r.Phase = was
		d, err = c.follow(ctx, d)
		if err != nil {
			return err
		}
		if d.Work.Phase != was {
			switch d.Work.Phase {
			case "question":
				c.checkout.Log.Say("It asks something in T3, and waits for the answer.")
			case "recovery":
				c.checkout.Log.Say("Its run failed, but T3 may go on with it.")
			case "draining":
				c.checkout.Log.Say("It is done, but something still runs in its checkout.")
			}
		}
	}
	c.owner = d.Work.Work
	r.Phase, r.Next = c.owner.Phase, d.Work.Next
	if c.owner.Phase != "finished" || c.owner.Commit == "" || c.owner.Dirty || !f.pushes(d) && c.owner.PublishUntil.IsZero() {
		return nil
	}
	return f.publish(ctx, *c, d, r)
}

// claim names the model, if it is one that the journal can name.
func claim(t v3.Target, host, runner string, m autofix.Model) v3.WorkEvent {
	e := v3.WorkEvent{Action: "claim", Target: t, Host: host, Runner: runner}
	if v3.ValidModel(m.Name) {
		e.Model, e.Effort = m.Name, m.Effort
	}
	return e
}

func (f fixer) publish(ctx context.Context, c coordinator, d v3.Decision, r *fixResult) error {
	w := c.owner
	m, err := f.marker(w)
	if err != nil || m == nil || m.Validator == "" || m.Validator != f.validatorID || w.Dirty || w.Commit == "" || w.CancelRequested && w.PublishUntil.IsZero() || w.Acknowledged {
		return errors.Join(err, errors.New("retaining result for manual inspection"))
	}
	path := f.markerPath(w.Receipt)
	// A spent validation or an ambiguous push cannot trigger another push.
	// Only a positive validation and authorization can lead to automatic ack.
	if w.PublishUntil.IsZero() {
		if w.Pushed {
			return errors.New("no automatic grant for this publication, inspect the receipt")
		}
		if !sameFix(d, w) {
			return errors.New("the pull request changed or cannot be fixed right now, keeping the local commit")
		}
		id, err := autofix.ValidatorID(f.validator)
		if err != nil || id != m.Validator {
			return ended{v3.OutcomeRestarted, errors.New("the validator changed since the fix began")}
		}
		if err := reserveFix(path+".publish", w.Commit); err != nil {
			return fmt.Errorf("cannot reserve publication, check for an earlier attempt: %w", err)
		}
		c.checkout.Log.Say("It made the commit %.10s.", w.Commit)
		asked, granted := false, false
		err = c.checkout.Publish(ctx, d.Pull, w, autofix.Validator{Path: f.validator, ID: m.Validator}, func(ctx context.Context) (time.Time, error) {
			id, err := autofix.ValidatorID(f.validator)
			if err != nil || id != m.Validator {
				return time.Time{}, errors.New("validator changed during verification")
			}
			if err := c.confirmFinished(ctx); err != nil {
				return time.Time{}, err
			}
			if err := reserveFix(path+".validated", w.Commit); err != nil {
				return time.Time{}, err
			}
			asked = true
			c.checked = f.validator == autofix.OnGitHub
			current, err := c.send(ctx, v3.WorkEvent{Action: "begin_publish", Commit: w.Commit})
			if err != nil {
				return time.Time{}, err
			}
			if !sameFix(current, w) || current.Work.Commit != w.Commit || current.Work.Pushed ||
				current.Work.Phase != "finished" || current.Work.Dirty {
				return time.Time{}, errors.New("writer did not confirm ownership of this commit")
			}
			granted = true
			return current.Work.PublishUntil, nil
		})
		switch {
		case err != nil && !asked && outcomeOf(err) == "":
			return ended{v3.OutcomeChecks, err}
		case err != nil && asked && !granted && !serverAway(err):
			return ended{v3.OutcomeOutdated, err}
		case err != nil: // also a push whose answer was lost
			c.checkout.Log.Say("Nobody confirmed the push. crq asks GitHub, and never pushes it again.")
			return err
		}
	} else if !w.Pushed || w.CancelRequested {
		// A push that nobody confirmed. It can still arrive until its grant ends,
		// so only a look at GitHub that began after that says it did not.
		late := time.Now().After(w.PublishUntil)
		current, err := c.read(ctx, "refresh", w.Repo, strconv.Itoa(w.PR))
		switch {
		case err != nil:
			return fmt.Errorf("cannot ask GitHub about the push yet: %w", err)
		case current.Work == nil || current.Work.Receipt != w.Receipt || current.Unverified:
			return errors.New("publication unconfirmed, retaining the receipt and checkout")
		case current.Work.Pushed && current.Work.CancelRequested:
			return nil // it was too late to stop it, so there is only the claim to settle
		case !current.Work.Pushed && !late:
			return errors.New("GitHub does not have the push yet")
		case !current.Work.Pushed && current.Pull.Head != w.Head:
			return ended{v3.OutcomeOutdated, errors.New("somebody else pushed meanwhile")}
		case !current.Work.Pushed:
			return ended{v3.OutcomeKept, errors.New("GitHub does not have the push")}
		}
	}
	var validated string
	if ok, err := fixRecord(path+".validated", &validated); err != nil || !ok || validated != w.Commit {
		return errors.New("no validated publication for this commit, retaining the receipt")
	}
	current, err := c.send(ctx, v3.WorkEvent{Action: "verify_publish", Commit: w.Commit})
	if err != nil {
		return err
	}
	if current.Unverified || !current.Work.Pushed || current.Work.PublishUntil.IsZero() || current.Pull.Head != w.Commit || current.Work.Commit != w.Commit ||
		current.Work.CancelRequested || current.Work.Dirty || current.Work.Phase != "finished" {
		return errors.New("publication unconfirmed, retaining the receipt and checkout")
	}
	if err := c.confirmFinished(ctx); err != nil {
		return err
	}
	if err := c.checkout.VerifyResult(ctx, w); err != nil {
		return err
	}
	ack, err := c.send(ctx, v3.WorkEvent{Action: "ack"})
	if err != nil {
		return err
	}
	c.owner = ack.Work.Work
	r.Phase, r.Next = published, ""
	c.checkout.Log.Say("GitHub has it.")
	f.logDone(c.owner.Receipt, fixEnd{Outcome: published})
	return c.cleanup(ctx)
}

func (c coordinator) confirmFinished(ctx context.Context) error {
	if c.owner.Runner == "codex" && c.owner.Phase == "finished" {
		return c.requireStopped(ctx)
	}
	if phase, err := c.checkout.Progress(ctx, c.owner); err != nil || phase != "finished" {
		return errors.New("worker no longer confirmed finished, keeping receipt")
	}
	return nil
}
