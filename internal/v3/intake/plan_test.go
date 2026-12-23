package intake

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

// What is about to change comes first, whatever else is due. Nobody is
// forgotten, and the budget holds.
func TestReadsAreForWhatChanges(t *testing.T) {
	const soon, quiet = 30 * time.Second, 20 * time.Minute
	for name, tc := range map[string]struct {
		soon, quiet      int
		soonGap, longest time.Duration
	}{
		// The first round spends half of the first hour's 300 reads.
		"a crowd of quiet ones is due at once": {1, 40, 90 * time.Second, 35 * time.Minute},
		"far more to do than the budget":       {60, 1, 25 * time.Minute, 50 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var s *Scheduler
				total, begun := tc.soon+tc.quiet, time.Now()
				changed, closed := total, 0 // the last one changes, the first quiet one closes
				if tc.quiet > 1 {
					closed = tc.soon + 1
				}
				at := func(d time.Duration) bool { return time.Since(begun) >= d }
				reads := map[int][]time.Time{}
				var all []time.Time
				config := Config{Repos: []string{"o/r"}, PollPerHour: 300, NextRead: func(_ string, pr int, last time.Time) time.Time {
					switch {
					case pr == closed && at(50*time.Minute):
						return time.Time{}
					case pr <= tc.soon:
						return last.Add(soon)
					}
					return last.Add(quiet)
				}}
				var err error
				s, err = New(config, func(context.Context, []string, func(string, int)) error {
					for pr := 1; pr <= total; pr++ {
						stamp := "old"
						if pr == changed && at(32*time.Minute) {
							stamp = "new"
						}
						if pr != closed || !at(50*time.Minute) {
							s.Listed("o/r", pr, stamp, false)
						}
					}
					return nil
				}, func(_ context.Context, _ string, pr int) error {
					reads[pr], all = append(reads[pr], time.Now()), append(all, time.Now())
					time.Sleep(time.Second)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Hour)
				defer cancel()
				s.Run(ctx)

				for i, from := range all {
					if n := i + config.PollPerHour; n < len(all) && all[n].Before(from.Add(time.Hour)) {
						t.Fatalf("more than %d reads in the hour from %s", config.PollPerHour, from.Sub(begun))
					}
				}
				for pr, list := range reads {
					want := tc.longest
					if pr <= tc.soon {
						want = tc.soonGap
					}
					end := begun.Add(3 * time.Hour)
					if pr == closed {
						end = begun.Add(50 * time.Minute)
						if last := list[len(list)-1]; last.After(end) {
							t.Error("read a closed one again")
						}
					}
					for i, from := range list {
						next := end
						if i+1 < len(list) {
							next = list[i+1]
						}
						if gap := next.Sub(from); gap > want {
							t.Errorf("#%d was not read for %s after %s", pr, gap, from.Sub(begun))
						}
					}
				}
				if tc.quiet > 1 {
					if n := len(reads[changed-1]); n > 10 {
						t.Errorf("read a quiet one %d times in three hours", n)
					}
					for _, read := range reads[changed] {
						if d := read.Sub(begun); d >= 32*time.Minute {
							if d > 32*time.Minute+5*time.Minute+soon { // one sweep later
								t.Errorf("a change was read only after %s", d)
							}
							break
						}
					}
				}
			})
		})
	}
}

// Everything a sweep finds goes through the same plan: a new pull request, one
// that closed before its last answer came, and a repository that is gone.
func TestPlanTakesWhatASweepFinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var s *Scheduler
		begun := time.Now()
		var gone atomic.Pointer[time.Time]
		var order []int
		reads := map[int][]time.Time{}
		config := Config{Repos: []string{"o/r"}, PollPerHour: 300, NextRead: func(_ string, pr int, last time.Time) time.Time {
			if pr >= 100 {
				return time.Time{} // closed
			}
			return last.Add(20 * time.Minute)
		}}
		var err error
		list := func(visit func(string, int)) {
			for pr := 1; pr <= 10; pr++ {
				s.Listed("o/r", pr, "", pr == 7)
			}
			for pr := 100; pr < 130; pr++ { // more than the budget reads until the next sweep
				visit("o/r", pr)
			}
		}
		s, err = New(config, func(_ context.Context, _ []string, visit func(string, int)) error {
			if now := time.Now(); now.Sub(begun) >= 2*time.Hour {
				s.RecordScan("o/r", github.Listing{Err: gh.ErrNotFound})
				gone.CompareAndSwap(nil, &now)
				return nil
			}
			list(visit)
			// It was not reached because another one stopped the sweep.
			s.RecordScan("o/r", github.Listing{Err: errors.Join(gh.ErrNotFound, &gh.RateLimitError{})})
			return nil
		}, func(_ context.Context, _ string, pr int) error {
			if since := gone.Load(); since != nil && time.Since(*since) > 2*time.Second { // one can be under way
				t.Errorf("read #%d in a repository that is gone", pr)
			}
			order, reads[pr] = append(order, pr), append(reads[pr], time.Now())
			time.Sleep(time.Second)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Hour)
		defer cancel()
		list(func(repo string, pr int) { s.discovered(ctx, repo, pr) })
		s.Run(ctx)
		if order[0] != 7 || len(reads[7]) > 7 {
			t.Errorf("the new one was read as number %d, and %d times in two hours", slices.Index(order, 7)+1, len(reads[7]))
		}
		for pr := range reads {
			for i, at := range reads[pr][1:] {
				if gap := at.Sub(reads[pr][i]); pr < 100 && gap > 35*time.Minute {
					t.Errorf("#%d was not read for %s while closed ones waited for answers", pr, gap)
				}
			}
		}
		if len(reads) != 40 {
			t.Errorf("read only %d of 40", len(reads))
		}
	})
}

// Whatever disappears between choosing and reading, the loop looks again.
func TestPlanAlwaysComesBack(t *testing.T) {
	s, err := New(Config{Repos: []string{"o/r", "o/gone"}, NextRead: func(string, int, time.Time) time.Time { return time.Time{} }},
		func(context.Context, []string, func(string, int)) error { return nil }, func(context.Context, string, int) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	s.Listed("o/r", 1, "", false)
	s.Hint("o/gone", 2) // goes first
	now := time.Now().Add(time.Second)
	again := s.plan(now)
	if err := s.SetRepos([]string{"o/r"}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, delay := s.next(now); delay >= 0 || again != planEvery {
		t.Fatalf("nothing is left to read, and nobody looks again: %s, %s", delay, again)
	}
	s.plan(now)
	if got, _, _, _ := s.next(now); got.pr != 1 {
		t.Fatal("the other repository is not read", got)
	}
}

// A poll is only chosen when it is next. Somebody who waits goes before it.
func TestPlanLeavesTheTurnToWhoeverWaits(t *testing.T) {
	s := scheduler(t)
	s.config.NextRead = func(_ string, _ int, last time.Time) time.Time { return last }
	s.hooks.saveUp(time.Now().Add(-time.Hour))
	s.Listed("acme/repo", 5, "new", false)
	now := time.Now().Add(time.Hour)
	s.Hint("acme/repo", 1)
	s.next(now)
	s.Hint("acme/repo", 2)
	s.checks[target{"acme/repo", 2}] = &verification{done: make(chan struct{}), waiting: 1}
	if s.plan(now); len(s.polls.pending) != 0 {
		t.Fatal("chose a poll although somebody waits")
	}
	s.next(now)
	s.Hint("acme/repo", 1) // which has to wait
	if s.plan(now); len(s.polls.pending) != 1 {
		t.Fatal("chose none")
	}
}
