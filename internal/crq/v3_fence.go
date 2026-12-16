package crq

import (
	"fmt"
	"strings"
	"time"

	crqstate "github.com/kristofferR/codereview-queue/internal/state"
)

// Only TakeV3 and RestoreV2 may write a takeover fence. A normal enrollment
// edit has no proof that the writer is stopped or its receipts are settled.
const v3FencePrefix = crqstate.V3FencePrefix

func v3Fenced(st *State, repo string) bool {
	rec, ok := st.Enrollment(st.ResolveRepo(repo))
	return ok && !rec.Enabled && strings.HasPrefix(rec.Reason, v3FencePrefix)
}

func requireV2Owner(st *State, repo string) error {
	if v3Fenced(st, repo) {
		return fmt.Errorf("%s is reserved for crq-v3", repo)
	}
	return nil
}

// A transferred repository is reviewed from its v3 writer's own rules. The
// writer still compares them with the reviewers configured here before each
// review request, agent verification and start, and refuses all three once
// they differ. An edit here changes no requirement and stops the writer.
func requireV2Reviewers(st *State, repo string) error {
	if v3Fenced(st, repo) {
		return fmt.Errorf("%s is reviewed by crq-v3, whose writer stops sending review requests once these reviewers differ from its baseline: change its rules with crq-v3 rule set", repo)
	}
	return nil
}

func v3LaggingWriters(st *State, now time.Time) []string {
	return st.LaggingRoleWriters(crqstate.CapsV3Fence, now, "autoreview", "autofix", "serve")
}

// CheckV3FenceReady is also run inside the enrollment CAS. A preliminary
// check alone would race another host's enqueue or work claim.
func CheckV3FenceReady(st State, repo string, now time.Time) error {
	repo = NormalizeRepo(repo)
	if err := checkRepoShape(repo); err != nil {
		return err
	}
	if now.IsZero() {
		return fmt.Errorf("checking v2 ownership requires a timestamp")
	}
	if current := st.ResolveRepo(repo); current != repo {
		return fmt.Errorf("%s was renamed to %s", repo, current)
	}
	if _, missing := st.RepoMissing(repo); missing {
		return fmt.Errorf("%s is missing from the v2 fleet", repo)
	}
	if lagging := v3LaggingWriters(&st, now); len(lagging) != 0 {
		return fmt.Errorf("upgrade v2 writers to capability %d before takeover: %s", crqstate.CapsV3Fence, strings.Join(lagging, ", "))
	}
	if err := checkV2Idle(&st, repo, now); err != nil {
		return err
	}
	for old, current := range st.RepoAliases {
		if current == repo {
			if err := checkV2Idle(&st, old, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkV2Idle(st *State, repo string, now time.Time) error {
	if err := pendingWriteBlock(st, repo); err != nil {
		return err
	}
	if busy := st.BusyPulls(repo, now); len(busy) > 0 {
		return fmt.Errorf("%s has active v2 work on PRs %v", repo, busy)
	}
	if err := expiredV2ClaimBlock(st, repo, now); err != nil {
		return err
	}
	if posting := triggerClaimedPulls(st, repo, now); len(posting) > 0 {
		return fmt.Errorf("%s has v2 review triggers in progress on PRs %v", repo, posting)
	}
	if st.FireSlot != nil && strings.HasPrefix(st.FireSlot.Key, repo+"#") && st.SlotHeld(now) {
		return fmt.Errorf("%s still holds the v2 fire slot", st.FireSlot.Key)
	}
	for key, r := range st.Rounds {
		if NormalizeRepo(r.Repo) != repo {
			continue
		}
		switch r.Phase {
		case PhaseCompleted, PhaseExpired, PhaseAbandoned:
			continue
		case PhaseQueued, PhaseAwaitingRetry:
			// Held work stays frozen for rollback. A hold cannot stop a
			// review that has already fired or a live dispatch.
			if _, held := st.HeldPR(repo, r.PR); held {
				continue
			}
		}
		return fmt.Errorf("%s still has a %s v2 review", key, r.Phase)
	}
	return nil
}

// CheckV3Fence verifies the exact rollout's ownership on a fresh v2 snapshot.
// A normal disabled enrollment cannot authorize v3 writes.
func CheckV3Fence(st State, repo, id string, now time.Time) error {
	repo = NormalizeRepo(repo)
	rec, ok := st.Enrollment(repo)
	if !crqstate.ValidV3FenceID(id) || !ok || rec.Enabled || rec.Reason != v3FencePrefix+id {
		return fmt.Errorf("%s lacks the matching v3 takeover fence", repo)
	}
	if err := CheckV3FenceReady(st, repo, now); err != nil {
		return err
	}
	_, err := (V3Transfer{ID: id, Repos: []string{repo}, CarryQueue: true}).queueHolds(&st)
	return err
}
