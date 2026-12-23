package writer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type stackAttempt struct {
	Plan      v3.StackPlan `json:"plan"`
	Validator string       `json:"validator"`
}

func (f fixer) stackMarker(p v3.StackPlan) string {
	of := sha256.Sum256([]byte(p.Target.Key() + "\x00" + p.Target.Head))
	return filepath.Join(f.dir, fmt.Sprintf("fixer-%x.stack.%d", of, p.ParentReceipt))
}

func (f fixer) ownsStack(p v3.StackPlan, t v3.Target) bool {
	return f.propagate && p.Target == t && p.Repo == f.repo && p.Parent.Repo == f.repo && f.prs[t.PR] && f.prs[p.Parent.PR] &&
		p.Host == f.host && p.Runner == f.Runner() && f.validatorID != "" && autofix.IsValidationProfile(f.validator)
}

func (f fixer) canConfirmStack(d v3.Decision) bool {
	p, w := d.Pull, d.Work
	if w == nil || w.Propagation == nil || !w.Pushed || w.Acknowledged || w.Runner != "stack" || w.Commit != p.Head || w.Key() != p.Key() ||
		w.PolicyRevision != d.PolicyRevision || d.Unverified || p.BaseHead != w.BaseHead || p.BaseBranch != w.BaseBranch || p.Branch != w.Branch || p.Stack != w.Stack ||
		!f.ownsStack(w.Propagation.StackPlan, w.Target) {
		return false
	}
	path := f.stackMarker(w.Propagation.StackPlan)
	var saved stackAttempt
	if ok, err := fixRecord(path, &saved); err != nil || !ok || saved.Plan != w.Propagation.StackPlan || saved.Validator != f.validatorID {
		return false
	}
	// Never keep taking the first slot for a receipt the writer rejected.
	spent, err := fixRecord(path+".recheck", nil)
	return err == nil && !spent
}

// The fleet owns its per-repository lock throughout this operation. A local
// attempt marker bounds validation. The durable grant bounds actual pushes.
func (f fixer) updateStack(ctx context.Context, d v3.Decision, r *fixResult) error {
	q := stackRequest{Repo: f.repo, PR: d.Pull.PR}
	var sendErr error
	if w := d.Work; w != nil && !w.Acknowledged {
		if !f.canConfirmStack(d) {
			return errors.New("inspect the original stack grant before recovery")
		}
		r.Receipt = w.Receipt
		q.Confirm = w.Propagation.Digest()
		if err := reserveFix(f.stackMarker(w.Propagation.StackPlan)+".recheck", q.Confirm); err != nil {
			return err
		}
	} else {
		p := d.StackPlan
		if p == nil || !f.ownsStack(*p, d.Pull.Target) || p.PolicyRevision != d.PolicyRevision {
			return errors.New("stack is outside this fixer's configured scope")
		}
		id, err := autofix.ValidateForRepo(f.validator, f.repo)
		if err != nil || id != f.validatorID {
			return errors.New("stack validator unavailable or changed, inspect the configured profile")
		}
		if err := reserveFix(f.stackMarker(*p), stackAttempt{Plan: *p, Validator: id}); err != nil {
			return fmt.Errorf("check for prior stack validation: %w", err)
		}
		r.Phase = "manual_review"
		sendErr = autofix.Propagate(ctx, *p, autofix.Validator{Path: f.validator, ID: id}, func(ctx context.Context, grant v3.StackGrant) (time.Time, error) {
			approve := q
			approve.Publish = &grant
			v, err := approve.call(ctx, f.dir)
			if err != nil {
				return time.Time{}, err
			}
			r.Receipt, q.Confirm = v.Receipt, v.Digest
			return v.Until, nil
		})
		if q.Confirm == "" {
			return sendErr
		}
	}
	// An interrupted Git response is not a reason to push again. The
	// writer must verify the exact remote pair even after reported success.
	r.Phase = "needs_recovery"
	r.Next = fmt.Sprintf("crq propagate %s %d --confirm %s", f.repo, r.PR, q.Confirm)
	out, err := q.call(ctx, f.dir)
	if err != nil || out.Receipt != r.Receipt {
		return errors.Join(sendErr, err, errors.New("stack publication unconfirmed, inspect the original grant"))
	}
	r.Phase, r.Next = "propagated", ""
	return nil
}
