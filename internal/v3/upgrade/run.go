package upgrade

import (
	"cmp"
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

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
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
	// Stopped is the operator's word that 2.x runs nowhere any more, for
	// services that were seen moments ago.
	Stopped bool
	// Autofix are the repositories the writers in Journals were started with
	// --allow-autofix for. No journal records that.
	Autofix []string
	// Unchanged confirms, right before Into is written, that State is still
	// what 2.x has. Without it there is only a preview.
	Unchanged func() error
	// Claim lets the writer act from Into once the journal is there.
	Claim func(dir string) error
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
	set.WriterAutofix = o.Autofix
	plan := &Plan{Into: o.Into, At: now.UTC(), StateSHA256: fmt.Sprintf("%x", sha256.Sum256(o.State)), StateRev: st.Rev, Changes: []Change{}, Blockers: []string{}}
	if err := unused(o.Into); err != nil {
		plan.Blockers = append(plan.Blockers, err.Error())
	}
	if !o.Stopped {
		for _, service := range st.services(now) {
			plan.Blockers = append(plan.Blockers, service+" may still be running. Stop it, then pass --stopped")
		}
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
	hist, err := readHistory(st, set, now)
	if err != nil {
		return nil, err
	}
	plan.Blockers = append(append(plan.Blockers, set.Blockers...), hist.Blockers...)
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
	off := 0
	for _, r := range set.Repos {
		if r.Autofix && !after.FixesUnattended(r.Repo) {
			off++
		}
	}
	if off > 0 {
		plan.Notes = append(plan.Notes, fmt.Sprintf("unattended fixing starts switched off in %d repositories. 2.x's switch was on, but their crq-v3 writer needed --allow-autofix as well. Name the ones that had it with --allow-autofix", off))
	}
	plan.reviewers(snap, set)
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
	if o.Unchanged == nil {
		return plan, errors.New("a saved 2.x state can only be previewed")
	}
	if err := cmp.Or(o.Unchanged(), unused(o.Into)); err != nil {
		return plan, err
	}
	// after went through Compare, so start from the untouched snapshot.
	store, err := journal.Create(o.Into, snap)
	if err != nil {
		return plan, err
	}
	if err := o.Claim(o.Into); err != nil {
		return plan, errors.Join(fmt.Errorf("the journal is written but not usable, remove %s and run this again: %w", o.Into, err), store.Close())
	}
	plan.Applied = true
	record, err := json.MarshalIndent(plan, "", "  ")
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(filepath.Join(o.Into, "migrated.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
			_, err = f.Write(append(record, '\n'))
			err = errors.Join(err, f.Close())
		}
	}
	return plan, errors.Join(err, store.Close())
}

func unused(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil && len(entries) > 0 {
		err = errors.New(dir + " is not empty, choose a new directory")
	}
	return err
}

// reviewers checks whoever the new rules select, also those only a journal's
// own rule selects.
func (p *Plan) reviewers(snap *v3.Snapshot, set *Settings) {
	refused := map[string]bool{}
	for _, rule := range snap.Policy.Rules {
		for _, name := range slices.Sorted(maps.Keys(rule.Reviewers)) {
			r, mode := snap.Policy.Reviewers[name], rule.Reviewers[name].Mode
			if r.Command == "" || mode == "off" {
				continue
			}
			if !dispatch.SupportsCommand(r) && !refused[name] {
				// The dispatcher only sends what it can recognize afterwards.
				refused[name] = true
				p.Blockers = append(p.Blockers, fmt.Sprintf("3.0 cannot ask %s with %q, set its command back to the default first", name, r.Command))
			}
			if mode == "optional" && slices.Contains(set.Quiet, name) {
				p.Blockers = append(p.Blockers, fmt.Sprintf("rule %s has %s as optional. 2.x never asks it there and 3.0 would, so require it or leave it out first", rule.ID, name))
			}
		}
	}
}

func (p *Plan) describe(snap *v3.Snapshot, now time.Time) {
	for _, repo := range slices.Sorted(maps.Keys(snap.Repos)) {
		if repo != v3.Everywhere {
			p.Repositories = append(p.Repositories, repo)
		}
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
		if why := snap.Prior[key].HoldReason; uncertain && why != "" {
			k.Holds[key] = why // in force again once that is verified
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
