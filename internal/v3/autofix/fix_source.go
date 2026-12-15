package autofix

import (
	"context"
	"errors"
	"os"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// FixSource holds a private copy only when a profile needs the original
// dependency inputs before claim. No worker receives this checkout.
type FixSource struct {
	dir    string
	source Checkout
	ref    remoteBranch
}

func (v Validator) CheckSource(ctx context.Context, root string, p v3.Pull) (FixSource, error) {
	var staged FixSource
	if !IsValidationProfile(v.Path) {
		id, err := ValidatorID(v.Path)
		if err != nil || id != v.ID {
			return staged, errors.New("validator changed since startup, inspect it before launch")
		}
		return staged, nil
	}
	profile, id, err := readProfile(v.Path, p.Repo)
	if err != nil || id != v.ID {
		return staged, errors.New("validator changed since startup, inspect it before launch")
	}
	if len(profile.dependencies.pins) != 0 {
		staged.ref = remoteBranch{p.Repo, p.Branch, p.Head}
		staged.dir, err = os.MkdirTemp(root, ".crq-inputs-")
		if err != nil {
			return FixSource{}, err
		}
		staged.source, err = Local(staged.dir, 1)
		if err == nil {
			err = staged.source.PrepareRemote(ctx, p)
		}
		if err != nil {
			return FixSource{}, errors.Join(err, staged.Close())
		}
	}
	if err := profile.probe(ctx, staged.source.Path); err != nil {
		return FixSource{}, errors.Join(err, staged.Close())
	}
	return staged, nil
}

// The writer rechecks the PR on claim. Use the inspected object only for
// the same managed branch and commit, in the actual receipt's new checkout.
func (s *FixSource) Prepare(ctx context.Context, c Checkout, p v3.Pull) error {
	if s.ref.repo == "" {
		return c.PrepareRemote(ctx, p)
	}
	if s.dir == "" || !ManagedBranch(p) || s.ref != (remoteBranch{p.Repo, p.Branch, p.Head}) {
		return errors.New("PR branch changed after dependency checks")
	}
	return errors.Join(c.Prepare(ctx, s.source.Path, p.Head), s.Close())
}

func (s *FixSource) Close() error {
	if s.dir == "" {
		return nil
	}
	if err := os.RemoveAll(s.dir); err != nil {
		return err
	}
	s.dir = ""
	return nil
}
