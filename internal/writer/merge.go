package writer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

type mergeClient interface {
	CheckWrites() error
	MergeOnce(context.Context, gh.MergeOperation) (gh.MergeReceipt, error)
	ReadAsyncMerge(ctx context.Context, repo string, pr int, request string) (gh.AsyncMerge, error)
}

const (
	mergeRetry = 10 * time.Minute
	mergePoll  = 10 * time.Second
	// Somebody waits for the outcome of a merge they just asked for.
	mergePollSoon = 2 * time.Second
	mergeBudget   = 4 * time.Minute
)

// noteMerge shows the automatic merge on a decision.
func (c *control) noteMerge(s *v3.State, d *v3.Decision, now time.Time) {
	var until time.Time
	if d.AutoMerge, until = s.MergeNote(d.Pull.Key(), now); !until.IsZero() {
		d.AutoMerge += ", until " + until.UTC().Format(time.RFC3339)
	}
	if !until.IsZero() && (d.RecheckAt == nil || until.Before(*d.RecheckAt)) {
		d.RecheckAt = &until
	}
}

// mergeReady settles what GitHub still owes an answer on, then starts at most
// one new merge. It runs in the sender goroutine, so a review request and a
// merge never race.
func (c *control) mergeReady(ctx context.Context) {
	client, ok := c.active.client.(mergeClient)
	if !ok {
		return
	}
	if c.mergeNext == nil {
		c.mergeNext = map[string]time.Time{}
	}
	report := func(m v3.Merge, err error) {
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "crq: merging %s: %v\n", m.Key(), err)
		}
	}
	var pending []v3.MergeRecord
	c.store.Read(func(s *v3.State) { pending = s.PendingMerges() })
	for _, m := range pending {
		if now := time.Now(); m.Status != v3.MergeAccepted || !now.Before(c.mergeNext[m.Key()]) {
			next := mergePoll
			if awaited(m, now) {
				next = mergePollSoon
			}
			c.mergeNext[m.Key()] = now.Add(next)
			report(m.Merge, c.settleMerge(ctx, client, m.Merge))
		}
	}
	var next *v3.Merge
	now := time.Now().UTC()
	c.store.Read(func(s *v3.State) {
		next = s.NextMerge(func(key string) bool { return now.Before(c.mergeNext[key]) }, now)
	})
	if next != nil {
		c.mergeNext[next.Key()] = now.Add(time.Minute) // a failed check costs reads
		report(*next, c.mergeOne(ctx, client, *next))
	}
}

// mergeOne reads the pull request once more, reserves the exact commit and
// asks GitHub a single time.
func (c *control) mergeOne(parent context.Context, client mergeClient, m v3.Merge) error {
	ctx, cancel := context.WithTimeout(parent, mergeBudget)
	defer cancel()
	if err := client.CheckWrites(); err != nil {
		return err
	}
	verified, err := c.verifyStack(ctx, m.Target, false, nil)
	if err != nil {
		return err
	}
	m.Receipt, err = c.commit(func(s *v3.State, now time.Time) (v3.Event, error) {
		if err := ctx.Err(); err != nil {
			return v3.Event{}, err
		}
		if !verifiedChain(s, m.Target, verified) {
			return v3.Event{}, errUnchanged
		}
		if _, err := s.CheckMerge(m, now); err != nil {
			return v3.Event{}, errUnchanged // the fresh read changed the answer
		}
		return v3.Event{Merge: &m}, nil
	})
	if err != nil {
		if errors.Is(err, errUnchanged) {
			return nil
		}
		return err
	}
	current := func() error {
		if err := c.active.check(ctx, m.Target, false); err != nil {
			return err
		}
		err := ctx.Err()
		c.store.Read(func(s *v3.State) {
			if err == nil {
				err = s.CanSendMerge(m.Receipt, time.Now().UTC())
			}
		})
		return err
	}
	var refusal *gh.MergeRefusal
	if err := current(); err != nil {
		refusal = &gh.MergeRefusal{Reason: "the pull request changed before the merge was sent"}
	} else {
		var receipt gh.MergeReceipt
		receipt, err = client.MergeOnce(ctx, gh.MergeOperation{Repo: m.Repo, PR: m.PR, Head: m.Head, Base: m.Base, Method: m.Method})
		if err == nil {
			m.Status, m.Request = v3.MergeAccepted, receipt.Request
			if c.mergeNext[m.Key()] = time.Now().Add(mergePoll); m.Person {
				c.mergeNext[m.Key()] = time.Now().Add(mergePollSoon)
			}
			return c.recordMerge(m)
		}
		if !errors.As(err, &refusal) {
			c.intake.Hint(m.Repo, m.PR)
			return err // keep the reservation, the pull request will tell
		}
	}
	m.Status, m.Reason, m.RetryAt = v3.MergeBlocked, refusal.Reason, refusal.RetryAt
	return errors.Join(c.recordMerge(m), refusal)
}

// awaited reports a merge that a person may still be waiting for.
func awaited(m v3.MergeRecord, now time.Time) bool {
	return m.Person && now.Before(m.ReservedAt.Add(mergeWait))
}

func (c *control) recordMerge(m v3.Merge) error {
	err := c.write(func(_ *v3.State, now time.Time) (v3.Event, error) {
		if m.Status == v3.MergeBlocked && !m.RetryAt.After(now) {
			m.RetryAt = now.Add(mergeRetry)
		}
		return v3.Event{Merge: &m}, nil
	})
	if err == nil && m.Status != v3.MergeAccepted {
		c.intake.Hint(m.Repo, m.PR)
	}
	return err
}

// settleMerge never asks again. GitHub's own answer settles an accepted merge.
// Without one, only what the writer has since observed on the pull request
// does: merged at this commit, closed, or moved to another commit.
func (c *control) settleMerge(parent context.Context, client mergeClient, m v3.Merge) error {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	forgotten := false
	if m.Status == v3.MergeAccepted {
		result, err := client.ReadAsyncMerge(ctx, m.Repo, m.PR, m.Request)
		switch forgotten = errors.Is(err, gh.ErrNotFound); {
		case err != nil && !forgotten:
			return err
		case result.Status == "pending":
			return nil
		case result.Status == "merged":
			m.Status, m.Commit = v3.MergeMerged, result.Details.SHA
			return c.recordMerge(m)
		case result.Status == "failed":
			fmt.Fprintf(os.Stderr, "crq: GitHub did not merge %s: %q\n", m.Key(), result.Details.Message)
			m.Status, m.Reason = v3.MergeBlocked, "GitHub could not merge this commit"
			return c.recordMerge(m)
		}
		// Anything else, such as a merge queue, can still merge this commit.
	}
	var p v3.Pull
	c.store.Read(func(s *v3.State) { p = s.Jobs[m.Key()].Pull })
	switch {
	case p.Merged && p.Head == m.Head:
		m.Status = v3.MergeMerged
	case p.Closed || p.Head != m.Head:
		m.Status, m.Reason = v3.MergeBlocked, "the pull request closed or moved to another commit"
	case forgotten: // GitHub drops a request a day after it last touched it
		m.Status, m.Reason = v3.MergeBlocked, "GitHub never merged this commit"
	default:
		return nil
	}
	return c.recordMerge(m)
}
