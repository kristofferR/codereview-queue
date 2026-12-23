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
		Repos: map[string]v3.RepoRecord{}, Renames: maps.Clone(set.Renames), Prior: maps.Clone(hist.Jobs),
		Usage: map[string]int64{}, Until: map[string]time.Time{}, Last: map[string]time.Time{}, Receipts: map[string]v3.Receipt{},
		Outages: map[string]v3.Outage{}, Returns: map[string]time.Time{}, Answered: maps.Clone(hist.Answered), Noticed: maps.Clone(hist.Noticed),
	}
	for key, j := range out.Prior {
		out.Prior[key] = retried(j, hist.Primary)
	}
	// Unattended fixing also needed the writer's own consent. fixes is what
	// both together allowed.
	fixes := map[string]bool{}
	for _, r := range set.Repos {
		out.Repos[r.Repo], fixes[r.Repo] = v3.RepoRecord{Repo: r.Repo}, r.Autofix
	}
	if set.KeepRequests {
		out.Repos[v3.Everywhere] = v3.RepoRecord{Repo: v3.Everywhere, Options: v3.Options{KeepRequests: &set.KeepRequests}}
	}
	for _, owner := range set.Owners {
		out.Repos[owner+"/*"] = v3.RepoRecord{Repo: owner + "/*", Options: v3.Options{Autofix: &set.AutofixDefault}}
	}
	for repo, reason := range set.Excluded {
		owner, _, _ := strings.Cut(repo, "/")
		r := v3.RepoRecord{Repo: repo, Removed: true, Reason: reason}
		on, own := set.OwnAutofix[repo]
		if own && !on { // it stays off if somebody adds it
			r.Autofix = new(false)
		}
		if v3.ValidRepo(repo) && (slices.Contains(set.Owners, owner) || r.Autofix != nil) {
			out.Repos[repo] = r
		}
	}
	for _, o := range hist.Outages {
		out.Outages[o.Key()] = o
	}
	for _, o := range hist.Returns {
		out.Returns[o.Key()] = o.Back
	}
	inService := maps.Clone(hist.InService)
	later(out.Last, hist.Primary, hist.Last)
	later(out.Until, hist.Primary, hist.Until)

	reviewers := maps.Clone(set.Reviewers)
	owner := map[string]string{}   // repository to the journal that has it
	budgets := map[string]string{} // rule to the journal that spent on it
	asked := map[string]v3.Reviewer{}
	holdsAccount := hist.PrimaryOwner == ""
	rules := map[string][]v3.Rule{}
	for _, src := range sources {
		m := src.State.Imported
		if src.State.Native() {
			return nil, fmt.Errorf("%s already keeps its own settings and needs no move. Stop its crq-v3 and use it as it is: crq serve install --journal DIR, and CRQ_DIR=DIR in the settings file", src.Name)
		}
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
			r.Repo, fixes[repo] = repo, fixes[repo] && !slices.Contains(m.AutofixDisabled, repo) && slices.Contains(set.WriterAutofix, repo)
			out.Repos[repo] = r
		}
		holdsAccount = holdsAccount || hist.PrimaryOwner == m.FenceID
		if err := merge(reviewers, asked, snap.Policy.Reviewers); err != nil {
			return nil, fmt.Errorf("%s: %w", src.Name, err)
		}
		if err := lateHolds(m, snap, hist); err != nil {
			return nil, fmt.Errorf("%s: %w", src.Name, err)
		}
		for id := range budgetRules(snap) {
			if budgets[id] != "" {
				return nil, fmt.Errorf("budget %q is used in both %s and %s, rename one of the rules first", id, budgets[id], src.Name)
			}
			budgets[id] = src.Name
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
		// What was posted keeps the number it has there.
		posted := make([]uint64, len(snap.Commands))
		for i, c := range snap.Commands {
			posted[i] = cmp.Or(c.Marked, c.Handoff)
		}
		renumber(reflect.ValueOf(snap).Elem(), out.Seq)
		for i := range snap.Commands {
			if c := &snap.Commands[i]; c.Handoff != posted[i] {
				c.Marked = posted[i]
			} else {
				c.Marked = 0
			}
		}
		out.Seq = snap.Seq
		for key, j := range m.Jobs {
			if j.Hold {
				j.HoldReason = hist.Holds[key]
			}
			out.Prior[key] = retried(j, m.Primary)
		}
		accounts(out, snap, inService)
		if until := weeklyReset(m, snap); until.After(now) {
			later(out.Until, m.Primary, until)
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
		for i := range snap.Commands {
			// A refusal stands for the rules it was made under. The new number
			// is not known yet.
			if c := &snap.Commands[i]; c.Outcome != nil || c.PolicyRevision == snap.PolicyRevision {
				c.PolicyRevision = 0
			}
		}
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
		maps.Copy(out.Usage, snap.Usage)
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
	if !holdsAccount {
		return nil, fmt.Errorf("journal %s holds the metered account, include that journal", hist.PrimaryOwner)
	}
	for _, repo := range slices.Sorted(maps.Keys(set.Transferred)) {
		if _, reviewed := out.Repos[repo]; reviewed && owner[repo] == "" {
			return nil, fmt.Errorf("%s belongs to journal %s, include that journal", repo, set.Transferred[repo])
		}
	}
	for _, repo := range set.WriterAutofix {
		if owner[repo] == "" || !fixes[repo] {
			return nil, fmt.Errorf("--allow-autofix names %s, but no crq-v3 writer could fix there", repo)
		}
	}
	for repo, r := range out.Repos {
		owner, _, _ := strings.Cut(repo, "/")
		covering := out.Repos[owner+"/*"].Autofix
		_, own := set.OwnAutofix[repo]
		if inherits := covering != nil && *covering; v3.ValidRepo(repo) && !r.Removed && (own || fixes[repo] != inherits) {
			r.Autofix = new(fixes[repo])
			out.Repos[repo] = r
		}
	}
	for place, fix := range set.Fixes {
		r := out.Repos[place]
		if r.Removed {
			continue
		}
		r.Repo, r.FixModel, r.FixEffort, r.FixAttempts, r.FixFrom = place, fix.FixModel, fix.FixEffort, fix.FixAttempts, fix.FixFrom
		out.Repos[place] = r
	}

	maps.DeleteFunc(out.Outages, func(key string, o v3.Outage) bool {
		return inService[key].After(o.Since) || out.Answered[key].After(o.Since)
	})

	merged, err := mergeRules(set, rules)
	if err != nil {
		return nil, err
	}
	out.Policy = v3.Policy{Reviewers: reviewers, Rules: merged}
	out.Seq++
	out.PolicyRevision, out.PolicyBase, out.RepoPolicy = out.Seq, out.Seq, map[string]uint64{}
	for i := range out.Commands {
		out.Commands[i].PolicyRevision = cmp.Or(out.Commands[i].PolicyRevision, out.PolicyBase)
	}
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

// retried drops the commit from a request that the metered reviewer turned
// down for now. It was spent, but nobody is working on it, and only a
// transferred journal knows which reviewer the retry is for.
func retried(j v3.ImportedJob, primary string) v3.ImportedJob {
	if j.RetryAt.IsZero() {
		return j
	}
	j.Commands = slices.Clone(j.Commands)
	for i := range j.Commands {
		if c := &j.Commands[i]; c.Reviewer == primary && c.Head == j.Head {
			c.Head = ""
		}
	}
	return j
}

// answers remembers when each reviewer last delivered, so an older notice
// about its account does not count once it is read again.
func answers(answered map[string]time.Time, j *v3.SnapshotJob) {
	owner, _, _ := strings.Cut(j.Pull.Repo, "/")
	answer := func(name string, at time.Time) {
		later(answered, v3.Outage{Reviewer: name, Owner: owner}.Key(), at)
	}
	for _, r := range j.History {
		if !r.Unbound && (r.Result == "clean" || r.Result == "findings") {
			answer(r.Reviewer, r.Observed)
		}
	}
	for name, w := range j.Pull.Prior {
		answer(name, w.Observed)
	}
	for _, c := range j.Pull.PriorSummaries {
		answer(c.Reviewer, c.Completed)
	}
}

// merge adds a journal's reviewers. Evidence is filed under their names, so
// one name has to mean the same reviewer everywhere. asked holds what the
// earlier journals said.
func merge(all, asked, more map[string]v3.Reviewer) error {
	for _, name := range slices.Sorted(maps.Keys(more)) {
		r := more[name]
		known, ok := all[name]
		if !ok {
			for other, have := range all {
				if r.Login != "" && strings.EqualFold(have.Login, r.Login) {
					return fmt.Errorf("%s is called %q here and %q elsewhere", r.Login, name, other)
				}
			}
			all[name], asked[name] = r, r
			continue
		}
		if !strings.EqualFold(known.Login, r.Login) || known.Model != r.Model || known.Effort != r.Effort || known.AppSlug != r.AppSlug ||
			known.CheckName != r.CheckName || !slices.Equal(known.CleanReviews, r.CleanReviews) {
			return fmt.Errorf("reviewer %q is somebody else in another journal", name)
		}
		if old, twice := asked[name]; twice && (old.Cleanup != r.Cleanup || !reflect.DeepEqual(old.EstimateCents, r.EstimateCents)) {
			return fmt.Errorf("reviewer %q has another price or cleanup setting in another journal, make them agree first", name)
		}
		asked[name] = r
		// How it is asked comes from the settings, which every journal
		// followed. Only the journals know what it costs and what may
		// happen to its comments.
		known.EstimateCents, known.Cleanup = r.EstimateCents, r.Cleanup
		known.OSS = cmp.Or(r.OSS, known.OSS)
		all[name] = known
	}
	return nil
}

// lateHolds refuses a hold that somebody placed in 2.x after the journal took
// over. The journal never heard of it.
func lateHolds(m *v3.Import, snap *v3.Snapshot, hist *History) error {
	held := map[string]bool{}
	for key, j := range m.Jobs {
		held[key] = j.Hold // already there, whatever became of it since
	}
	for _, j := range snap.Jobs {
		held[j.Pull.Key()] = held[j.Pull.Key()] || j.Hold != ""
	}
	var late []string
	for key := range hist.Holds {
		if repo, ok := pullKey(key); ok && m.Contains(repo) && !held[key] {
			late = append(late, key)
		}
	}
	if len(late) == 0 {
		return nil
	}
	slices.Sort(late)
	return fmt.Errorf("2.x was told to hold %s after this journal took over. Hold it in the journal too, or lift it in 2.x", strings.Join(late, ", "))
}

// budgetRules are the rules money was or can still be spent on.
func budgetRules(snap *v3.Snapshot) map[string]bool {
	ids := map[string]bool{}
	for _, r := range snap.Policy.Rules {
		if r.BudgetCents != nil {
			ids[r.ID] = true
		}
	}
	for id := range snap.Usage {
		ids[id] = true
	}
	for _, c := range snap.Commands {
		for _, b := range c.Budgets {
			ids[b.Rule] = true
		}
	}
	return ids
}

// accounts adds a journal's word on the reviewer accounts. The newest notice
// counts, unless there is a later sign that the account works. Only a recorded
// return retires what was asked before it, an answer does not.
func accounts(out, snap *v3.Snapshot, inService map[string]time.Time) {
	for key, back := range snap.Returns {
		later(out.Returns, key, back)
		later(inService, key, back)
	}
	for key, o := range snap.Outages {
		if o.Since.After(out.Outages[key].Since) {
			out.Outages[key] = o
		}
	}
}

// weeklyReset is when an old journal's binding weekly allowance opens again,
// if it is used up now. 3.0 has no such cap, so it only delays the first
// request.
func weeklyReset(m *v3.Import, snap *v3.Snapshot) time.Time {
	if m.WeeklyLimit == nil || *m.WeeklyLimit == 0 || !slices.ContainsFunc(m.Repos, func(repo string) bool { return m.Grants(repo, m.Primary) }) {
		return time.Time{}
	}
	fires := snap.WeeklyFires
	if len(fires) < *m.WeeklyLimit {
		return time.Time{}
	}
	return fires[len(fires)-*m.WeeklyLimit].Add(7*24*time.Hour + time.Nanosecond)
}
