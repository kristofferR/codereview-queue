package migrate

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Rehearsal preserves the frozen v2 plan and the additional obligations
// that restoring its bytes alone would lose. Neither side is a live lease.
type Rehearsal struct {
	At            time.Time `json:"at"`
	ExportSHA256  string    `json:"export_sha256"`
	JournalSHA256 string    `json:"journal_sha256"`
	Sequence      uint64    `json:"sequence"`
	Frozen        Report    `json:"frozen_v2"`
	Rollback      Guards    `json:"rollback"`
}

type Guards struct {
	Repos          []string             `json:"repos,omitempty"`
	Metered        bool                 `json:"metered,omitempty"`
	SharedPrimary  bool                 `json:"shared_primary,omitempty"`
	Held           []string             `json:"held"`
	HoldsProjected bool                 `json:"holds_projected,omitempty"`
	Claimed        []string             `json:"claimed"`
	Unverified     []string             `json:"unverified,omitempty"`
	ReviewedHeads  map[string]int       `json:"v3_reviewed_head_counts,omitempty"`
	Pending        []v3.PendingReview   `json:"pending_v3_reviews,omitempty"`
	Fixes          map[string]uint64    `json:"unacknowledged_v3_fixes,omitempty"`
	Spent          map[string]int64     `json:"v3_spent_cents,omitempty"`
	Limits         map[string]int64     `json:"v3_budget_cents,omitempty"`
	Windows        map[string]time.Time `json:"recheck_after,omitempty"`
	Blockers       []string             `json:"blockers"`
}

// Rehearse evaluates both sides at the last recorded v3 time so a drill
// remains reproducible. A new receipt is a reconciliation obligation even
// if a reviewer answered it after the original v2 snapshot was frozen.
func Rehearse(export []byte, baseline v3.Policy, primary string, trace io.Reader) (Rehearsal, error) {
	hash := sha256.New()
	s, err := v3.Replay(io.TeeReader(trace, hash))
	if err != nil {
		return Rehearsal{}, err
	}
	if s.Now.IsZero() {
		return Rehearsal{}, errors.New("rehearsal requires a nonempty v3 journal")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(export))
	if s.Imported != nil && !strings.EqualFold(s.Imported.SHA256, digest) {
		return Rehearsal{}, errors.New("rollback requires the exact frozen export used to seed this journal")
	}
	old, err := decodeExport(export)
	if err != nil {
		return Rehearsal{}, err
	}
	frozen, err := preview(old, baseline, primary, s.Now)
	if err != nil {
		return Rehearsal{}, err
	}
	g := Guards{
		Held: slices.Clone(frozen.Held), Claimed: slices.Clone(frozen.Claimed),
		ReviewedHeads: map[string]int{},
		Pending:       s.PendingReviews(), Fixes: map[string]uint64{},
		Spent: maps.Clone(s.Usage), Limits: map[string]int64{}, Windows: map[string]time.Time{},
		Blockers: slices.Clone(frozen.Blockers),
	}
	m := s.Imported
	fenced := m != nil && m.FenceID != ""
	if fenced {
		// Keep the original fleet report intact. Only the transferred
		// repositories participate in the stopped writer's handback.
		g.Repos, g.Metered = m.Repos, m.PrimaryEpoch != 0
		g.SharedPrimary = m.SharedPrimary
		if receipt, shared := old.V3PrimaryShares[m.FenceID]; shared != g.SharedPrimary || receipt != 0 {
			return Rehearsal{}, errors.New("frozen shared account registration does not match this transfer")
		}
		if g.Metered && !old.HasV3PrimaryGrant(m.FenceID, m.PrimaryEpoch, m.Repos, s.Now) ||
			!g.Metered && old.V3PrimaryOwner == m.FenceID {
			return Rehearsal{}, errors.New("frozen account grant does not match this transfer")
		}
		g.Blockers = nil
		if err := Rollback(s, &old, s.Now); err != nil {
			g.Blockers = append(g.Blockers, fmt.Sprintf("frozen rollback check failed (%v)", err))
		} else {
			g.HoldsProjected = true
		}
		outside := func(key string) bool {
			repo, _, _ := strings.Cut(key, "#")
			return !m.Contains(repo)
		}
		g.Held = slices.DeleteFunc(slices.Sorted(maps.Keys(old.Holds)), outside)
		g.Claimed = slices.DeleteFunc(g.Claimed, outside)
	}
	window := func(id string, until time.Time) {
		if until.After(s.Now) && until.After(g.Windows[id]) {
			g.Windows[id] = until
		}
	}
	if !fenced || g.Metered || g.SharedPrimary {
		for _, t := range []*time.Time{frozen.BlockedUntil, frozen.PacedUntil} {
			if t != nil {
				window("v2/"+frozen.Primary, *t)
			}
		}
		// A shared transfer leaves an ordinary slot hold with the v2 scheduler.
		if !g.SharedPrimary && frozen.SlotUntil != nil {
			window("v2/"+frozen.Primary, *frozen.SlotUntil)
		}
	}
	for name, cfg := range s.Policy.Reviewers {
		if fenced && !g.Metered && !g.SharedPrimary && name == m.Primary {
			continue
		}
		window("v3/"+name, s.Until[name])
		window("v3/"+name, s.Last[name].Add(time.Duration(cfg.Interval)))
	}
	for _, c := range s.Commands() {
		if c.Outcome != nil && c.Outcome.RetryAt != nil {
			window("v3/"+c.Reviewer, *c.Outcome.RetryAt)
		}
	}
	for _, rule := range s.Policy.Rules {
		if rule.BudgetCents != nil {
			g.Limits[rule.ID] = *rule.BudgetCents
		}
	}
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		if j.ReviewedHeads > 0 {
			g.ReviewedHeads[key] = j.ReviewedHeads
		}
		if !g.HoldsProjected && j.Hold != "" {
			g.Held = append(g.Held, key)
		}
		if w := j.Work; w != nil && !w.Acknowledged {
			g.Fixes[key] = w.Receipt
			g.Claimed = append(g.Claimed, key)
		}
		if j.Unverified {
			g.Unverified = append(g.Unverified, key)
		}
	}
	slices.Sort(g.Held)
	g.Held = slices.Compact(g.Held)
	slices.Sort(g.Claimed)
	g.Claimed = slices.Compact(g.Claimed)
	add := func(condition bool, message string) {
		if condition {
			g.Blockers = append(g.Blockers, message)
		}
	}
	if fenced {
		if g.HoldsProjected {
			add(len(g.Held) > 0, "inspect the projected holds before releasing individual pull requests")
		} else {
			add(true, "only recorded holds are listed until the rollback check succeeds")
		}
		add(g.Metered, "verify the transferred account usage and cooldown at handback")
		add(g.SharedPrimary, "verify the borrowed slot is settled and the shared cooldown is recorded in v2")
	} else {
		add(len(g.Held) > len(frozen.Held), "restore additional v3 holds before resuming v2")
	}
	add(len(g.ReviewedHeads) > 0, "reconcile distinct reviewed heads across both queues before resuming")
	add(len(g.Pending) > 0, "verify every outstanding v3 reviewer, including superseded heads")
	add(len(g.Fixes) > 0, "reconcile v3 fix receipts and saved commits, including overdue workers")
	add(len(g.Unverified) > 0, "refresh invalidated pull requests")
	add(len(g.Windows) > 0, "respect both writers' cooldown and pacing windows")
	add(len(g.Spent)+len(g.Limits) > 0, "reconcile v3 budget limits and spend separately from the v2 weekly allowance")
	if fenced {
		add(true, "stop this v3 writer and run cutover rollback-check against the current v2 state")
	} else {
		add(len(s.Last) > 0, "reconcile v3 handoffs with the v2 command history before allowing another request")
		add(true, "verify both writers are stopped and compare the frozen checksums before restoring one writer")
	}
	return Rehearsal{
		At: s.Now, Sequence: s.Seq, Frozen: frozen, Rollback: g,
		ExportSHA256: digest, JournalSHA256: fmt.Sprintf("%x", hash.Sum(nil)),
	}, nil
}
