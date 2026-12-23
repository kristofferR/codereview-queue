package intake

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

func scheduler(t *testing.T) *Scheduler {
	t.Helper()
	s, err := New(Config{Repos: []string{"Acme/Repo"}, Secret: []byte("test"), Invalidate: func(string, []int) error { return nil }},
		func(context.Context, []string, func(string, int)) error { return nil },
		func(context.Context, string, int) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRefreshUsesANewBudgetedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := scheduler(t)
		first := make(chan struct{})
		reads := 0
		s.observe = func(ctx context.Context, repo string, pr int) error {
			reads++
			if reads == 1 {
				<-first
				return nil
			}
			return fmt.Errorf("private response for %s", repo)
		}
		s.Hint("acme/repo", 9)
		go s.Run(ctx)
		synctest.Wait()
		result := make(chan error, 2)
		for range 2 {
			go func() { result <- s.Refresh(ctx, "acme/repo", 9) }()
		}
		synctest.Wait()
		close(first)
		synctest.Wait()
		if len(result) != 0 || s.Status().WebhookPending != 1 {
			t.Fatal("an old read certified a new launch or verifications failed to coalesce")
		}
		for range 2 {
			if err := <-result; err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("fresh verification error: %v", err)
			}
		}
		if reads != 2 || s.Status().WebhookReads != 2 {
			t.Fatal("unexpected observation cost")
		}
	})
}

func TestHintDuringLaunchCheckCannotConfirmFreshness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := scheduler(t)
		s.observe = func(ctx context.Context, repo string, pr int) error {
			s.BeginRead(repo, pr)
			s.delivery("newer", repo, []pullRef{{Number: pr}})
			return nil
		}
		go s.Run(ctx)
		err := s.Refresh(ctx, "acme/repo", 1)
		if err == nil || !s.Status().Repositories["acme/repo"].ObservedAt.IsZero() {
			t.Fatalf("stale observation certified launch: %v", err)
		}
	})
}

func TestFailedRefreshRetainsIndependentReads(t *testing.T) {
	for _, test := range []struct {
		order        string
		throttle     bool
		hooks, polls int
	}{
		{"refresh", false, 0, 0},
		{"hint first", false, 1, 0},
		{"hint last", false, 1, 0},
		{"poll first", false, 0, 0},
		{"poll last", true, 0, 1},
		{"poll first", true, 0, 1},
		{"refresh", true, 0, 0},
	} {
		t.Run(fmt.Sprintf("%s/throttle=%t", test.order, test.throttle), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s := scheduler(t)
				s.observe = func(context.Context, string, int) error {
					if test.throttle {
						return &gh.RateLimitError{Until: time.Now().Add(time.Hour)}
					}
					return gh.ErrNotFound
				}
				switch test.order {
				case "hint first":
					s.Hint("acme/repo", 9)
				case "poll first":
					s.discovered(ctx, "acme/repo", 9)
				}
				result := make(chan error, 1)
				go func() { result <- s.RefreshOnce(ctx, "acme/repo", 9) }()
				synctest.Wait()
				switch test.order {
				case "hint last":
					s.delivery("edit", "acme/repo", []pullRef{{Number: 9}})
				case "poll last":
					s.discovered(ctx, "acme/repo", 9)
				}
				go s.Run(ctx)
				if err := <-result; err == nil || !test.throttle && !strings.Contains(err.Error(), "missing") {
					t.Fatalf("missing failure: %v", err)
				}
				synctest.Wait()
				status := s.Status()
				if status.WebhookReads != 1 || status.WebhookPending != test.hooks || status.PollPending != test.polls {
					t.Fatalf("unexpected read cost or dropped retry: %+v", status)
				}
			})
		})
	}
}

func TestSignedIntakeRequiresInvalidator(t *testing.T) {
	for _, secret := range []string{"", "test"} {
		_, err := New(Config{Repos: []string{"acme/repo"}, Secret: []byte(secret)},
			func(context.Context, []string, func(string, int)) error { return nil },
			func(context.Context, string, int) error { return nil })
		if (err != nil) != (secret != "") {
			t.Fatalf("secret %q: error %v", secret, err)
		}
	}
}

func send(h http.Handler, event, body, secret string) int {
	r := httptest.NewRequest(http.MethodPost, "/hook", strings.NewReader(body))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-GitHub-Event", event)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestSignedHintsAreScopedAndCoalesced(t *testing.T) {
	s := scheduler(t)
	h := s.Webhook()
	const repo = `{"repository":{"full_name":"ACME/repo"},`
	const body = repo + `"number":7,"pull_request":{"number":7,"state":"closed"}}`
	for _, tc := range []struct {
		event, body, key string
		code             int
	}{
		{"pull_request", body, "wrong", 401},
		{"pull_request", strings.Repeat("x", maxBody+1), "test", 413},
		{"pull_request", strings.Replace(body, "ACME", "other", 1), "test", 204},
		{"issue_comment", repo + `"issue":{"number":8}}`, "test", 204},
		{"pull_request", body, "test", 202},
		{"pull_request_review", repo + `"pull_request":{"number":7}}`, "test", 202},
		{"issue_comment", repo + `"issue":{"number":8,"pull_request":{}}}`, "test", 202},
		{"check_run", repo + `"check_run":{"pull_requests":[{"number":7},{"number":9}]}}`, "test", 202},
	} {
		if got := send(h, tc.event, tc.body, tc.key); got != tc.code {
			t.Fatalf("%s code %d, want %d", tc.event, got, tc.code)
		}
	}
	now := time.Now()
	for i := 0; i < 3; i++ {
		next, hook, _, _ := s.next(now.Add(time.Duration(i) * time.Minute))
		if !hook || next != (target{"acme/repo", 7 + i}) {
			t.Fatalf("unexpected hint %+v", next)
		}
	}
	if send(h, "pull_request", body, "test") != 202 || s.Status().WebhookPending != 0 {
		t.Fatal("replayed delivery triggered another read")
	}
}

func TestWebhookRetriesFailedInvalidation(t *testing.T) {
	s := scheduler(t)
	calls := 0
	s.config.Invalidate = func(repo string, prs []int) error {
		if repo != "acme/repo" || !slices.Equal(prs, []int{7, 8}) {
			t.Fatalf("unexpected invalidation %q %v", repo, prs)
		}
		if s.Status().WebhookPending != 0 {
			t.Fatal("hint was queued before the journal write")
		}
		calls++
		if calls == 1 {
			return fmt.Errorf("write failed")
		}
		return nil
	}
	h := s.Webhook()
	const body = `{"repository":{"full_name":"Acme/Repo"},"check_run":{"pull_requests":[{"number":7},{"number":8},{"number":7}]}}`
	for _, want := range []int{503, 202, 202} {
		if code := send(h, "check_run", body, "test"); code != want {
			t.Fatalf("response %d, want %d", code, want)
		}
	}
	if calls != 2 || s.Status().WebhookPending != 2 {
		t.Fatalf("got %d writes, status %+v", calls, s.Status())
	}
}

// A restart waits for nothing it can read right away, and still keeps to its
// budget in every hour.
func TestFirstRoundIsReadAtOnce(t *testing.T) {
	if s := scheduler(t); s.polls.ahead != s.config.PollPerHour/2 || s.hooks.ahead != 0 {
		t.Fatalf("a start may read %d ahead, and %d on demand", s.polls.ahead, s.hooks.ahead)
	}
	begun := time.Now()
	for _, backlog := range []time.Duration{0, 4 * time.Minute, 59 * time.Minute, 2 * time.Hour} {
		s := scheduler(t)
		s.polls = newQueue(120)
		s.polls.ahead = 60
		var reads []time.Time
		s.discovered(t.Context(), "acme/repo", 1) // one at the start, and then always more after the backlog
		for now := begun; now.Before(begun.Add(4 * time.Hour)); {
			if now.Sub(begun) >= backlog {
				s.discovered(t.Context(), "acme/repo", 1)
			}
			next, _, _, wait := s.next(now)
			if next.pr != 0 {
				reads = append(reads, now)
			} else if wait < 0 {
				now = begun.Add(max(backlog, now.Sub(begun)+time.Second))
			} else {
				now = now.Add(wait)
			}
		}
		atOnce := 0
		for i, from := range reads {
			if from.Equal(begun) {
				atOnce++
			}
			n := 0
			for _, at := range reads[i:] {
				if at.Before(from.Add(time.Hour)) {
					n++
				}
			}
			if n > 121 { // both ends of the hour
				t.Fatalf("backlog after %s: %d reads in the hour from %s", backlog, n, from.Sub(begun))
			}
		}
		if backlog == 0 && atOnce < 60 {
			t.Fatalf("only %d reads at once", atOnce)
		}
	}
}

// Reads are saved up in a quiet moment for whoever waits for one. A restart
// begins without them.
func TestAPersonIsNotPaced(t *testing.T) {
	for budget, saved := range map[int]int{600: 10, 240: 5} {
		synctest.Test(t, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			s, err := New(Config{Repos: []string{"acme/repo"}, WebhookPerHour: budget},
				func(context.Context, []string, func(string, int)) error { return nil },
				func(context.Context, string, int) error { time.Sleep(100 * time.Millisecond); return nil })
			if err != nil {
				t.Fatal(err)
			}
			go s.Run(ctx)
			atOnce := func() (n int) {
				for from := time.Now(); ; from = time.Now() {
					if err := s.RefreshOnce(ctx, "acme/repo", 1); err != nil {
						t.Fatal(err)
					}
					if time.Since(from) > 100*time.Millisecond {
						return n
					}
					n++
				}
			}
			if n := atOnce(); n != 1 {
				t.Fatalf("%d at once after a restart", n)
			}
			time.Sleep(2 * time.Minute)
			if n := atOnce(); n != saved {
				t.Fatalf("%d of %d at once", n, saved)
			}
			// The second delivery keeps its distance from the first, and whoever
			// waits does not stand in line behind it.
			time.Sleep(2 * time.Minute)
			s.Hint("acme/repo", 2)
			time.Sleep(2 * time.Second)
			s.Hint("acme/repo", 2)
			time.Sleep(time.Second)
			if s.Status().WebhookPending != 1 {
				t.Fatal("the deliveries of one push were read one by one")
			}
			from := time.Now()
			if err := s.RefreshOnce(ctx, "acme/repo", 1); err != nil || time.Since(from) != 100*time.Millisecond || s.Status().WebhookPending != 1 {
				t.Fatal("waited", time.Since(from), err)
			}
		})
	}
}

// Deliveries get every fourth read however many wait, but in a burst the next
// ones of a push still keep their distance.
func TestDeliveriesGetEveryFourthRead(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		step time.Duration
		want []int
	}{
		{time.Minute, []int{11, 12, 13, 1, 14, 15, 16, 1, 17, 1}},
		{100 * time.Millisecond, []int{11, 12, 13, 1, 14, 15, 16, 17, 0}},
	} {
		s := scheduler(t)
		s.hooks = newQueue(600)
		s.hooks.saveUp(now.Add(-time.Hour))
		s.Hint("acme/repo", 1)
		for i := 11; i <= 17; i++ {
			s.Hint("acme/repo", i)
			s.checks[target{"acme/repo", i}] = &verification{done: make(chan struct{}), waiting: 1}
		}
		for i, want := range tc.want {
			next, _, _, _ := s.next(now.Add(time.Duration(i) * tc.step))
			if next.pr != want {
				t.Fatalf("after %d of %s: %d, want %d", i, tc.step, next.pr, want)
			}
			if next.pr == 1 {
				s.Hint("acme/repo", 1)
			}
		}
	}
}

func TestNobodyWaitsForAnAbandonedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		s := scheduler(t)
		var reads []int
		s.observe = func(_ context.Context, _ string, pr int) error {
			reads = append(reads, pr)
			time.Sleep(time.Minute)
			return nil
		}
		s.Hint("acme/repo", 9)
		go s.Run(ctx)
		synctest.Wait()
		gone, leave := context.WithCancel(ctx)
		go s.RefreshOnce(gone, "acme/repo", 1)
		synctest.Wait()
		go s.RefreshOnce(ctx, "acme/repo", 2)
		synctest.Wait()
		leave()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if !slices.Equal(reads, []int{9, 2, 1}) {
			t.Fatal(reads)
		}
	})
}

func TestNoHourGetsMorePriorityReadsThanItsBudget(t *testing.T) {
	for budget, saved := range map[int]int{1: 1, 7: 1, 30: 4, 60: 5, 240: 5, 600: 10, 3000: 20} {
		s := scheduler(t)
		s.hooks = newQueue(budget)
		begun := time.Now()
		if s.hooks.saveUp(begun); s.hooks.burst != saved {
			t.Fatalf("saves up %d with a budget of %d", s.hooks.burst, budget)
		}
		var reads []time.Time
		for now := begun; now.Before(begun.Add(9 * time.Hour)); {
			if at := now.Sub(begun) - 3*time.Hour; at > 0 && at%(90*time.Minute) < 20*time.Minute {
				now = now.Add(20*time.Minute - at%(90*time.Minute)) // a quiet moment before each busy hour
			}
			s.Hint("acme/repo", 1)
			s.Hint("acme/repo", 2)
			s.checks[target{"acme/repo", 2}] = &verification{done: make(chan struct{}), waiting: 1}
			if next, _, _, wait := s.next(now); next.pr != 0 {
				reads = append(reads, now)
			} else {
				now = now.Add(wait)
			}
		}
		for i, from := range reads {
			if last := i + budget; last < len(reads) && reads[last].Before(from.Add(time.Hour)) {
				t.Fatalf("more than %d reads in the hour from %s", budget, from.Sub(begun))
			}
		}
		if n, _ := slices.BinarySearchFunc(reads, begun.Add(3*time.Hour), time.Time.Compare); n < budget*3*85/100 {
			t.Fatalf("only %d reads in three busy hours with a budget of %d", n, budget)
		}
	}
}

func TestPendingPollPromotedWithoutSpendingPollBudget(t *testing.T) {
	s := scheduler(t)
	s.polls = newQueue(120)
	for i := 1; i <= 3; i++ {
		s.discovered(t.Context(), "acme/repo", i)
	}
	s.Hint("acme/repo", 2)
	s.Hint("acme/repo", 4)
	if st := s.Status(); st.PollPending != 2 || st.WebhookPending != 2 {
		t.Fatalf("queues = %+v", st)
	}
	now := time.Now()
	for _, tc := range []struct {
		elapsed time.Duration
		pr      int
		hook    bool
	}{
		{0, 2, true}, {0, 1, false}, {14 * time.Second, 0, false}, {s.hooks.refill, 4, true}, {30 * time.Second, 3, false},
	} {
		next, hook, _, _ := s.next(now.Add(tc.elapsed))
		if next.pr != tc.pr || hook != tc.hook {
			t.Fatalf("at %s got %+v hook %t", tc.elapsed, next, hook)
		}
	}
}

func TestThrottledHintKeepsItsPlaceWhenQueueFills(t *testing.T) {
	s := scheduler(t)
	if s.Hint("other/repo", 1) || s.Hint("acme/repo/..", 1) || !s.Hint("ACME/Repo", 1) {
		t.Fatal("unexpected allowlist decision")
	}
	now := time.Now()
	first, hook, _, _ := s.next(now)
	for i := 0; i < maxPending; i++ {
		s.Hint("acme/repo", i+2)
	}
	if s.Hint("acme/repo", maxPending+2) {
		t.Fatal("unexpected admission at capacity")
	}
	stale := s.BeginRead("acme/repo", 1)
	invalidated := false
	s.config.Invalidate = func(repo string, prs []int) error {
		invalidated = repo == "acme/repo" && slices.Equal(prs, []int{1})
		return nil
	}
	const body = `{"repository":{"full_name":"Acme/Repo"},"number":1}`
	if code := send(s.Webhook(), "pull_request", body, "test"); code != 503 {
		t.Fatalf("unexpected response at capacity: %d", code)
	}
	if !stale() || !invalidated {
		t.Fatal("a full queue kept a stale observation live")
	}
	s.retry(first, hook, true)
	if next, _, _, _ := s.next(now.Add(time.Minute)); next != first {
		t.Fatalf("lost throttled read %v, got %v", first, next)
	}
}

func TestSlowDiscoveryDoesNotBlockHintOrCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := scheduler(t)
		s.discover = func(ctx context.Context, _ []string, _ func(string, int)) error {
			<-ctx.Done()
			return ctx.Err()
		}
		var reads []int
		s.observe = func(_ context.Context, _ string, pr int) error { reads = append(reads, pr); return nil }
		go s.Run(ctx)
		synctest.Wait()
		s.Hint("acme/repo", 7)
		synctest.Wait()
		if !slices.Equal(reads, []int{7}) {
			t.Fatalf("reads = %v", reads)
		}
	})
}

func TestFailedCloseHintRetriesWithinWebhookBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := scheduler(t)
		var reads []int
		s.observe = func(_ context.Context, _ string, pr int) error {
			reads = append(reads, pr)
			if len(reads) <= 2 {
				return fmt.Errorf("temporary read failure")
			}
			return nil
		}
		const body = `{"repository":{"full_name":"Acme/Repo"},"number":7,"pull_request":{"state":"closed"}}`
		if send(s.Webhook(), "pull_request", body, "test") != http.StatusAccepted {
			t.Fatal("close hint was not accepted")
		}
		go s.Run(ctx)
		synctest.Wait()
		for range 2 {
			before := len(reads)
			time.Sleep(s.hooks.refill - time.Nanosecond)
			synctest.Wait()
			if len(reads) != before || s.Status().WebhookPending != 1 {
				t.Fatalf("premature or lost retry: reads %v, status %+v", reads, s.Status())
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
		}
		if !slices.Equal(reads, []int{7, 7, 7}) || s.Status().WebhookPending != 0 {
			t.Fatalf("reads %v, status %+v", reads, s.Status())
		}
	})
}

func TestRetryPreservesWebhookPriorityOverConcurrentPoll(t *testing.T) {
	for _, newerHint := range []bool{false, true} {
		s := scheduler(t)
		s.Hint("acme/repo", 7)
		now := time.Now()
		first, hook, _, _ := s.next(now)
		s.discovered(t.Context(), "acme/repo", 8)
		s.discovered(t.Context(), "acme/repo", 7)
		if newerHint {
			s.Hint("acme/repo", 7)
		}
		s.retry(first, hook, true)
		if st := s.Status(); st.WebhookPending != 1 || st.PollPending != 1 {
			t.Fatalf("newer hint %t: queues %+v", newerHint, st)
		}
		if next, hook, _, _ := s.next(now.Add(time.Minute)); next != first || !hook {
			t.Fatalf("newer hint %t: got %+v, hook %t", newerHint, next, hook)
		}
	}
}

func TestFailedHintDoesNotStarveOtherHints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := scheduler(t)
		var reads []int
		s.observe = func(_ context.Context, _ string, pr int) error {
			reads = append(reads, pr)
			if pr == 7 {
				return fmt.Errorf("read failed")
			}
			return nil
		}
		s.Hint("acme/repo", 7)
		s.Hint("acme/repo", 8)
		go s.Run(ctx)
		synctest.Wait()
		time.Sleep(s.hooks.refill)
		synctest.Wait()
		if !slices.Equal(reads, []int{7, 8}) || s.Status().WebhookPending != 1 {
			t.Fatalf("reads %v, status %+v", reads, s.Status())
		}
	})
}

func TestThrottlePausesBothAndRetriesAtReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := scheduler(t)
		s.config.SweepInterval = time.Minute
		reset := time.Now().Add(2 * time.Minute)
		var reads []int
		s.observe = func(_ context.Context, _ string, pr int) error {
			reads = append(reads, pr)
			if len(reads) == 1 {
				return fmt.Errorf("private diagnostic: %w", &gh.RateLimitError{Until: reset})
			}
			return nil
		}
		s.Hint("acme/repo", 7)
		go s.Run(ctx)
		synctest.Wait()
		s.discovered(ctx, "acme/repo", 8)
		s.NoteQuota([]gh.QuotaSeen{{Resource: "core", Limit: 5000, Reset: reset.Add(-time.Minute)}})
		time.Sleep(2*time.Minute - time.Nanosecond)
		synctest.Wait()
		st := s.Status()
		if st.WebhookReads != 1 || st.PollReads != 0 || st.Sweeps > 1 || st.LastFailure != "observation throttled" || !st.BlockedUntil.Equal(reset) {
			t.Fatalf("premature retry, lost deadline or leaked diagnostics: %+v", st)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !slices.Equal(reads, []int{7, 7, 8}) {
			t.Fatalf("after reset reads = %v", reads)
		}
	})
}

func TestLowAllowanceReservesProgressForPolls(t *testing.T) {
	s := scheduler(t)
	now := time.Now()
	s.NoteQuota([]gh.QuotaSeen{
		{Resource: "search", Limit: 30, Remaining: 0, Reset: now.Add(time.Hour)},
		{Resource: "core", Limit: 5000, Remaining: 250, Reset: now.Add(time.Hour)},
	})
	for i := 1; i <= 5; i++ {
		s.Hint("acme/repo", i)
	}
	s.discovered(t.Context(), "acme/repo", 9)
	for i, want := range []int{1, 2, 3, 9, 4} {
		at := now.Add(time.Duration(i) * time.Minute)
		if next, _, _, _ := s.next(at); next.pr != want {
			t.Fatalf("minute %d: got %v, want %d", i, next, want)
		}
		if next, _, _, delay := s.next(at); next.pr != 0 || delay != time.Minute {
			t.Fatalf("extra read %v or wrong wait %v", next, delay)
		}
	}
}

func TestFullQueueBackpressuresDiscoveryInsteadOfLosingTail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := scheduler(t)
		s.config.SweepInterval = time.Hour
		s.discover = func(_ context.Context, repos []string, visit func(string, int)) error {
			for i := 1; i <= maxPending+1; i++ {
				visit(repos[0], i)
			}
			return nil
		}
		go s.sweep(ctx)
		synctest.Wait()
		if st := s.Status(); st.Sweeps != 0 || st.PollPending != maxPending {
			t.Fatalf("before = %+v", st)
		}
		s.next(time.Now())
		synctest.Wait()
		if st := s.Status(); st.Sweeps != 1 || st.PollPending != maxPending {
			t.Fatalf("after = %+v", st)
		}
	})
}

func TestSuggestionsUseConsecutiveScansWithoutOpenPRs(t *testing.T) {
	const repo = "acme/repo"
	s := scheduler(t)
	now := time.Now().UTC()
	p := v3.Policy{Reviewers: map[string]v3.Reviewer{
		"public":   {OSS: &v3.Eligibility{}},
		"active":   {OSS: &v3.Eligibility{Stars: 10, Licenses: []string{"MIT"}, PushedWithin: v3.Duration(time.Hour)}},
		"invite":   {OSS: &v3.Eligibility{Approval: true}},
		"disabled": {OSS: &v3.Eligibility{}},
		"scoped":   {OSS: &v3.Eligibility{}},
	}, Rules: []v3.Rule{
		{Scope: v3.Scope{Repo: repo}, Reviewers: map[string]v3.Selection{"disabled": {Mode: "off"}}},
		{Scope: v3.Scope{Label: "docs"}, Reviewers: map[string]v3.Selection{"scoped": {Mode: "required"}}},
		{Scope: v3.Scope{Repo: "another/repo"}, Reviewers: map[string]v3.Selection{"public": {Mode: "optional"}}},
		{Expires: &now, Reviewers: map[string]v3.Selection{"active": {Mode: "off"}}},
	}}
	scan := github.Listing{Signals: gh.RepoSignals{Visibility: "PUBLIC", Stars: 9, License: "MIT", PushedAt: now}}
	read := func() []Suggestion {
		s.RecordScan(repo, scan)
		return s.ReviewerStatus(p, time.Now()).Repositories[repo].Suggestions
	}
	if got := read(); len(got) != 1 || got[0].Reviewer != "public" || got[0].NewlyEligible {
		t.Fatalf("baseline: %+v", got)
	}
	scan.Signals.Stars++
	if got := read(); len(got) != 2 || got[0].Reviewer != "active" || !got[0].NewlyEligible || got[0].Previous == nil ||
		got[0].Previous.Stars != 9 || got[1].NewlyEligible {
		t.Fatalf("threshold: %+v", got)
	}
	if got := read(); len(got) != 2 || got[0].NewlyEligible || len(s.Status().Repositories[repo].Suggestions) != 0 {
		t.Fatalf("repeated or stored suggestion: %+v", got)
	}
	if got := s.ReviewerStatus(p, now.Add(2*time.Hour)).Repositories[repo].Suggestions; len(got) != 1 {
		t.Fatalf("expired activity: %+v", got)
	}
	scan.Signals.License = "Apache-2.0"
	if got := read(); len(got) != 1 {
		t.Fatalf("wrong license: %+v", got)
	}
	scan.Signals.License = "MIT"
	for _, push := range []time.Time{{}, now.Add(time.Hour), now.Add(-2 * time.Hour)} {
		scan.Signals.PushedAt = push
		if got := read(); len(got) != 1 {
			t.Fatalf("activity %v: %+v", push, got)
		}
	}
	scan.Signals.PushedAt = now
	if got := read(); len(got) != 2 || !got[0].NewlyEligible {
		t.Fatalf("reactivation: %+v", got)
	}
	scan.Signals.Visibility = "PRIVATE"
	if got := read(); len(got) != 0 {
		t.Fatalf("private project: %+v", got)
	}
	scan.Signals.Visibility = "PUBLIC"
	scan.Err = gh.ErrNotFound
	if got := read(); len(got) != 0 {
		t.Fatalf("incomplete discovery: %+v", got)
	}
	scan.Err = nil
	if got := read(); len(got) != 2 || got[0].NewlyEligible || got[1].NewlyEligible {
		t.Fatalf("missing baseline: %+v", got)
	}
}

func TestCoverageSeparatesListingFromIndividualReadHealth(t *testing.T) {
	s := scheduler(t)
	const repo = "acme/repo"
	s.RecordScan(repo, github.Listing{Open: 3, Signals: gh.RepoSignals{Visibility: "PUBLIC", Stars: 42}})
	good := s.Status()
	s.RecordScan(repo, github.Listing{RenamedTo: "acme/new", Err: gh.ErrNotFound})
	s.recordRead(target{repo, 7}, &gh.APIError{Status: 401, Body: "private response"})
	s.recordRead(target{repo, 8}, nil)
	st := s.Status()
	key := repo + "#7"
	if good.Repositories[repo].Signals.Stars != 42 || st.Repositories[repo].Signals.Visibility != "" {
		t.Fatal("repository signals should be available only on a complete current scan")
	}
	if !st.Repositories[repo].CompleteAt.Equal(good.Repositories[repo].CompleteAt) || good.Repositories[repo].Issue != "" ||
		!strings.Contains(st.Repositories[repo].Issue, "acme/new") || st.Repositories[repo].ObservedAt.IsZero() ||
		!strings.Contains(st.ReadFailures[key], "credentials") || strings.Contains(st.ReadFailures[key], "private") {
		t.Fatalf("missing or unsafe coverage: %+v", st)
	}
	s.recordRead(target{repo, 7}, nil)
	s.RecordScan(repo, github.Listing{Open: 4})
	if len(s.Status().ReadFailures) != 0 || s.Status().Repositories[repo].Issue != "" || st.ReadFailures[key] == "" {
		t.Fatal("recovery lost or mutated prior snapshot")
	}
}

func TestRemovedRepositoryIsNotReadAgain(t *testing.T) {
	s, err := New(Config{Repos: []string{"acme/repo"}, WebhookPerHour: 1, PollPerHour: 1},
		func(context.Context, []string, func(string, int)) error { return nil }, func(context.Context, string, int) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	running := target{"acme/repo", 1} // taken off the queue before the removal
	if err := s.SetRepos(nil); err != nil {
		t.Fatal(err)
	}
	s.recordRead(running, nil)
	s.retry(running, true, false)
	if len(s.hooks.pending) != 0 || len(s.Status().Repositories) != 0 {
		t.Fatal("still reads a removed repository", len(s.hooks.pending), s.Status().Repositories)
	}
}

func TestDiscoveryStopsForARemovedRepository(t *testing.T) {
	s, err := New(Config{Repos: []string{"acme/repo", "acme/gone"}, WebhookPerHour: 1, PollPerHour: 1},
		func(context.Context, []string, func(string, int)) error { return nil }, func(context.Context, string, int) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	for pr := 1; pr <= maxPending; pr++ {
		s.enqueue(target{"acme/repo", pr}, false)
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.discovered(t.Context(), "acme/gone", 1) // waits for room in a full queue
		close(done)
	}()
	if err := s.SetRepos([]string{"acme/repo"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting to read a removed repository")
	}
	if s.polls.pending[target{"acme/gone", 1}] != nil {
		t.Fatal("queued a removed repository")
	}
}
