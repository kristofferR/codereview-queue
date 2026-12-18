package crq

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	crqstate "github.com/kristofferR/codereview-queue/internal/state"
)

func reservePrimary(st *State, id string, scope []string, now time.Time) error {
	if err := pendingWriteBlock(st, ""); err != nil {
		return err
	}
	if st.V3PrimaryOwner != "" || st.V3PrimarySince != nil || len(st.V3PrimaryRepos) != 0 || borrowedPrimary(st) ||
		st.V3PrimaryEpoch < 0 || st.V3PrimaryEpoch == math.MaxInt64 {
		return errors.New("the metered account already has a v3 owner or an invalid grant")
	}
	if st.SlotHeld(now) || st.FireSlot != nil || st.FireSlotHoldUntil != nil || st.FireSlotHoldLastFired != nil {
		return errors.New("v2 still holds the metered review slot")
	}
	if key := st.ActivePrimary(); key != "" {
		return primaryBusy(key)
	}
	for i := range st.Archive {
		r := &st.Archive[i]
		if r.ReservedAt != nil && now.Before(r.ReservedAt.Add(triggerClaimTTL)) {
			return primaryBusy(QueueKey(r.Repo, r.PR))
		}
	}
	for i, repo := range scope {
		if i > 0 && repo == scope[i-1] {
			return fmt.Errorf("repeated primary takeover repository %s", repo)
		}
		if err := CheckV3Fence(*st, repo, id, now); err != nil {
			return err
		}
	}
	st.V3PrimaryEpoch++
	st.V3PrimaryOwner, st.V3PrimaryRepos, st.V3PrimarySince = id, scope, &now
	until := crqstate.V3PrimaryHoldUntil()
	st.FireSlotHoldUntil = &until
	return nil
}

func primaryBusy(key string) error {
	return fmt.Errorf("%s still has a v2 metered review or trigger in flight", key)
}

// CheckV3Primary verifies a fresh snapshot against the writer's original
// grant. A missing compatibility hold or a changed repository stops new work.
func CheckV3Primary(st State, repo, id string, epoch int64, now time.Time) error {
	if borrowedPrimary(&st) {
		return errors.New("the account is reserved for a single review command")
	}
	return checkV3Grant(st, repo, id, epoch, now)
}

func checkV3Grant(st State, repo, id string, epoch int64, now time.Time) error {
	if !st.HasV3PrimaryGrant(id, epoch, st.V3PrimaryRepos, now) || !slices.Contains(st.V3PrimaryRepos, NormalizeRepo(repo)) {
		return fmt.Errorf("%s lacks the matching v3 metered account grant", repo)
	}
	for _, name := range st.V3PrimaryRepos {
		if err := CheckV3FenceReady(st, name, now); err != nil {
			return err
		}
	}
	return nil
}

// V3PrimaryUsage describes only this grant's metered attempts, including
// uncertain deliveries. Export them from the stopped writer's journal.
type V3PrimaryUsage struct {
	LastFired    time.Time
	BlockedUntil time.Time
	Fires        []time.Time
}

func releasePrimary(st *State, id string, epoch int64, usage V3PrimaryUsage, now time.Time) error {
	if borrowedPrimary(st) || !st.HasV3PrimaryGrant(id, epoch, st.V3PrimaryRepos, now) {
		return errors.New("cannot release a different or damaged v3 primary grant")
	}
	var last time.Time
	for _, fire := range usage.Fires {
		if fire.Before(*st.V3PrimarySince) || fire.After(now) {
			return errors.New("metered attempt outside this v3 grant")
		}
		if fire.After(last) {
			last = fire.UTC()
		}
	}
	if !usage.LastFired.IsZero() && !usage.LastFired.Equal(last) {
		return errors.New("last v3 metered attempt does not match the supplied fire log")
	}
	for _, fire := range usage.Fires {
		st.NoteObservedFire(fire, now)
	}
	if !last.IsZero() && (st.LastFired == nil || last.After(*st.LastFired)) {
		st.LastFired = &last
	}
	extendV3Cooldown(st, usage.BlockedUntil, now)
	if !last.IsZero() || usage.BlockedUntil.After(now) {
		st.Account.Remaining, st.Account.CalibAskedAt, st.Account.CheckedAt = nil, nil, &now
	}
	st.FireSlotHoldUntil = nil
	st.V3PrimaryOwner, st.V3PrimaryRepos, st.V3PrimarySince = "", nil, nil
	return nil
}

func extendV3Cooldown(st *State, until, now time.Time) bool {
	if !until.After(now) || st.Account.BlockedUntil != nil && !until.After(*st.Account.BlockedUntil) {
		return false
	}
	until = until.UTC()
	st.Account.BlockedUntil, st.Account.Source = &until, "crq-v3"
	st.Account.RLCommentID, st.Account.RLCommentUpdated = 0, nil
	return true
}
