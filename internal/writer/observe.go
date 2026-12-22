package writer

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

// gatewayFunc opens a GitHub client under a caller's name, so the process
// that owns the gateway can hand out its own.
type gatewayFunc func(caller string) (*gh.GitHub, crq.Config, error)

// gatewayClient reaches the configured crq gateway. Ordinary shadow
// observation needs no access to the v2 state repository.
func gatewayClient(caller string) (*gh.GitHub, crq.Config, error) {
	cfg, err := crq.LoadGatewayConfig()
	if err != nil {
		return nil, cfg, err
	}
	client, err := crq.NewGatewayClient()
	if err != nil {
		return nil, cfg, err
	}
	client.EnableRequestLog(caller + "@" + cfg.Host)
	return client, cfg, nil
}

// intakeClient gives up on a throttle early, because the scheduler has its own
// queue. Other reads of a separate writer wait one out.
func intakeClient(caller string) (*gh.GitHub, crq.Config, error) {
	client, cfg, err := gatewayClient(caller)
	if err == nil {
		client.LimitThrottleWait(5 * time.Second)
	}
	return client, cfg, err
}

func (c *control) startIntake(opts intake.Config, active bool, connect gatewayFunc) error {
	caller := "crq-v3-shadow"
	if active {
		caller = "crq-v3"
	}
	client, cfg, err := connect(caller)
	if err != nil {
		return err
	}
	c.shadowSkip = cfg.ReviewExclusion
	quota := func() { c.intake.NoteQuota(client.Requests(time.Minute).Quota) }
	discover := func(ctx context.Context, repos []string, visit func(string, int)) error {
		defer quota()
		// Open PR listings cannot tell us about a missed close webhook.
		// Release the read lock before pushing work into a bounded queue.
		outstanding := map[string]v3.Target{}
		c.store.Read(func(s *v3.State) {
			for key, j := range s.Jobs {
				if (!j.Pull.Closed || j.Unverified) && slices.Contains(repos, j.Pull.Repo) {
					outstanding[key] = j.Pull.Target
				}
			}
			// A final reply may arrive after the first closed snapshot.
			for _, review := range s.PendingReviews() {
				if j := s.Jobs[review.Key()]; j != nil && j.Pull.Closed && slices.Contains(repos, j.Pull.Repo) {
					outstanding[review.Key()] = j.Pull.Target
				}
			}
		})
		coverage, err := github.Discover(ctx, client, repos, func(repo string, pr int) {
			key := v3.Key(repo, pr)
			delete(outstanding, key)
			var known bool
			c.store.Read(func(s *v3.State) { known = s.Jobs[key] != nil })
			// Someone may be waiting for a new pull request. Rereading the
			// ones already known can wait its turn behind it.
			if known || !c.intake.Discovered(repo, pr) {
				visit(repo, pr)
			}
		})
		for _, repo := range repos {
			scan, ok := coverage[repo]
			if !ok {
				scan.Err = err
			}
			c.intake.RecordScan(repo, scan)
		}
		// A PR missing from the open list may have closed. Do not keep
		// handing out the previous head while its final read is queued.
		if len(outstanding) > 0 && ctx.Err() == nil {
			err = errors.Join(err, c.invalidate(func(j *v3.Job) bool { return outstanding[j.Pull.Key()] == j.Pull.Target }))
		}
		if !gh.IsThrottled(err) && !gh.IsServerUnreachable(err) {
			for _, k := range slices.Sorted(maps.Keys(outstanding)) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				target := outstanding[k]
				if scan := coverage[target.Repo]; scan.RenamedTo == "" && !errors.Is(scan.Err, gh.ErrNotFound) {
					visit(target.Repo, target.PR)
				}
			}
		}
		return err
	}
	observe := func(ctx context.Context, repo string, pr int) error {
		defer quota()
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return c.observe(ctx, client, repo, pr)
	}
	opts.Invalidate = c.invalidateHints
	c.intake, err = intake.New(opts, discover, observe)
	return err
}

func (c *control) invalidateHints(repo string, prs []int) error {
	err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
		var e v3.Event
		for _, pr := range prs {
			if job := s.Jobs[v3.Key(repo, pr)]; job != nil {
				e.Invalidate = append(e.Invalidate, job.Pull.Target)
			}
		}
		if len(e.Invalidate) == 0 {
			return v3.Event{}, errUnchanged
		}
		return e, nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

func (c *control) invalidate(matches func(*v3.Job) bool) error {
	err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
		var event v3.Event
		for _, key := range s.Keys() {
			j := s.Jobs[key]
			if !j.Unverified && !j.Pull.Closed && matches(j) {
				event.Invalidate = append(event.Invalidate, j.Pull.Target)
			}
		}
		if len(event.Invalidate) == 0 {
			return v3.Event{}, errUnchanged
		}
		return event, nil
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

func (c *control) observe(ctx context.Context, client github.Observer, repo string, pr int) error {
	var superseded func() bool
	if c.intake != nil {
		superseded = c.intake.BeginRead(repo, pr)
	}
	var policy v3.Policy
	var policyRev, jobRev uint64
	var pending []v3.Command
	var original, retry v3.Command
	var filters v3.Filters
	skip := c.shadowSkip
	if c.active != nil {
		skip = c.active.skip
	}
	key := v3.Key(repo, pr)
	started := time.Now().UTC()
	c.store.Read(func(s *v3.State) {
		// Policies are replaced as immutable values by the journal.
		policy, policyRev = s.Policy, s.PolicyRevision
		if filters = s.Filters(); s.Native() {
			skip = exclusion(filters)
		}
		if job := s.Jobs[key]; job != nil {
			jobRev = job.Revision
			pending = s.PendingCommands(key)
			for _, cmd := range pending {
				if last, ok := s.RetryForCheck(cmd.Request, started); ok && last.RetryOf == cmd.Handoff {
					original, retry = cmd, last
					break
				}
			}
		}
	})
	failed := func(err error) error {
		return errors.Join(err, c.invalidate(func(j *v3.Job) bool { return j.Revision == jobRev && j.Pull.Key() == key }))
	}
	opts := github.ObservationOptions{Repo: func(id int64) error { return c.checkID(repo, id) }, Skip: skip, Pending: pending, SummaryTiming: func(r v3.Review) (cutoff, recovered time.Time) {
		c.store.Read(func(s *v3.State) { cutoff, recovered = s.SummaryTiming(r) })
		return
	}}
	var comments []github.PersonComment
	if c.active != nil {
		opts.Comments = func(read []github.PersonComment) { comments = read }
	}
	pull, reviews, err := github.ObserveWith(ctx, client, policy, repo, pr, started, opts)
	if err != nil {
		return failed(err)
	}
	var ack *v3.CommandAck
	if c.active != nil && retry.Handoff != 0 && retry.Target == pull.Target && !pull.Closed {
		// Missing reaction pages leave the check pending. A late reaction
		// can clear a stall, but never supplies the review itself.
		id, err := dispatch.Acknowledged(ctx, c.active.client, repo, retry.ReviewerConfig.Login,
			original.Outcome.CommentID, retry.Outcome.CommentID)
		if err == nil && (retry.Ack == nil || id != 0) {
			ack = &v3.CommandAck{Handoff: retry.Handoff, CommentID: id}
		}
	}
	err = c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
		if superseded != nil && superseded() {
			return v3.Event{}, errUnchanged // a newer observation is already queued
		}
		job := s.Jobs[key]
		if policyRev != s.PolicyRevision || !sameJSON(filters, s.Filters()) || job != nil && job.Revision != jobRev {
			if c.intake != nil {
				c.intake.Hint(repo, pr)
			}
			return v3.Event{}, errors.New("observation overtaken by a newer policy or job")
		}
		event, changed := s.Observation(pull, reviews)
		if ack != nil {
			event = v3.Event{Pull: &pull, Snapshot: true, Reviews: reviews, Ack: ack}
		} else if !changed {
			return v3.Event{}, errUnchanged
		}
		if event.Snapshot {
			event.ReadStartedAt = started
		}
		return event, nil
	})
	if err != nil && !errors.Is(err, errUnchanged) {
		return failed(err)
	}
	c.offerPRCommands(repo, pr, comments)
	if c.active != nil && c.active.fleet != nil {
		c.noteAccounts(ctx, policy, pull, reviews)
	}
	return nil
}
