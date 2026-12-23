package writer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

// Only receipts claimed by this fixer may be resumed automatically. Keep a
// permanent per-head record even after the writer moves on to another head.
type fixerReceipt struct {
	Target    v3.Target
	Host      string
	Receipt   uint64
	Validator string
	Runner    string `json:",omitempty"`
}

func (f fixer) markerPath(t v3.Target) string {
	return filepath.Join(f.dir, fmt.Sprintf("fixer-%x", sha256.Sum256([]byte(t.Key()+"\x00"+t.Head))))
}

func (f fixer) marker(w v3.Work) (*fixerReceipt, error) {
	m, err := f.readMarker(w.Target)
	if err != nil || m == nil || m.Host != w.Host || m.Receipt != w.Receipt {
		return nil, err
	}
	if m.Runner == "" {
		m.Runner = "t3"
	}
	if m.Runner != w.Runner || m.Runner != f.Runner() {
		return nil, errors.New("automatic receipt runner changed, inspect the original configuration")
	}
	return m, nil
}

func (f fixer) readMarker(target v3.Target) (*fixerReceipt, error) {
	var m fixerReceipt
	if present, err := fixRecord(f.markerPath(target), &m); !present || err != nil {
		return nil, err
	}
	if m.Target != target || m.Host == "" || m.Receipt == 0 {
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
	p := d.Pull
	return d.Work != nil && !d.Work.Acknowledged && !d.Work.CancelRequested && d.Work.Host == w.Host && d.Work.Receipt == w.Receipt &&
		v3.AutomatedRunner(w.Runner) && d.Work.Runner == w.Runner &&
		d.AutofixHost == w.Host && d.PolicyRevision == w.PolicyRevision && p.Target == w.Target &&
		p.Stack == w.Stack && p.Branch == w.Branch && p.BaseHead == w.BaseHead && p.BaseBranch == w.BaseBranch && eligibleFix(d)
}

func resumeProblem(w v3.Work) error {
	if w.Phase == "claimed" {
		return errors.New("claim interrupted before launch, inspect and cancel it before manual retry")
	}
	if w.Runner == "codex" && w.Phase != "finished" {
		return errors.New("local worker interrupted, inspect the original receipt before recovery")
	}
	return nil
}

func (f fixer) process(ctx context.Context, d v3.Decision, r *fixResult) error {
	c := coordinator{socket: filepath.Join(f.dir, "control.sock"), automatic: true}
	launch := d.Work == nil || d.Work.Acknowledged
	var source autofix.FixSource
	var err error
	if launch {
		if err := checkCoverage(f.coverage, d); err != nil {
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
		d, err = c.send(ctx, v3.WorkEvent{Action: "claim", Target: d.Pull.Target, Host: f.host, Runner: f.Runner()})
		if err != nil {
			return err
		}
		r.Receipt, r.Phase = d.Work.Receipt, d.Work.Phase
		if d.Work.Phase != "claimed" || d.Work.Receipt == 0 || d.Work.Attempts != 0 || d.Work.Runner != f.Runner() ||
			d.PolicyRevision != revision || !sameFix(d, d.Work.Work) {
			return errors.New("claim changed or no longer eligible, inspect the receipt before starting")
		}
		if err := reserveFix(f.markerPath(d.Work.Target), fixerReceipt{d.Work.Target, f.host, d.Work.Receipt, validator.ID, f.Runner()}); err != nil {
			return fmt.Errorf("cannot record this attempt, reconcile the claim: %w", err)
		}
	} else if err := resumeProblem(d.Work.Work); err != nil {
		return err
	}
	if d.Work.Runner != f.Runner() {
		return errors.New("resume the original runner on the owning host")
	}
	c.owner = d.Work.Work
	r.Receipt, r.Phase = c.owner.Receipt, c.owner.Phase
	c.checkout, err = autofix.Local(f.dir, c.owner.Receipt)
	if err != nil {
		return err
	}
	if launch {
		p := d.Pull
		var instructions string
		if c.owner.Runner == "t3" {
			instructions = "Leave a clean local commit on the assigned head after testing. If a finding is disputed or you need input, ask in this thread."
		}
		d, err = c.launch(ctx, func(ctx context.Context) error { return source.Prepare(ctx, c.checkout, p) }, f.model, instructions)
	} else if c.owner.Phase == "starting" {
		id, recoverErr := c.checkout.Recover(ctx, c.owner)
		if recoverErr != nil {
			return fmt.Errorf("launch unconfirmed, keep the receipt for recovery: %w", recoverErr)
		}
		d, err = c.send(ctx, v3.WorkEvent{Action: "bind", ThreadID: id})
	}
	if err != nil {
		r.Phase = "needs_recovery"
		return fmt.Errorf("inspect this receipt and recover any existing worker before retrying: %w", err)
	}
	switch d.Work.Phase {
	case "running", "question", "draining", "recovery":
		r.Phase = d.Work.Phase
		d, err = c.follow(ctx, d)
		if err != nil {
			return err
		}
	}
	c.owner = d.Work.Work
	r.Phase, r.Next = c.owner.Phase, d.Work.Next
	if c.owner.Phase == "failed" {
		return errors.New("fix failed, inspect the retained receipt before any manual retry")
	}
	if c.owner.Phase != "finished" || f.validator == "" {
		return nil
	}
	return f.publish(ctx, c, d, r)
}

func (f fixer) publish(ctx context.Context, c coordinator, d v3.Decision, r *fixResult) error {
	w := c.owner
	m, err := f.marker(w)
	if err != nil || m == nil || m.Validator == "" || m.Validator != f.validatorID || w.Dirty || w.Commit == "" || w.CancelRequested || w.Acknowledged {
		return errors.Join(err, errors.New("retaining result for manual inspection"))
	}
	path := f.markerPath(w.Target)
	// A spent validation or an ambiguous push cannot trigger another push.
	// Only a positive validation and authorization can lead to automatic ack.
	if w.PublishUntil.IsZero() {
		if w.Pushed {
			return errors.New("no automatic grant for this publication, inspect the receipt")
		}
		if !sameFix(d, w) {
			return errors.New("ownership, PR or policy changed, retaining the local commit")
		}
		id, err := autofix.ValidatorID(f.validator)
		if err != nil || id != m.Validator {
			return errors.New("validator changed since launch, retaining the local commit")
		}
		if err := reserveFix(path+".publish", w.Commit); err != nil {
			return fmt.Errorf("cannot reserve publication, check for an earlier attempt: %w", err)
		}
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
			current, err := c.send(ctx, v3.WorkEvent{Action: "begin_publish", Commit: w.Commit})
			if err != nil {
				return time.Time{}, err
			}
			if !sameFix(current, w) || current.Work.Commit != w.Commit || current.Work.Pushed ||
				current.Work.Phase != "finished" || current.Work.Dirty {
				return time.Time{}, errors.New("writer did not confirm ownership of this commit")
			}
			return current.Work.PublishUntil, nil
		})
		if err != nil {
			return err
		}
	} else if !w.Pushed {
		if err := reserveFix(path+".rechecked", w.Commit); err != nil {
			return fmt.Errorf("cannot reserve a publication check: %w", err)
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
	r.Phase, r.Next = "published", ""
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
