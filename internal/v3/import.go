package v3

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Import is a one-time seed for a fresh journal. It records restrictions
// and prior spend. Only a new observation can supply a job or verdict.
type Import struct {
	SHA256          string                 `json:"sha256"`
	FenceID         string                 `json:"fence_id,omitempty"`
	WriterHost      string                 `json:"writer_host,omitempty"`
	PrimaryEpoch    int64                  `json:"primary_epoch,omitempty"`
	SharedPrimary   bool                   `json:"shared_primary,omitempty"`
	CarryQueue      bool                   `json:"carry_queue,omitempty"`
	NewRepos        []string               `json:"new_repos,omitempty"`
	InflightTimeout Duration               `json:"inflight_timeout,omitempty"`
	Revision        int64                  `json:"revision"`
	Repos           []string               `json:"repos"`
	AutofixDisabled []string               `json:"autofix_disabled,omitempty"`
	Policy          Policy                 `json:"policy"`
	Primary         string                 `json:"primary"`
	Last            time.Time              `json:"last,omitzero"`
	Until           time.Time              `json:"until,omitzero"`
	WeeklyLimit     *int                   `json:"weekly_limit,omitempty"`
	Fires           []time.Time            `json:"fires,omitempty"`
	Jobs            map[string]ImportedJob `json:"jobs,omitempty"`
}

type ImportedJob struct {
	Hold bool `json:"hold,omitempty"`
	// HoldReason is why. Imports before a snapshot left it in the v2 state.
	HoldReason        string            `json:"hold_reason,omitempty"`
	HoldSHA256        string            `json:"hold_sha256,omitempty"`
	Uncertain         bool              `json:"uncertain,omitempty"`
	ReviewedHeads     []string          `json:"reviewed_heads,omitempty"`
	KnownActive       []string          `json:"known_active,omitempty"`
	Head              string            `json:"head,omitempty"`
	Finalized         bool              `json:"finalized,omitempty"`
	Queued            bool              `json:"queued,omitempty"`
	Sequence          int64             `json:"sequence,omitempty"`
	LastAttemptAt     time.Time         `json:"last_attempt_at,omitzero"`
	RetryAt           time.Time         `json:"retry_at,omitzero"`
	ConfirmationAfter time.Time         `json:"confirmation_after,omitzero"`
	Commands          []ImportedCommand `json:"commands,omitempty"`
}

// A v2 command may have outlived the bounded archive that named its head.
// Keep such IDs as historical tombstones, never as answers.
type ImportedCommand struct {
	Reviewer string    `json:"reviewer"`
	Head     string    `json:"head,omitempty"`
	ID       int64     `json:"id"`
	At       time.Time `json:"at,omitzero"`
}

func (j ImportedJob) HasCommand(id int64) bool {
	_, found := slices.BinarySearchFunc(j.Commands, id, func(c ImportedCommand, id int64) int {
		return cmp.Compare(c.ID, id)
	})
	return found
}

// Never adopt a trigger that predates a v2 retry, even if its head
// binding was evicted from the archive or its comment was edited.
func (j ImportedJob) AfterCommand(reviewer string, after time.Time) time.Time {
	if j.LastAttemptAt.After(after) {
		after = j.LastAttemptAt
	}
	for _, c := range j.Commands {
		if c.Reviewer == reviewer && c.At.After(after) {
			after = c.At
		}
	}
	return after
}

func (m *Import) Contains(repo string) bool {
	_, found := slices.BinarySearch(m.Repos, repo)
	return found
}

// A rollback needs exact receipts for the distinct-head budget, including
// a review that was withdrawn after delivery.
func (j *Job) ReviewedCommits() []string {
	var heads []string
	for head, r := range j.Rounds {
		if r.reviewed {
			heads = append(heads, head)
		}
	}
	slices.Sort(heads)
	return heads
}

func (j *Job) VerifiedHead() bool {
	return !j.Unverified && j.Pull.Head != "" && j.observedHead == j.Pull.Head
}

func (s *State) checkImport(m *Import, at time.Time) error {
	if s.Imported != nil || len(s.Jobs) != 0 || s.Seq != 0 && (s.Seq != 1 || s.PolicyRevision != 1 || len(s.Policy.Rules) > 0) {
		return errors.New("v2 import needs a fresh journal")
	}
	if digest, err := hex.DecodeString(m.SHA256); err != nil || len(digest) != 32 || m.Revision < 0 || m.PrimaryEpoch < 0 || m.InflightTimeout < 0 {
		return errors.New("invalid v2 export fingerprint or revision")
	}
	if (m.FenceID != "" || m.WriterHost != "") && (!nameRE.MatchString(m.FenceID) || !nameRE.MatchString(m.WriterHost)) {
		return errors.New("expected both a valid v2 fence ID and writer host")
	}
	if (m.CarryQueue || m.SharedPrimary || len(m.NewRepos) != 0) && m.FenceID == "" ||
		m.SharedPrimary && (m.PrimaryEpoch != 0 || m.InflightTimeout <= 0) {
		return errors.New("inconsistent scoped transfer or account reservation")
	}
	for i, repo := range m.NewRepos {
		if !slices.Contains(m.AutofixDisabled, repo) || i > 0 && repo <= m.NewRepos[i-1] {
			return errors.New("new repositories require explicit autofix exclusions")
		}
	}
	if len(m.Repos) == 0 || !slices.IsSorted(m.Repos) {
		return errors.New("v2 import needs a sorted explicit repository list")
	}
	for i, repo := range m.AutofixDisabled {
		if !m.Contains(repo) || i > 0 && repo <= m.AutofixDisabled[i-1] {
			return errors.New("invalid imported autofix exclusion")
		}
	}
	if err := s.validatePolicy(m.Policy); err != nil {
		return err
	}
	for _, rule := range m.Policy.Rules {
		if !m.Contains(rule.Scope.Repo) {
			return errors.New("v2 import rules must be scoped to the selected repositories")
		}
	}
	for i, repo := range m.Repos {
		if !ValidRepo(repo) || i > 0 && repo == m.Repos[i-1] {
			return errors.New("invalid or repeated v2 import repository")
		}
		gate := false
		for _, sel := range m.Policy.resolve(Pull{Target: Target{Repo: repo}}, at).reviewers {
			gate = gate || sel.Mode == "required"
		}
		if !gate {
			return fmt.Errorf("v2 import leaves %s without a required reviewer", repo)
		}
	}
	if _, known := m.Policy.Reviewers[m.Primary]; !known || m.Last.After(at) || m.WeeklyLimit != nil && *m.WeeklyLimit < 0 {
		return errors.New("invalid imported metered reviewer or allowance")
	}
	for i, t := range m.Fires {
		if t.IsZero() || t.After(at) || i > 0 && t.Before(m.Fires[i-1]) {
			return errors.New("invalid imported review history")
		}
	}
	ids := map[int64]bool{}
	for key, j := range m.Jobs {
		repo, num, _ := strings.Cut(key, "#")
		n, err := strconv.Atoi(num)
		if err != nil || n <= 0 || key != Key(repo, n) || !m.Contains(repo) {
			return errors.New("invalid or out-of-scope v2 import key")
		}
		if j.HoldSHA256 != "" {
			if digest, err := hex.DecodeString(j.HoldSHA256); !j.Hold || err != nil || len(digest) != 32 {
				return fmt.Errorf("invalid imported hold identity for %s", key)
			}
		}
		if j.Head != "" && !nameRE.MatchString(j.Head) || j.Head == "" && (j.Queued || j.Finalized || !j.ConfirmationAfter.IsZero()) || j.Finalized && j.Queued ||
			j.LastAttemptAt.After(at) || j.ConfirmationAfter.After(at) || !j.Queued && (j.Sequence != 0 || !j.RetryAt.IsZero()) {
			return fmt.Errorf("invalid imported round for %s", key)
		}
		for i, h := range j.ReviewedHeads {
			if !nameRE.MatchString(h) || i > 0 && h <= j.ReviewedHeads[i-1] {
				return fmt.Errorf("invalid imported reviewed heads for %s", key)
			}
		}
		for i, name := range j.KnownActive {
			if _, known := m.Policy.Reviewers[name]; !known || i > 0 && name <= j.KnownActive[i-1] {
				return fmt.Errorf("invalid imported reviewer activity for %s", key)
			}
		}
		for i, c := range j.Commands {
			_, known := m.Policy.Reviewers[c.Reviewer]
			if !known || c.ID <= 0 || ids[c.ID] || i > 0 && c.ID <= j.Commands[i-1].ID || c.At.After(at) || c.Head != "" && !nameRE.MatchString(c.Head) {
				return fmt.Errorf("invalid imported command for %s", key)
			}
			ids[c.ID] = true
		}
	}
	return nil
}

func (s *State) acceptImport(m *Import) {
	s.Imported = m
	s.Policy, s.PolicyRevision = m.Policy, s.Seq
	if !m.Last.IsZero() {
		s.Last[m.Primary] = m.Last
	}
	if !m.Until.IsZero() {
		s.Until[m.Primary] = m.Until
	}
	s.weeklyFires = slices.Clone(m.Fires)
}

// ImportedCommandHold identifies the initial hold paired with an uncertain
// import. It is not an administrative hold or a reviewer verdict.
const ImportedCommandHold = "verify outstanding v2 commands before releasing"

// handOver keeps what matters about an open pull request when its repository
// gets another name: the hold, the commits already reviewed and the requests
// already made. GitHub still has what the reviewers said.
func (s *State) handOver(j *Job, old ImportedJob) ImportedJob {
	key, out := j.Pull.Key(), old
	out.Head, out.Queued, out.Finalized = j.Pull.Head, false, false
	out.Hold, out.HoldReason = j.Hold != "", j.Hold
	out.ConfirmationAfter = j.Rounds[j.Pull.Head].ConfirmationAfter
	out.ReviewedHeads, out.Commands = slices.Clone(out.ReviewedHeads), slices.Clone(out.Commands)
	out.KnownActive = slices.Clone(out.KnownActive)
	for head, r := range j.Rounds {
		if r.reviewed && !slices.Contains(out.ReviewedHeads, head) {
			out.ReviewedHeads = append(out.ReviewedHeads, head)
		}
	}
	for _, r := range j.History {
		if !slices.Contains(out.KnownActive, r.Reviewer) {
			out.KnownActive = append(out.KnownActive, r.Reviewer)
		}
	}
	for _, c := range s.commands {
		if c.Key() == key && c.Outcome != nil && c.Outcome.CommentID != 0 {
			out.Commands = append(out.Commands, ImportedCommand{Reviewer: c.Reviewer, Head: c.Head, ID: c.Outcome.CommentID, At: c.Outcome.CreatedAt})
		}
	}
	slices.Sort(out.ReviewedHeads)
	slices.Sort(out.KnownActive)
	slices.SortFunc(out.Commands, func(a, b ImportedCommand) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

func (s *State) importJob(j *Job, p Pull) {
	if s.Imported == nil && s.Prior == nil {
		return
	}
	j.Unverified = true
	old := s.prior(p.Key())
	j.ReviewedHeads = len(old.ReviewedHeads)
	if old.Hold {
		j.Hold = cmp.Or(old.HoldReason, "preserved v2 hold, inspect the frozen export before releasing")
	}
	if old.Uncertain {
		j.Hold = ImportedCommandHold
	}
}

// V2 retained abbreviated commit IDs. A prefix can withhold a duplicate
// request or mark prior spend, but never identify an answer.
func sameImportedHead(old, head string) bool {
	return old != "" && (old == head || len(old) >= 7 && strings.HasPrefix(head, old))
}

func (old ImportedJob) reviewed(head string, rounds map[string]*Round) bool {
	if slices.Contains(old.ReviewedHeads, head) {
		return true
	}
receipts:
	for _, prefix := range old.ReviewedHeads {
		if !sameImportedHead(prefix, head) {
			continue
		}
		// A prefix covers one distinct SHA. An exact receipt from a
		// previous rollback already covers its own SHA separately.
		for other := range rounds {
			if other != head && sameImportedHead(prefix, other) && !slices.Contains(old.ReviewedHeads, other) {
				continue receipts
			}
		}
		return true
	}
	return false
}

func (s *State) newRound(j *Job, head string) *Round {
	r := &Round{Sequence: s.Seq, attempts: map[string]attempt{}}
	if s.Imported == nil && s.Prior == nil {
		return r
	}
	old := s.prior(j.Pull.Key())
	r.reviewed = old.reviewed(head, j.Rounds)
	current := sameImportedHead(old.Head, head)
	if current && !old.ConfirmationAfter.IsZero() {
		r.ConfirmationAfter, r.confirmationSeq = old.ConfirmationAfter, s.Seq
	}
	var fallback time.Time
	if !j.v2Repaired {
		fallback = s.Now
	}
	r.importRequests(old, head, s.v2Primary(), fallback)
	for name, a := range r.attempts {
		if !a.requested.After(s.AccountBack(name, j.Pull.Repo)) {
			delete(r.attempts, name) // asked while the account could not review
		}
	}
	return r
}

func (r *Round) importRequests(old ImportedJob, head, primary string, fallback time.Time) {
	current := sameImportedHead(old.Head, head)
	for _, c := range old.Commands {
		if !sameImportedHead(c.Head, head) || current && c.Reviewer == primary && !old.RetryAt.IsZero() {
			continue
		}
		at := c.At
		if at.IsZero() {
			at = fallback
		}
		if !at.Before(r.ConfirmationAfter) && at.After(r.attempts[c.Reviewer].requested) {
			r.attempts[c.Reviewer] = attempt{requested: at}
		}
	}
}

// Older imports used discovery time for an undated, head-bound comment.
// Only an explicit reconciliation may replace that cutoff, and only with
// the latest dated v2 request. A v3 handoff always owns its own clock.
func (s *State) v2RequestRepair(j *Job, head string) map[string]time.Time {
	old := s.prior(j.Pull.Key())
	r := j.Rounds[head]
	dated := Round{ConfirmationAfter: r.ConfirmationAfter, attempts: map[string]attempt{}}
	dated.importRequests(old, head, s.v2Primary(), time.Time{})
	repair := map[string]time.Time{}
	for _, c := range old.Commands {
		if !c.At.IsZero() || !sameImportedHead(c.Head, head) {
			continue
		}
		a, prior := r.attempts[c.Reviewer], dated.attempts[c.Reviewer].requested
		if a.handoff == 0 && a.requested.After(prior) {
			repair[c.Reviewer] = prior
		}
	}
	return repair
}

func (s *State) NeedsV2Refresh(key string) bool {
	j := s.Jobs[key]
	return j != nil && s.prior(key).Uncertain && len(s.v2RequestRepair(j, j.Pull.Head)) > 0
}

// ImportedRun identifies an observed GitHub run without retaining the body.
// The fingerprint also distinguishes old records without an external ID.
type ImportedRun struct {
	Request
	Observed    time.Time `json:"observed"`
	CommentID   int64     `json:"comment_id,omitempty"`
	CheckID     string    `json:"check_id,omitempty"`
	URL         string    `json:"url,omitempty"`
	Fingerprint string    `json:"fingerprint"`
}

func importedRun(r Review) ImportedRun {
	data, _ := json.Marshal(r)
	return ImportedRun{r.Request, r.Observed, r.CommentID, r.CheckID, r.URL, fmt.Sprintf("%x", sha256.Sum256(data))}
}

// Unfiltered activity is still a handback obligation even if a legacy
// synthetic cutoff kept it out of the normal pending review projection.
func (j *Job) HasImportedRuns() bool {
	for _, r := range j.Rounds {
		if len(r.importRuns) > 0 {
			return true
		}
	}
	return false
}

// V2Cancellation covers every run in each prior head's last complete read.
// A fresh scan of the current head cannot see their cancellations.
func (s *State) V2Cancellation(key string) ([]ImportedRun, string, error) {
	j := s.Jobs[key]
	if j == nil {
		return nil, "", errors.New("unknown pull request")
	}
	blocked := errors.New("a review is still outstanding on this PR")
	var runs []ImportedRun
	for _, head := range slices.Sorted(maps.Keys(j.Rounds)) {
		for _, run := range j.Rounds[head].importRuns {
			if run.Head == j.Pull.Head {
				return nil, "", blocked
			}
			runs = append(runs, run)
		}
	}
	for _, p := range s.PendingReviews() {
		if p.Key() != key {
			continue
		}
		a := j.Rounds[p.Head].attempts[p.Reviewer]
		if p.Handoff != 0 || a.handoff != 0 || p.Head == j.Pull.Head ||
			!slices.ContainsFunc(runs, func(r ImportedRun) bool { return r.Request == p.Request }) ||
			slices.ContainsFunc(a.updates, func(u reviewUpdate) bool { return !u.github }) {
			return nil, "", blocked
		}
	}
	if len(runs) == 0 {
		return nil, "", nil
	}
	slices.SortFunc(runs, func(a, b ImportedRun) int { return strings.Compare(a.Fingerprint, b.Fingerprint) })
	data, _ := json.Marshal(runs)
	return runs, fmt.Sprintf("%x", sha256.Sum256(append([]byte(j.Pull.Head+"\x00"), data...))), nil
}

func (s *State) checkV2Reconciliation(j *Job, h *Hold) error {
	if !h.ReconciledV2 || h.Release || !j.VerifiedHead() || j.Hold != ImportedCommandHold ||
		!s.live() || !s.prior(h.Key()).Uncertain {
		return errors.New("reconciliation needs a verified import with an outstanding command hold")
	}
	if s.NeedsV2Refresh(h.Key()) != (strings.TrimSpace(h.Reason) == ImportedCommandHold) {
		return errors.New("refresh the imported command history before reconciling")
	}
	if s.NeedsV2Refresh(h.Key()) && h.CancelPrior == "" {
		// The hold remains in force and the next read verifies activity.
		return nil
	}
	_, cancel, err := s.V2Cancellation(h.Key())
	if err != nil {
		return err
	}
	if cancel != h.CancelPrior {
		return errors.New("inspect the outstanding reviews and confirm their exact cancellation digest")
	}
	return nil
}

func (s *State) restoreV2Requests(j *Job, cancel bool) {
	j.v2Repaired = true
	if cancel {
		for _, p := range s.PendingReviews() {
			if p.Key() == j.Pull.Key() {
				r := j.Rounds[p.Head]
				a := r.attempts[p.Reviewer]
				a.current, a.updates = verdict{result: "unavailable"}, nil
				r.attempts[p.Reviewer] = a
			}
		}
	}
	for head, r := range j.Rounds {
		if cancel {
			r.importRuns = nil
		}
		for name, at := range s.v2RequestRepair(j, head) {
			a := r.attempts[name]
			a.requested = at
			r.attempts[name] = a
			if head == j.Pull.Head {
				// A previously masked running review must block acknowledgement.
				j.Revision, j.Unverified = s.Seq, true
			}
		}
	}
}

// A new explicit priority overrides old queue order. Otherwise the old
// signed sequence (including negative manual priorities) precedes new work.
func (s *State) ahead(j *Job, selected Target) bool {
	p := j.Pull
	a, b := j.Rounds[p.Head], s.Jobs[selected.Key()].Rounds[selected.Head]
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	if s.Imported != nil || s.Prior != nil {
		x, y := s.prior(p.Key()), s.prior(selected.Key())
		first := x.Queued && sameImportedHead(x.Head, p.Head)
		next := y.Queued && sameImportedHead(y.Head, selected.Head)
		if first != next {
			return first
		}
		if first && x.Sequence != y.Sequence {
			return x.Sequence < y.Sequence
		}
	}
	return a.Sequence < b.Sequence
}

const fireWindow = 7 * 24 * time.Hour

// A v2 retry can be farther away than the v3 response deadline. Start
// the clock when the first required reviewer actually becomes eligible.
func (s *State) importStart(j *Job, at time.Time, e effective) (time.Time, *earlyReview) {
	if s.Native() {
		return at, nil // each reviewer has its own window
	}
	m := s.Imported
	if m == nil || !m.Contains(j.Pull.Repo) {
		return at, nil
	}
	first := at
	_, waived := s.summaryOnlyPrimary(j, e, at)
	old := m.Jobs[j.Pull.Key()]
	if sameImportedHead(old.Head, j.Pull.Head) && old.RetryAt.After(at) {
		at = old.RetryAt
	}
	retry := at
	metered := e.reviewers[m.Primary]
	if metered.Mode != "required" {
		return at, nil
	}
	for name, sel := range e.reviewers {
		if !waived && name != m.Primary && sel.Mode == "required" && sel.Stage <= metered.Stage {
			return at, nil
		}
	}
	for _, until := range []time.Time{s.availableAt(m.Primary), m.weeklyReset(s.weeklyFires)} {
		if until.After(at) {
			at = until
		}
	}
	if waived && at.After(first) {
		// Start the co-review now. A later withdrawal of the footer must
		// not spend the primary's response window during its cooldown.
		return first, &earlyReview{primary: at, retry: retry, pauses: make(map[string][]reviewPause)}
	}
	return at, nil
}

// A plan exception can open a stage before the primary's scheduled start.
// Count only the portion of a withdrawn exception that actually prevented
// co-review. The first eligible time still anchors self-healing.
type earlyReview struct {
	primary, retry time.Time
	pauses         map[string][]reviewPause
}

type reviewPause struct {
	from, to time.Time
	staged   bool
}

func (s *State) extendCooldown(name string, until time.Time) {
	if !until.After(s.Until[name]) {
		return
	}
	s.Until[name] = until
	if s.Native() {
		s.limits[name] = append(s.trimmed(s.limits[name]), span{s.Now, until})
	}
	if name != s.v2Primary() {
		return
	}
	for _, j := range s.Jobs {
		for _, r := range j.Rounds {
			if w := r.early; w != nil && w.primary.After(s.Now) && until.After(w.primary) {
				for _, pauses := range w.pauses {
					if last := &pauses[len(pauses)-1]; last.staged && last.to.Equal(w.primary) {
						last.to = until
					}
				}
				w.primary = until
			}
		}
	}
}

func (s *State) updateEarlyReview(j *Job, r *Round) {
	w := r.early
	e := s.Policy.resolve(j.Pull, s.Now)
	if !w.primary.After(s.Now) {
		return
	}
	_, waived := s.summaryOnlyPrimary(j, e, s.Now)
	primary := s.v2Primary()
	gate := e.reviewers[primary]
	for name, sel := range e.reviewers {
		if name == primary || sel.Mode == "off" || e.windowFor(name).duration == 0 {
			continue
		}
		a := r.attempts[name]
		staged := gate.Mode == "required" && sel.Stage > gate.Stage && r.attempts[primary].current.answered.IsZero()
		until := w.retry
		if staged {
			until = w.primary
		}
		blocked := !waived && a.requested.IsZero() && a.current.result == "" && s.Now.Before(until)
		pauses := w.pauses[name]
		if n := len(pauses); n > 0 && pauses[n-1].to.After(s.Now) {
			if blocked && pauses[n-1].staged == staged {
				continue
			}
			pauses[n-1].to = s.Now
		}
		if blocked {
			w.pauses[name] = append(pauses, reviewPause{from: s.Now, to: until, staged: staged})
		}
	}
}

// A reviewer whose account was out gets its whole window once it is back.
// except names a reviewer that no stage waits for, if any.
func (s *State) reviewDeadline(j *Job, e effective, name, except string) time.Time {
	r, w := j.Rounds[j.Pull.Head], e.windowFor(name)
	if s.Native() {
		return s.nativeDeadline(r, name, w, s.stageOpened(j, e, e.reviewers[name].Stage, except))
	}
	window := w.duration
	end := s.plannedDeadline(r, name, window)
	if back := r.returned[name]; !back.IsZero() && back.Add(time.Duration(window)).After(end) {
		return back.Add(time.Duration(window))
	}
	return end
}

func (s *State) plannedDeadline(r *Round, name string, window Duration) time.Time {
	end := r.Started.Add(time.Duration(window))
	w := r.early
	if w == nil {
		return end
	}
	if name == s.v2Primary() {
		return w.primary.Add(time.Duration(window))
	}
	// A lost POST can be adopted after a pause ended. A completed check
	// may also be the first observation of its start. In both cases only
	// the time before that work began was actually blocked.
	a := r.attempts[name]
	start := a.requested
	for _, u := range a.updates {
		if at := cmp.Or(u.since, u.at); u.after(r.ConfirmationAfter) && (start.IsZero() || at.Before(start)) {
			start = at
		}
	}
	for _, p := range w.pauses[name] {
		if !p.from.Before(end) || !start.IsZero() && !p.from.Before(start) {
			break
		}
		if !start.IsZero() && start.Before(p.to) {
			p.to = start
		}
		end = end.Add(p.to.Sub(p.from))
	}
	return end
}

func (m *Import) weeklyReset(fires []time.Time) time.Time {
	if n := m.WeeklyLimit; n != nil && *n > 0 && len(fires) >= *n {
		// V2 counts the boundary timestamp inclusively.
		return fires[len(fires)-*n].Add(fireWindow + time.Nanosecond)
	}
	return time.Time{}
}

func (s *State) noteImportedFire(req Request) {
	if s.Imported == nil || req.Reviewer != s.Imported.Primary || s.Imported.WeeklyLimit == nil || *s.Imported.WeeklyLimit == 0 {
		return
	}
	for len(s.weeklyFires) > 0 && s.weeklyFires[0].Before(s.Now.Add(-fireWindow)) {
		s.weeklyFires = s.weeklyFires[1:]
	}
	s.weeklyFires = append(s.weeklyFires, s.Now)
}

func (s *State) importDenied(d *Decision, r *ReviewerStatus, e effective, now time.Time) bool {
	if s.Native() {
		return s.nativeDenied(d, r, now)
	}
	m := s.Imported
	if m == nil {
		return false
	}
	if !m.Contains(d.Pull.Repo) {
		r.Status, r.Reason = "observing", "outside the imported repository scope"
		return true
	}
	if m.FenceID != "" && m.PrimaryEpoch == 0 && !m.SharedPrimary && r.Name == m.Primary {
		r.Status, r.Reason = "observing", "v2 still owns the metered reviewer"
		return true
	}
	j := m.Jobs[d.Pull.Key()]
	var until time.Time
	if sameImportedHead(j.Head, d.Pull.Head) {
		round := s.Jobs[d.Pull.Key()].Rounds[d.Pull.Head]
		if j.Finalized && !round.ConfirmationAfter.After(j.ConfirmationAfter) && round.attempts[r.Name].current.result != "retry" {
			if prev := m.Policy.resolve(d.Pull, now).reviewers[r.Name]; prev.Mode != "" && prev.Mode != "off" {
				r.Status, r.Reason = "observing", "v2 round closed, verify surviving evidence before requesting another"
				return true
			}
		}
		if j.RetryAt.After(now) {
			if _, waived := s.summaryOnlyPrimary(s.Jobs[d.Pull.Key()], e, now); r.Name == m.Primary || !waived {
				until, r.Window = j.RetryAt, "v2 retry"
			}
		}
	}
	if end := m.weeklyReset(s.weeklyFires); r.Name == m.Primary && end.After(now) && end.After(until) {
		until, r.Window = end, "rolling weekly allowance"
	}
	if until.IsZero() {
		return false
	}
	r.Status, r.RetryAfter = "cooldown", until
	r.Reason = r.Window + ", recheck at " + until.UTC().Format(time.RFC3339)
	d.recheck(until, now)
	return true
}
