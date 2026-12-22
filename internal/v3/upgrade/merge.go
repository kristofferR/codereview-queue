package upgrade

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Source is one journal that took repositories over from 2.x.
type Source struct {
	Name  string // shown in errors
	State *v3.State
}

// importedHold is what a journal says about a hold it took over. The reason
// stayed behind in the 2.x state.
const importedHold = "preserved v2 hold, inspect the frozen export before releasing"

// Merge builds the state a native journal starts from. It leaves the sources
// untouched, so the caller can compare their decisions with the result.
func Merge(sources []Source, set *Settings, hist *History, now time.Time) (*v3.Snapshot, error) {
	out := &v3.Snapshot{
		Version: v3.JournalVersion, Now: now.UTC(), Filters: set.Filters,
		Repos: map[string]v3.RepoSettings{}, Prior: maps.Clone(hist.Jobs),
		Usage: map[string]int64{}, Until: map[string]time.Time{}, Last: map[string]time.Time{}, Receipts: map[string]v3.Receipt{},
		Outages: map[string]v3.Outage{}, Returns: map[string]time.Time{}, Answered: maps.Clone(hist.Answered), Noticed: maps.Clone(hist.Noticed),
	}
	for _, r := range set.Repos {
		out.Repos[r.Repo] = r
	}
	for key, reason := range hist.Holds {
		j := out.Prior[key]
		j.HoldReason = reason
		out.Prior[key] = j
	}
	for _, o := range hist.Outages {
		out.Outages[o.Key()] = o
	}
	for _, o := range hist.Returns {
		out.Returns[o.Key()] = o.Back
	}
	later(out.Last, hist.Primary, hist.Last)
	later(out.Until, hist.Primary, hist.Until)

	reviewers := maps.Clone(set.Reviewers)
	owner := map[string]string{} // repository to the journal that has it
	rules := map[string][]v3.Rule{}
	for _, src := range sources {
		m := src.State.Imported
		if m == nil || m.FenceID == "" {
			return nil, fmt.Errorf("%s was not transferred from 2.x", src.Name)
		}
		if src.State.Now.After(now) {
			return nil, fmt.Errorf("%s has records from the future", src.Name)
		}
		snap, err := src.State.Snapshot()
		if err == nil {
			snap, err = detach(snap)
		}
		if err == nil {
			err = settled(snap, now)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", src.Name, err)
		}
		for _, repo := range m.Repos {
			if owner[repo] != "" {
				return nil, fmt.Errorf("%s is in both %s and %s", repo, owner[repo], src.Name)
			}
			if set.Transferred[repo] != m.FenceID {
				return nil, fmt.Errorf("%s no longer belongs to %s, 2.x gives it to %q", repo, src.Name, set.Transferred[repo])
			}
			owner[repo] = src.Name
			r := out.Repos[repo]
			r.Repo, r.Autofix = repo, r.Autofix && !slices.Contains(m.AutofixDisabled, repo)
			out.Repos[repo] = r
		}
		if err := merge(reviewers, snap.Policy.Reviewers); err != nil {
			return nil, fmt.Errorf("%s: %w", src.Name, err)
		}
		for _, rule := range snap.Policy.Rules {
			if !m.Contains(rule.Scope.Repo) {
				return nil, fmt.Errorf("%s has rule %s for %q, which it does not own", src.Name, rule.ID, rule.Scope.Repo)
			}
			if rule.Expires == nil || rule.Expires.After(now) {
				rules[rule.Scope.Repo] = append(rules[rule.Scope.Repo], rule)
			}
		}

		// Receipts are sequence numbers, and every journal counted from one.
		renumber(reflect.ValueOf(snap).Elem(), out.Seq)
		out.Seq = snap.Seq
		for key, j := range m.Jobs {
			if old := hist.Holds[key]; j.Hold {
				j.HoldReason = old
			}
			out.Prior[key] = j
		}
		for i := range snap.Jobs {
			j := &snap.Jobs[i]
			if j.Hold == importedHold && hist.Holds[j.Pull.Key()] != "" {
				j.Hold = hist.Holds[j.Pull.Key()]
			}
			for head, r := range j.Rounds {
				j.Rounds[head] = nativeRound(r, m.Primary)
			}
			answers(out.Answered, j)
		}
		out.Jobs = append(out.Jobs, snap.Jobs...)
		out.Commands = append(out.Commands, snap.Commands...)
		out.Reports = append(out.Reports, snap.Reports...)
		out.Pending = append(out.Pending, snap.Pending...)
		out.InFlight = append(out.InFlight, snap.InFlight...)
		for id, r := range snap.Receipts {
			if _, taken := out.Receipts[id]; taken {
				return nil, fmt.Errorf("%s reuses request id %q", src.Name, id)
			}
			out.Receipts[id] = r
		}
		for id, spent := range snap.Usage {
			if _, taken := out.Usage[id]; taken {
				return nil, fmt.Errorf("%s spent on budget %q, and so did another journal. Rename one of the rules first", src.Name, id)
			}
			out.Usage[id] = spent
		}
		for name, at := range snap.Last {
			later(out.Last, name, at)
		}
		for name, at := range snap.Until {
			later(out.Until, name, at)
		}
		if snap.CommentRetryAt.After(out.CommentRetryAt) {
			out.CommentRetryAt = snap.CommentRetryAt
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(set.Transferred)) {
		if _, reviewed := out.Repos[repo]; reviewed && owner[repo] == "" {
			return nil, fmt.Errorf("%s belongs to journal %s, include that journal", repo, set.Transferred[repo])
		}
	}

	merged, err := mergeRules(set, rules)
	if err != nil {
		return nil, err
	}
	out.Policy = v3.Policy{Reviewers: reviewers, Rules: merged}
	out.Seq++
	out.PolicyRevision, out.PolicyBase, out.RepoPolicy = out.Seq, out.Seq, map[string]uint64{}
	for i := range out.Jobs {
		// The rules did not change for these agents, only their number.
		if w := out.Jobs[i].Work; w != nil && !w.Acknowledged {
			w.PolicyRevision = out.PolicyBase
		}
	}
	slices.SortFunc(out.Jobs, func(a, b v3.SnapshotJob) int { return strings.Compare(a.Pull.Key(), b.Pull.Key()) })
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

func later(times map[string]time.Time, name string, at time.Time) {
	if name != "" && at.After(times[name]) {
		times[name] = at
	}
}

// detach copies a snapshot, which shares its data with the state behind it.
func detach(snap *v3.Snapshot) (*v3.Snapshot, error) {
	data, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	out := new(v3.Snapshot)
	return out, v3.Decode(data, out)
}

// settled refuses work that is bound to the old journal: a fixer keeps its
// checkout beside it, and an open grant is sealed with its numbers.
func settled(snap *v3.Snapshot, now time.Time) error {
	for _, j := range snap.Jobs {
		if w := j.Work; w != nil && !w.Acknowledged && w.Runner != "manual" {
			return fmt.Errorf("settle work receipt %d on %s first", w.Receipt, j.Pull.Key())
		}
		if j.ChildGrant != "" {
			return fmt.Errorf("settle the stack update on %s first", j.ChildGrant)
		}
	}
	for _, r := range snap.Reports {
		if r.Outcome == nil {
			return fmt.Errorf("settle the report action on %s first", r.Grant.Key())
		}
	}
	return nil
}

var (
	workType  = reflect.TypeFor[v3.Work]()
	stackType = reflect.TypeFor[v3.StackGrant]()
	grantType = reflect.TypeFor[v3.ReportGrant]()
)

// renumber adds by to every sequence number under v. A fix claim keeps its
// receipt: agents have saved it, and it is only read with its pull request.
// Settled grants are sealed by a digest and stay as they were.
func renumber(v reflect.Value, by uint64) {
	switch v.Kind() {
	case reflect.Uint64:
		if v.Uint() != 0 {
			v.SetUint(v.Uint() + by)
		}
	case reflect.Pointer:
		if !v.IsNil() {
			renumber(v.Elem(), by)
		}
	case reflect.Slice:
		for i := range v.Len() {
			renumber(v.Index(i), by)
		}
	case reflect.Struct:
		if v.Type() == stackType || v.Type() == grantType {
			return
		}
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() && !(v.Type() == workType && f.Name == "Receipt") {
				renumber(v.Field(i), by)
			}
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		moved := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			key.Set(it.Key())
			value.Set(it.Value())
			renumber(key, by)
			renumber(value, by)
			moved.SetMapIndex(key, value)
		}
		v.Set(moved)
	}
}

// nativeRound drops the head start a round had while the metered reviewer
// was cooling down. Restarting each window when that ended never makes one
// shorter than it was.
func nativeRound(r v3.SnapshotRound, primary string) v3.SnapshotRound {
	if r.Early == nil {
		return r
	}
	r.Returned = maps.Clone(r.Returned)
	if r.Returned == nil {
		r.Returned = map[string]time.Time{}
	}
	later(r.Returned, primary, r.Early.Primary)
	for name, pauses := range r.Early.Pauses {
		for _, p := range pauses {
			later(r.Returned, name, p.To)
		}
	}
	r.Early = nil
	return r
}

// answers remembers when each reviewer last delivered, so an older notice
// about its account does not count once it is read again.
func answers(answered map[string]time.Time, j *v3.SnapshotJob) {
	owner, _, _ := strings.Cut(j.Pull.Repo, "/")
	for _, r := range j.History {
		if !r.Unbound && (r.Result == "clean" || r.Result == "findings") {
			later(answered, v3.Outage{Reviewer: r.Reviewer, Owner: owner}.Key(), r.Observed)
		}
	}
}

// merge adds a journal's reviewers. Evidence is filed under their names, so
// one name has to mean the same reviewer everywhere.
func merge(all, more map[string]v3.Reviewer) error {
	for name, r := range more {
		known, ok := all[name]
		if !ok {
			for other, have := range all {
				if r.Login != "" && strings.EqualFold(have.Login, r.Login) {
					return fmt.Errorf("%s is called %q here and %q elsewhere", r.Login, name, other)
				}
			}
			all[name] = r
			continue
		}
		if !strings.EqualFold(known.Login, r.Login) || known.Model != r.Model || known.Effort != r.Effort || known.AppSlug != r.AppSlug ||
			known.CheckName != r.CheckName || !slices.Equal(known.CleanReviews, r.CleanReviews) {
			return fmt.Errorf("reviewer %q is somebody else in another journal", name)
		}
		// How it is asked comes from the settings, which every journal
		// followed. What it costs only the journals know.
		known.EstimateCents = cmp.Or(known.EstimateCents, r.EstimateCents)
		known.Cleanup = cmp.Or(r.Cleanup, known.Cleanup)
		known.OSS = cmp.Or(known.OSS, r.OSS)
		all[name] = known
	}
	return nil
}
