package v3

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Snapshot is the whole projection in a form that can be written down. A
// journal can start with one in place of the records it stands for, and the
// restored state then decides, accepts and rejects exactly as before.
//
// Every uint64 in it is a journal sequence number. Receipts are sequence
// numbers, so a journal that starts here continues from Seq. What another
// field already says (indexes, the last command per request) is rebuilt.
//
// Adding a field to State, or to anything it holds, means adding it here.
// TestSnapshotCoversTheProjection fails until it is.
type Snapshot struct {
	Version        uint8           `json:"version"` // JournalVersion of the program that took it
	Now            time.Time       `json:"now"`
	Seq            uint64          `json:"seq"`
	Imported       *Import         `json:"imported,omitzero"`
	Policy         Policy          `json:"policy"`
	PolicyRevision uint64          `json:"policy_revision,omitzero"`
	FleetRules     map[string]bool `json:"fleet_rules,omitzero"`
	// PRCommands are the comments that were used up, so none runs twice.
	PRCommands map[int64]time.Time `json:"pr_commands,omitzero"`
	// Repos is nil until the journal owns its settings.
	Repos          map[string]RepoRecord     `json:"repos,omitzero"`
	Filters        Filters                   `json:"filters,omitzero"`
	PolicyBase     uint64                    `json:"policy_base,omitzero"`
	SettingsRev    uint64                    `json:"settings_revision,omitzero"`
	RepoPolicy     map[string]uint64         `json:"repo_policy,omitzero"`
	Prior          map[string]ImportedJob    `json:"prior,omitzero"`
	Renames        map[string]string         `json:"renames,omitzero"`
	WeeklyFires    []time.Time               `json:"weekly_fires,omitzero"`
	Usage          map[string]int64          `json:"usage,omitzero"`
	Until          map[string]time.Time      `json:"until,omitzero"`
	Last           map[string]time.Time      `json:"last,omitzero"`
	CommentRetryAt time.Time                 `json:"comment_retry_at,omitzero"`
	Outages        map[string]Outage         `json:"outages,omitzero"`
	Returns        map[string]time.Time      `json:"returns,omitzero"`
	Answered       map[string]time.Time      `json:"answered,omitzero"`
	Noticed        map[string]time.Time      `json:"noticed,omitzero"`
	Untested       map[string]UntestedFix    `json:"untested,omitzero"`
	Busy           map[string][]SnapshotSpan `json:"busy,omitzero"`
	Activity       []Activity                `json:"activity,omitzero"`
	InFlight       []SnapshotLease           `json:"in_flight,omitzero"`
	Pending        []PendingReview           `json:"pending,omitzero"`
	Receipts       map[string]Receipt        `json:"receipts,omitzero"`
	Commands       []SnapshotCommand         `json:"commands,omitzero"`
	Reports        []SnapshotReport          `json:"reports,omitzero"`
	Jobs           []SnapshotJob             `json:"jobs,omitzero"`
}

// SnapshotSpan is a time a reviewer could not be asked, or an allowance limit
// from when it was reported.
type SnapshotSpan struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// SnapshotLease is a reviewer slot. A zero end is open-ended.
type SnapshotLease struct {
	Request
	Until time.Time `json:"until,omitzero"`
}

type SnapshotCommand struct {
	Command
	Budgets []Budget `json:"budgets,omitzero"`
}

type SnapshotReport struct {
	ReportRecord
	// Restored says its sender is gone, so only a confirmation settles it.
	Restored bool `json:"restored,omitzero"`
	Fence    bool `json:"fence,omitzero"`
}

type SnapshotJob struct {
	Pull          Pull                          `json:"pull"`
	Hold          string                        `json:"hold,omitzero"`
	HeldAt        time.Time                     `json:"held_at,omitzero"`
	V2Repaired    bool                          `json:"v2_repaired,omitzero"`
	Merge         *MergeRecord                  `json:"merge,omitzero"`
	Propagated    map[string]bool               `json:"propagated,omitzero"`
	Work          *SnapshotWork                 `json:"work,omitzero"`
	Fixes         []Fix                         `json:"fixes,omitzero"`
	Fixed         map[string]FixedThread        `json:"fixed,omitzero"`
	LastStack     *SnapshotWork                 `json:"last_stack,omitzero"`
	WorkIsStack   bool                          `json:"work_is_stack,omitzero"` // the last stack grant is Work itself
	ChildGrant    string                        `json:"child_grant,omitzero"`   // the child PR whose Work reserves this one
	ObservedHead  string                        `json:"observed_head,omitzero"`
	ReadStartedAt time.Time                     `json:"read_started_at,omitzero"`
	ReadTimed     bool                          `json:"read_timed,omitzero"`
	ReviewedHeads int                           `json:"reviewed_heads,omitzero"`
	Updated       time.Time                     `json:"updated,omitzero"`
	GateSince     time.Time                     `json:"gate_since,omitzero"`
	ReadySince    time.Time                     `json:"ready_since,omitzero"`
	Changed       time.Time                     `json:"changed,omitzero"`
	HeadSince     time.Time                     `json:"head_since,omitzero"`
	Revision      uint64                        `json:"revision,omitzero"`
	Unverified    bool                          `json:"unverified,omitzero"`
	History       []Review                      `json:"history,omitzero"`
	Observed      []SnapshotSeen                `json:"observed,omitzero"`
	Resolutions   []Resolution                  `json:"resolutions,omitzero"`
	ChangeText    *ChangeText                   `json:"change_text,omitzero"`
	Rounds        map[string]SnapshotRound      `json:"rounds,omitzero"`
	Open          []Finding                     `json:"open,omitzero"`
	Settled       []SnapshotSettled             `json:"settled,omitzero"`
	Threads       map[string]bool               `json:"threads,omitzero"`
	Reopened      map[string]uint64             `json:"reopened,omitzero"`
	Refusals      map[string]SnapshotRefusal    `json:"refusals,omitzero"`
	Comparisons   map[uint64]SnapshotComparison `json:"comparisons,omitzero"`
	ModelFindings []SnapshotModelFinding        `json:"model_findings,omitzero"`
}

// SnapshotSeen is one review from the last complete read. Most are also in
// the history, one-based, and repeating their bodies would double the file.
type SnapshotSeen struct {
	History int     `json:"history,omitzero"`
	Review  *Review `json:"review,omitzero"`
}

type SnapshotSettled struct {
	Head string    `json:"head,omitzero"`
	ID   string    `json:"id"`
	At   time.Time `json:"at"`
}

type SnapshotRefusal struct {
	Handoff  uint64    `json:"handoff,omitzero"`
	Comment  int64     `json:"comment,omitzero"`
	Observed time.Time `json:"observed,omitzero"`
	At       time.Time `json:"at,omitzero"`
}

type SnapshotComparison struct {
	Head string `json:"head,omitzero"`
	Base string `json:"base,omitzero"`
}

type SnapshotModelFinding struct {
	Head    string `json:"head,omitzero"`
	ID      string `json:"id"`
	Handoff uint64 `json:"handoff"`
}

type SnapshotRound struct {
	Came              time.Time                  `json:"came,omitzero"`
	Started           time.Time                  `json:"started,omitzero"`
	Early             *SnapshotEarly             `json:"early,omitzero"`
	Sequence          uint64                     `json:"sequence,omitzero"`
	Priority          uint64                     `json:"priority,omitzero"`
	ConfirmationAfter time.Time                  `json:"confirmation_after,omitzero"`
	ConfirmationSeq   uint64                     `json:"confirmation_seq,omitzero"`
	ConfirmOnly       string                     `json:"confirm_only,omitzero"`
	Again             map[string]Asked           `json:"again,omitzero"`
	Cancelled         time.Time                  `json:"cancelled,omitzero"`
	Freed             uint64                     `json:"freed,omitzero"`
	LegacyPass        *SnapshotPass              `json:"legacy_pass,omitzero"`
	ConfirmPending    bool                       `json:"confirm_pending,omitzero"`
	RepeatedDismissal bool                       `json:"repeated_dismissal,omitzero"`
	Reviewed          bool                       `json:"reviewed,omitzero"`
	Attempts          map[string]SnapshotAttempt `json:"attempts,omitzero"`
	ImportRuns        []ImportedRun              `json:"import_runs,omitzero"`
	Returned          map[string]time.Time       `json:"returned,omitzero"`
	Opened            map[string]time.Time       `json:"opened,omitzero"`
}

type SnapshotAttempt struct {
	Handoff   uint64           `json:"handoff,omitzero"`
	Requested time.Time        `json:"requested,omitzero"`
	Result    string           `json:"result,omitzero"`
	Observed  time.Time        `json:"observed,omitzero"`
	Answered  time.Time        `json:"answered,omitzero"`
	Updates   []SnapshotUpdate `json:"updates,omitzero"`
}

type SnapshotUpdate struct {
	At           time.Time `json:"at"`
	Result       string    `json:"result,omitzero"`
	GitHub       bool      `json:"github,omitzero"`
	Since        time.Time `json:"since,omitzero"`
	DatedSummary bool      `json:"dated_summary,omitzero"`
	Check        bool      `json:"check,omitzero"`
	AccountOut   bool      `json:"account_out,omitzero"`
}

type SnapshotPass struct {
	Threads   map[string]string          `json:"threads,omitzero"`
	Started   time.Time                  `json:"started,omitzero"`
	Attempts  map[string]SnapshotAttempt `json:"attempts,omitzero"`
	Dismissed bool                       `json:"dismissed,omitzero"`
}

type SnapshotEarly struct {
	Primary time.Time                  `json:"primary,omitzero"`
	Retry   time.Time                  `json:"retry,omitzero"`
	Pauses  map[string][]SnapshotPause `json:"pauses,omitzero"`
}

type SnapshotPause struct {
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Staged bool      `json:"staged,omitzero"`
}

type SnapshotWork struct {
	Work
	StackConfirmed bool                `json:"stack_confirmed,omitzero"`
	Lease          Duration            `json:"lease,omitzero"`
	Assignment     *SnapshotAssignment `json:"assignment,omitzero"`
	CoveredCommit  string              `json:"covered_commit,omitzero"`
}

type SnapshotAssignment struct {
	Base         string           `json:"base,omitzero"`
	Confirmation uint64           `json:"confirmation,omitzero"`
	Findings     []SnapshotSource `json:"findings,omitzero"`
	Failures     []Check          `json:"failures,omitzero"`
	MergeFix     bool             `json:"merge_fix,omitzero"`
	Conflict     bool             `json:"conflict,omitzero"`
	Reason       string           `json:"reason,omitzero"`
}

type SnapshotSource struct {
	Finding  Finding   `json:"finding"`
	Request  Request   `json:"request"`
	Handoff  uint64    `json:"handoff,omitzero"`
	Comment  int64     `json:"comment,omitzero"`
	URL      string    `json:"url,omitzero"`
	Body     string    `json:"body,omitzero"`
	Settled  time.Time `json:"settled,omitzero"`
	Reopened uint64    `json:"reopened,omitzero"`
}

// Snapshot describes the current projection. It shares event data with the
// state, so encode it before the state changes.
func (s *State) Snapshot() (*Snapshot, error) {
	if s.legacy {
		return nil, errors.New("the historical scheduler has no snapshot")
	}
	n := &Snapshot{
		Version: JournalVersion, Now: s.Now, Seq: s.Seq, Imported: s.Imported,
		Policy: s.Policy, PolicyRevision: s.PolicyRevision, FleetRules: s.fleetRules, PRCommands: s.prCommands,
		WeeklyFires: s.weeklyFires, Usage: s.Usage, Until: s.Until, Last: s.Last,
		CommentRetryAt: s.commentRetryAt, Outages: s.outages, Returns: s.returns, Receipts: s.receipts,
		Repos: s.repos, Filters: s.filters, PolicyBase: s.policyBase, RepoPolicy: s.repoPolicy, SettingsRev: s.settingsRevision,
		Prior: s.Prior, Renames: s.renames, Answered: s.answered, Noticed: s.noticed, Untested: s.untested,
		Busy: snapshotSpans(s.busy), Activity: s.activity,
	}
	for req, until := range s.inFlight {
		n.InFlight = append(n.InFlight, SnapshotLease{req, until})
	}
	slices.SortFunc(n.InFlight, func(a, b SnapshotLease) int { return compareRequests(a.Request, b.Request) })
	for _, id := range slices.Sorted(maps.Keys(s.pending)) {
		n.Pending = append(n.Pending, PendingReview{s.pending[id], id})
	}
	for _, c := range s.Commands() {
		n.Commands = append(n.Commands, SnapshotCommand{c, c.budgets})
	}
	for _, r := range s.reports {
		n.Reports = append(n.Reports, SnapshotReport{r, r.restored, r.fence})
	}
	for _, key := range s.Keys() {
		j, err := s.snapshotJob(s.Jobs[key])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		n.Jobs = append(n.Jobs, j)
	}
	return n, nil
}

func compareRequests(a, b Request) int {
	return cmp.Or(strings.Compare(a.Repo, b.Repo), cmp.Compare(a.PR, b.PR), strings.Compare(a.Head, b.Head), strings.Compare(a.Reviewer, b.Reviewer))
}

func (s *State) snapshotJob(j *Job) (SnapshotJob, error) {
	n := SnapshotJob{
		Pull: j.Pull, Hold: j.Hold, HeldAt: j.heldAt, V2Repaired: j.v2Repaired, Merge: j.merge, Propagated: j.propagated,
		Work: snapshotWork(j.Work), Fixes: j.fixes, Fixed: j.fixed, ObservedHead: j.observedHead, ReadStartedAt: j.readStartedAt, ReadTimed: j.readTimed,
		ReviewedHeads: j.ReviewedHeads, Updated: j.Updated, GateSince: j.gateSince, ReadySince: j.readySince, Changed: j.changed, HeadSince: j.headSince, Revision: j.Revision, Unverified: j.Unverified,
		History: j.History, Resolutions: j.Resolutions, ChangeText: j.changeText, Threads: j.threads, Reopened: j.reopened,
	}
	if j.lastStack != nil {
		if n.WorkIsStack = j.lastStack == j.Work; !n.WorkIsStack {
			n.LastStack = snapshotWork(j.lastStack)
		}
	}
	if w := j.childGrant; w != nil {
		n.ChildGrant = w.Key()
		if child := s.Jobs[n.ChildGrant]; child == nil || child.Work != w {
			return n, errors.New("reserved by a stack grant its child no longer holds")
		}
	}
	n.Observed = convertAll(j.observed, func(r Review) SnapshotSeen {
		for _, i := range j.seen[r.evidenceKey()] {
			if reflect.DeepEqual(j.History[i], r) {
				return SnapshotSeen{History: i + 1}
			}
		}
		return SnapshotSeen{Review: &r}
	})
	n.Rounds = convert(j.Rounds, snapshotRound)
	for k, f := range j.open {
		if k != (findingKey{f.Head, f.ID}) {
			return n, fmt.Errorf("finding %q is filed under another commit", f.ID)
		}
		n.Open = append(n.Open, f)
	}
	slices.SortFunc(n.Open, func(a, b Finding) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), strings.Compare(a.Head, b.Head))
	})
	for k, at := range j.settled {
		n.Settled = append(n.Settled, SnapshotSettled{k.head, k.id, at})
	}
	slices.SortFunc(n.Settled, func(a, b SnapshotSettled) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), strings.Compare(a.Head, b.Head))
	})
	n.Refusals = convert(j.refusals, func(r seenRefusal) SnapshotRefusal {
		return SnapshotRefusal{r.handoff, r.comment, r.observed, r.at}
	})
	n.Comparisons = convert(j.comparisons, func(c modelComparison) SnapshotComparison { return SnapshotComparison{c.head, c.base} })
	for k, handoff := range j.modelFindings {
		n.ModelFindings = append(n.ModelFindings, SnapshotModelFinding{k.head, k.id, handoff})
	}
	slices.SortFunc(n.ModelFindings, func(a, b SnapshotModelFinding) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), strings.Compare(a.Head, b.Head))
	})
	return n, nil
}

// convert and convertAll keep nil apart from empty. Some maps are only made
// on first use.
func convert[K comparable, V, W any](in map[K]V, fn func(V) W) map[K]W {
	if in == nil {
		return nil
	}
	out := make(map[K]W, len(in))
	for k, v := range in {
		out[k] = fn(v)
	}
	return out
}

func convertAll[V, W any](in []V, fn func(V) W) []W {
	if in == nil {
		return nil
	}
	out := make([]W, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}

func snapshotSpans(in map[string][]span) map[string][]SnapshotSpan {
	return convert(in, func(spans []span) []SnapshotSpan {
		return convertAll(spans, func(b span) SnapshotSpan { return SnapshotSpan{b.from, b.to} })
	})
}

func restoreSpans(in map[string][]SnapshotSpan) map[string][]span {
	return convert(in, func(spans []SnapshotSpan) []span {
		return convertAll(spans, func(b SnapshotSpan) span { return span{b.From, b.To} })
	})
}

func snapshotRound(r *Round) SnapshotRound {
	n := SnapshotRound{
		Started: r.Started, Sequence: r.Sequence, Priority: r.Priority, ConfirmationAfter: r.ConfirmationAfter,
		Came: r.came, ConfirmationSeq: r.confirmationSeq, ConfirmOnly: r.confirmOnly, Again: r.again, Cancelled: r.cancelled, Freed: r.freed, ConfirmPending: r.confirmPending, RepeatedDismissal: r.repeatedDismissal,
		Reviewed: r.reviewed, Attempts: convert(r.attempts, snapshotAttempt), ImportRuns: r.importRuns, Returned: r.returned, Opened: r.opened,
	}
	if w := r.early; w != nil {
		n.Early = &SnapshotEarly{Primary: w.primary, Retry: w.retry, Pauses: convert(w.pauses, func(in []reviewPause) []SnapshotPause {
			return convertAll(in, func(p reviewPause) SnapshotPause { return SnapshotPause{p.from, p.to, p.staged} })
		})}
	}
	if p := r.legacyPass; p != nil {
		n.LegacyPass = &SnapshotPass{Threads: p.threads, Started: p.started, Attempts: convert(p.attempts, snapshotAttempt), Dismissed: p.dismissed}
	}
	return n
}

func snapshotAttempt(a attempt) SnapshotAttempt {
	return SnapshotAttempt{Handoff: a.handoff, Requested: a.requested,
		Result: a.current.result, Observed: a.current.observed, Answered: a.current.answered,
		Updates: convertAll(a.updates, func(u reviewUpdate) SnapshotUpdate {
			return SnapshotUpdate{u.at, u.result, u.github, u.since, u.datedSummary, u.check, u.accountOut}
		})}
}

func snapshotWork(w *Work) *SnapshotWork {
	if w == nil {
		return nil
	}
	n := &SnapshotWork{Work: *w, StackConfirmed: w.stackConfirmed, Lease: Duration(w.lease), CoveredCommit: w.coveredCommit}
	if a := w.assignment; a != nil {
		n.Assignment = &SnapshotAssignment{Base: a.base, Confirmation: a.confirmation, MergeFix: a.mergeFix, Conflict: a.conflict, Reason: a.reason}
		for f, src := range a.findings {
			n.Assignment.Findings = append(n.Assignment.Findings,
				SnapshotSource{f, src.Request, src.handoff, src.comment, src.url, src.body, src.settled, src.reopened})
		}
		slices.SortFunc(n.Assignment.Findings, func(a, b SnapshotSource) int {
			x, y := a.Finding, b.Finding
			return cmp.Or(strings.Compare(x.ID, y.ID), strings.Compare(x.Head, y.Head))
		})
		n.Assignment.Failures = slices.SortedFunc(maps.Keys(a.failures), func(a, b Check) int {
			return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.AppSlug, b.AppSlug), strings.Compare(a.ID, b.ID), strings.Compare(a.URL, b.URL))
		})
	}
	return n
}

// KeepMerged is how long a merged pull request stays after its last change.
// It outlasts the weekly review allowance and leaves time to look back, to
// settle with others what the journal already holds and to clean up checkouts.
const KeepMerged = 14 * 24 * time.Hour

// GitHub reruns a workflow for this long. Two pull requests can share the run.
const rerunLimit = 30 * 24 * time.Hour

// outstanding names every pull request that something is still owed on. Trim
// never drops one. A new kind of claim or reservation belongs here.
//
// A delivered request that nobody answered is not one. Its charge is counted,
// and on a merged pull request no answer could matter.
func (n *Snapshot) outstanding() map[string]bool {
	owed := map[string]bool{}
	for _, j := range n.Jobs {
		if j.Unverified || j.Hold != "" || j.ChildGrant != "" || j.Work != nil && !j.Work.Acknowledged || j.Merge != nil && j.Merge.Pending() {
			owed[j.Pull.Key()] = true
		}
	}
	for _, l := range n.InFlight {
		if l.Until.IsZero() || l.Until.After(n.Now) {
			owed[l.Key()] = true
		}
	}
	// An account shared with v2 is settled there, which no record here says.
	m := n.Imported
	shared := m != nil && m.FenceID != "" && m.SharedPrimary
	for _, c := range n.Commands {
		if c.Unconfirmed() || c.Tidy != nil && c.Tidy.Status == TidyReserved || shared && c.Reviewer == m.Primary {
			owed[c.Key()] = true
		}
	}
	for _, r := range n.Reports {
		if r.Pending() || r.Grant.Kind == "rerun" && r.Outcome.Status == "confirmed" && n.Now.Before(r.ReservedAt.Add(rerunLimit)) {
			owed[r.Grant.Key()] = true
		}
	}
	return owed
}

// Trim leaves out what no later decision needs, so a journal that starts with
// the snapshot stays small.
//
// A closed pull request can reopen. It keeps every fact that prevents a
// repeat: who was asked and answered on which commit, receipts, rulings and
// claims. Only text goes that the next GitHub read brings back.
//
// A merged one cannot reopen, so nothing can be asked, answered or claimed on
// it again. After KeepMerged it goes entirely. What was spent stays, and so
// does the reply to each request ID, or a late retry would take other work.
func (n *Snapshot) Trim() {
	owed, gone := n.outstanding(), map[string]bool{}
	jobs := make([]SnapshotJob, 0, len(n.Jobs))
	for _, j := range n.Jobs {
		key, p := j.Pull.Key(), j.Pull
		if p.Merged && !owed[key] && !n.Now.Before(j.Changed.Add(KeepMerged)) {
			gone[key] = true
			continue
		}
		// An open claim compares the text it was given with the current one.
		claimed := j.Work != nil && !j.Work.Acknowledged
		if p.Closed && !j.Unverified && !claimed && j.ObservedHead != "" {
			j.dropText()
		}
		jobs = append(jobs, j)
	}
	n.Jobs = jobs
	n.drop(gone)
}

// drop leaves out everything about some pull requests.
func (n *Snapshot) drop(gone map[string]bool) {
	if len(gone) == 0 {
		return
	}
	n.Jobs = slices.DeleteFunc(slices.Clone(n.Jobs), func(j SnapshotJob) bool { return gone[j.Pull.Key()] })
	n.InFlight = slices.DeleteFunc(slices.Clone(n.InFlight), func(l SnapshotLease) bool { return gone[l.Key()] })
	n.Pending = slices.DeleteFunc(slices.Clone(n.Pending), func(p PendingReview) bool { return gone[p.Key()] })
	n.Commands = slices.DeleteFunc(slices.Clone(n.Commands), func(c SnapshotCommand) bool { return gone[c.Key()] })
	n.Reports = slices.DeleteFunc(slices.Clone(n.Reports), func(r SnapshotReport) bool { return gone[r.Grant.Key()] })
}

func (j *SnapshotJob) dropText() {
	j.Pull.Checks = nil
	j.History = slices.Clone(j.History)
	for i := range j.History {
		// GitHub cannot bring back what a local worker reported. The findings
		// stay either way, since reports count them for each earlier commit.
		if r := &j.History[i]; r.Handoff == 0 {
			r.Body = ""
		}
	}
	j.Observed = slices.Clone(j.Observed)
	for i, o := range j.Observed {
		if o.Review != nil {
			r := *o.Review
			r.Body = ""
			j.Observed[i].Review = &r
		}
	}
}

// Validate says why the snapshot cannot start a journal. It checks what the
// projection relies on without looking: every receipt has its round, and no
// number lies past Seq, where a new record could take it again.
func (n *Snapshot) Validate() error {
	switch {
	case n.Version < 21 || n.Version > JournalVersion:
		return fmt.Errorf("unsupported snapshot version %d", n.Version)
	case n.Now.IsZero() || max(n.PolicyRevision, n.PolicyBase) > n.Seq:
		return errors.New("a snapshot needs its time and the sequence it reached")
	case n.Imported != nil && !slices.IsSorted(n.Imported.Repos):
		return errors.New("imported repositories must be sorted")
	}
	if err := n.Policy.Validate(); err != nil {
		return err
	}
	for repo, revision := range n.RepoPolicy {
		if revision > n.Seq {
			return fmt.Errorf("policy of %s is past the snapshot", repo)
		}
	}
	for repo, r := range n.Repos {
		if !ValidRepo(repo) && !r.covers() || r.Repo != repo || repo == Everywhere && n.Version < 24 {
			return fmt.Errorf("settings of %s are filed under %q", r.Repo, repo)
		}
		if err := r.checkFixes(n.Version); err != nil {
			return fmt.Errorf("settings of %s: %w", repo, err)
		}
	}
	jobs := make(map[string]*SnapshotJob, len(n.Jobs))
	for i := range n.Jobs {
		j := &n.Jobs[i]
		key := j.Pull.Key()
		err := j.validate(n.Seq)
		if jobs[key] != nil {
			err = errors.New("listed twice")
		}
		if err != nil {
			return fmt.Errorf("snapshot of %s: %w", key, err)
		}
		jobs[key] = j
	}
	for i := range n.Jobs {
		if key := n.Jobs[i].ChildGrant; key != "" {
			if child := jobs[key]; child == nil || child.Work == nil || child.Work.Runner != "stack" || child.Work.Acknowledged {
				return fmt.Errorf("snapshot lost the stack grant on %s", key)
			}
		}
	}
	// Settling a receipt reads its job and round.
	known := func(req Request, receipt uint64) error {
		if j := jobs[req.Key()]; j == nil || receipt > n.Seq {
			return fmt.Errorf("snapshot lost the job of receipt %d on %s", receipt, req.Key())
		} else if _, ok := j.Rounds[req.Head]; !ok {
			return fmt.Errorf("snapshot lost the round of receipt %d on %s at %s", receipt, req.Key(), req.Head)
		}
		return nil
	}
	pending := make(map[uint64]Request, len(n.Pending))
	for _, p := range n.Pending {
		if err := known(p.Request, p.Handoff); err != nil {
			return err
		}
		if _, dup := pending[p.Handoff]; dup || p.Handoff == 0 {
			return fmt.Errorf("receipt %d is outstanding twice", p.Handoff)
		}
		pending[p.Handoff] = p.Request
	}
	for _, l := range n.InFlight {
		if err := known(l.Request, 0); err != nil {
			return err
		}
	}
	// These only repeat an old reply, and may outlive the job.
	for id, r := range n.Receipts {
		if r.Handoff == 0 || r.Handoff > n.Seq {
			return fmt.Errorf("request %s has no receipt from before the snapshot", id)
		}
	}
	for i, c := range n.Commands {
		if err := known(c.Request, c.Handoff); err != nil {
			return err
		}
		if c.Handoff == 0 || i > 0 && c.Handoff <= n.Commands[i-1].Handoff || c.Unconfirmed() && pending[c.Handoff] != c.Request {
			return fmt.Errorf("command %d is out of order or no longer owed", c.Handoff)
		}
	}
	for i, r := range n.Reports {
		if jobs[r.Grant.Key()] == nil || r.Receipt == 0 || r.Receipt > n.Seq || i > 0 && r.Receipt <= n.Reports[i-1].Receipt {
			return fmt.Errorf("report %d is out of order or lost its job", r.Receipt)
		}
	}
	return nil
}

func (n *SnapshotJob) validate(seq uint64) error {
	if !ValidRepo(n.Pull.Repo) || n.Pull.PR <= 0 {
		return errors.New("invalid pull request")
	}
	if _, ok := n.Rounds[n.Pull.Head]; !ok {
		return errors.New("no round for the current head")
	}
	last := n.Revision
	for _, r := range n.Rounds {
		last = max(last, r.Sequence, r.Priority, r.ConfirmationSeq)
		for _, a := range r.Attempts {
			last = max(last, a.Handoff)
		}
	}
	if w := n.Work; w != nil {
		if last = max(last, w.Receipt); w.Key() != n.Pull.Key() || w.Receipt == 0 {
			return errors.New("work belongs to another pull request")
		}
	} else if n.WorkIsStack {
		return errors.New("lost its stack grant")
	}
	if m := n.Merge; m != nil {
		if last = max(last, m.Receipt); m.Key() != n.Pull.Key() || m.Receipt == 0 {
			return errors.New("an automatic merge belongs to another pull request")
		}
	}
	if last > seq {
		return fmt.Errorf("sequence %d is past the snapshot", last)
	}
	for _, o := range n.Observed {
		if (o.Review == nil) == (o.History == 0) || o.History < 0 || o.History > len(n.History) {
			return errors.New("an observed review is missing")
		}
	}
	for _, f := range n.ModelFindings {
		if _, ok := n.Comparisons[f.Handoff]; !ok {
			return errors.New("a model finding lost its comparison")
		}
	}
	return nil
}

// Restore rebuilds the projection from a valid snapshot. The two share data,
// so use only one of them afterwards.
func (n *Snapshot) Restore() (*State, error) {
	if err := n.Validate(); err != nil {
		return nil, err
	}
	return n.state(), nil
}

func (n *Snapshot) state() *State {
	s := New()
	s.version, s.Now, s.Seq, s.Imported = n.Version, n.Now, n.Seq, n.Imported
	s.Policy, s.PolicyRevision, s.weeklyFires, s.commentRetryAt = n.Policy, n.PolicyRevision, n.WeeklyFires, n.CommentRetryAt
	s.repos, s.filters, s.policyBase, s.Prior, s.renames = n.Repos, n.Filters, n.PolicyBase, n.Prior, n.Renames
	if s.Native() {
		s.repoPolicy = map[string]uint64{} // always made together
	}
	s.settingsRevision, s.activity = n.SettingsRev, slices.Clone(n.Activity)
	if n.Version < 24 {
		s.repos = convert(n.Repos, RepoRecord.spelledOut)
	}
	keep(&s.repoPolicy, n.RepoPolicy)
	keep(&s.busy, restoreSpans(n.Busy))
	keep(&s.answered, n.Answered)
	keep(&s.noticed, n.Noticed)
	keep(&s.untested, n.Untested)
	keep(&s.fleetRules, n.FleetRules)
	keep(&s.prCommands, n.PRCommands)
	keep(&s.Usage, n.Usage)
	keep(&s.Until, n.Until)
	keep(&s.Last, n.Last)
	keep(&s.outages, n.Outages)
	keep(&s.returns, n.Returns)
	keep(&s.receipts, n.Receipts)
	for i := range n.Jobs {
		s.Jobs[n.Jobs[i].Pull.Key()] = n.Jobs[i].job()
	}
	for i := range n.Jobs {
		if child := n.Jobs[i].ChildGrant; child != "" {
			s.Jobs[n.Jobs[i].Pull.Key()].childGrant = s.Jobs[child].Work
		}
	}
	for _, l := range n.InFlight {
		s.inFlight[l.Request] = l.Until
	}
	for _, p := range n.Pending {
		s.pending[p.Handoff] = p.Request
	}
	for _, c := range n.Commands { // in order, so the latest stays
		c.Command.budgets = c.Budgets
		s.commands[c.Handoff] = c.Command
		s.latestCommand[c.Request] = c.Handoff
	}
	for i, r := range n.Reports {
		r.ReportRecord.restored, r.ReportRecord.fence = r.Restored, r.Fence
		s.reports = append(s.reports, r.ReportRecord)
		s.Jobs[r.Grant.Key()].lastReport = i + 1
	}
	return s
}

// Clone copies everything, to try a change on. It costs as much as writing
// the state down.
func (s *State) Clone() (*State, error) {
	n, err := s.Snapshot()
	if err != nil {
		return nil, err
	}
	n.Activity = nil // it is most of the text, and copied as it is below
	data, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	var copied Snapshot
	if err := json.Unmarshal(data, &copied); err != nil {
		return nil, err
	}
	copied.Activity = s.activity
	return copied.state(), nil
}

// A snapshot starts a journal, or stands in the middle of one put back
// together from its segments. There it must follow the record it was taken at.
func (s *State) checkRestore(e Event) error {
	n := e.Restore
	if e.Version != n.Version || !e.At.Equal(n.Now) {
		return errors.New("a snapshot keeps the version and time it was taken with")
	}
	if s.Seq != 0 && (s.Seq != n.Seq || !s.Now.Equal(n.Now)) {
		return fmt.Errorf("snapshot of sequence %d cannot follow sequence %d", n.Seq, s.Seq)
	}
	return n.Validate()
}

// keep leaves New's empty map in place of an absent one.
func keep[M ~map[K]V, K comparable, V any](dst *M, src M) {
	if src != nil {
		*dst = src
	}
}

func (n *SnapshotJob) job() *Job {
	j := &Job{
		Pull: n.Pull, Hold: n.Hold, heldAt: n.HeldAt, v2Repaired: n.V2Repaired, merge: n.Merge, propagated: n.Propagated, Work: n.Work.work(), fixes: n.Fixes, fixed: n.Fixed, lastStack: n.LastStack.work(),
		observedHead: n.ObservedHead, readStartedAt: n.ReadStartedAt, readTimed: n.ReadTimed,
		ReviewedHeads: n.ReviewedHeads, Updated: n.Updated, gateSince: n.GateSince, readySince: n.ReadySince, changed: n.Changed, headSince: n.HeadSince, Revision: n.Revision, Unverified: n.Unverified,
		History: n.History, Resolutions: n.Resolutions, changeText: n.ChangeText, reopened: n.Reopened,
		Rounds: map[string]*Round{}, open: map[findingKey]Finding{}, settled: map[findingKey]time.Time{},
		threads: map[string]bool{}, seen: map[evidenceKey][]int{},
	}
	if n.WorkIsStack {
		j.lastStack = j.Work
	}
	keep(&j.threads, n.Threads)
	for i, r := range n.History {
		key := r.evidenceKey()
		j.seen[key] = append(j.seen[key], i)
	}
	j.observed = convertAll(n.Observed, func(o SnapshotSeen) Review {
		if o.Review != nil {
			return *o.Review
		}
		return n.History[o.History-1]
	})
	for head, r := range n.Rounds {
		j.Rounds[head] = r.round()
	}
	for _, f := range n.Open {
		j.open[findingKey{f.Head, f.ID}] = f
	}
	for _, f := range n.Settled {
		j.settled[findingKey{f.Head, f.ID}] = f.At
	}
	j.refusals = convert(n.Refusals, func(r SnapshotRefusal) seenRefusal {
		return seenRefusal{r.Handoff, r.Comment, r.Observed, r.At}
	})
	j.comparisons = convert(n.Comparisons, func(c SnapshotComparison) modelComparison { return modelComparison{c.Head, c.Base} })
	if j.comparisons != nil {
		j.modelFindings = map[findingKey]uint64{} // always made together
	}
	for _, f := range n.ModelFindings {
		j.modelFindings[findingKey{f.Head, f.ID}] = f.Handoff
	}
	return j
}

func (n SnapshotRound) round() *Round {
	r := &Round{
		Started: n.Started, Sequence: n.Sequence, Priority: n.Priority, ConfirmationAfter: n.ConfirmationAfter,
		came: n.Came, confirmationSeq: n.ConfirmationSeq, confirmOnly: n.ConfirmOnly, again: n.Again, cancelled: n.Cancelled, freed: n.Freed, confirmPending: n.ConfirmPending, repeatedDismissal: n.RepeatedDismissal,
		reviewed: n.Reviewed, attempts: map[string]attempt{}, importRuns: n.ImportRuns, returned: n.Returned, opened: n.Opened,
	}
	keep(&r.attempts, convert(n.Attempts, SnapshotAttempt.attempt))
	if w := n.Early; w != nil {
		r.early = &earlyReview{primary: w.Primary, retry: w.Retry, pauses: map[string][]reviewPause{}}
		keep(&r.early.pauses, convert(w.Pauses, func(in []SnapshotPause) []reviewPause {
			return convertAll(in, func(p SnapshotPause) reviewPause { return reviewPause{p.From, p.To, p.Staged} })
		}))
	}
	if p := n.LegacyPass; p != nil {
		r.legacyPass = &carriedPass{threads: map[string]string{}, started: p.Started, attempts: convert(p.Attempts, SnapshotAttempt.attempt), dismissed: p.Dismissed}
		keep(&r.legacyPass.threads, p.Threads)
	}
	return r
}

func (n SnapshotAttempt) attempt() attempt {
	return attempt{handoff: n.Handoff, requested: n.Requested, current: verdict{n.Result, n.Observed, n.Answered},
		updates: convertAll(n.Updates, func(u SnapshotUpdate) reviewUpdate {
			return reviewUpdate{at: u.At, result: u.Result, github: u.GitHub, since: u.Since,
				datedSummary: u.DatedSummary, check: u.Check, accountOut: u.AccountOut}
		})}
}

func (n *SnapshotWork) work() *Work {
	if n == nil {
		return nil
	}
	w := n.Work
	w.stackConfirmed, w.lease, w.coveredCommit = n.StackConfirmed, time.Duration(n.Lease), n.CoveredCommit
	if a := n.Assignment; a != nil {
		w.assignment = &manualAssignment{base: a.Base, confirmation: a.Confirmation, mergeFix: a.MergeFix, conflict: a.Conflict, reason: a.Reason,
			findings: map[Finding]manualSource{}, failures: map[Check]bool{}}
		for _, f := range a.Findings {
			w.assignment.findings[f.Finding] = manualSource{f.Request, f.Handoff, f.Comment, f.URL, f.Body, f.Settled, f.Reopened}
		}
		for _, c := range a.Failures {
			w.assignment.failures[c] = true
		}
	}
	return &w
}
