package upgrade

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

// Options name what to migrate. Nothing here is written to except Into.
type Options struct {
	// Env is the 2.x configuration of this machine.
	Env map[string]string
	// State is the 2.x state, exactly as stored.
	State []byte
	// Journals are the directories of the writers that took repositories over.
	Journals []string
	Into     string
	Apply    bool
}

// Plan says what the new journal keeps and what stands in the way.
type Plan struct {
	Applied      bool      `json:"applied"`
	Into         string    `json:"into"`
	At           time.Time `json:"at"`
	StateSHA256  string    `json:"state_sha256"`
	StateRev     int64     `json:"state_revision"`
	Journals     []string  `json:"journals,omitempty"`
	Repositories []string  `json:"repositories"`
	Rules        []v3.Rule `json:"rules"`
	Kept         Kept      `json:"kept"`
	// Changes are decisions that would differ. Any one of them stops --apply.
	Changes []Change `json:"changes"`
	// Blockers have to be cleared before --apply can write.
	Blockers []string `json:"blockers"`
	Notes    []string `json:"notes,omitempty"`
}

type Kept struct {
	PullRequests int               `json:"pull_requests"`
	Requests     int               `json:"requests"`
	Unanswered   []string          `json:"unanswered,omitempty"`
	Claims       []string          `json:"open_claims,omitempty"`
	Holds        map[string]string `json:"holds,omitempty"`
	ToVerify     []string          `json:"to_verify,omitempty"`
	AccountsOut  []string          `json:"accounts_out,omitempty"`
	Cooldowns    map[string]string `json:"cooldowns,omitempty"`
}

// Run plans the migration and, with Apply, creates the new journal.
func Run(o Options, now time.Time) (*Plan, error) {
	st, err := readV2(o.State)
	if err != nil {
		return nil, err
	}
	set, err := readSettings(o.Env, st)
	if err != nil {
		return nil, err
	}
	plan := &Plan{Into: o.Into, At: now.UTC(), StateSHA256: fmt.Sprintf("%x", sha256.Sum256(o.State)), StateRev: st.Rev, Changes: []Change{}, Blockers: []string{}}
	if entries, err := os.ReadDir(o.Into); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else if len(entries) > 0 {
		plan.Blockers = append(plan.Blockers, o.Into+" is not empty, choose a new directory")
	}
	if st.Leader.ExpiresAt.After(now) {
		plan.Blockers = append(plan.Blockers, fmt.Sprintf("crq autoreview is still running (%s), stop it first", st.Leader.Owner))
	}

	var sources []Source
	for _, dir := range o.Journals {
		state, busy, release, err := journal.Freeze(dir)
		if err != nil {
			return nil, fmt.Errorf("read the journal in %s: %w", dir, err)
		}
		defer release() // no old writer may start before the new journal exists
		if busy {
			plan.Blockers = append(plan.Blockers, dir+" is still in use, stop its writer first")
		}
		sources = append(sources, Source{dir, state})
		plan.Journals = append(plan.Journals, dir)
	}
	wanted := map[string]bool{}
	for _, r := range set.Repos {
		wanted[r.Repo] = true
	}
	owners := map[string]bool{}
	for _, owner := range set.Owners {
		owners[owner] = true
	}
	hist, err := readHistory(st, set.Reviewers, env(o.Env).or("CRQ_BOT", dialect.CodeRabbitLogin), func(repo string) bool {
		owner, _, _ := strings.Cut(repo, "/")
		return wanted[repo] || owners[owner]
	}, now)
	if err != nil {
		return nil, err
	}
	snap, err := Merge(sources, set, hist, now)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	var stored v3.Snapshot
	if err := v3.Decode(data, &stored); err != nil {
		return nil, err
	}
	after, err := stored.Restore()
	if err != nil {
		return nil, err
	}
	plan.Changes = append(plan.Changes, Compare(sources, after, now)...)
	plan.Notes = append(set.Notes, hist.Notes...)
	plan.describe(snap, now)
	if !o.Apply {
		return plan, nil
	}
	if len(plan.Blockers) > 0 {
		return plan, errors.New(strings.Join(plan.Blockers, "\n"))
	}
	if len(plan.Changes) > 0 {
		return plan, fmt.Errorf("%d decisions would change, nothing was written", len(plan.Changes))
	}
	// after went through Compare, so start from the untouched snapshot.
	store, err := journal.Create(o.Into, snap)
	if err != nil {
		return plan, err
	}
	plan.Applied = true
	record, err := json.MarshalIndent(plan, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(o.Into, "migrated.json"), append(record, '\n'), 0600)
	}
	return plan, errors.Join(err, store.Close())
}

func (p *Plan) describe(snap *v3.Snapshot, now time.Time) {
	for _, repo := range slices.Sorted(maps.Keys(snap.Repos)) {
		p.Repositories = append(p.Repositories, repo)
	}
	p.Rules = snap.Policy.Rules
	k := &p.Kept
	k.Holds, k.Cooldowns = map[string]string{}, map[string]string{}
	pulls := map[string]bool{}
	hold := func(key string, uncertain bool, reason string) {
		if uncertain {
			k.ToVerify = append(k.ToVerify, key)
		} else {
			k.Holds[key] = reason
		}
	}
	for _, j := range snap.Jobs {
		key := j.Pull.Key()
		pulls[key] = true
		if j.Pull.Closed {
			continue
		}
		if j.Hold != "" {
			hold(key, j.Hold == v3.ImportedCommandHold, j.Hold)
		}
		if w := j.Work; w != nil && !w.Acknowledged {
			k.Claims = append(k.Claims, fmt.Sprintf("%s receipt %d", key, w.Receipt))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(snap.Prior)) {
		j := snap.Prior[key]
		k.Requests += len(j.Commands)
		if pulls[key] {
			continue
		}
		pulls[key] = true
		if j.Hold || j.Uncertain {
			hold(key, j.Uncertain, j.HoldReason)
		}
	}
	for _, r := range snap.Pending {
		k.Unanswered = append(k.Unanswered, r.Key()+" "+r.Reviewer)
	}
	k.PullRequests, k.Requests = len(pulls), k.Requests+len(snap.Commands)
	k.AccountsOut = slices.Sorted(maps.Keys(snap.Outages))
	for name, until := range snap.Until {
		if until.After(now) {
			k.Cooldowns[name] = until.UTC().Format(time.RFC3339)
		}
	}
}
