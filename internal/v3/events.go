package v3

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Target struct {
	Repo string `json:"repo"`
	PR   int    `json:"pr"`
	Head string `json:"head"`
}

func Key(repo string, pr int) string { return repo + "#" + strconv.Itoa(pr) }

func (t Target) Key() string { return Key(t.Repo, t.PR) }

// Pull is the authoritative metadata for a job. A missing merge verdict
// always waits, including for manual or offline observations.
type Pull struct {
	Target
	Title           string   `json:"title,omitempty"`
	Author          string   `json:"author,omitempty"`
	Branch          string   `json:"branch,omitempty"`
	HeadRepo        string   `json:"head_repo,omitempty"`
	ReviewBlocked   bool     `json:"review_blocked,omitempty"`
	SkipReason      string   `json:"skip_reason,omitempty"`
	BaseBranch      string   `json:"base_branch,omitempty"`
	DefaultBranch   string   `json:"default_branch,omitempty"`
	BaseHead        string   `json:"base_head,omitempty"`
	RecordedBase    string   `json:"recorded_base,omitempty"` // previous base on a native child whose parent moved
	Behind          bool     `json:"behind,omitempty"`
	Conflict        bool     `json:"conflict,omitempty"`
	Stack           string   `json:"stack,omitempty"`
	StackBase       string   `json:"stack_base,omitempty"` // base of the entire GitHub stack
	Labels          []string `json:"labels,omitempty"`
	Public          bool     `json:"public,omitempty"`
	ManagedHead     bool     `json:"managed_head,omitempty"`     // same repository, viewer has admin rights
	ObservationOnly bool     `json:"observation_only,omitempty"` // no administrative permission observed
	Stars           int      `json:"stars,omitempty"`
	License         string   `json:"license,omitempty"`
	Approved        []string `json:"approved,omitempty"`
	Closed          bool     `json:"closed,omitempty"`
	Merged          bool     `json:"merged,omitempty"` // closed for good, GitHub cannot reopen it
	Draft           bool     `json:"draft,omitempty"`
	Merge           string   `json:"merge,omitempty"` // ready, wait, fix or blocked
	Reason          string   `json:"reason,omitempty"`
	Checks          []Check  `json:"checks,omitempty"`
	// Opened and Size only describe it. No decision depends on them, and a
	// change in them alone is not recorded.
	Opened time.Time `json:"opened,omitzero"`
	Size   *Size     `json:"size,omitempty"` // nil when GitHub did not say
	// Nil means unavailable. A complete, empty diff survives replay as [].
	ChangedPaths []string `json:"changed_paths,omitzero"`
	// Explicit thread states only. A missing thread never proves resolution.
	Threads map[string]bool `json:"threads,omitempty"`
	// Resolved thread ID to reviewer, only for authenticated submissions
	// from another head. Closing these must not spend a same-head pass.
	PriorResolutions map[string]string `json:"prior_resolutions,omitempty"`
	// Current witnesses for explicit once-per-PR rules. A dismissed
	// submission disappears on the next complete GitHub read.
	Prior map[string]Witness `json:"prior,omitempty"`
	// Dated summaries can satisfy a once rule, but must never settle a
	// command through an unguarded comment creation or completion time.
	PriorSummaries []ReviewSummary `json:"prior_summaries,omitempty"`
	// Summary comments that were read in full on this head. A finding that
	// one of them no longer lists was closed by the bot or got a thread.
	Summaries []int64 `json:"summaries,omitempty"`
}

type Size struct {
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
	Files     int `json:"files"`
}

type Witness struct {
	Head     string    `json:"head"`
	Observed time.Time `json:"observed"`
	// Only the latest submission supplies the once-per-PR answer. Earlier
	// submissions still settle outstanding commands on their own commits.
	OtherHeads map[string]time.Time `json:"other_heads,omitempty"`
}

type ReviewSummary struct {
	Reviewer  string    `json:"reviewer"`
	Head      string    `json:"head"`
	CommentID int64     `json:"comment_id"`
	CreatedAt time.Time `json:"created_at"`
	Completed time.Time `json:"completed"`
}

func (r Review) Summary() ReviewSummary {
	return ReviewSummary{Reviewer: r.Reviewer, Head: r.Head, CommentID: r.CommentID,
		CreatedAt: r.CommentCreatedAt, Completed: r.Observed}
}

// Legacy commit statuses have no app identity or check-run ID.
type Check struct {
	Name       string `json:"name"`
	AppSlug    string `json:"app_slug,omitempty"`
	State      string `json:"state"`
	PassReason string `json:"pass_reason,omitempty"` // skipped or neutral clears the gate without a successful test
	URL        string `json:"url,omitempty"`
	ID         string `json:"id,omitempty"`
}

func (c Check) Outcome() string { return cmp.Or(c.PassReason, c.State) }

// Request identifies the logical review. A lost response never authorizes
// another write, even when a confirmed delivery would qualify for a retry.
type Request struct {
	Target
	Reviewer string `json:"reviewer"`
}

type Finding struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
	Path  string `json:"path,omitempty"`
	Line  int    `json:"line,omitempty"`
	// Body-only review findings apply to one head. Threads and explicit
	// carry-over work remain open across a push until resolved.
	Head string `json:"head,omitempty"`
}

type Review struct {
	Request
	// Unbound signals can surface work, diagnostics or a shared cooldown.
	// They never answer a request or release its slot.
	Unbound          bool        `json:"unbound,omitempty"`
	SummaryOnly      bool        `json:"summary_only,omitempty"`
	RefusedRun       *RefusedRun `json:"refused_run,omitempty"`
	Handoff          uint64      `json:"handoff,omitempty"`
	CommentID        int64       `json:"comment_id,omitempty"`
	CommentCreatedAt time.Time   `json:"comment_created_at,omitzero"`
	SummaryStartedAt time.Time   `json:"summary_started_at,omitzero"`
	// Observed comes from an exact, commit-bound run, not an edit time.
	DatedSummary   bool       `json:"dated_summary,omitempty"`
	CheckID        string     `json:"check_id,omitempty"`
	CheckStartedAt time.Time  `json:"check_started_at,omitzero"`
	Result         string     `json:"result"` // running, clean, findings, retry, failed, unavailable or notice
	Notice         string     `json:"notice,omitempty"`
	Observed       time.Time  `json:"observed,omitzero"`
	RetryAt        *time.Time `json:"retry_at,omitempty"`
	Findings       []Finding  `json:"findings,omitempty"`
	Body           string     `json:"body,omitempty"`
	URL            string     `json:"url,omitempty"`
	// AccountOut marks a check run or notice saying the reviewer's account
	// cannot review at all, such as a billing failure. It stops counting once
	// the account is back.
	AccountOut bool `json:"account_out,omitempty"`
}

type Resolution struct {
	Target
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// Event is the wire format and the journal record. Exactly one operation is
// allowed. At is assigned by the writer and explicit in offline traces.
type Event struct {
	At       time.Time `json:"at,omitzero"`
	Restore  *Snapshot `json:"restore,omitempty"` // stands for every record up to its Seq
	Import   *Import   `json:"import,omitempty"`
	Policy   *Policy   `json:"policy,omitempty"`
	RuleEdit *RuleEdit `json:"rule_edit,omitempty"`
	Outage   *Outage   `json:"outage,omitempty"`
	// These four belong to a native journal.
	Repo         *RepoRecord   `json:"repo,omitempty"`
	Rename       *Rename       `json:"rename,omitempty"`
	ReviewerEdit *ReviewerEdit `json:"reviewer_edit,omitempty"`
	Filters      *Filters      `json:"filters,omitempty"`
	// Batch holds settings that were saved together. They land together or
	// not at all.
	Batch  []Event `json:"batch,omitempty"`
	Ask    *Ask    `json:"ask,omitempty"`
	Cancel *Cancel `json:"cancel,omitempty"`
	Pull   *Pull   `json:"pull,omitempty"`
	// A GitHub observation publishes its pull and evidence together so no
	// worker can take a request while its answer is being recorded.
	Reviews []Review    `json:"reviews,omitempty"`
	Ack     *CommandAck `json:"command_ack,omitempty"`
	// Snapshot replaces all GitHub verdicts on this head. Omitting it
	// appends individual results, as when a worker reports back.
	Snapshot bool `json:"snapshot,omitempty"`
	// GitHub may accept a review between reading the PR and recording it.
	ReadStartedAt time.Time `json:"read_started_at,omitzero"`
	// A failed live refresh or writer restart suspends admission and
	// positive verdicts until the next complete observation.
	Invalidate  []Target       `json:"invalidate,omitempty"`
	Prioritize  *Target        `json:"prioritize,omitempty"`
	Request     *Request       `json:"request,omitempty"`
	Reserve     *Request       `json:"reserve,omitempty"`
	Delivery    *Delivery      `json:"delivery,omitempty"`
	Tidy        *Tidy          `json:"tidy,omitempty"`
	Fixed       *FixedThread   `json:"fixed,omitempty"`
	Report      *ReportGrant   `json:"report,omitempty"`
	Reported    *ReportOutcome `json:"reported,omitempty"`
	Merge       *Merge         `json:"merge,omitempty"`
	ChangeText  *ChangeText    `json:"change_text,omitempty"`
	RequestID   string         `json:"request_id,omitempty"`
	ReviewBase  string         `json:"review_base,omitempty"`
	Review      *Review        `json:"review,omitempty"`
	Resolve     *Resolution    `json:"resolve,omitempty"`
	Hold        *Hold          `json:"hold,omitempty"`
	PRCommand   *PRCommand     `json:"pr_command,omitempty"`
	Work        *WorkEvent     `json:"work,omitempty"`
	Propagation *Propagation   `json:"propagation,omitempty"`
	Tick        bool           `json:"tick,omitempty"`
	Version     uint8          `json:"version,omitempty"` // journal format, assigned by the writer
}

// Decode rejects misspelled selectors rather than broadening their scope.
func Decode(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return fmt.Errorf("expected a single JSON value")
	}
	return nil
}

type Round struct {
	came              time.Time // when crq first saw this commit
	Started           time.Time // first eligibility, possibly at a future rule expiry
	early             *earlyReview
	Sequence          uint64
	Priority          uint64
	ConfirmationAfter time.Time
	confirmationSeq   uint64
	confirmOnly       string // the one reviewer asked for a fresh pass, empty means all
	// again is when a person asked one reviewer once more. Its earlier answers
	// do not count, and the others' stay.
	again             map[string]Asked
	cancelled         time.Time // by a person, see Cancel
	freed             uint64    // requests up to this record hold no slot, it was cancelled since
	legacyPass        *carriedPass
	confirmPending    bool
	repeatedDismissal bool
	reviewed          bool
	attempts          map[string]attempt
	importRuns        []ImportedRun
	// returned is when one reviewer's response window started over: its
	// account came back before it answered, or it was asked for a re-review.
	returned map[string]time.Time
	// opened is when the stage opened for each reviewer that has begun its
	// window in this pass. See keepStages.
	opened map[string]time.Time
}

// confirmedAfter is when name's fresh pass on this head began. It is zero
// for a reviewer that was not asked for one, whose answer still stands.
func (r *Round) confirmedAfter(name string) time.Time {
	if r.confirmOnly != "" && r.confirmOnly != name {
		return r.again[name].At
	}
	return latest(r.ConfirmationAfter, r.again[name].At)
}

// named reports a reviewer somebody asked for by name. It is asked even if
// nothing else is owed.
func (r *Round) named(name string) bool { return r.confirmOnly == name || !r.again[name].At.IsZero() }

// restart gives one reviewer a whole new window.
func (r *Round) restart(name string, at time.Time) {
	delete(r.opened, name)
	if r.returned == nil {
		r.returned = map[string]time.Time{}
	}
	r.returned[name] = at
}

type attempt struct {
	handoff   uint64
	requested time.Time
	current   verdict
	updates   []reviewUpdate
}

// Keep only the timing and result needed to replay a single attempt.
// GitHub can withdraw evidence between two worker reports. A summary of
// each source alone loses where the new run began.
type reviewUpdate struct {
	at     time.Time
	result string
	github bool
	// Checks and editable summaries must also start after the request.
	since        time.Time
	datedSummary bool
	check        bool
	accountOut   bool
}

func (u reviewUpdate) after(cutoff time.Time) bool {
	if u.datedSummary && !cutoff.IsZero() {
		// GitHub publishes command times in whole seconds. A summary
		// can be created after the run began, so require its actual start.
		return u.since.Truncate(time.Second).After(cutoff) && u.at.Truncate(time.Second).After(cutoff)
	}
	return u.at.After(cutoff) && (u.since.IsZero() || u.since.After(cutoff))
}

type verdict struct {
	result   string
	observed time.Time
	answered time.Time
}

// Recompute once per complete snapshot. An earlier answer must not
// release the slot if a newer run in that same snapshot is still active.
func (s *State) reduce(req Request, a *attempt) {
	if len(a.updates) == 0 {
		if a.current.result != "" {
			a.current = verdict{result: "unavailable"}
		}
		return
	}
	slices.SortFunc(a.updates, func(x, y reviewUpdate) int {
		if c := x.at.Compare(y.at); c != 0 {
			return c
		}
		// Within one timestamp the start precedes any answer.
		if x.result != y.result {
			if x.result == "running" {
				return -1
			}
			if y.result == "running" {
				return 1
			}
		}
		return strings.Compare(x.result, y.result)
	})
	var v verdict
	var workerRunning, previousCompletion bool
	after := s.Jobs[req.Key()].Rounds[req.Head].confirmedAfter(req.Reviewer)
	back := s.AccountBack(req.Reviewer, req.Repo)
	for _, u := range a.updates {
		if u.accountOut && !u.at.After(back) {
			continue // the account has come back since
		}
		// Overlapping runs may finish out of order. An older one
		// cannot settle a newer check that is still running.
		if s.version >= 2 && v.result == "running" && !u.since.IsZero() && v.observed.After(u.since) {
			continue
		}
		if u.github && !u.after(after) {
			// A check or summary can span the confirmation cutoff.
			// It settles the old pass without erasing newer activity. Older
			// journals ignored such edits entirely.
			if u.at.After(after) && (s.version < 2 || v.observed.After(after)) {
				continue
			}
			previousCompletion = u.result != "running" && u.after(a.requested)
			v = verdict{}
			if u.result == "running" {
				v.result, v.observed = u.result, u.at
			}
			continue
		}
		if !u.github {
			workerRunning = u.result == "running"
		}
		switch u.result {
		case "running", "failed":
			v.answered = time.Time{}
		case "clean", "findings":
			if v.answered.IsZero() {
				v.answered = u.at
			}
		default:
			if !v.answered.IsZero() {
				continue
			}
		}
		v.result, v.observed = u.result, u.at
	}
	a.current = v
	if workerRunning || v.result == "running" || a.requested.IsZero() {
		return
	}
	if v.result == "" {
		// The acknowledgement can arrive after confirmation began. A
		// response newer than the recovered comment can settle that
		// receipt without answering or suppressing the new review.
		c, ok := s.commands[a.handoff]
		if s.version < 2 || !previousCompletion || !ok || c.Unconfirmed() || !c.ConfirmationAfter.Before(after) {
			return
		}
		a.requested = time.Time{}
	}
	delete(s.inFlight, req)
	delete(s.pending, a.handoff)
}

type evidenceKey struct {
	Request
	observed time.Time
	comment  int64
}

// A missing head denotes work that carries across pushes, such as a thread.
type findingKey struct{ head, id string }

type modelComparison struct {
	head string
	base string // empty once this comparison is superseded
}

type Job struct {
	Pull          Pull
	Hold          string
	heldAt        time.Time // an older resume comment cannot lift a newer hold
	v2Repaired    bool
	lastReport    int             // one-based index into the writer's report history
	merge         *MergeRecord    // the latest automatic merge
	changeText    *ChangeText     // see Described
	propagated    map[string]bool // a rewind cannot rearm either tip of a spent grant
	childGrant    *Work           // still reserved if a new observation removes the stack
	lastStack     *Work           // inspect the last grant even after a new fix starts
	Work          *Work
	fixes         []Fix                  // unattended ones before Work, the latest last
	fixed         map[string]FixedThread // threads that crq resolved after a fix, or tried to
	observedHead  string
	readStartedAt time.Time
	readTimed     bool
	ReviewedHeads int
	Updated       time.Time
	gateSince     time.Time // see noteGate
	headSince     time.Time // when crq saw this commit replace another one
	readySince    time.Time // when it was first ready to merge, while GitHub only looks again
	changed       time.Time // last event of any kind, not only a new observation
	Revision      uint64
	Unverified    bool
	History       []Review
	Resolutions   []Resolution
	observed      []Review
	seen          map[evidenceKey][]int
	Rounds        map[string]*Round
	open          map[findingKey]Finding
	settled       map[findingKey]time.Time
	threads       map[string]bool
	reopened      map[string]uint64
	refusals      map[string]seenRefusal
	comparisons   map[uint64]modelComparison
	modelFindings map[findingKey]uint64
}

// HeldAt is when the current hold was set.
func (j *Job) HeldAt() time.Time { return j.heldAt }

// HasSnapshot distinguishes previously watched jobs from manual inputs.
func (j *Job) HasSnapshot() bool { return j.observedHead != "" }

func (j *Job) finding(id string) findingKey {
	k := findingKey{j.Pull.Head, id}
	if _, ok := j.open[k]; ok {
		return k
	}
	return findingKey{id: id}
}

func (r Review) evidenceKey() evidenceKey {
	// Workers can omit their timestamp. Match their receipt and payload
	// before assigning a fresh writer timestamp on redelivery.
	if r.Handoff != 0 {
		return evidenceKey{Request: r.Request}
	}
	if r.CommentID != 0 {
		return evidenceKey{Request: r.Request, comment: r.CommentID}
	}
	return evidenceKey{Request: r.Request, observed: r.Observed}
}

func (j *Job) recorded(r Review) bool {
	for _, i := range j.seen[r.evidenceKey()] {
		prior := j.History[i]
		if r.Observed.IsZero() {
			prior.Observed = time.Time{}
		}
		if reflect.DeepEqual(prior, r) {
			return true
		}
	}
	return false
}

// Observation skips identical refreshes. Fenced writers admit only complete
// snapshots. Other journals can omit unchanged evidence on metadata updates.
func (s *State) Observation(p Pull, reviews []Review) (Event, bool) {
	j := s.Jobs[p.Key()]
	e := Event{Pull: &p, Version: JournalVersion}
	same := p
	if j != nil {
		same.Opened, same.Size = j.Pull.Opened, j.Pull.Size
	}
	sameEvidence := j != nil && !j.Unverified && p.Head == j.Pull.Head && reflect.DeepEqual(p.Threads, j.Pull.Threads) &&
		reflect.DeepEqual(p.Prior, j.Pull.Prior) && reflect.DeepEqual(reviews, j.observed)
	if sameEvidence && reflect.DeepEqual(same, j.Pull) && !j.Rounds[p.Head].carriedOnly(p) {
		return Event{}, false
	}
	if !sameEvidence || len(p.PriorResolutions) > 0 || len(p.PriorSummaries) > 0 || len(p.Summaries) > 0 || s.live() {
		e.Reviews, e.Snapshot = reviews, true
	}
	return e, true
}

// A thread can be submitted and resolved between two complete reads. Only
// count a new, head-bound submission. A first scan can contain years of
// resolved threads, and a refresh can repeat the same review indefinitely.
func (j *Job) resolvedBetweenReads(e Event) (settled, ambiguous bool) {
	if !e.Snapshot || j.observedHead != e.Pull.Head || j.Pull.Closed || e.Pull.Closed {
		return false, false
	}
	round := j.Rounds[e.Pull.Head]
	repair := e.Version >= 4 && round.carriedOnly(*e.Pull)
	// GitHub truncates submission timestamps to seconds. A thread absent
	// from the previous complete read may have appeared in that second.
	start := j.readStartedAt.Truncate(time.Second)
	for _, r := range e.Reviews {
		if r.Unbound || j.readTimed && r.Observed.Before(start) {
			continue
		}
		for _, f := range r.Findings {
			if _, seen := j.threads[f.ID]; !seen && e.Pull.Threads[f.ID] {
				after := r.Observed.After(round.confirmedAfter(r.Reviewer))
				if e.Version >= 2 && !r.Observed.Before(start) && (after || repair) {
					return true, false
				}
				// With no read start, a submission in the cutoff second
				// can still be newer. Only repair uses this wider window.
				if round.legacyPass != nil && round.confirmationSeq != 0 &&
					!r.Observed.Before(round.ConfirmationAfter.Truncate(time.Second)) {
					round.legacyPass.dismissed = true
					continue
				}
				// An old writer could miss a dismissal before the
				// cutoff, especially when only the save time is known.
				ambiguous = true
			}
		}
	}
	if repair && round.legacyPass.dismissed {
		return true, false
	}
	return false, ambiguous
}

// State is a projection. Only accepted events change it. The journal is the
// durable archive, including superseded heads and the original review bodies.
type State struct {
	Imported *Import
	// Prior is what earlier installations did on each pull request. Only a
	// snapshot sets it.
	Prior          map[string]ImportedJob
	weeklyFires    []time.Time
	Policy         Policy
	PolicyRevision uint64
	Now            time.Time
	Seq            uint64
	Jobs           map[string]*Job
	Usage          map[string]int64
	Until          map[string]time.Time
	Last           map[string]time.Time
	inFlight       map[Request]time.Time
	pending        map[uint64]Request // survives expiry and replacement by a confirmation
	receipts       map[string]Receipt
	commands       map[uint64]Command
	reports        []ReportRecord
	latestCommand  map[Request]uint64
	commentRetryAt time.Time // shared GitHub throttle, separate from vendor allowance
	outages        map[string]Outage
	returns        map[string]time.Time // when each account last came back
	fleetRules     map[string]bool      // rule IDs accepted as fleet rules, from version 19
	prCommands     map[int64]time.Time  // handled comment IDs and when each was written

	repos      map[string]RepoRecord // nil until the journal owns its settings
	filters    Filters
	renames    map[string]string    // former repository names, and what they became
	policyBase uint64               // last change to rules for every repository
	repoPolicy map[string]uint64    // and for one
	answered   map[string]time.Time // newest answer per account
	noticed    map[string]time.Time // and newest notice that it cannot review
	busy       map[string][]span    // when each reviewer could not be asked, oldest first

	settingsRevision uint64 // last change a person made to settings
	activity         []Activity

	untested map[string]UntestedFix // by commit

	batching map[*Job]bool // to activate once every change of a batch is made

	version uint8 // format of the record being applied
	legacy  bool  // only on the historical scheduler used by replay
}

func New() *State {
	return &State{
		Jobs: make(map[string]*Job), Usage: make(map[string]int64),
		Until: make(map[string]time.Time), Last: make(map[string]time.Time), inFlight: make(map[Request]time.Time),
		receipts: map[string]Receipt{}, pending: map[uint64]Request{},
		commands: map[uint64]Command{}, latestCommand: map[Request]uint64{},
		outages: map[string]Outage{}, returns: map[string]time.Time{}, answered: map[string]time.Time{}, noticed: map[string]time.Time{}, busy: map[string][]span{}, fleetRules: map[string]bool{},
		prCommands: map[int64]time.Time{},
	}
}

// Receipt is an immutable acknowledgement. A client retrying after a lost
// response must not take the next PR or execute an old assignment again.
type Receipt struct {
	Offer
	Handoff  uint64 `json:"handoff,omitempty"`
	Replayed bool   `json:"replayed,omitempty"`
	// Marked is the number in the comment on GitHub, where a migration gave
	// the receipt another one.
	Marked uint64 `json:"marked,omitempty"`
}

func (s *State) Receipt(id string) (Receipt, bool) {
	v, ok := s.receipts[id]
	return v, ok
}

func (s *State) validatePolicy(p Policy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	// Evidence and allowance belong to identities. Do not let a policy
	// edit silently assign a prior review to another model or GitHub app.
	for name, old := range s.Policy.Reviewers {
		next, ok := p.Reviewers[name]
		if !ok || next.Login != old.Login || next.Model != old.Model || next.Effort != old.Effort ||
			next.AppSlug != old.AppSlug || next.CheckName != old.CheckName || !slices.Equal(old.CleanReviews, next.CleanReviews) {
			return fmt.Errorf("reviewer %q has a stable identity, use a new name or disable it in a rule", name)
		}
	}
	return nil
}

func (s *State) validateReview(r Review, at time.Time, pull *Pull, snapshot bool, version uint8) error {
	if r.AccountOut && (version < 20 || !snapshot || r.Result != "unavailable" && (version < 21 || r.Result != "notice")) {
		return fmt.Errorf("an account failure needs an observed check run or notice and journal version 20 or later")
	}
	if r.SummaryOnly && (!snapshot || r.Result != "notice" || r.CommentID <= 0) {
		return fmt.Errorf("a summary-only plan requires an authenticated comment notice")
	}
	if f := r.RefusedRun; f != nil {
		if !snapshot || !r.Unbound || r.CommentID <= 0 || r.CommentCreatedAt.IsZero() || !commitRE.MatchString(f.Head) || !nameRE.MatchString(f.ID) {
			return fmt.Errorf("a refused run needs an authenticated comment, run identity and exact commit")
		}
		if r.Result == "notice" {
			if version < 6 || pull == nil || !pull.Closed || f.Head != pull.Head || r.SummaryOnly ||
				f.IntroducedAt.Before(r.CommentCreatedAt) || !f.IntroducedAt.Before(r.Observed.Truncate(time.Second)) {
				return fmt.Errorf("a canceled run needs the verified start and closure on the same commit")
			}
		} else if r.Result != "retry" || !f.IntroducedAt.IsZero() &&
			(version < 5 || !f.IntroducedAt.After(r.CommentCreatedAt) || f.IntroducedAt.After(r.Observed)) {
			return fmt.Errorf("a refused run needs an authenticated cooldown")
		}
	}
	if r.DatedSummary && (version < 3 || !snapshot || r.CommentID <= 0 ||
		r.Result != "running" && (r.Result != "clean" || r.CommentCreatedAt.IsZero())) {
		return fmt.Errorf("invalid dated review summary")
	}
	if !r.SummaryStartedAt.IsZero() && (version < 13 || !snapshot || r.Unbound || r.DatedSummary ||
		r.Result != "clean" || r.CommentCreatedAt.IsZero() || !r.SummaryStartedAt.After(r.CommentCreatedAt) ||
		!r.SummaryStartedAt.Before(r.Observed.Truncate(time.Second))) {
		return fmt.Errorf("invalid review start from comment history")
	}
	if !r.CheckStartedAt.IsZero() && (!snapshot || r.CommentID != 0 || r.CheckStartedAt.After(r.Observed) ||
		(r.Result != "clean" && r.Result != "unavailable" && r.Result != "failed")) {
		return fmt.Errorf("invalid start time for completed review check")
	}
	if !r.CommentCreatedAt.IsZero() && (!snapshot || r.CommentID <= 0 ||
		(r.Result != "clean" && r.Result != "unavailable" && r.RefusedRun == nil) || r.CommentCreatedAt.After(r.Observed)) {
		return fmt.Errorf("invalid creation time for review comment")
	}
	if _, ok := s.Policy.Reviewers[r.Reviewer]; !ok {
		return fmt.Errorf("unknown reviewer %q", r.Reviewer)
	}
	job := s.Jobs[r.Key()]
	if pull != nil && r.Target != pull.Target {
		return fmt.Errorf("evidence does not match the observed pull")
	}
	if pull == nil && (job == nil || job.Rounds[r.Head] == nil) {
		return fmt.Errorf("review for an unknown PR or head")
	}
	var receipt uint64
	if job != nil && job.Rounds[r.Head] != nil {
		receipt = job.Rounds[r.Head].attempts[r.Reviewer].handoff
	}
	if snapshot {
		if r.Observed.IsZero() || r.Handoff != 0 {
			return fmt.Errorf("GitHub snapshots require timestamped observations without worker receipts")
		}
	} else if r.Handoff != 0 && pull == nil && job.recorded(r) {
		return nil // lost acknowledgement, even if a later attempt now owns this request
	} else if r.Handoff != receipt && (r.Handoff == 0 || r.Result == "running" || s.pending[r.Handoff] != r.Request) {
		return fmt.Errorf("missing or stale reviewer handoff")
	}
	if r.Handoff != 0 {
		if pull != nil {
			return fmt.Errorf("submit a worker receipt as a standalone review")
		}
		if r.Result == "running" {
			if _, held := s.ReviewSlot(r.Request, at); !held {
				return fmt.Errorf("reviewer handoff no longer holds a slot")
			}
		}
	}
	if r.Observed.After(at) {
		return fmt.Errorf("review observation is in the future")
	}
	switch r.Result {
	case "running", "clean", "findings", "retry", "unavailable":
	case "failed":
		if !snapshot {
			return fmt.Errorf("failed checks require a GitHub observation")
		}
	case "notice":
		if !snapshot || !r.Unbound || strings.TrimSpace(r.Notice) == "" {
			return fmt.Errorf("a diagnostic notice requires an unbound snapshot observation")
		}
	default:
		return fmt.Errorf("invalid review result %q", r.Result)
	}
	if (r.Result == "findings") != (len(r.Findings) > 0) {
		return fmt.Errorf("only findings results must carry findings")
	}
	if r.Unbound && (r.Handoff != 0 || r.Result != "findings" && r.Result != "notice" && r.Result != "retry") {
		return fmt.Errorf("unbound evidence cannot answer a handoff")
	}
	for _, f := range r.Findings {
		if strings.TrimSpace(f.ID) == "" || strings.TrimSpace(f.Title) == "" {
			return fmt.Errorf("a finding needs an id and title")
		}
		if f.Head != "" && (r.Unbound || f.Head != r.Head || strings.HasPrefix(f.ID, "thread:")) {
			return fmt.Errorf("finding is for a different head")
		}
		if id, reply := strings.CutPrefix(f.ID, "thread-reply:"); reply {
			if !snapshot || !r.Unbound {
				return fmt.Errorf("a thread reply needs a GitHub observation")
			}
			if _, known := pull.Threads["thread:"+id]; !known {
				return fmt.Errorf("thread reply without its thread")
			}
		}
	}
	observed := r.Observed
	if observed.IsZero() {
		observed = at
	}
	if (r.Result == "retry") != (r.RetryAt != nil) || r.RetryAt != nil && !r.RetryAt.After(observed) {
		return fmt.Errorf("a retry needs a reset after its observation")
	}
	return nil
}

func (s *State) Check(e Event) error {
	if e.Version > JournalVersion {
		return fmt.Errorf("unsupported journal version %d", e.Version)
	}
	if e.ReviewBase != "" {
		if e.Version < 12 || e.Request == nil || e.RequestID == "" || s.Imported != nil && !s.Native() {
			return fmt.Errorf("a comparison base requires a standalone, identified model handoff at journal version 12 or later")
		}
		j, cfg := s.Jobs[e.Request.Key()], s.Policy.Reviewers[e.Request.Reviewer]
		if j == nil || j.Pull.BaseHead != e.ReviewBase || cfg.Model == "" || cfg.Login != "" || cfg.Command != "" {
			return fmt.Errorf("comparison base or model reviewer does not match the current assignment")
		}
	}
	if e.Version < 19 && (e.Policy != nil || e.Import != nil) {
		p := e.Policy
		if e.Import != nil {
			p = &e.Import.Policy
		}
		for _, r := range p.Rules {
			if err := r.checkVersion(e.Version); err != nil {
				return err
			}
		}
		for _, reviewer := range p.Reviewers {
			if e.Version < 11 && reviewer.OSS != nil && reviewer.OSS.PushedWithin != 0 {
				return fmt.Errorf("reviewer activity windows require journal version 11 or later")
			}
		}
	}
	if e.Version < 7 && (e.Report != nil || e.Reported != nil) {
		return fmt.Errorf("report receipts require journal version 7 or later")
	}
	if e.At.IsZero() || e.At.Before(s.Now) {
		return fmt.Errorf("events need nondecreasing timestamps")
	}
	n := 0
	for _, present := range []bool{e.Restore != nil, e.Import != nil, e.Reserve != nil, e.Delivery != nil, e.Tidy != nil, e.Fixed != nil, e.Report != nil, e.Reported != nil, e.ChangeText != nil, e.Merge != nil, e.Policy != nil, e.RuleEdit != nil, e.Outage != nil,
		e.Repo != nil, e.Rename != nil, e.ReviewerEdit != nil, e.Filters != nil, e.Batch != nil, e.Ask != nil, e.Cancel != nil,
		e.Pull != nil, e.Invalidate != nil, e.Request != nil, e.Review != nil, e.Resolve != nil, e.Prioritize != nil, e.Hold != nil, e.PRCommand != nil, e.Work != nil, e.Propagation != nil, e.Tick} {
		if present {
			n++
		}
	}
	if n != 1 || (e.Reviews != nil || e.Snapshot) && e.Pull == nil {
		return fmt.Errorf("expected exactly one event operation")
	}
	if !e.ReadStartedAt.IsZero() && (e.Version < 2 || !e.Snapshot || e.ReadStartedAt.After(e.At)) {
		return fmt.Errorf("read start requires a snapshot recorded at or after that time")
	}
	if ack := e.Ack; ack != nil {
		cmd := s.commands[ack.Handoff]
		retry, due := s.RetryForCheck(cmd.Request, e.ReadStartedAt)
		if e.Version < 17 || !e.Snapshot || !due || retry.Handoff != ack.Handoff || retry.Target != e.Pull.Target ||
			ack.CommentID != 0 && ack.CommentID != cmd.Outcome.CommentID && ack.CommentID != s.commands[cmd.RetryOf].Outcome.CommentID {
			return fmt.Errorf("expected a reaction check of the current outstanding retry")
		}
	}
	if e.RequestID != "" {
		if !nameRE.MatchString(e.RequestID) || e.Request == nil {
			return fmt.Errorf("request_id needs a handoff and a valid identifier")
		}
		if _, ok := s.receipts[e.RequestID]; ok {
			return fmt.Errorf("request_id already recorded")
		}
	}
	switch {
	case e.Restore != nil:
		return s.checkRestore(e)
	case e.Import != nil:
		return s.checkImport(e.Import, e.At)
	case e.Reserve != nil:
		next := s.nextCommand(e.Reserve.Reviewer, e.At, 0, e.Version >= 17)
		if next == nil || next.Request != *e.Reserve {
			return fmt.Errorf("command is no longer eligible or another PR is ahead")
		}
	case e.Delivery != nil:
		return s.checkDelivery(*e.Delivery, e.At)
	case e.Tidy != nil:
		return s.checkTidy(*e.Tidy, e.At, e.Version)
	case e.Fixed != nil:
		return s.checkFixed(*e.Fixed, e.At, e.Version)
	case e.Report != nil:
		if e.Version < 21 && (e.Report.Auto || e.Report.View != "") {
			return fmt.Errorf("automatic reports require journal version 21 or later")
		}
		return s.checkReport(*e.Report, e.At, 0, e.Version)
	case e.Reported != nil:
		return s.checkReported(*e.Reported, e.At, e.Version)
	case e.Merge != nil:
		return s.checkMerge(*e.Merge, e.At, e.Version)
	case e.ChangeText != nil:
		return s.checkChangeText(*e.ChangeText, e.Version)
	case e.Propagation != nil:
		if e.Version < 8 {
			return fmt.Errorf("stack propagation requires journal version 8 or later")
		}
		return s.checkPropagation(*e.Propagation, e.At)
	case e.Work != nil:
		return s.checkWork(*e.Work, e.At, e.Version)
	case e.Hold != nil:
		h := e.Hold
		j := s.Jobs[h.Key()]
		if j == nil || j.Pull.Target != h.Target || h.Release != (strings.TrimSpace(h.Reason) == "") || h.Release && j.Hold == "" {
			return fmt.Errorf("hold needs the current head and a reason, release needs an existing hold")
		}
		if owner := s.workOwner(j.Pull); owner != nil && owner.publishing(e.At) {
			return fmt.Errorf("publication already in progress on %s, recheck after the push", owner.Key())
		}
		if j.merging() && !h.Release {
			return fmt.Errorf("%s is already being merged automatically, a hold cannot stop it any more", j.Pull.Key())
		}
		if h.ReconciledV2 || h.CancelPrior != "" {
			return s.checkV2Reconciliation(j, h)
		}
	case e.PRCommand != nil:
		return s.checkPRCommand(*e.PRCommand, e.At, e.Version)
	case e.Outage != nil:
		return s.checkOutage(*e.Outage, e.Version, e.At)
	case e.Batch != nil:
		return s.checkBatch(e)
	case e.Ask != nil:
		if e.Version < 25 {
			return fmt.Errorf("asking one reviewer again needs journal version 25 or later")
		}
		_, err := s.CanAsk(e.Ask.Request, e.At)
		return err
	case e.Cancel != nil:
		if e.Version < 29 {
			return fmt.Errorf("cancelling a review round needs journal version 29 or later")
		}
		return s.CanCancel(*e.Cancel, e.At)
	case e.Repo != nil || e.Rename != nil || e.ReviewerEdit != nil || e.Filters != nil:
		return s.checkSettings(e)
	case e.RuleEdit != nil:
		if e.RuleEdit.Set != nil {
			if err := e.RuleEdit.Set.checkVersion(e.Version); err != nil {
				return err
			}
		}
		if e.Version < 9 {
			return fmt.Errorf("individual rule edits require journal version 9 or later")
		}
		return s.checkRuleEdit(*e.RuleEdit, e.At, e.Version)
	case e.Policy != nil:
		if s.fenced() {
			return fmt.Errorf("the active baseline is bound to the transfer, use rule set or rule remove")
		}
		if s.Native() {
			return fmt.Errorf("an active writer changes one rule or reviewer at a time")
		}
		return s.validatePolicy(*e.Policy)
	case e.Invalidate != nil:
		if len(e.Invalidate) == 0 {
			return fmt.Errorf("empty invalidation")
		}
		for _, target := range e.Invalidate {
			if j := s.Jobs[target.Key()]; j == nil || j.Pull.Target != target {
				return fmt.Errorf("invalidation needs the current head")
			}
		}
	case e.Pull != nil:
		p := e.Pull
		if s.live() && (!e.Snapshot || !s.Owns(p.Repo)) {
			return fmt.Errorf("an active writer requires an in-scope GitHub snapshot")
		}
		if !ValidRepo(p.Repo) || p.PR <= 0 || !nameRE.MatchString(p.Head) || p.Stars < 0 ||
			p.BaseHead != "" && !nameRE.MatchString(p.BaseHead) {
			return fmt.Errorf("invalid pull target or repository metadata")
		}
		if p.ChangedPaths != nil && (e.Version < 14 || !ValidChangedPaths(p.ChangedPaths)) {
			return fmt.Errorf("expected a complete changed file list at journal version 14 or later")
		}
		if (!p.Opened.IsZero() || p.Size != nil) && e.Version < 23 {
			return fmt.Errorf("an opening time and a size need journal version 23 or later")
		}
		if p.Merged && (e.Version < 21 || !p.Closed) {
			return fmt.Errorf("a merged pull request is closed and needs journal version 21 or later")
		}
		switch p.Merge {
		case "", "ready", "wait", "fix", "blocked":
		default:
			return fmt.Errorf("invalid merge verdict %q", p.Merge)
		}
		for _, check := range p.Checks {
			if check.PassReason != "" && (e.Version < 14 || check.State != "pass" || check.PassReason != "skipped" && check.PassReason != "neutral") {
				return fmt.Errorf("invalid passing check outcome for %q", check.Name)
			}
			if (check.State != "pass" && check.State != "pending" && check.State != "fail") ||
				p.Merge == "ready" && check.State != "pass" {
				return fmt.Errorf("invalid or contradictory check evidence for %q", check.Name)
			}
		}
		if p.Behind && p.Merge == "ready" {
			return fmt.Errorf("a head behind its base cannot be ready")
		}
		if p.RecordedBase != "" && (e.Version < 10 || p.Stack == "" || p.BaseBranch == "" || p.BaseBranch == cmp.Or(p.StackBase, p.DefaultBranch) ||
			!p.Behind || p.BaseHead == "" || !nameRE.MatchString(p.RecordedBase) || p.RecordedBase == p.BaseHead) {
			return fmt.Errorf("inconsistent stack parent evidence")
		}
		if p.Conflict && p.Merge == "ready" {
			return fmt.Errorf("a conflicting head cannot be ready")
		}
		for name, a := range p.Prior {
			if _, known := s.Policy.Reviewers[name]; !known || !nameRE.MatchString(a.Head) || a.Head == p.Head ||
				a.Observed.IsZero() || a.Observed.After(e.At) {
				return fmt.Errorf("invalid prior submission for %s", name)
			}
			for head, observed := range a.OtherHeads {
				if !nameRE.MatchString(head) || head == p.Head || head == a.Head || observed.IsZero() ||
					observed.After(a.Observed) || observed.Equal(a.Observed) && head < a.Head {
					return fmt.Errorf("invalid earlier submission for %s", name)
				}
			}
		}
		if len(p.Summaries) > 0 && (e.Version < 21 || !e.Snapshot || slices.Min(p.Summaries) < 1) {
			return fmt.Errorf("summary comments need a GitHub observation and journal version 21 or later")
		}
		for _, c := range p.PriorSummaries {
			if _, known := s.Policy.Reviewers[c.Reviewer]; !known || !nameRE.MatchString(c.Head) || c.Head == p.Head ||
				e.Version < 3 || !e.Snapshot || c.CommentID < 1 || c.CreatedAt.IsZero() ||
				c.Completed.Before(c.CreatedAt) || c.Completed.After(e.At) {
				return fmt.Errorf("invalid prior summary for %s", c.Reviewer)
			}
		}
		for _, r := range e.Reviews {
			if err := s.validateReview(r, e.At, p, e.Snapshot, e.Version); err != nil {
				return err
			}
		}
		for key := range p.Threads {
			if !strings.HasPrefix(key, "thread:") || key == "thread:" {
				return fmt.Errorf("invalid GitHub thread key")
			}
		}
		for id, reviewer := range p.PriorResolutions {
			if e.Version < 3 || !e.Snapshot || !p.Threads[id] || p.Prior[reviewer].Head == "" {
				return fmt.Errorf("prior thread resolution requires a resolved thread and earlier review")
			}
		}
	case e.Prioritize != nil:
		j := s.Jobs[e.Prioritize.Key()]
		if j == nil || j.Pull.Target != *e.Prioritize || j.Pull.Closed {
			return fmt.Errorf("priority requires the current open head")
		}
	case e.Request != nil:
		want := e.Request
		if s.fenced() || s.Native() && !s.Policy.Reviewers[want.Reviewer].local() {
			return fmt.Errorf("an active writer asks its GitHub reviewers itself")
		}
		if s.Native() && e.ReviewBase == "" {
			return fmt.Errorf("a model review needs a request id and the comparison base it will read")
		}
		next := s.Next(want.Reviewer, e.At)
		if next == nil || next.Request != *want {
			return fmt.Errorf("request is no longer eligible or another PR is ahead of it")
		}
	case e.Review != nil:
		if s.fenced() || s.Native() && (e.Review.Handoff == 0 || !s.Policy.Reviewers[e.Review.Reviewer].local()) {
			return fmt.Errorf("live reviews require an authenticated GitHub observation")
		}
		return s.validateReview(*e.Review, e.At, nil, false, e.Version)
	case e.Resolve != nil:
		r := e.Resolve
		j := s.Jobs[r.Key()]
		if j == nil || j.Pull.Head != r.Head || j.open[j.finding(r.ID)].ID == "" || strings.TrimSpace(r.Reason) == "" {
			return fmt.Errorf("resolution needs the current head, an open finding and a reason")
		}
		if _, live := j.threads[r.ID]; live {
			return fmt.Errorf("resolve the review thread on GitHub first")
		}
	}
	return nil
}

// Apply checks first so rejected input cannot partially update the projection.
// The accepted sequence is the handoff receipt for a request event.
func (s *State) Apply(e Event) (uint64, error) {
	if err := s.Check(e); err != nil {
		return 0, err
	}
	return s.Accept(e), nil
}

// Rule expiry doesn't need a journal event. Schedule the first eligible
// instant now, and only reschedule if conditions change before it arrives.
func (s *State) activate(j *Job) {
	if s.batching != nil {
		s.batching[j] = true
		return
	}
	r := j.Rounds[j.Pull.Head]
	if !r.Started.IsZero() && !r.Started.After(s.Now) {
		if r.early != nil && !j.Unverified {
			s.updateEarlyReview(j, r)
		}
		return
	}
	r.Started, r.early = time.Time{}, nil
	if j.Pull.Closed || j.Pull.Draft || j.Pull.SkipReason != "" || j.Unverified || j.Hold != "" {
		return
	}
	for at := s.Now; ; {
		e := s.Policy.resolve(j.Pull, at)
		for _, sel := range e.reviewers {
			if sel.Mode == "required" {
				r.Started, r.early = s.importStart(j, at, e)
				return
			}
		}
		if e.expires == nil {
			return
		}
		at = *e.expires
	}
}

// Accept commits an already checked event. The single writer calls Check,
// syncs the record, then calls Accept under the same lock. Event data becomes
// owned by this state and must not be modified afterwards.
// The accepted sequence is the handoff receipt for a request event.
func (s *State) Accept(e Event) uint64 {
	if e.Restore != nil {
		// Receipts are sequence numbers, so this record takes none.
		*s = *e.Restore.state()
		return s.Seq
	}
	if e.Batch != nil {
		s.batch(e, nil) // it was checked
		return s.Seq
	}
	s.Now, s.Seq, s.version = e.At, s.Seq+1, e.Version
	s.accept(e)
	if s.Native() {
		s.noteBusy()
	}
	return s.Seq
}

func (s *State) accept(e Event) {
	if s.Native() {
		defer s.note(e, s.glimpse(e))
	}
	if s.Native() && s.batching == nil {
		s.keepStages(e)
	}
	if e.Rename != nil || e.ReviewerEdit != nil || e.Filters != nil || e.RuleEdit != nil || e.Policy != nil || e.Outage != nil || e.Repo != nil && !s.learnsID(*e.Repo) {
		s.settingsRevision = s.Seq
	}
	switch {
	case e.Import != nil:
		s.acceptImport(e.Import)
	case e.Reserve != nil:
		s.reserveCommand(*e.Reserve)
	case e.Delivery != nil:
		s.acceptDelivery(e.Delivery)
	case e.Tidy != nil:
		s.acceptTidy(*e.Tidy)
	case e.Fixed != nil:
		s.acceptFixed(*e.Fixed)
	case e.Report != nil:
		s.reserveReport(*e.Report)
	case e.Reported != nil:
		s.acceptReported(*e.Reported)
	case e.Merge != nil:
		s.acceptMerge(*e.Merge)
	case e.ChangeText != nil:
		s.Jobs[e.ChangeText.Key()].changeText = e.ChangeText
	case e.Propagation != nil:
		s.acceptPropagation(*e.Propagation)
	case e.Work != nil:
		s.acceptWork(*e.Work)
	case e.Ask != nil:
		s.acceptAsk(e.Ask.Request)
	case e.Cancel != nil:
		s.acceptCancel(*e.Cancel)
	case e.Hold != nil:
		j := s.Jobs[e.Hold.Key()]
		if e.Hold.ReconciledV2 {
			s.restoreV2Requests(j, e.Hold.CancelPrior != "")
		}
		j.Hold, j.heldAt = strings.TrimSpace(e.Hold.Reason), s.Now
		if why := s.prior(e.Hold.Key()).HoldReason; e.Hold.ReconciledV2 && j.Hold != ImportedCommandHold && why != "" {
			j.Hold = why // somebody's own hold was waiting behind this one
		}
		s.activate(j)
	case e.PRCommand != nil:
		s.acceptPRCommand(*e.PRCommand)
	case e.Outage != nil:
		s.acceptOutage(*e.Outage)
	case e.Repo != nil || e.Rename != nil || e.ReviewerEdit != nil || e.Filters != nil:
		s.acceptSettings(e)
	case e.RuleEdit != nil && s.Native():
		s.acceptRule(*e.RuleEdit)
	case e.Policy != nil || e.RuleEdit != nil:
		if e.RuleEdit != nil {
			s.Policy = s.Policy.edited(*e.RuleEdit)
			s.fleetRules[e.RuleEdit.ID] = e.Version >= 19 && IsFleetRule(e.RuleEdit.ID) && e.RuleEdit.Set != nil
		} else {
			s.Policy = *e.Policy
		}
		s.PolicyRevision = s.Seq
		for _, j := range s.Jobs {
			// checkRuleEdit only admits an added deadline while a manual
			// claim is open on a transferred writer. Keep its receipt valid.
			if e.RuleEdit != nil && s.Imported != nil && s.Imported.FenceID != "" &&
				j.Work != nil && !j.Work.Acknowledged && j.Work.Runner == "manual" {
				j.Work.PolicyRevision = s.PolicyRevision
			}
			s.activate(j)
		}
	case e.Invalidate != nil:
		for _, target := range e.Invalidate {
			j := s.Jobs[target.Key()]
			j.Revision, j.Unverified = s.Seq, true
			s.activate(j)
		}
	case e.Pull != nil:
		p := *e.Pull
		if e.Ack != nil {
			c := s.commands[e.Ack.Handoff]
			c.Ack = e.Ack
			s.commands[c.Handoff] = c
		}
		j := s.Jobs[p.Key()]
		if j == nil {
			j = &Job{
				Rounds: map[string]*Round{}, open: map[findingKey]Finding{},
				settled: map[findingKey]time.Time{}, seen: map[evidenceKey][]int{},
				threads: map[string]bool{},
			}
			s.Jobs[p.Key()] = j
			s.importJob(j, p)
		}
		sameHead := p.Head == j.Pull.Head
		if len(j.comparisons) != 0 && (!sameHead || p.BaseHead != j.Pull.BaseHead || p.BaseBranch != j.Pull.BaseBranch) {
			j.retarget(p)
		}
		var settledThread, ambiguous bool
		if sameHead {
			settledThread, ambiguous = j.resolvedBetweenReads(e)
		}
		if ambiguous {
			j.Rounds[p.Head].legacyPass = nil
		} else if e.Version >= 4 && e.Snapshot {
			j.restoreCarried(p)
		}
		var legacyPass *carriedPass
		if e.Version < 3 && sameHead && e.Snapshot && !settledThread && !ambiguous {
			legacyPass = j.carriedPass(p)
		}
		var settledPrior bool
		if !sameHead {
			if old := j.Rounds[j.Pull.Head]; old != nil && old.Started.After(s.Now) {
				old.Started = time.Time{}
			}
			j.observed = nil
			if j.Pull.Head != "" {
				j.headSince = s.Now
			}
		}
		j.noteGate(p, s.Now)
		j.Pull, j.Revision, j.Updated = p, s.Seq, s.Now
		if e.Snapshot || s.legacy {
			// The first preview also cleared invalidation on metadata.
			j.Unverified = false
		}
		if e.Snapshot {
			j.observedHead = p.Head
			j.readStartedAt = e.ReadStartedAt
			j.readTimed = !e.ReadStartedAt.IsZero()
			if !j.readTimed {
				j.readStartedAt = s.Now
			}
			s.seeUntested(p.Head)
			if w := j.Work; w != nil && w.Commit == p.Head {
				// Publication is historical. Cleanup separately requires a
				// new observation with this commit still at the tip.
				w.Pushed = true
			}
		}
		for id, resolved := range p.Threads {
			// Omitting a known thread never relinquishes GitHub ownership.
			if j.threads[id] && !resolved {
				if j.reopened == nil {
					j.reopened = make(map[string]uint64)
				}
				j.reopened[id] = s.Seq
			}
			j.threads[id] = resolved
			k := findingKey{id: id}
			_, open := j.open[k]
			if e.Snapshot {
				// The current reply, if still disputed, is restored from the
				// same complete observation before considering confirmation.
				reply := findingKey{id: "thread-reply:" + strings.TrimPrefix(id, "thread:")}
				_, disputed := j.open[reply]
				open = open || disputed
				delete(j.open, reply)
			}
			if resolved {
				if open {
					// Neither asks for another look, but one that is owed for
					// something else may have waited for it.
					if p.PriorResolutions[id] != "" || j.settledByFix(id) {
						settledPrior = true
					} else {
						settledThread = true
					}
				}
				delete(j.open, k)
				j.settled[k] = s.Now
			} else {
				delete(j.settled, k)
			}
		}
		settledSummary := e.Version >= 21 && e.Snapshot && j.closeUnlisted(e.Reviews)
		if j.Rounds[p.Head] == nil {
			j.Rounds[p.Head] = s.newRound(j, p.Head)
		}
		round := j.Rounds[p.Head]
		// For plan notices, evaluate the primary exception after replacing
		// all current activity. Earlier journals started before reduction.
		checkPlan := e.Snapshot && (round.early != nil || slices.ContainsFunc(e.Reviews, func(r Review) bool { return r.SummaryOnly }))
		if e.Snapshot {
			j.observed = e.Reviews
		}
		if !checkPlan {
			s.activate(j)
		}
		if e.Snapshot {
			// A legacy undated request can mask a running check. Keep
			// each head's last authenticated set until reconciliation.
			round.importRuns = nil
			if s.prior(p.Key()).Uncertain && j.Hold == ImportedCommandHold {
				for _, review := range e.Reviews {
					if review.Result == "running" && !review.Unbound {
						round.importRuns = append(round.importRuns, importedRun(review))
					}
				}
			}
			s.settlePrior(j)
			// A dismissed approval or edited check must not keep a PR
			// green. Keep its receipt and history to prevent another fire.
			for name, a := range round.attempts {
				a.updates = slices.DeleteFunc(a.updates, func(u reviewUpdate) bool { return u.github })
				round.attempts[name] = a
			}
		}
		for _, r := range e.Reviews {
			s.acceptReview(r, e.Snapshot)
		}
		if e.Snapshot {
			for name, a := range round.attempts {
				s.reduce(Request{p.Target, name}, &a)
				round.attempts[name] = a
			}
			for _, r := range e.Reviews {
				if r.RefusedRun != nil {
					s.observeRefusal(j, r)
				}
			}
			if checkPlan {
				s.activate(j)
			}
		}
		if sameHead && (settledThread || settledSummary || settledPrior && round.confirmPending) {
			if settledThread {
				round.legacyPass = legacyPass
			}
			s.confirm(j, "")
		}
		if s.Native() && e.Snapshot {
			s.noteAccounts(p, e.Reviews)
		}
	case e.Prioritize != nil:
		s.Jobs[e.Prioritize.Key()].Rounds[e.Prioritize.Head].Priority = s.Seq
	case e.Request != nil:
		req := e.Request
		if e.RequestID != "" {
			s.receipts[e.RequestID] = Receipt{Offer: Offer{Request: *req, ReviewerConfig: s.Policy.Reviewers[req.Reviewer]}, Handoff: s.Seq}
		}
		j := s.Jobs[req.Key()]
		round := j.Rounds[req.Head]
		j.Revision = s.Seq
		if e.ReviewBase != "" {
			if j.comparisons == nil {
				j.comparisons = make(map[uint64]modelComparison)
				j.modelFindings = make(map[findingKey]uint64)
			}
			j.comparisons[s.Seq] = modelComparison{head: req.Head, base: e.ReviewBase}
		}
		round.attempts[req.Reviewer] = attempt{requested: e.At, handoff: s.Seq}
		effective := s.Policy.resolve(j.Pull, e.At)
		for request, end := range s.inFlight {
			if !end.IsZero() && !e.At.Before(end) {
				delete(s.inFlight, request)
			}
		}
		s.inFlight[*req] = s.reviewLease(j, req.Reviewer, effective)
		s.pending[s.Seq] = *req
		s.Last[req.Reviewer] = e.At
		s.noteImportedFire(*req)
		for _, rule := range effective.budgets {
			s.Usage[rule.ID] += *s.Policy.Reviewers[req.Reviewer].EstimateCents
		}
	case e.Review != nil:
		s.acceptReview(*e.Review, false)
	case e.Resolve != nil:
		j := s.Jobs[e.Resolve.Key()]
		j.Revision = s.Seq
		k := j.finding(e.Resolve.ID)
		delete(j.open, k)
		j.settled[k] = s.Now
		j.Resolutions = append(j.Resolutions, *e.Resolve)
		j.Rounds[e.Resolve.Head].legacyPass = nil
		s.confirm(j, "")
	}
	if j := s.Jobs[s.about(e)]; j != nil {
		j.changed = s.Now
	}
}

// about names the pull request an accepted event changed, if it is one.
func (s *State) about(e Event) string {
	switch {
	case e.Pull != nil:
		return e.Pull.Key()
	case e.Request != nil:
		return e.Request.Key()
	case e.Reserve != nil:
		return e.Reserve.Key()
	case e.Delivery != nil:
		return s.commands[e.Delivery.Handoff].Key()
	case e.Tidy != nil:
		return s.commands[e.Tidy.Handoff].Key()
	case e.Fixed != nil:
		return e.Fixed.Key()
	case e.Report != nil:
		return e.Report.Key()
	case e.Reported != nil:
		return s.reportRecord(e.Reported.Digest).Grant.Key()
	case e.Merge != nil:
		return e.Merge.Key()
	case e.ChangeText != nil:
		return e.ChangeText.Key()
	case e.Review != nil:
		return e.Review.Key()
	case e.Resolve != nil:
		return e.Resolve.Key()
	case e.Prioritize != nil:
		return e.Prioritize.Key()
	case e.Ask != nil:
		return e.Ask.Key()
	case e.Cancel != nil:
		return e.Cancel.Key()
	case e.Hold != nil:
		return e.Hold.Key()
	case e.PRCommand != nil:
		return e.PRCommand.Key()
	case e.Work != nil:
		return e.Work.Key()
	case e.Propagation != nil:
		return e.Propagation.Key()
	}
	return ""
}

// Finite handoffs keep their lease. A temporary exemption only reserves
// capacity until the first applicable deadline after the exemption ends.
func (s *State) reviewLease(j *Job, name string, e effective) time.Time {
	if s.Native() {
		return s.nativeLease(name, s.Now, e.windowFor(name).duration)
	}
	finite := e.windowFor(name).duration > 0
	for at := s.Now; ; {
		var until time.Time
		if w := e.windowFor(name); w.duration > 0 {
			until = s.reviewDeadline(j, e, name, "")
			if until.Before(at) {
				until = at
			}
		}
		if finite || e.expires == nil || !until.IsZero() && until.Before(*e.expires) {
			return until
		}
		at = *e.expires
		e = s.Policy.resolve(j.Pull, at)
	}
}

// Settling the last finding without a push buys at most one confirmation.
// Preserve the receipt so late workers can release their slots and redeliver
// reports, but do not let an answer to the first pass certify the second.
// A re-review command can ask for the same pass, from only one reviewer.
func (s *State) confirm(j *Job, only string) {
	if s.legacy {
		return
	}
	r := j.Rounds[j.Pull.Head]
	// A current-head dismissal still needs confirmation if the last
	// remaining item turns out to be a thread carried across a push.
	r.confirmPending = false
	for k := range j.open {
		if k.head == "" || k.head == j.Pull.Head {
			r.confirmPending = true
			return
		}
	}
	if s.Policy.resolve(j.Pull, s.Now).onePass {
		r.legacyPass = nil
		return
	}
	if r.confirmationSeq != 0 {
		r.repeatedDismissal = true
		return
	}
	if r.legacyPass != nil {
		r.legacyPass.save(r)
	}
	r.ConfirmationAfter, r.confirmationSeq, r.confirmOnly = s.Now, s.Seq, only
	if only == "" {
		r.Started, r.opened = time.Time{}, nil
	} else {
		r.restart(only, s.Now)
	}
	for name, a := range r.attempts {
		if only != "" && name != only {
			continue
		}
		next := attempt{handoff: a.handoff, updates: slices.DeleteFunc(a.updates, func(u reviewUpdate) bool { return !u.github })}
		// A different reviewer's dismissal cannot retire a pending comment.
		// Its eventual response still has to pass the confirmation cutoff.
		if _, pending := s.pending[a.handoff]; pending {
			if _, command := s.commands[a.handoff]; command {
				next.requested = a.requested
			}
		}
		s.reduce(Request{j.Pull.Target, name}, &next)
		r.attempts[name] = next
	}
	s.activate(j)
}

// A bot edits its summary comment as findings are fixed, dismissed or given
// a thread. Close what it no longer lists, unless the comment is missing or
// could not be read in full. An operator's own ruling stays on record.
// It reports whether it closed any. Like a resolved thread, that needs
// confirmation, which waits while a thread that replaced one is open.
func (j *Job) closeUnlisted(reviews []Review) (closed bool) {
	listed := map[findingKey]bool{}
	for _, r := range reviews {
		for _, f := range r.Findings {
			listed[findingKey{f.Head, f.ID}] = true
		}
	}
	for k := range j.open {
		if k.head == j.Pull.Head && !listed[k] && slices.ContainsFunc(j.Pull.Summaries, func(id int64) bool {
			return strings.HasPrefix(k.id, fmt.Sprintf("comment:%d:", id))
		}) {
			delete(j.open, k)
			closed = true
		}
	}
	return closed
}

// SummaryTiming asks for history only when a reused comment spans a
// request or confirmation. The first snapshot can follow a v2 transfer.
// Reuse a verified start only for the same comment revision.
func (s *State) SummaryTiming(r Review) (cutoff, recovered time.Time) {
	j := s.Jobs[r.Key()]
	if j == nil {
		j = &Job{Pull: Pull{Target: r.Target}}
	}
	for _, i := range j.seen[r.evidenceKey()] {
		prev := j.History[i]
		if !prev.SummaryStartedAt.IsZero() && prev.Observed.Equal(r.Observed) &&
			prev.CommentCreatedAt.Equal(r.CommentCreatedAt) && prev.Body == r.Body {
			return time.Time{}, prev.SummaryStartedAt
		}
	}
	round := j.Rounds[r.Head]
	if round == nil {
		round = s.newRound(j, r.Head)
	}
	// An older command can still need settlement during a confirmation.
	// Look for the first boundary the known run has not cleared.
	start, _ := j.summaryTimes(r)
	for _, at := range []time.Time{round.attempts[r.Reviewer].requested, round.confirmedAfter(r.Reviewer)} {
		if !at.IsZero() && !start.After(at) && r.Observed.Truncate(time.Second).After(at) &&
			(cutoff.IsZero() || at.Before(cutoff)) {
			cutoff = at
		}
	}
	return cutoff, time.Time{}
}

// An edit is not a new answer. A bot can reuse its status comment if we
// saw another run on that exact comment and commit.
func (j *Job) summaryTimes(r Review) (since, observed time.Time) {
	observed = r.Observed
	// A verified run can precede publication of the comment. Earlier
	// writers recorded edits, so never treat those as dated starts.
	if !r.DatedSummary {
		since = cmp.Or(r.SummaryStartedAt, r.CommentCreatedAt)
	}
	seen := j.seen[r.evidenceKey()]
	for _, i := range seen {
		prev := j.History[i]
		if !r.DatedSummary && prev.SummaryStartedAt.After(since) && !prev.Observed.After(observed) {
			since = prev.SummaryStartedAt
		}
		if prev.Result == "running" && (!r.DatedSummary || prev.DatedSummary) && prev.Observed.After(since) && !prev.Observed.After(observed) {
			since = prev.Observed
		}
	}
	for _, i := range seen {
		prev := j.History[i]
		if prev.Result == r.Result && !prev.Observed.Before(since) && prev.Observed.Before(observed) {
			observed = prev.Observed
		}
	}
	return since, observed
}

func (j *Job) datedUpdate(c ReviewSummary) reviewUpdate {
	target := j.Pull.Target
	target.Head = c.Head
	since, at := j.summaryTimes(Review{Request: Request{target, c.Reviewer}, Result: "clean", DatedSummary: true,
		CommentID: c.CommentID, CommentCreatedAt: c.CreatedAt, Observed: c.Completed})
	return reviewUpdate{at: at, since: since, datedSummary: true}
}

// Retargeting changes the files supplied to a model even on the same
// head. Leave the cost, history and live lease with the old handoff.
func (j *Job) retarget(p Pull) {
	// A normal rebase onto the same branch can advance both tips.
	// Its prior-head review still qualifies for a once-per-PR rule.
	for handoff, previous := range j.comparisons {
		if (previous.head == p.Head || p.BaseBranch != j.Pull.BaseBranch) && previous.base != p.BaseHead {
			j.comparisons[handoff] = modelComparison{}
		}
	}
	for _, r := range j.Rounds {
		for name, a := range r.attempts {
			if j.staleComparison(a.handoff) {
				r.attempts[name] = attempt{handoff: a.handoff}
			}
		}
	}
	for key, handoff := range j.modelFindings {
		if j.staleComparison(handoff) {
			delete(j.open, key)
			delete(j.modelFindings, key)
		}
	}
}

func (j *Job) staleComparison(handoff uint64) bool {
	c, queued := j.comparisons[handoff]
	return queued && c.base == ""
}

func (s *State) acceptReview(r Review, external bool) {
	j := s.Jobs[r.Key()]
	since := cmp.Or(r.CheckStartedAt, r.CommentCreatedAt)
	if external && r.CommentID != 0 && (r.Result == "clean" || r.Result == "unavailable") {
		since, r.Observed = j.summaryTimes(r)
	}
	duplicate := j.recorded(r)
	if r.Handoff != 0 && duplicate {
		return
	}
	if r.Observed.IsZero() {
		r.Observed = s.Now
	}
	j.Revision = s.Seq
	if !duplicate {
		key := r.evidenceKey()
		j.seen[key] = append(j.seen[key], len(j.History))
		j.History = append(j.History, r)
	}
	round := j.Rounds[r.Head]
	if j.staleComparison(r.Handoff) {
		if r.Result != "running" {
			delete(s.pending, r.Handoff)
			if round.attempts[r.Reviewer].handoff == r.Handoff {
				delete(s.inFlight, r.Request)
			}
		}
		return
	}
	// A delayed delivery can carry unresolved work even when its clean
	// verdict can no longer speak for the active head.
	for _, f := range r.Findings {
		// A manual resolution covers prior evidence. GitHub alone tells
		// us that a previously resolved thread has reopened.
		k := findingKey{f.Head, f.ID}
		last, resolved := j.settled[k]
		if id, reply := strings.CutPrefix(f.ID, "thread-reply:"); reply && !j.threads["thread:"+id] {
			// The open thread already covers this reply. Do not resurrect
			// it when GitHub later confirms that thread was resolved.
			if r.Observed.After(last) {
				j.settled[k] = r.Observed
			}
			continue
		}
		if !resolved || !strings.HasPrefix(f.ID, "thread:") && r.Observed.After(last) {
			j.open[k] = f
			if _, queued := j.comparisons[r.Handoff]; queued {
				j.modelFindings[k] = r.Handoff
			} else {
				delete(j.modelFindings, k)
			}
		}
	}
	if r.RetryAt != nil {
		s.extendCooldown(r.Reviewer, *r.RetryAt)
	}
	if r.Unbound {
		return
	}
	// A withdrawal revokes readiness but cannot refund a delivered review.
	if !round.reviewed && (r.Result == "clean" || r.Result == "findings") {
		round.reviewed = true
		j.ReviewedHeads++
	}
	a := round.attempts[r.Reviewer]
	confirmed := round.confirmedAfter(r.Reviewer)
	if r.Handoff != 0 && (r.Handoff != a.handoff || !confirmed.IsZero() && r.Handoff <= round.confirmationSeq) {
		// Keep late worker results with their original request, in
		// case a later read disproves this legacy confirmation.
		if pass := round.legacyPass; pass != nil && r.Handoff == a.handoff {
			old := pass.attempts[r.Reviewer]
			if !r.Observed.Before(old.requested) {
				old.updates = append(old.updates, reviewUpdate{at: r.Observed, result: r.Result})
				pass.attempts[r.Reviewer] = old
			}
		}
		if r.Result != "running" {
			delete(s.pending, r.Handoff)
			if a.handoff == r.Handoff {
				delete(s.inFlight, r.Request)
			}
		}
		return
	}
	if !external && r.Handoff == 0 && !r.Observed.After(confirmed) {
		return
	}
	// A same-second GitHub response may predate a live comment. It can
	// surface findings but cannot certify or settle this command.
	u := reviewUpdate{at: r.Observed, result: r.Result, github: external, since: since,
		datedSummary: r.DatedSummary && r.Result == "clean", check: r.CheckID != "", accountOut: r.AccountOut}
	if c, ok := s.commands[a.handoff]; external && ok && !c.Unconfirmed() && !u.after(c.Outcome.CreatedAt) {
		return
	}
	if r.Observed.Before(a.requested) || (u.datedSummary || s.version >= 4 && !u.since.IsZero()) && !u.after(a.requested) {
		return
	}
	a.updates = append(a.updates, u)
	if !external {
		s.reduce(r.Request, &a)
	}
	round.attempts[r.Reviewer] = a
}

func (s *State) Keys() []string {
	keys := make([]string, 0, len(s.Jobs))
	for key := range s.Jobs {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

type PendingReview struct {
	Request
	Handoff uint64 `json:"handoff,omitempty"`
}

// PendingReviews includes old heads. A deadline releases capacity, but it
// cannot prove that the worker stopped or an external command was canceled.
func (s *State) PendingReviews() []PendingReview {
	var pending []PendingReview
	for id, request := range s.pending {
		pending = append(pending, PendingReview{request, id})
	}
	for _, j := range s.Jobs {
		for head, r := range j.Rounds {
			for name, a := range r.attempts {
				if _, held := s.pending[a.handoff]; !held && a.current.result == "running" {
					pending = append(pending, PendingReview{Request{Target{j.Pull.Repo, j.Pull.PR, head}, name}, 0})
				}
			}
		}
	}
	slices.SortFunc(pending, func(a, b PendingReview) int {
		if a.Handoff != b.Handoff {
			return cmp.Compare(a.Handoff, b.Handoff)
		}
		if a.Key() != b.Key() {
			return strings.Compare(a.Key(), b.Key())
		}
		if a.Head != b.Head {
			return strings.Compare(a.Head, b.Head)
		}
		return strings.Compare(a.Reviewer, b.Reviewer)
	})
	return pending
}
