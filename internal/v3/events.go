package v3

import (
	"bytes"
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
	Title      string   `json:"title,omitempty"`
	Author     string   `json:"author,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	BaseBranch string   `json:"base_branch,omitempty"`
	BaseHead   string   `json:"base_head,omitempty"`
	Behind     bool     `json:"behind,omitempty"`
	Stack      string   `json:"stack,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	Public     bool     `json:"public,omitempty"`
	Stars      int      `json:"stars,omitempty"`
	License    string   `json:"license,omitempty"`
	Approved   []string `json:"approved,omitempty"`
	Closed     bool     `json:"closed,omitempty"`
	Draft      bool     `json:"draft,omitempty"`
	Merge      string   `json:"merge,omitempty"` // ready, wait, fix or blocked
	Reason     string   `json:"reason,omitempty"`
	Checks     []Check  `json:"checks,omitempty"`
	// Explicit thread states only. A missing thread never proves resolution.
	Threads map[string]bool `json:"threads,omitempty"`
}

// Legacy commit statuses have no app identity or check-run ID.
type Check struct {
	Name    string `json:"name"`
	AppSlug string `json:"app_slug,omitempty"`
	State   string `json:"state"`
	URL     string `json:"url,omitempty"`
	ID      string `json:"id,omitempty"`
}

// Request records a handoff, not an attempt to execute a command. Once a
// worker takes it, silence or a lost response must never cause a second post.
type Request struct {
	Target
	Reviewer string `json:"reviewer"`
}

type Finding struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	URL   string `json:"url,omitempty"`
	// Body-only review findings apply to one head. Threads and explicit
	// carry-over work remain open across a push until resolved.
	Head string `json:"head,omitempty"`
}

type Review struct {
	Request
	// Unbound findings block the job but cannot answer for a specific head.
	Unbound   bool       `json:"unbound,omitempty"`
	Handoff   uint64     `json:"handoff,omitempty"`
	CommentID int64      `json:"comment_id,omitempty"`
	Result    string     `json:"result"` // running, clean, findings, retry or unavailable
	Observed  time.Time  `json:"observed,omitzero"`
	RetryAt   *time.Time `json:"retry_at,omitempty"`
	Findings  []Finding  `json:"findings,omitempty"`
	Body      string     `json:"body,omitempty"`
	URL       string     `json:"url,omitempty"`
}

type Resolution struct {
	Target
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// Event is the wire format and the journal record. Exactly one operation is
// allowed. At is assigned by the writer and explicit in offline traces.
type Event struct {
	At     time.Time `json:"at,omitzero"`
	Policy *Policy   `json:"policy,omitempty"`
	Pull   *Pull     `json:"pull,omitempty"`
	// A GitHub observation publishes its pull and evidence together so no
	// worker can take a request while its answer is being recorded.
	Reviews []Review `json:"reviews,omitempty"`
	// Snapshot replaces all GitHub verdicts on this head. Omitting it
	// appends individual results, as when a worker reports back.
	Snapshot bool `json:"snapshot,omitempty"`
	// A failed live refresh or writer restart suspends admission and
	// positive verdicts until the next complete observation.
	Invalidate []Target    `json:"invalidate,omitempty"`
	Prioritize *Target     `json:"prioritize,omitempty"`
	Request    *Request    `json:"request,omitempty"`
	Review     *Review     `json:"review,omitempty"`
	Resolve    *Resolution `json:"resolve,omitempty"`
	Tick       bool        `json:"tick,omitempty"`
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
	Started  time.Time // first eligibility, possibly at a future rule expiry
	Sequence uint64
	Priority uint64
	attempts map[string]attempt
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
	var workerRunning bool
	for _, u := range a.updates {
		if !u.github {
			workerRunning = u.result == "running"
		}
		switch u.result {
		case "running":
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
	if !workerRunning && v.result != "running" {
		delete(s.inFlight, req)
	}
}

type evidenceKey struct {
	Request
	observed time.Time
}

// A missing head denotes work that carries across pushes, such as a thread.
type findingKey struct{ head, id string }

type Job struct {
	Pull       Pull
	Updated    time.Time
	Revision   uint64
	Unverified bool
	History    []Review
	observed   []Review
	seen       map[evidenceKey][]int
	Rounds     map[string]*Round
	open       map[findingKey]Finding
	settled    map[findingKey]time.Time
	threads    map[string]bool
}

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
	return evidenceKey{r.Request, r.Observed}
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

// Observation skips identical refreshes. A metadata-only change need
// not store another copy of every review body in the journal.
func (j *Job) Observation(p Pull, reviews []Review) (Event, bool) {
	e := Event{Pull: &p}
	if j == nil || j.Unverified || p.Head != j.Pull.Head || !reflect.DeepEqual(p.Threads, j.Pull.Threads) || !reflect.DeepEqual(reviews, j.observed) {
		e.Reviews, e.Snapshot = reviews, true
		return e, true
	}
	return e, !reflect.DeepEqual(p, j.Pull)
}

// State is a projection. Only accepted events change it. The journal is the
// durable archive, including superseded heads and the original review bodies.
type State struct {
	Policy         Policy
	PolicyRevision uint64
	Now            time.Time
	Seq            uint64
	Jobs           map[string]*Job
	Usage          map[string]int64
	Until          map[string]time.Time
	Last           map[string]time.Time
	inFlight       map[Request]time.Time
}

func New() *State {
	return &State{
		Jobs: make(map[string]*Job), Usage: make(map[string]int64),
		Until: make(map[string]time.Time), Last: make(map[string]time.Time), inFlight: make(map[Request]time.Time),
	}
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

func (s *State) validateReview(r Review, at time.Time, pull *Pull, snapshot bool) error {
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
	} else if r.Handoff != receipt {
		return fmt.Errorf("missing or stale reviewer handoff")
	}
	if r.Handoff != 0 {
		if pull != nil {
			return fmt.Errorf("submit a worker receipt as a standalone review")
		}
		if job.recorded(r) {
			return nil
		}
		if r.Result == "running" {
			if _, held := s.activeSlot(r.Request, at); !held {
				return fmt.Errorf("reviewer handoff no longer holds a slot")
			}
		}
	}
	if r.Observed.After(at) {
		return fmt.Errorf("review observation is in the future")
	}
	switch r.Result {
	case "running", "clean", "findings", "retry", "unavailable":
	default:
		return fmt.Errorf("invalid review result %q", r.Result)
	}
	if (r.Result == "findings") != (len(r.Findings) > 0) {
		return fmt.Errorf("only findings results must carry findings")
	}
	if r.Unbound && (r.Result != "findings" || r.Handoff != 0) {
		return fmt.Errorf("unbound findings cannot answer a handoff")
	}
	for _, f := range r.Findings {
		if strings.TrimSpace(f.ID) == "" || strings.TrimSpace(f.Title) == "" {
			return fmt.Errorf("a finding needs an id and title")
		}
		if f.Head != "" && (r.Unbound || f.Head != r.Head || strings.HasPrefix(f.ID, "thread:")) {
			return fmt.Errorf("finding is for a different head")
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
	if e.At.IsZero() || e.At.Before(s.Now) {
		return fmt.Errorf("events need nondecreasing timestamps")
	}
	n := 0
	for _, present := range []bool{e.Policy != nil, e.Pull != nil, e.Invalidate != nil, e.Request != nil, e.Review != nil, e.Resolve != nil, e.Prioritize != nil, e.Tick} {
		if present {
			n++
		}
	}
	if n != 1 || (e.Reviews != nil || e.Snapshot) && e.Pull == nil {
		return fmt.Errorf("expected exactly one event operation")
	}
	switch {
	case e.Policy != nil:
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
		if !ValidRepo(p.Repo) || p.PR <= 0 || !nameRE.MatchString(p.Head) || p.Stars < 0 ||
			p.BaseHead != "" && !nameRE.MatchString(p.BaseHead) {
			return fmt.Errorf("invalid pull target or repository metadata")
		}
		switch p.Merge {
		case "", "ready", "wait", "fix", "blocked":
		default:
			return fmt.Errorf("invalid merge verdict %q", p.Merge)
		}
		for _, check := range p.Checks {
			if (check.State != "pass" && check.State != "pending" && check.State != "fail") ||
				p.Merge == "ready" && check.State != "pass" {
				return fmt.Errorf("invalid or contradictory check evidence for %q", check.Name)
			}
		}
		if p.Behind && p.Merge == "ready" {
			return fmt.Errorf("a head behind its base cannot be ready")
		}
		for _, r := range e.Reviews {
			if err := s.validateReview(r, e.At, p, e.Snapshot); err != nil {
				return err
			}
		}
		for key := range p.Threads {
			if !strings.HasPrefix(key, "thread:") || key == "thread:" {
				return fmt.Errorf("invalid GitHub thread key")
			}
		}
	case e.Prioritize != nil:
		j := s.Jobs[e.Prioritize.Key()]
		if j == nil || j.Pull.Target != *e.Prioritize || j.Pull.Closed {
			return fmt.Errorf("priority requires the current open head")
		}
	case e.Request != nil:
		want := e.Request
		next := s.Next(want.Reviewer, e.At)
		if next == nil || next.Request != *want {
			return fmt.Errorf("request is no longer eligible or another PR is ahead of it")
		}
	case e.Review != nil:
		return s.validateReview(*e.Review, e.At, nil, false)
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
	r := j.Rounds[j.Pull.Head]
	if !r.Started.IsZero() && !r.Started.After(s.Now) {
		return
	}
	r.Started = time.Time{}
	if j.Pull.Closed || j.Pull.Draft || j.Unverified {
		return
	}
	for at := s.Now; ; {
		e := s.Policy.resolve(j.Pull, at)
		for _, sel := range e.reviewers {
			if sel.Mode == "required" {
				r.Started = at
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
	s.Now, s.Seq = e.At, s.Seq+1
	switch {
	case e.Policy != nil:
		s.Policy = *e.Policy
		s.PolicyRevision = s.Seq
		for _, j := range s.Jobs {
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
		j := s.Jobs[p.Key()]
		if j == nil {
			j = &Job{
				Rounds: map[string]*Round{}, open: map[findingKey]Finding{},
				settled: map[findingKey]time.Time{}, seen: map[evidenceKey][]int{},
				threads: map[string]bool{},
			}
			s.Jobs[p.Key()] = j
		}
		if p.Head != j.Pull.Head {
			if old := j.Rounds[j.Pull.Head]; old != nil && old.Started.After(s.Now) {
				old.Started = time.Time{}
			}
			j.observed = nil
		}
		j.Pull, j.Revision, j.Updated = p, s.Seq, s.Now
		if e.Snapshot {
			j.Unverified = false
		}
		for id, resolved := range p.Threads {
			// Omitting a known thread never relinquishes GitHub ownership.
			j.threads[id] = resolved
			k := findingKey{id: id}
			if resolved {
				delete(j.open, k)
				j.settled[k] = s.Now
			} else {
				delete(j.settled, k)
			}
		}
		if j.Rounds[p.Head] == nil {
			j.Rounds[p.Head] = &Round{
				Sequence: s.Seq, attempts: map[string]attempt{},
			}
		}
		s.activate(j)
		round := j.Rounds[p.Head]
		if e.Snapshot {
			j.observed = e.Reviews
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
		}
	case e.Prioritize != nil:
		s.Jobs[e.Prioritize.Key()].Rounds[e.Prioritize.Head].Priority = s.Seq
	case e.Request != nil:
		req := e.Request
		j := s.Jobs[req.Key()]
		round := j.Rounds[req.Head]
		j.Revision = s.Seq
		round.attempts[req.Reviewer] = attempt{requested: e.At, handoff: s.Seq}
		effective := s.Policy.resolve(j.Pull, e.At)
		for request, end := range s.inFlight {
			if !end.IsZero() && !e.At.Before(end) {
				delete(s.inFlight, request)
			}
		}
		var until time.Time
		// Finite handoffs keep their lease; exemptions follow known expirations.
		for at, future := e.At, effective; ; {
			until = time.Time{}
			if future.deadline > 0 {
				until = round.Started.Add(time.Duration(future.deadline))
				if until.Before(at) {
					until = at
				}
			}
			if effective.deadline > 0 || future.expires == nil || !until.IsZero() && until.Before(*future.expires) {
				break
			}
			at = *future.expires
			future = s.Policy.resolve(j.Pull, at)
		}
		s.inFlight[*req] = until
		s.Last[req.Reviewer] = e.At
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
	}
	return s.Seq
}

func (s *State) acceptReview(r Review, external bool) {
	j := s.Jobs[r.Key()]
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
	// A delayed delivery can carry unresolved work even when its clean
	// verdict can no longer speak for the active head.
	for _, f := range r.Findings {
		// A manual resolution covers prior evidence. GitHub alone tells
		// us that a previously resolved thread has reopened.
		k := findingKey{f.Head, f.ID}
		last, resolved := j.settled[k]
		if !resolved || !strings.HasPrefix(f.ID, "thread:") && r.Observed.After(last) {
			j.open[k] = f
		}
	}
	if r.Unbound {
		return
	}
	if r.RetryAt != nil && r.RetryAt.After(s.Until[r.Reviewer]) {
		s.Until[r.Reviewer] = *r.RetryAt
	}
	a := round.attempts[r.Reviewer]
	if r.Observed.Before(a.requested) {
		return
	}
	a.updates = append(a.updates, reviewUpdate{r.Observed, r.Result, external})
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
