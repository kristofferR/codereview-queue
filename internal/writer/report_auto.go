package writer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

type reportPace struct {
	behalf string // the person a report names beside a model, or nobody
	// A comment changes at most this often. Editing is silent on GitHub, but
	// each edit costs a read of the PR's comments and a write.
	interval time.Duration
	// Several events usually arrive together, after a push for example.
	settle time.Duration
	pause  time.Duration // between writes, for GitHub's secondary limits
	idle   time.Duration // a deadline or an interval can pass without a journal write
}

var defaultReportPace = reportPace{interval: 2 * time.Minute, settle: 3 * time.Second, pause: 2 * time.Second, idle: 30 * time.Second}

// reportKeeper remembers what the journal does not need to: which views
// already match GitHub, and how long to leave a failing PR alone.
type reportKeeper struct {
	reportPace
	settled map[string]string // PR key to the state that needed no write
	failed  map[string]reportFailure
}

type reportFailure struct {
	until time.Time
	wait  time.Duration
}

type reportJob struct {
	v3.Target
	view    string
	state   string // the view, and whether a comment waits to be folded away
	pending string // digest of an action without a known outcome
	last    time.Time
	edit    time.Time // when the summary may change again
}

func (k *reportKeeper) fail(job reportJob, now time.Time) {
	key := job.Key()
	wait := min(max(k.interval, 2*k.failed[key].wait), time.Hour)
	k.failed[key] = reportFailure{now.Add(wait), wait}
}

// next picks the PR that has waited longest among those whose report differs
// from the published one. It reads the journal only.
func (k *reportKeeper) next(s *v3.State, now time.Time) *reportJob {
	var due []reportJob
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		p := j.Pull
		pending := s.PendingReport(key)
		// Turned off, it still finds out what became of an earlier action.
		if pending == nil && !s.AutoReports(p.Repo) || now.Before(k.failed[key].until) {
			continue
		}
		last, published := s.LastSummary(key)
		job := reportJob{Target: p.Target, last: last.ReservedAt}
		if last.ReportedAt.After(job.last) {
			job.last = last.ReportedAt
		}
		job.edit = job.last.Add(k.interval)
		if pending != nil {
			if pending.Auto {
				job.pending = pending.Digest
				due = append(due, job)
			}
			continue
		}
		done := published && last.Outcome.Status == report.Confirmed
		tidy := done && s.CleanupDue(key, now)
		if !j.VerifiedHead() || p.ObservationOnly || s.ReportSummaryID(key) == 0 && (p.Closed || p.Draft || p.SkipReason != "") ||
			// Nothing observes a closed PR again after its last report.
			p.Closed && done && last.JobRevision == j.Revision && !tidy {
			continue
		}
		var err error
		if job.view, err = report.View(s, p.Repo, p.PR, now, k.behalf); err != nil {
			continue
		}
		done = done && last.Grant.View == job.view
		job.state = fmt.Sprint(job.view, tidy)
		if job.state == k.settled[key] || done && !tidy || !done && published && now.Before(job.edit) {
			continue
		}
		due = append(due, job)
	}
	if len(due) == 0 {
		return nil
	}
	first := slices.MinFunc(due, func(a, b reportJob) int { return cmp.Or(a.last.Compare(b.last), strings.Compare(a.Key(), b.Key())) })
	return &first
}

// keepReports publishes one report at a time. A failure never holds back
// another PR, and it never holds back reviews or fixes on the same one.
func (c *control) keepReports(ctx context.Context) {
	client, ok := c.active.client.(github.ReportClient)
	if !ok || c.active.check == nil {
		return
	}
	k := reportKeeper{reportPace: c.reportPace, settled: map[string]string{}, failed: map[string]reportFailure{}}
	for ctx.Err() == nil {
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		var job *reportJob
		c.store.Read(func(s *v3.State) { job = k.next(s, time.Now().UTC()) })
		if job != nil {
			err := c.keepReport(ctx, client, &k, *job)
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "crq: report on %s: %v\n", job.Key(), err)
			}
			sleep(ctx, k.pause)
			continue
		}
		select {
		case <-ctx.Done():
		case <-change:
			sleep(ctx, k.settle)
		case <-time.After(k.idle):
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (c *control) keepReport(parent context.Context, client github.ReportClient, k *reportKeeper, job reportJob) error {
	key := job.Key()
	if _, busy := c.reporting.LoadOrStore(key, struct{}{}); busy {
		k.fail(job, time.Now())
		return errReportBusy
	}
	defer c.reporting.Delete(key)
	ctx, cancel := context.WithTimeout(parent, 4*time.Minute)
	defer cancel()
	if job.pending != "" {
		view, err := c.confirmReport(ctx, client, key, job.pending)
		return k.outcome(job, view, err)
	}
	p, actions, err := c.prepareReport(ctx, client, job.Target, true)
	if len(actions) == 0 && (err == nil || errors.Is(err, report.ErrSummary)) {
		k.settled[key] = job.state
		delete(k.failed, key)
		return err
	}
	if err != nil {
		k.fail(job, time.Now())
		return err
	}
	if a := actions[0]; a.CommentID == 0 && time.Now().Before(job.edit) {
		// It came to fold a comment away, but the text changed as well.
		k.failed[key] = reportFailure{until: job.edit}
		return nil
	}
	view, err := c.applyReport(ctx, client, p, actions[0])
	return k.outcome(job, view, err)
}

func (k *reportKeeper) outcome(job reportJob, view reportView, err error) error {
	if err == nil && view.Result != nil && view.Result.Status == report.Confirmed {
		delete(k.failed, job.Key())
		delete(k.settled, job.Key()) // GitHub now shows something else
		return nil
	}
	k.fail(job, time.Now())
	if err == nil && view.Result != nil {
		err = errors.New(view.Result.Reason)
	}
	return err
}
