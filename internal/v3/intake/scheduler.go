// Package intake schedules read-only observations. Neither a webhook nor a
// discovery result is itself evidence about a review.
package intake

import (
	"container/list"
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

// Budgets count complete observations, not individual HTTP requests. A
// paginated observation can cost more, or an unchanged one can be free.
type Config struct {
	Repos          []string
	Secret         []byte                             // empty disables HTTP intake
	Invalidate     func(repo string, prs []int) error // persist before accepting a signed hint
	SweepInterval  time.Duration
	WebhookPerHour int
	PollPerHour    int
}

type Status struct {
	Repositories   map[string]Coverage `json:"repositories,omitempty"`
	ReadFailures   map[string]string   `json:"read_failures,omitempty"`
	NextSweep      time.Time           `json:"next_sweep,omitzero"`
	BlockedBy      string              `json:"blocked_by,omitempty"`
	WebhookPending int                 `json:"webhook_pending"`
	PollPending    int                 `json:"poll_pending"`
	WebhookReads   uint64              `json:"webhook_reads"`
	PollReads      uint64              `json:"poll_reads"`
	Sweeps         uint64              `json:"sweeps"`
	Errors         uint64              `json:"errors"`
	LastFailure    string              `json:"last_failure,omitempty"`
	FailedAt       time.Time           `json:"failed_at,omitzero"`
	BlockedUntil   time.Time           `json:"blocked_until,omitzero"`
	LowUntil       time.Time           `json:"low_until,omitzero"`
}

type Coverage struct {
	Signals     gh.RepoSignals `json:"signals,omitzero"`
	Suggestions []Suggestion   `json:"suggestions,omitempty"`
	ScannedAt   time.Time      `json:"scanned_at,omitzero"`
	CompleteAt  time.Time      `json:"complete_at,omitzero"`
	ObservedAt  time.Time      `json:"observed_at,omitzero"`
	Open        int            `json:"open"`
	Issue       string         `json:"issue,omitempty"`
	Archived    bool           `json:"archived,omitempty"`
	RenamedTo   string         `json:"renamed_to,omitempty"`
	ID          int64          `json:"id,omitempty"`
	previous    gh.RepoSignals
	previousAt  time.Time
}

// ReadProblem only exposes typed causes. Transport errors can contain request URLs and
// private GitHub responses. Keep a successful scan distinct from a PR read.
func ReadProblem(err error) string {
	var api *gh.APIError
	var quota *gh.RateLimitError
	switch {
	case err == nil:
		return ""
	case gh.IsServerUnreachable(err):
		return "gateway unavailable"
	case errors.As(err, &quota):
		if quota.Kind == "graphql" {
			return "GitHub GraphQL allowance exhausted"
		}
		return "GitHub request allowance exhausted"
	case errors.Is(err, context.DeadlineExceeded):
		return "read timed out"
	case errors.Is(err, gh.ErrNotFound):
		return "missing or inaccessible"
	case errors.As(err, &api) && (api.Status == 401 || api.Status == 403):
		return "check gateway credentials and repository access"
	case gh.IsUpstreamFailure(err):
		return "upstream unavailable"
	default:
		return "incomplete GitHub read"
	}
}

func (s *Scheduler) RecordScan(repo string, listing github.Listing) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, watched := s.status.Repositories[repo]
	if !watched {
		return // removed while it was being scanned
	}
	c.previous, c.previousAt = c.Signals, c.ScannedAt
	c.ScannedAt, c.Open, c.Archived, c.RenamedTo = time.Now().UTC(), listing.Open, listing.Archived, listing.RenamedTo
	if listing.ID != 0 {
		c.ID = listing.ID
	}
	c.Signals = gh.RepoSignals{}
	c.Issue = ReadProblem(listing.Err)
	if listing.RenamedTo != "" {
		c.Issue = "renamed to " + listing.RenamedTo + ", check allowlist and policy"
	} else if listing.Err == nil {
		c.CompleteAt = c.ScannedAt
		if !listing.Archived {
			c.Signals = listing.Signals
		}
	}
	s.status.Repositories[repo] = c
}

func (s *Scheduler) recordRead(t target, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.reading; r != nil && r.target == t && r.superseded.Load() {
		return false
	}
	key := v3.Key(t.repo, t.pr)
	if err != nil {
		s.status.ReadFailures[key] = ReadProblem(err)
		return true
	}
	delete(s.status.ReadFailures, key)
	if c, watched := s.status.Repositories[t.repo]; watched {
		c.ObservedAt = time.Now().UTC()
		s.status.Repositories[t.repo] = c
	}
	return true
}

type target struct {
	repo string
	pr   int
}

const maxPending = 4096 // per queue, plus the single in-flight observation

type queue struct {
	items   list.List
	pending map[target]*list.Element
	spacing time.Duration
	next    time.Time
	perHour int
	// ahead are reads that need not wait for next, in the first minutes after
	// a start. The budget of the hour after them pays for them.
	ahead, taken int
	begun, paid  time.Time
}

const startup = 5 * time.Minute

// took plans the next read after one at now.
func (q *queue) took(now time.Time) {
	if q.begun.IsZero() {
		q.begun = now
	}
	if q.ahead > 0 && now.Before(q.begun.Add(startup)) {
		q.ahead--
		q.taken++
		q.paid = now.Add(time.Hour)
		return
	}
	spacing := q.spacing
	if now.Before(q.paid) {
		spacing = time.Hour/time.Duration(q.perHour-q.taken) + 1
	}
	q.next = now.Add(spacing)
}

func newQueue(perHour int) queue {
	// Round up, so even an uneven divisor respects the hourly budget.
	return queue{pending: make(map[target]*list.Element), spacing: (time.Hour-1)/time.Duration(perHour) + 1, perHour: perHour}
}

func (q *queue) remove(t target) {
	q.items.Remove(q.pending[t])
	delete(q.pending, t)
}

type Scheduler struct {
	config      Config
	watched     atomic.Pointer[watchlist]
	resweep     chan struct{}
	discover    func(context.Context, []string, func(string, int)) error
	observe     func(context.Context, string, int) error
	wake, space chan struct{}

	mu           sync.Mutex
	hooks, polls queue
	streak       int
	status       Status
	lastRead     time.Time
	reading      *observation
	checks       map[target]*verification

	// Serialize admissions while their durable writes run without mu.
	deliveryMu sync.Mutex
	deliveries map[string]bool
	order      []string
}

// watchlist is replaced as a whole when the writer's repositories change.
type watchlist struct {
	repos   []string
	allowed map[string]bool
}

func newWatchlist(names []string) (*watchlist, error) {
	w := &watchlist{allowed: make(map[string]bool)}
	for _, repo := range names {
		repo = strings.ToLower(repo)
		if !v3.ValidRepo(repo) {
			return nil, errors.New("expected owner/repo in intake allowlist")
		}
		if !w.allowed[repo] {
			w.repos = append(w.repos, repo)
			w.allowed[repo] = true
		}
	}
	return w, nil
}

// SetRepos changes what a running scheduler watches. A new repository is
// scanned at once. Reads already queued for a removed one are dropped.
func (s *Scheduler) SetRepos(names []string) error {
	w, err := newWatchlist(names)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	added := false
	for _, repo := range w.repos {
		if _, known := s.status.Repositories[repo]; !known {
			s.status.Repositories[repo], added = Coverage{}, true
		}
	}
	for repo := range s.status.Repositories {
		if !w.allowed[repo] {
			delete(s.status.Repositories, repo)
			signal(s.space) // discovery may be waiting to queue one of its pull requests
		}
	}
	for _, q := range []*queue{&s.hooks, &s.polls} {
		for t := range q.pending {
			if !w.allowed[t.repo] && s.checks[t] == nil {
				q.remove(t)
				signal(s.space)
			}
		}
	}
	s.watched.Store(w)
	if added {
		signal(s.resweep)
	}
	return nil
}

// Resweep scans every repository again without waiting for the interval.
func (s *Scheduler) Resweep() { signal(s.resweep) }

type observation struct {
	target
	superseded atomic.Bool
}

type verification struct {
	done       chan struct{}
	err        error
	hint, poll bool // preserve the retry rules of coalesced background reads
}

// BeginRead fences the serial observer's current read, including a first
// observation that has no durable job revision yet. The returned function
// is checked inside the writer transaction, before publishing its result.
func (s *Scheduler) BeginRead(repo string, pr int) func() bool {
	read := &observation{target: target{repo, pr}}
	s.mu.Lock()
	s.reading = read
	s.mu.Unlock()
	return read.superseded.Load
}

func New(c Config, discover func(context.Context, []string, func(string, int)) error, observe func(context.Context, string, int) error) (*Scheduler, error) {
	if discover == nil || observe == nil {
		return nil, errors.New("intake needs discovery and observation")
	}
	if len(c.Secret) > 0 && c.Invalidate == nil {
		return nil, errors.New("signed webhook intake needs a durable invalidator")
	}
	if c.SweepInterval < 0 || c.WebhookPerHour < 0 || c.PollPerHour < 0 {
		return nil, errors.New("negative sweep interval or observation budget")
	}
	if c.SweepInterval == 0 {
		c.SweepInterval = 5 * time.Minute
	}
	if c.WebhookPerHour == 0 {
		c.WebhookPerHour = 240
	}
	if c.PollPerHour == 0 {
		c.PollPerHour = 300
	}
	watched, err := newWatchlist(c.Repos)
	if err != nil {
		return nil, err
	}
	c.Secret = append([]byte(nil), c.Secret...)
	status := Status{Repositories: map[string]Coverage{}, ReadFailures: map[string]string{}}
	for _, repo := range watched.repos {
		status.Repositories[repo] = Coverage{}
	}
	s := &Scheduler{
		status: status,
		config: c, discover: discover, observe: observe, resweep: make(chan struct{}, 1),
		wake: make(chan struct{}, 1), space: make(chan struct{}, 1),
		hooks: newQueue(c.WebhookPerHour), polls: newQueue(c.PollPerHour),
		checks:     make(map[target]*verification),
		deliveries: make(map[string]bool),
	}
	// After a start nothing is decided before it has been read again. Half the
	// hour's budget need not wait, so the other half still reaches the end.
	s.polls.ahead = c.PollPerHour / 2
	s.watched.Store(watched)
	return s, nil
}

// Watches reports whether the repository is in the configured allowlist.
func (s *Scheduler) Watches(repo string) bool {
	return s.watched.Load().allowed[strings.ToLower(repo)]
}

func (s *Scheduler) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	st.Repositories = maps.Clone(st.Repositories)
	st.ReadFailures = maps.Clone(st.ReadFailures)
	st.WebhookPending, st.PollPending = len(s.hooks.pending), len(s.polls.pending)
	now := time.Now()
	if !now.Before(st.BlockedUntil) {
		st.BlockedUntil = time.Time{}
		st.BlockedBy = ""
	}
	if !now.Before(st.LowUntil) {
		st.LowUntil = time.Time{}
	}
	return st
}

// NoteQuota consumes already-observed response headers. With the last 5%
// of either allowance, space reads a minute apart but keep serving both
// queues. Only exhaustion stops them. Old headers cannot shorten a block.
func (s *Scheduler) NoteQuota(quotas []gh.QuotaSeen) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, q := range quotas {
		if q.Resource != "core" && q.Resource != "graphql" || q.Limit <= 0 || q.Remaining < 0 || !q.Reset.After(now) {
			continue
		}
		until := &s.status.LowUntil
		if q.Remaining == 0 {
			until = &s.status.BlockedUntil
		}
		if q.Remaining <= q.Limit/20 && q.Reset.After(*until) {
			*until = q.Reset.UTC()
			if q.Remaining == 0 {
				s.status.BlockedBy = q.Resource
			}
			signal(s.wake)
		}
	}
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// Hint promotes a pending poll to a priority read. An event that arrives
// during a read is queued for one more pass to catch intervening changes.
func (s *Scheduler) Hint(repo string, pr int) bool {
	if !s.Watches(repo) || pr <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueue(target{strings.ToLower(repo), pr}, true)
}

// Discovered queues a pull request nobody has read yet ahead of routine
// rereads, within the same budget. In a full queue it replaces the last of
// them, which the next sweep finds again.
func (s *Scheduler) Discovered(repo string, pr int) bool {
	if !s.Watches(repo) || pr <= 0 {
		return false
	}
	t := target{strings.ToLower(repo), pr}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.polls.pending) >= maxPending && s.polls.pending[t] == nil && s.hooks.pending[t] == nil {
		last := s.polls.items.Back()
		for last != nil && s.checks[last.Value.(target)] != nil { // someone waits for it
			last = last.Prev()
		}
		if last == nil {
			return false
		}
		s.polls.remove(last.Value.(target))
	}
	if !s.enqueue(t, false) {
		return false
	}
	if item := s.polls.pending[t]; item != nil {
		s.polls.items.MoveToFront(item)
	}
	return true
}

// Refresh must see a read that began after the request. It shares the
// normal priority budget and never attaches to an in-flight observation.
func (s *Scheduler) Refresh(ctx context.Context, repo string, pr int) error {
	return s.refresh(ctx, repo, pr, true)
}

// RefreshOnce lets operators inspect an arbitrary PR number without
// subscribing the scheduler to future retries of a failed lookup.
func (s *Scheduler) RefreshOnce(ctx context.Context, repo string, pr int) error {
	return s.refresh(ctx, repo, pr, false)
}

func (s *Scheduler) refresh(ctx context.Context, repo string, pr int, retry bool) error {
	t := target{strings.ToLower(repo), pr}
	s.mu.Lock()
	if !s.Watches(t.repo) || t.pr <= 0 || time.Now().Before(s.status.BlockedUntil) {
		s.mu.Unlock()
		return errors.New("live verification unavailable, check intake allowlist, quota and queue capacity")
	}
	check := s.checks[t]
	if check == nil {
		check = &verification{done: make(chan struct{}), hint: s.hooks.pending[t] != nil, poll: s.polls.pending[t] != nil}
		if !s.enqueue(t, true) {
			s.mu.Unlock()
			return errors.New("live verification unavailable, intake queue full")
		}
		s.checks[t] = check
	}
	check.hint = check.hint || retry
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-check.done:
		return check.err
	}
}

// A verification occupies a priority slot, but a poll sharing it still
// retries only on throttles, against the poll budget.
func (s *Scheduler) coalesce(t target, hook bool) bool {
	if check := s.checks[t]; check != nil {
		check.hint = check.hint || hook
		check.poll = check.poll || !hook
	}
	return s.hooks.pending[t] != nil || !hook && s.polls.pending[t] != nil
}

// Called with mu held. A full queue must retain its current FIFO order.
func (s *Scheduler) enqueue(t target, hook bool) bool {
	if s.coalesce(t, hook) {
		return true
	}
	q := &s.polls
	if hook {
		q = &s.hooks
	}
	if len(q.pending) >= maxPending {
		return false
	}
	if hook && s.polls.pending[t] != nil {
		s.polls.remove(t)
		signal(s.space)
	}
	q.pending[t] = q.items.PushBack(t)
	if q.items.Len() == 1 {
		signal(s.wake)
	}
	return true
}

// Backpressure on discovery keeps the tail of a large listing reachable.
// Dropping items after maxPending would revisit the same prefix every sweep.
func (s *Scheduler) discovered(ctx context.Context, repo string, pr int) {
	t := target{strings.ToLower(repo), pr}
	if !s.Watches(t.repo) || pr <= 0 {
		return
	}
	for ctx.Err() == nil {
		s.mu.Lock()
		ok := !s.Watches(t.repo) || s.enqueue(t, false) // it may be removed while this waits
		s.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-s.space:
		}
	}
}

// failed reports whether the upstream told us to retry at a later time.
func (s *Scheduler) failed(operation string, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	s.status.Errors++
	s.status.FailedAt = now
	s.status.LastFailure = operation + " failed"
	// A transport error can contain a request URL or a private response.
	// Only publish the operation and the scheduling consequence.
	var throttle *gh.RateLimitError
	if !errors.As(err, &throttle) {
		return false
	}
	until := throttle.Until.UTC()
	if !until.After(now) {
		until = now.Add(time.Minute)
	}
	if until.After(s.status.BlockedUntil) {
		s.status.BlockedUntil = until
		s.status.BlockedBy = ReadProblem(err)
	}
	s.status.LastFailure = operation + " throttled"
	signal(s.wake)
	return true
}

// A throttled read retains its place even when arrivals filled the queue
// while it was in flight. Other failures rotate behind pending reads.
// Only a newer hint can replace a priority read.
func (s *Scheduler) retry(t target, hook, throttled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.Watches(t.repo) && s.checks[t] == nil {
		return // removed while this read was running
	}
	if s.coalesce(t, hook) {
		return
	}
	q := &s.polls
	if hook {
		q = &s.hooks
		if s.polls.pending[t] != nil {
			s.polls.remove(t)
			signal(s.space)
		}
	}
	if throttled {
		q.pending[t] = q.items.PushFront(t)
	} else {
		q.pending[t] = q.items.PushBack(t)
	}
}

// The producer runs independently of observation so a slow page never
// holds up a signed hint. No callback runs while mu is held.
func (s *Scheduler) sweep(ctx context.Context) {
	for ctx.Err() == nil {
		if until := s.Status().BlockedUntil; time.Now().Before(until) {
			if gh.SleepCtx(ctx, time.Until(until)) != nil {
				return
			}
			continue
		}
		s.mu.Lock()
		s.status.NextSweep = time.Time{}
		s.mu.Unlock()
		var err error
		if repos := s.watched.Load().repos; len(repos) > 0 {
			err = s.discover(gh.WithCaller(ctx, "v3-discovery"), repos, func(repo string, pr int) { s.discovered(ctx, repo, pr) })
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.status.Sweeps++
		s.mu.Unlock()
		if err != nil && s.failed("discovery", err) {
			continue // use the reported reset instead of the normal interval
		}
		s.mu.Lock()
		s.status.NextSweep = time.Now().UTC().Add(s.config.SweepInterval)
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-s.resweep:
		case <-time.After(s.config.SweepInterval):
		}
	}
}

// next returns either a target or the delay before a budget frees up.
// Negative delay means idle until a new hint or discovery wakes the loop.
func (s *Scheduler) next(now time.Time) (target, bool, *verification, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.status.BlockedUntil) {
		return target{}, false, nil, s.status.BlockedUntil.Sub(now)
	}
	if now.Before(s.status.LowUntil) && now.Sub(s.lastRead) < time.Minute {
		return target{}, false, nil, min(s.status.LowUntil.Sub(now), s.lastRead.Add(time.Minute).Sub(now))
	}
	hasHook, hasPoll := s.hooks.items.Len() > 0, s.polls.items.Len() > 0
	if !hasHook && !hasPoll {
		return target{}, false, nil, -1
	}
	// Under a continuous stream of hints, every fourth eligible read goes
	// to the safety sweep. Neither consumer can spend the other's budget.
	hook := hasHook && !now.Before(s.hooks.next)
	poll := hasPoll && !now.Before(s.polls.next)
	if !hook && !poll {
		if !hasPoll || hasHook && s.hooks.next.Before(s.polls.next) {
			return target{}, false, nil, s.hooks.next.Sub(now)
		}
		return target{}, false, nil, s.polls.next.Sub(now)
	}
	q := &s.hooks
	if poll && (!hook || s.streak >= 3) {
		q = &s.polls
		s.streak = 0
		s.status.PollReads++
		signal(s.space)
	} else {
		s.streak++
		s.status.WebhookReads++
	}
	t := q.items.Front().Value.(target)
	q.remove(t)
	s.lastRead = now
	q.took(now)
	// An arriving request must never attach to an already dequeued read.
	check := s.checks[t]
	delete(s.checks, t)
	return t, q == &s.hooks, check, 0
}

// Run starts one producer and one serial consumer. Both stop on cancellation.
func (s *Scheduler) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); s.sweep(ctx) }()
	defer func() { <-done }()
	for ctx.Err() == nil {
		t, hook, check, delay := s.next(time.Now().UTC())
		if t.pr == 0 {
			var ready <-chan time.Time
			if delay > 0 {
				ready = time.After(delay)
			}
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			case <-ready:
			}
			continue
		}
		caller := "v3-poll"
		if hook {
			caller = "v3-webhook"
		}
		err := s.observe(gh.WithCaller(ctx, caller), t.repo, t.pr)
		oneShot := check != nil && !check.hint && !check.poll
		current := true
		if !oneShot || err == nil {
			current = s.recordRead(t, err)
		}
		if check != nil {
			if !current {
				check.err = errors.New("a newer GitHub delivery superseded this verification")
			} else if err != nil {
				check.err = errors.New(ReadProblem(err))
			}
			close(check.done)
		}
		if err != nil && ctx.Err() == nil {
			throttled := s.failed("observation", err)
			// Closed PRs cannot return through open-PR discovery. Retain
			// hints on read failures; queue pacing bounds the retry rate.
			retryHint := hook && (check == nil || check.hint)
			if retryHint || throttled && !oneShot {
				s.retry(t, retryHint, throttled)
			}
		}
	}
}
