package crq

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// V3Borrow is one metered command from a fenced writer that shares the
// account with v2. Handoff is the writer's durable reservation sequence.
type V3Borrow struct {
	ID      string
	Repos   []string
	Repo    string
	PR      int
	Head    string
	Handoff uint64
}

var borrowHead = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (b V3Borrow) target() string {
	return QueueKey(b.Repo, b.PR) + "@" + b.Head
}

func (b V3Borrow) holdStamp(chargedAt, until time.Time) string {
	data := fmt.Sprintf("%q %q %q %d %s %s", b.ID, b.Repos, b.target(), b.Handoff,
		chargedAt.UTC().Format(time.RFC3339Nano), until.UTC().Format(time.RFC3339Nano))
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

func (b V3Borrow) valid() bool {
	return b.PR > 0 && b.Handoff > 0 && borrowHead.MatchString(b.Head) &&
		slices.IsSorted(b.Repos) && slices.Contains(b.Repos, b.Repo) && b.Repo == NormalizeRepo(b.Repo)
}

func checkBorrowScope(st *State, id string, repos []string) error {
	if _, ok := st.V3PrimaryShares[id]; !ok {
		return errors.New("missing shared account registration")
	}
	for repo, rec := range st.Enrolled {
		if !rec.Enabled && rec.Reason == v3FencePrefix+id && !slices.Contains(repos, repo) {
			return errors.New("shared account operation requires the complete writer scope")
		}
	}
	return nil
}

func borrowedPrimary(st *State) bool {
	return st.V3PrimaryHandoff != 0 || st.V3PrimaryTarget != "" || st.V3PrimaryPacing != nil
}

func (b V3Borrow) matches(st *State) bool {
	return b.valid() && b.ID == st.V3PrimaryOwner && b.Handoff == st.V3PrimaryHandoff &&
		b.target() == st.V3PrimaryTarget && slices.Equal(b.Repos, st.V3PrimaryRepos)
}

// BorrowV3Primary acquires the same durable slot as a full transfer, for
// exactly one command. The caller's side-effect-free policy check runs
// against the winning revision, before the grant is written.
func (s *Service) BorrowV3Primary(ctx context.Context, b V3Borrow, check func(State) error) error {
	if s.cfg.DryRun || !b.valid() || check == nil {
		return errors.New("invalid temporary metered reservation")
	}
	_, err := s.store.Update(ctx, func(st *State) error {
		now := s.clock().UTC()
		if err := checkBorrowScope(st, b.ID, b.Repos); err != nil {
			return err
		}
		if st.V3PrimaryShares[b.ID] != 0 {
			return errors.New("confirm the previous metered comment before sending again")
		}
		cfg := s.cfgFor(*st, b.Repo)
		if _, ok := cfg.Primary(); !ok || cfg.MinInterval < 0 || cfg.InflightTimeout <= 0 {
			return errors.New("metered reviewer or pacing unavailable")
		}
		if meteredFireBlocked(st, now, cfg.MinInterval) {
			return errors.New("shared metered account is busy or cooling down")
		}
		if err := check(*st); err != nil {
			// A store considers ErrNoChange a successful update. A failed
			// policy check must never look like a successful reservation.
			return fmt.Errorf("cannot authorize shared account: %v", err)
		}
		if err := reservePrimary(st, b.ID, slices.Clone(b.Repos), now); err != nil {
			return err
		}
		st.V3PrimaryHandoff, st.V3PrimaryTarget, st.V3PrimaryPacing = b.Handoff, b.target(), st.LastFired
		return nil
	})
	return err
}

// CheckV3Borrow is the final read before the single POST. A newly learned
// account block or an intervening charge withdraws permission to send.
func CheckV3Borrow(st State, b V3Borrow, now time.Time) error {
	// The initial check included the writer's local defaults. The fleet
	// can tighten its interval while the writer reads GitHub.
	interval := Config{}.WithFleet(st.Fleet).MinInterval
	if !b.matches(&st) || stampChanged(st.V3PrimaryPacing, st.LastFired) ||
		st.LastFired != nil && now.Sub(*st.LastFired) < interval ||
		st.Account.BlockedUntil != nil && st.Account.BlockedUntil.After(now) {
		return errors.New("temporary metered reservation or pacing changed")
	}
	if err := checkBorrowScope(&st, b.ID, b.Repos); err != nil {
		return err
	}
	return checkV3Grant(st, b.Repo, b.ID, st.V3PrimaryEpoch, now)
}

// SettleV3Primary returns the slot only after the writer journals a response.
// A lost response costs one review. A definite refusal has no charge time.
func (s *Service) SettleV3Primary(ctx context.Context, b V3Borrow, commentID int64, chargedAt, blockedUntil time.Time) error {
	if s.cfg.DryRun || !b.valid() || commentID < 0 || chargedAt.IsZero() && commentID != 0 {
		return errors.New("invalid temporary metered settlement")
	}
	_, err := s.store.Update(ctx, func(st *State) error {
		if !borrowedPrimary(st) && st.V3PrimaryOwner == "" {
			return ErrNoChange // Another settlement attempt already committed.
		}
		if !b.matches(st) {
			return errors.New("cannot release a different metered reservation")
		}
		if err := checkBorrowScope(st, b.ID, b.Repos); err != nil {
			return err
		}
		now := s.clock().UTC()
		usage := V3PrimaryUsage{BlockedUntil: blockedUntil}
		if !chargedAt.IsZero() && st.RecordPrimaryCharge(commentID) {
			usage.Fires = []time.Time{chargedAt}
			if commentID == 0 {
				st.V3PrimaryShares[b.ID] = b.Handoff
			}
		}
		st.V3PrimaryHandoff, st.V3PrimaryTarget, st.V3PrimaryPacing = 0, "", nil
		if err := releasePrimary(st, b.ID, st.V3PrimaryEpoch, usage, now); err != nil {
			return err
		}
		// V2 has no round for a new request. Keep its in-flight window
		// across a push. An already accounted comment cannot restart it.
		if len(usage.Fires) != 0 {
			until := chargedAt.UTC().Add(s.cfgFor(*st, b.Repo).InflightTimeout)
			if until.After(now) {
				st.FireSlotHoldUntil = &until
				st.V3PrimaryHold = b.holdStamp(chargedAt, until)
			}
		}
		return nil
	})
	return err
}

// ConfirmV3Charge attaches a recovered comment ID to the original charge.
// The uncertain send already counted against the shared account.
func (s *Service) ConfirmV3Charge(ctx context.Context, b V3Borrow, commentID int64) error {
	if s.cfg.DryRun || !b.valid() || commentID <= 0 {
		return errors.New("invalid shared account confirmation")
	}
	_, err := s.store.Update(ctx, func(st *State) error {
		if err := checkBorrowScope(st, b.ID, b.Repos); err != nil {
			return err
		}
		if st.V3PrimaryShares[b.ID] == 0 && slices.Contains(st.V2PrimaryCharges, commentID) {
			return ErrNoChange
		}
		if st.V3PrimaryShares[b.ID] != b.Handoff {
			return errors.New("another receipt owns the shared account confirmation")
		}
		if err := CheckV3Fence(*st, b.Repo, b.ID, s.clock()); err != nil {
			return err
		}
		st.RecordPrimaryCharge(commentID)
		st.V3PrimaryShares[b.ID] = 0
		return nil
	})
	return err
}

// AcknowledgeV3Primary shortens only this command's in-flight hold after
// authenticated evidence arrives. It never alters the pacing or quota window.
func (s *Service) AcknowledgeV3Primary(ctx context.Context, b V3Borrow, chargedAt time.Time) error {
	if s.cfg.DryRun || !b.valid() || chargedAt.IsZero() {
		return errors.New("invalid shared account acknowledgement")
	}
	_, err := s.store.Update(ctx, func(st *State) error {
		until := st.FireSlotHoldUntil
		if st.V3PrimaryOwner != "" || st.FireSlot != nil || st.FireSlotHoldLastFired != nil ||
			until == nil || !until.After(s.clock()) || st.LastFired == nil || !st.LastFired.Equal(chargedAt) ||
			st.V3PrimaryHold != b.holdStamp(chargedAt, *until) {
			return ErrNoChange
		}
		st.ClearSlotHold()
		return nil
	})
	return err
}

// SyncV3Cooldown mirrors a throttle observed after settlement. Only a
// currently fenced scope may extend the account's existing block.
func (s *Service) SyncV3Cooldown(ctx context.Context, id string, repos []string, until time.Time) error {
	if s.cfg.DryRun || len(repos) == 0 || !slices.IsSorted(repos) {
		return errors.New("invalid shared account scope")
	}
	_, err := s.store.Update(ctx, func(st *State) error {
		now := s.clock().UTC()
		if err := checkBorrowScope(st, id, repos); err != nil {
			return err
		}
		for i, repo := range repos {
			if i > 0 && repo == repos[i-1] {
				return errors.New("duplicate shared account repository")
			}
			if err := CheckV3Fence(*st, repo, id, now); err != nil {
				return err
			}
		}
		if !extendV3Cooldown(st, until, now) {
			return ErrNoChange
		}
		st.Account.Remaining, st.Account.CalibAskedAt, st.Account.CheckedAt = nil, nil, &now
		return nil
	})
	return err
}
