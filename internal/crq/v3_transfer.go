package crq

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/state"
)

// A transfer changes every enrollment and, if necessary, the account slot
// in one compare-and-swap. The same operation on a private copy is the
// preflight. A heartbeat on another repository need not abort a transfer.
type V3Transfer struct {
	ID       string
	Repos    []string
	Previous map[string]RepoEnrollment
	Metered  bool
}

func (t V3Transfer) validate() error {
	if !state.ValidV3FenceID(t.ID) || len(t.Repos) == 0 || !slices.IsSorted(t.Repos) {
		return errors.New("expected a rollout ID and sorted non-empty repository list")
	}
	for i, repo := range t.Repos {
		if repo != NormalizeRepo(repo) || checkRepoShape(repo) != nil || i > 0 && t.Repos[i-1] == repo {
			return errors.New("expected unique canonical owner/repo names")
		}
		if e, ok := t.Previous[repo]; ok && !e.Enabled {
			return fmt.Errorf("%s was disabled before the transfer", repo)
		}
	}
	return nil
}

func (s *Service) PrepareV3(st *State, t V3Transfer, now time.Time) error {
	if err := t.validate(); err != nil {
		return err
	}
	var metered bool
	for _, repo := range t.Repos {
		rec, known := st.Enrollment(repo)
		old, wasKnown := t.Previous[repo]
		if !s.EnrollmentIn(*st, repo).Enabled || known != wasKnown || !reflect.DeepEqual(rec, old) {
			return fmt.Errorf("%s is disabled or its saved enrollment changed", repo)
		}
		if _, ok := s.ConfigIn(*st, repo).Primary(); ok {
			metered = true
		}
		if err := CheckV3FenceReady(*st, repo, now); err != nil {
			return err
		}
	}
	if metered != t.Metered {
		return fmt.Errorf("the selected scope requires --metered=%t", metered)
	}
	for _, repo := range t.Repos {
		rec, _ := st.Enrollment(repo)
		rec.Enabled, rec.Reason, rec.By, rec.UpdatedAt = false, state.V3FencePrefix+t.ID, s.cfg.Host, &now
		st.SetEnrollment(repo, rec)
	}
	if t.Metered {
		return reservePrimary(st, t.ID, slices.Clone(t.Repos), now)
	}
	return nil
}

func (s *Service) TakeV3(ctx context.Context, t V3Transfer) (State, error) {
	if s.cfg.DryRun {
		return State{}, errors.New("takeover requires a live writer")
	}
	return s.store.Update(ctx, func(st *State) error {
		return s.PrepareV3(st, t, s.clock().UTC())
	})
}

// RestoreV2 runs the journal projection against the same revision that
// clears the grant. No v2 dispatcher can race the restoration of receipts.
func (s *Service) RestoreV2(ctx context.Context, t V3Transfer, epoch int64, usage V3PrimaryUsage, preview bool, transfer func(*State, time.Time) error) (State, error) {
	if s.cfg.DryRun || transfer == nil || t.Metered != (epoch > 0) {
		return State{}, errors.New("invalid v2 restoration request")
	}
	if err := t.validate(); err != nil {
		return State{}, err
	}
	restore := func(st *State) error {
		now := s.clock().UTC()
		for _, repo := range t.Repos {
			if err := CheckV3Fence(*st, repo, t.ID, now); err != nil {
				return err
			}
		}
		if t.Metered {
			if !slices.Equal(t.Repos, st.V3PrimaryRepos) {
				return errors.New("account scope changed before restoration")
			}
			if err := releasePrimary(st, t.ID, epoch, usage, now); err != nil {
				return err
			}
		} else if st.V3PrimaryOwner == t.ID {
			return errors.New("a metered grant cannot be returned without its usage")
		}
		if err := transfer(st, now); err != nil {
			return err
		}
		for _, repo := range t.Repos {
			if rec, known := t.Previous[repo]; known {
				st.SetEnrollment(repo, rec)
			} else {
				st.ClearEnrollment(repo)
			}
		}
		return nil
	}
	if preview {
		st, _, err := s.store.Load(ctx)
		if err != nil {
			return State{}, err
		}
		if err := restore(&st); err != nil {
			return State{}, err
		}
		return st, nil
	}
	return s.store.Update(ctx, restore)
}
