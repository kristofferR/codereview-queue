package autofix

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Propagate checks a writer-selected pair of tips and tests the resulting
// merge before requesting a single-use grant. Only the child ref is sent.
// The caller still has to confirm both tips with the writer after the push.
func Propagate(ctx context.Context, p v3.StackPlan, validator Validator, authorize func(context.Context, v3.StackGrant) (time.Time, error)) error {
	if authorize == nil || p.Repo != p.Parent.Repo || p.PR <= 0 || p.Parent.PR <= 0 || p.PR == p.Parent.PR ||
		!v3.ValidRepo(p.Repo) || !v3.AutomatedRunner(p.Runner) || !fullSHA.MatchString(p.Parent.Head) ||
		!fullSHA.MatchString(p.Base) || p.ParentReceipt == 0 || p.Host == "" || p.Stack == "" || p.StackBase == "" ||
		p.DefaultBranch == "" || p.ParentBranch == "" || p.ParentBranch == p.DefaultBranch || p.ParentBranch == p.StackBase ||
		p.Branch == p.DefaultBranch || p.Branch == p.StackBase {
		return errors.New("propagation requires a verified same-repository stack and a published parent receipt")
	}
	if !IsValidationProfile(validator.Path) {
		return errors.New("stack propagation requires an isolated validation profile")
	}
	_, id, err := readProfile(validator.Path, p.Repo)
	if err != nil {
		return err
	}
	if id != validator.ID {
		return errors.New("stack validator has changed, reload the approved profile")
	}
	dir, err := os.MkdirTemp("", "crq-propagate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := run(ctx, dir, nil, "git", "init", "--bare", "--template=", "-q", "objects.git"); err != nil {
		return err
	}
	dest := remoteBranch{p.Repo, p.Branch, p.Head}
	if err := dest.transfer(ctx, dir, p.ParentBranch, ""); err != nil {
		return err
	}
	tips, err := run(ctx, dir, nil, "git", "--git-dir=objects.git", "rev-parse", "refs/crq/base", "refs/crq/parent")
	if err != nil || tips != p.Head+"\n"+p.Parent.Head {
		return errors.New("fetched stack tips have moved, refresh the parent and child")
	}

	store := filepath.Join(dir, "objects.git")
	change := stackPatch{base: p.Base, tip: p.Parent.Head, merged: p.MergedHead}
	commit, err := change.build(ctx, store, p.Head)
	if err != nil {
		return err
	}
	// The disposable validation tree has no journal receipt of its own.
	// Use the initiating receipt for its local checkout name.
	w := v3.Work{Target: p.Target, Runner: "stack", Receipt: p.ParentReceipt, Commit: commit}
	grant := v3.StackGrant{StackPlan: p, Commit: commit, Validator: strings.TrimPrefix(id, validator.Path+":")}
	return validateAndSend(ctx, nil, store, dest, w, validator, func(ctx context.Context) (time.Time, error) {
		return authorize(ctx, grant)
	})
}
