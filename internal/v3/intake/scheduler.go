// Package intake schedules read-only observations. Neither a webhook nor a
// discovery result is itself evidence about a review.
package intake

import (
	"container/list"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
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
	WebhookPending int       `json:"webhook_pending"`
	PollPending    int       `json:"poll_pending"`
	WebhookReads   uint64    `json:"webhook_reads"`
	PollReads      uint64    `json:"poll_reads"`
	Sweeps         uint64    `json:"sweeps"`
	Errors         uint64    `json:"errors"`
	LastFailure    string    `json:"last_failure,omitempty"`
	FailedAt       time.Time `json:"failed_at,omitzero"`
	BlockedUntil   time.Time `json:"blocked_until,omitzero"`
	LowUntil       time.Time `json:"low_until,omitzero"`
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
}

func newQueue(perHour int) queue {
	// Round up, so even an uneven divisor respects the hourly budget.
	return queue{pending: make(map[target]*list.Element), spacing: (time.Hour-1)/time.Duration(perHour) + 1}
}

func (q *queue) remove(t target) {
	q.items.Remove(q.pending[t])
	delete(q.pending, t)
}

type Scheduler struct {
	config      Config
	allowed     map[string]bool
	discover    func(context.Context, []string, func(string, int)) error
	observe     func(context.Context, string, int) error
	wake, space chan struct{}

	mu           sync.Mutex
	hooks, polls queue
	streak       int
	status       Status
	lastRead     time.Time
	reading      *observation

	// Serialize admissions while their durable writes run without mu.
	deliveryMu sync.Mutex
	deliveries map[string]bool
	order      []string
}

type observation struct {
	target
	superseded atomic.Bool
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
	if len(c.Repos) == 0 || discover == nil || observe == nil {
		return nil, errors.New("intake needs a repository allowlist, discovery and observation")
	}
	if len(c.Secret) > 0 && c.Invalidate == nil {
		return nil, errors.New("signed webhook intake needs a durable invalidator")
	}
	if c.SweepInterval < 0 || c.WebhookPerHour < 0 || c.PollPerHour < 0 {
		return nil, errors.New("negative sweep interval or observation budget")
	}
	if c.SweepInterval == 0 {
		c.SweepInterval = 15 * time.Minute
	}
	if c.WebhookPerHour == 0 {
		c.WebhookPerHour = 240
	}
	if c.PollPerHour == 0 {
		c.PollPerHour = 120
	}
	allowed := make(map[string]bool)
	repos := make([]string, 0, len(c.Repos))
	for _, repo := range c.Repos {
		repo = strings.ToLower(repo)
		if !v3.ValidRepo(repo) {
			return nil, errors.New("expected owner/repo in intake allowlist")
		}
		if !allowed[repo] {
			repos = append(repos, repo)
			allowed[repo] = true
		}
	}
	c.Repos = repos
	c.Secret = append([]byte(nil), c.Secret...)
	return &Scheduler{
		config: c, allowed: allowed, discover: discover, observe: observe,
		wake: make(chan struct{}, 1), space: make(chan struct{}, 1),
		hooks: newQueue(c.WebhookPerHour), polls: newQueue(c.PollPerHour),
		deliveries: make(map[string]bool),
	}, nil
}

// Watches reports whether the repository is in the configured allowlist.
func (s *Scheduler) Watches(repo string) bool {
	return s.allowed[strings.ToLower(repo)]
}

func (s *Scheduler) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	st.WebhookPending, st.PollPending = len(s.hooks.pending), len(s.polls.pending)
	now := time.Now()
	if !now.Before(st.BlockedUntil) {
		st.BlockedUntil = time.Time{}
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

// Called with mu held. A full queue must retain its current FIFO order.
func (s *Scheduler) enqueue(t target, hook bool) bool {
	if s.hooks.pending[t] != nil || !hook && s.polls.pending[t] != nil {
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
	if !s.allowed[t.repo] || pr <= 0 {
		return
	}
	for ctx.Err() == nil {
		s.mu.Lock()
		ok := s.enqueue(t, false)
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
	if s.hooks.pending[t] != nil || !hook && s.polls.pending[t] != nil {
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
		err := s.discover(gh.WithCaller(ctx, "v3-discovery"), s.config.Repos, func(repo string, pr int) { s.discovered(ctx, repo, pr) })
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.status.Sweeps++
		s.mu.Unlock()
		if err != nil && s.failed("discovery", err) {
			continue // use the reported reset instead of the normal interval
		}
		if gh.SleepCtx(ctx, s.config.SweepInterval) != nil {
			return
		}
	}
}

// next returns either a target or the delay before a budget frees up.
// Negative delay means idle until a new hint or discovery wakes the loop.
func (s *Scheduler) next(now time.Time) (target, bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.status.BlockedUntil) {
		return target{}, false, s.status.BlockedUntil.Sub(now)
	}
	if now.Before(s.status.LowUntil) && now.Sub(s.lastRead) < time.Minute {
		return target{}, false, min(s.status.LowUntil.Sub(now), s.lastRead.Add(time.Minute).Sub(now))
	}
	hasHook, hasPoll := s.hooks.items.Len() > 0, s.polls.items.Len() > 0
	if !hasHook && !hasPoll {
		return target{}, false, -1
	}
	// Under a continuous stream of hints, every fourth eligible read goes
	// to the safety sweep. Neither consumer can spend the other's budget.
	hook := hasHook && !now.Before(s.hooks.next)
	poll := hasPoll && !now.Before(s.polls.next)
	if !hook && !poll {
		if !hasPoll || hasHook && s.hooks.next.Before(s.polls.next) {
			return target{}, false, s.hooks.next.Sub(now)
		}
		return target{}, false, s.polls.next.Sub(now)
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
	q.next = now.Add(q.spacing)
	return t, q == &s.hooks, 0
}

// Run starts one producer and one serial consumer. Both stop on cancellation.
func (s *Scheduler) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); s.sweep(ctx) }()
	defer func() { <-done }()
	for ctx.Err() == nil {
		t, hook, delay := s.next(time.Now().UTC())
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
		if err != nil && ctx.Err() == nil {
			throttled := s.failed("observation", err)
			// Closed PRs cannot return through open-PR discovery. Retain
			// hints on read failures; queue pacing bounds the retry rate.
			if throttled || hook {
				s.retry(t, hook, throttled)
			}
		}
	}
}
