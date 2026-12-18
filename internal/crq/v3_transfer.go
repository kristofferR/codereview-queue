package crq

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/state"
)

// A transfer changes every enrollment and, if necessary, the account slot
// in one compare-and-swap. The same operation on a private copy is the
// preflight. A heartbeat on another repository need not abort a transfer.
type V3Transfer struct {
	ID            string
	Repos         []string
	Previous      map[string]RepoEnrollment
	Metered       bool
	SharedPrimary bool
	NewRepos      []string
	CarryQueue    bool
}

func (t V3Transfer) validate() error {
	if !state.ValidV3FenceID(t.ID) || len(t.Repos) == 0 || !slices.IsSorted(t.Repos) {
		return errors.New("expected a rollout ID and sorted non-empty repository list")
	}
	if t.Metered && t.SharedPrimary {
		return errors.New("choose either permanent or per-command primary ownership")
	}
	for i, repo := range t.NewRepos {
		if _, known := t.Previous[repo]; known || !slices.Contains(t.Repos, repo) || i > 0 && t.NewRepos[i-1] >= repo {
			return errors.New("new repositories must be a sorted, unique subset with no saved enrollment")
		}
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

const (
	queueHoldPrefix = "crq-v3:queue:"
	queueHoldReason = "queued work transferred to crq-v3"
)

// The token identifies one frozen round even if a head is enqueued twice.
// A new operator hold, including one with identical text, has its own token.
func (t V3Transfer) queueToken(r Round) (string, error) {
	// A v2 discovery already in flight can still fill in the title.
	r.Title = ""
	data, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	// A field known to one v2 writer may be opaque to the next one.
	// Canonicalize nested JSON keys without rounding large GitHub IDs.
	var value map[string]any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(&value); err != nil {
		return "", err
	}
	data, err = json.Marshal(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%s:%x", queueHoldPrefix, t.ID, sha256.Sum256(data)), nil
}

func (t V3Transfer) holdQueue(st *State, now time.Time) error {
	st.Holds, st.HoldTokens = maps.Clone(st.Holds), maps.Clone(st.HoldTokens)
	for key, r := range st.Rounds {
		if !slices.Contains(t.Repos, r.Repo) || r.Phase != PhaseQueued && r.Phase != PhaseAwaitingRetry {
			continue
		}
		if key != QueueKey(r.Repo, r.PR) || r.PR < 1 || r.Head == "" || r.Token != "" || r.ReservedAt != nil ||
			r.CodexClaimedAt != nil || triggerPostClaimed(&r) || r.Dispatch != nil && r.Dispatch.Token != "" || r.DispatchHoldPhase != "" {
			return fmt.Errorf("%s needs an unreserved v2 round before transfer", key)
		}
		if _, held := st.HeldPR(r.Repo, r.PR); held {
			continue
		}
		token, err := t.queueToken(r)
		if err != nil {
			return err
		}
		st.HoldWithToken(r.Repo, r.PR, queueHoldReason, "crq-v3", now, token)
	}
	return nil
}

func (t V3Transfer) OwnsQueueHold(st *State, repo string, pr int) bool {
	if !t.CarryQueue || !slices.Contains(t.Repos, repo) {
		return false
	}
	e, _ := st.Enrollment(repo)
	h, _ := st.HeldPR(repo, pr)
	r := st.Round(repo, pr)
	if e.Enabled || e.Reason != v3FencePrefix+t.ID || e.UpdatedAt == nil || !h.At.Equal(*e.UpdatedAt) ||
		h.By != "crq-v3" || h.Reason != queueHoldReason || r == nil || r.Repo != repo || r.PR != pr {
		return false
	}
	token, err := t.queueToken(*r)
	return err == nil && token == st.HoldToken(repo, pr)
}

func (t V3Transfer) queueHolds(st *State) ([]string, error) {
	var remove []string
	for key, tok := range st.HoldTokens {
		if !strings.HasPrefix(tok, queueHoldPrefix) {
			continue
		}
		repo, pr, ok := parseHoldKey(key)
		if !slices.Contains(t.Repos, repo) {
			continue
		}
		if !ok || key != QueueKey(repo, pr) || !t.OwnsQueueHold(st, repo, pr) {
			return nil, fmt.Errorf("%s changed during the v3 queue transfer", key)
		}
		remove = append(remove, key)
	}
	return remove, nil
}

// ClearQueueHolds removes the v2 scheduling barriers on the private import
// snapshot or inside the stopped writer's rollback transaction.
func (t V3Transfer) ClearQueueHolds(st *State) error {
	remove, err := t.queueHolds(st)
	if err != nil || len(remove) == 0 {
		return err
	}
	st.Holds, st.HoldTokens = maps.Clone(st.Holds), maps.Clone(st.HoldTokens)
	for _, key := range remove {
		delete(st.Holds, key)
		delete(st.HoldTokens, key)
	}
	return nil
}

func (s *Service) PrepareV3(st *State, t V3Transfer, now time.Time) error {
	if err := t.validate(); err != nil {
		return err
	}
	if t.SharedPrimary && (st.V3PrimaryOwner != "" || st.V3PrimarySince != nil || len(st.V3PrimaryRepos) != 0 || borrowedPrimary(st)) {
		return errors.New("the metered account already has a v3 owner")
	}
	if _, shared := st.V3PrimaryShares[t.ID]; shared || t.Metered && len(st.V3PrimaryShares) != 0 {
		return errors.New("return the existing shared metered grant before taking exclusive ownership or reusing its ID")
	}
	if _, err := t.queueHolds(st); err != nil {
		return err
	}
	next := *st
	if t.CarryQueue {
		if err := t.holdQueue(&next, now); err != nil {
			return err
		}
	}
	var metered bool
	for _, repo := range t.Repos {
		rec, known := st.Enrollment(repo)
		old, wasKnown := t.Previous[repo]
		view := s.EnrollmentIn(*st, repo)
		eligible := view.Enabled
		if slices.Contains(t.NewRepos, repo) {
			eligible = !known && view.Source == "off"
		} else if view.Source == "off" {
			return fmt.Errorf("%s is outside this host's v2 allowlist, check crq repos list on every host", repo)
		}
		if !eligible || known != wasKnown || !reflect.DeepEqual(rec, old) {
			return fmt.Errorf("%s is disabled or its saved enrollment changed", repo)
		}
		if _, ok := s.ConfigIn(*st, repo).Primary(); ok {
			metered = true
		}
		if err := CheckV3FenceReady(next, repo, now); err != nil {
			return err
		}
	}
	if metered != (t.Metered || t.SharedPrimary) {
		return fmt.Errorf("the selected scope requires metered ownership=%t", metered)
	}
	next.Enrolled = maps.Clone(st.Enrolled)
	for _, repo := range t.Repos {
		rec, _ := st.Enrollment(repo)
		rec.Enabled, rec.Reason, rec.By, rec.UpdatedAt = false, state.V3FencePrefix+t.ID, s.cfg.Host, &now
		next.SetEnrollment(repo, rec)
	}
	if t.Metered {
		if err := reservePrimary(&next, t.ID, slices.Clone(t.Repos), now); err != nil {
			return err
		}
	} else if t.SharedPrimary {
		next.V3PrimaryShares = maps.Clone(st.V3PrimaryShares)
		if next.V3PrimaryShares == nil {
			next.V3PrimaryShares = map[string]uint64{}
		}
		next.V3PrimaryShares[t.ID] = 0
	}
	*st = next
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
		if borrowedPrimary(st) && st.V3PrimaryOwner == t.ID {
			return errors.New("settle the borrowed metered command before rollback")
		}
		if _, shared := st.V3PrimaryShares[t.ID]; t.SharedPrimary != shared {
			return errors.New("shared account registration changed before rollback")
		}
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
		if err := t.ClearQueueHolds(st); err != nil {
			return err
		}
		if err := transfer(st, now); err != nil {
			return err
		}
		if t.SharedPrimary {
			if st.V3PrimaryShares[t.ID] != 0 {
				return errors.New("confirm the last charged comment before rollback")
			}
			delete(st.V3PrimaryShares, t.ID)
			if extendV3Cooldown(st, usage.BlockedUntil, now) {
				st.Account.Remaining, st.Account.CalibAskedAt, st.Account.CheckedAt = nil, nil, &now
			}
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
