//go:build linux || darwin

package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

const reviewPolicy = `{"reviewers":{"audit":{"model":"fixture","effort":"high","slots":1,"estimate_cents":7}},"rules":[{"id":"example","scope":{"repo":"o/r"},"reviewers":{"audit":{"mode":"required"}},"budget_cents":7,"deadline":"10m"}]}`

func reviewFixture(t *testing.T) (dir string, args []string, stop func()) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	fixtureGit(t, "init", "-q")
	fixtureGit(t, "remote", "add", "origin", "git@github.com:O/R.git")
	base := agentCommit(t)
	if err := os.WriteFile("a.go", []byte("private content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, "add", "a.go")
	head := agentCommit(t)
	dir = t.TempDir()
	_, stop = start(t, dir)
	cli(t, dir, "policy", reviewPolicy)
	cli(t, dir, "event", fmt.Sprintf(`{"pull":{"repo":"o/r","pr":1,"head":"%s","base_head":"%s","merge":"ready"}}`, head, base))
	args = []string{"audit", "O/R", "1", "--id", "test-1", "--head", head, "--source", "."}
	return
}

func TestQueuedReviewOnce(t *testing.T) {
	dir, args, stop := reviewFixture(t)
	preview := cli(t, dir, append(append([]string{"review"}, args...), "--check")...)
	if strings.Contains(preview, "private content") || !strings.Contains(preview, "a.go") || strings.Contains(preview, "handoff") {
		t.Fatalf("unexpected scope %s", preview)
	}
	var checked struct{ Scope autofix.ReviewScope }
	if err := json.Unmarshal([]byte(preview), &checked); err != nil || checked.Scope.Digest == "" {
		t.Fatal("missing digest", err)
	}
	if err := queuedReview(t.Context(), dir, append(args, "--digest", "changed"), io.Discard, subscriptionReview{}); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatal("accepted a different preview", err)
	}
	args = append(args, "--digest", checked.Scope.Digest)
	var calls atomic.Int32
	worker := subscriptionReview{check: func(context.Context) error { return nil },
		run: func(r autofix.ReviewInput, ctx context.Context, m autofix.Model, name string, until time.Time) (autofix.ReviewResult, error) {
			if m.Name != "fixture" || m.Effort != "high" || name != "audit" || time.Until(until) > 10*time.Minute || time.Until(until) < 9*time.Minute || r.Scope().Head != args[6] {
				t.Error("wrong grant or model", m, until)
			}
			calls.Add(1)
			return autofix.ReviewResult{Result: "clean"}, nil
		}}
	results := make(chan string, 2)
	for range 2 {
		go func() {
			var out bytes.Buffer
			if err := queuedReview(t.Context(), dir, args, &out, worker); err != nil {
				t.Error(err)
			}
			results <- out.String()
		}()
	}
	first, second := <-results, <-results
	if calls.Load() != 1 || strings.Contains(first, "replayed") == strings.Contains(second, "replayed") {
		t.Fatal("expected one fresh review", first, second, calls.Load())
	}
	stop()
	start(t, dir)
	var replay reviewerTicket
	out := cli(t, dir, append([]string{"review"}, args...)...)
	if err := json.Unmarshal([]byte(out), &replay); err != nil || !replay.Replayed || replay.Handoff == 0 || replay.Pending {
		t.Fatalf("lost receipt on restart: %v %s", err, out)
	}
	var status snapshot
	if err := json.Unmarshal([]byte(cli(t, dir, "status")), &status); err != nil || status.Usage["example"] != 7 || len(status.Pending) != 0 || len(status.Jobs) != 1 || status.Jobs[0].Action != "done" {
		t.Fatalf("wrong terminal state: %+v %v", status, err)
	}
}

func TestQueuedReviewRevalidates(t *testing.T) {
	for _, change := range []string{"head", "base", "policy", "login"} {
		t.Run(change, func(t *testing.T) {
			dir, args, _ := reviewFixture(t)
			worker := subscriptionReview{check: func(context.Context) error {
				switch change {
				case "login":
					return errors.New("fixture unavailable")
				case "policy":
					cli(t, dir, "policy", reviewPolicy)
				case "base":
					cli(t, dir, "event", fmt.Sprintf(`{"pull":{"repo":"o/r","pr":1,"head":"%s","base_head":"%s","merge":"ready"}}`, args[6], strings.Repeat("1", 40)))
				case "head":
					cli(t, dir, "event", `{"pull":{"repo":"o/r","pr":1,"head":"moved","base_head":"base","merge":"ready"}}`)
				}
				return nil
			}}
			if err := queuedReview(t.Context(), dir, args, io.Discard, worker); err == nil {
				t.Fatalf("accepted changed %s", change)
			}
			var status snapshot
			if err := json.Unmarshal([]byte(cli(t, dir, "status")), &status); err != nil || status.Usage["example"] != 0 || len(status.Pending) != 0 {
				t.Fatal("spent before launch checks", status, err)
			}
		})
	}
}

func TestQueuedReviewPinsPolicyInDigest(t *testing.T) {
	dir, args, _ := reviewFixture(t)
	var preview struct{ Scope autofix.ReviewScope }
	if err := json.Unmarshal([]byte(cli(t, dir, append(append([]string{"review"}, args...), "--check")...)), &preview); err != nil {
		t.Fatal(err)
	}
	cli(t, dir, "policy", strings.ReplaceAll(reviewPolicy, "7", "9"))
	worker := subscriptionReview{check: func(context.Context) error { return errors.New("reached provider setup") }}
	err := queuedReview(t.Context(), dir, append(args, "--digest", preview.Scope.Digest), io.Discard, worker)
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatal("accepted an approval for a cheaper policy", err)
	}
}

func TestQueuedReviewRetarget(t *testing.T) {
	for _, timing := range []string{"during", "after"} {
		t.Run(timing, func(t *testing.T) {
			dir, args, stop := reviewFixture(t)
			cli(t, dir, "policy", strings.Replace(reviewPolicy, `"budget_cents":7`, `"budget_cents":14`, 1))
			move := func() {
				cli(t, dir, "event", fmt.Sprintf(`{"pull":{"repo":"o/r","pr":1,"head":"%s","base_head":"%s","merge":"ready"}}`, args[6], strings.Repeat("1", 40)))
			}
			worker := subscriptionReview{check: func(context.Context) error { return nil },
				run: func(r autofix.ReviewInput, ctx context.Context, m autofix.Model, name string, until time.Time) (autofix.ReviewResult, error) {
					if timing == "during" {
						move()
						return autofix.ReviewResult{Result: "clean"}, nil
					}
					return autofix.ReviewResult{Result: "findings", Findings: []v3.Finding{{ID: "local:1", Title: "old comparison", Head: r.Scope().Head, Path: "a.go", Line: 1}}}, nil
				}}
			if err := queuedReview(t.Context(), dir, args, io.Discard, worker); err != nil {
				t.Fatal(err)
			}
			if timing == "after" {
				move()
			}
			stop()
			start(t, dir)
			var status snapshot
			if err := json.Unmarshal([]byte(cli(t, dir, "status")), &status); err != nil || status.Usage["example"] != 7 ||
				len(status.Pending) != 0 || len(status.Jobs) != 1 || len(status.Jobs[0].Findings) > 0 || status.Jobs[0].Action != "review" {
				t.Fatal("stale result or stale reservation", status, err)
			}
		})
	}
}

func TestQueuedReviewOnceAfterRebase(t *testing.T) {
	dir, args, stop := reviewFixture(t)
	cli(t, dir, "policy", strings.Replace(reviewPolicy, `"mode":"required"`, `"mode":"required","once":true`, 1))
	worker := subscriptionReview{check: func(context.Context) error { return nil },
		run: func(autofix.ReviewInput, context.Context, autofix.Model, string, time.Time) (autofix.ReviewResult, error) {
			return autofix.ReviewResult{Result: "clean"}, nil
		}}
	if err := queuedReview(t.Context(), dir, args, io.Discard, worker); err != nil {
		t.Fatal(err)
	}
	move := func(head string) {
		cli(t, dir, "event", fmt.Sprintf(`{"pull":{"repo":"o/r","pr":1,"head":"%s","base_head":"%s","merge":"ready"}}`,
			head, strings.Repeat("2", 40)))
	}
	move(strings.Repeat("3", 40))
	stop()
	start(t, dir)
	var status snapshot
	if err := json.Unmarshal([]byte(cli(t, dir, "status")), &status); err != nil || status.Usage["example"] != 7 ||
		len(status.Jobs) != 1 || status.Jobs[0].Action != "done" || status.Jobs[0].Reviewers[0].Status != "answered_once" {
		t.Fatal("lost prior-head receipt after rebase", err)
	}
	// Returning to the original head with a different base still changes
	// that comparison even though the immediately preceding base is equal.
	move(args[6])
	if err := json.Unmarshal([]byte(cli(t, dir, "status")), &status); err != nil || status.Jobs[0].Action != "blocked" {
		t.Fatal("revived a stale same-head review after a rewind", err)
	}
}

func TestQueuedReviewLostReport(t *testing.T) {
	dir, args, stop := reviewFixture(t)
	worker := subscriptionReview{check: func(context.Context) error { return nil }, run: func(r autofix.ReviewInput, ctx context.Context, m autofix.Model, name string, until time.Time) (autofix.ReviewResult, error) {
		stop()
		return autofix.ReviewResult{Result: "findings", Findings: []v3.Finding{{ID: "local:1", Title: "real", Head: r.Scope().Head, Path: "a.go", Line: 1}}}, nil
	}}
	if err := queuedReview(t.Context(), dir, args, io.Discard, worker); err == nil || !strings.Contains(err.Error(), "saved event") {
		t.Fatalf("expected missing acknowledgement, got %v", err)
	}
	start(t, dir)
	var replay reviewerTicket
	if err := json.Unmarshal([]byte(cli(t, dir, append([]string{"review"}, args...)...)), &replay); err != nil || !replay.Replayed || !replay.Pending {
		t.Fatalf("lost pending receipt: %v %+v", err, replay)
	}
	file := filepath.Join(dir, fmt.Sprintf("review-%d.json", replay.Handoff))
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("expected private response file", err)
	}
	data, err := os.ReadFile(file)
	var report v3.Event
	if err != nil || json.Unmarshal(data, &report) != nil || report.Review == nil || report.Review.Observed.IsZero() || !report.At.IsZero() {
		t.Fatal("lost the worker result timestamp", err)
	}
	for range 2 {
		cli(t, dir, "event", file)
	}
	var status snapshot
	if err := json.Unmarshal([]byte(cli(t, dir, "status")), &status); err != nil || status.Usage["example"] != 7 || len(status.Pending) != 0 ||
		len(status.Jobs) != 1 || status.Jobs[0].Action != "fix" || len(status.Jobs[0].Findings) != 1 {
		t.Fatalf("unexpected recovered result %+v, %v", status, err)
	}
}

func TestQueuedReviewHearsWhatWasDismissed(t *testing.T) {
	dir, args, _ := reviewFixture(t)
	cli(t, dir, "policy", strings.Replace(reviewPolicy, `"budget_cents":7`, `"budget_cents":14`, 1))
	var digests []string
	worker := subscriptionReview{check: func(context.Context) error { return nil },
		run: func(r autofix.ReviewInput, _ context.Context, _ autofix.Model, _ string, _ time.Time) (autofix.ReviewResult, error) {
			digests = append(digests, r.Scope().Digest)
			return autofix.ReviewResult{Result: "findings", Findings: []v3.Finding{{ID: "local:1", Title: "Overflow", Head: r.Scope().Head, Path: "a.go", Line: 1}}}, nil
		}}
	if err := queuedReview(t.Context(), dir, args, io.Discard, worker); err != nil {
		t.Fatal(err)
	}
	cli(t, dir, "event", fmt.Sprintf(`{"resolve":{"repo":"o/r","pr":1,"head":"%s","id":"local:1","reason":"prices are small"}}`, args[6]))
	args[4] = "test-2"
	var preview reviewerTicket
	out := cli(t, dir, append(append([]string{"review"}, args...), "--check")...)
	if err := json.Unmarshal([]byte(out), &preview); err != nil || len(preview.Dismissed) != 1 || preview.Dismissed[0].Reason != "prices are small" {
		t.Fatal("the preview has to show what is sent", out, err)
	}
	take := reviewerIntent{Request: v3.Request{Target: v3.Target{Repo: "o/r", PR: 1, Head: args[6]}, Reviewer: "audit"}, ID: "test-2", Take: true, Revision: preview.Revision, Base: preview.Base}
	if _, err := reviewTicket(t.Context(), dir, take); err == nil || !strings.Contains(err.Error(), "dismissed findings changed") {
		t.Fatal("started with another list than the preview showed", err)
	}
	if err := queuedReview(t.Context(), dir, args, io.Discard, worker); err != nil || len(digests) != 2 || digests[0] == digests[1] {
		t.Fatal("the second round got the same input", digests, err)
	}
}

func TestQueuedReviewUnavailable(t *testing.T) {
	dir, args, _ := reviewFixture(t)
	failed := errors.New("reviewer interrupted")
	worker := subscriptionReview{check: func(context.Context) error { return nil },
		run: func(autofix.ReviewInput, context.Context, autofix.Model, string, time.Time) (autofix.ReviewResult, error) {
			return autofix.ReviewResult{Result: "clean"}, failed
		}}
	var out bytes.Buffer
	if err := queuedReview(t.Context(), dir, args, &out, worker); !errors.Is(err, failed) || !strings.Contains(out.String(), "unavailable") {
		t.Fatal(out.String(), err)
	}
	var status snapshot
	if err := json.Unmarshal([]byte(cli(t, dir, "status")), &status); err != nil || status.Usage["example"] != 7 ||
		len(status.Pending) != 0 || len(status.Jobs) != 1 || status.Jobs[0].Action == "done" {
		t.Fatal("lost or approved interrupted review", status, err)
	}
}

func TestWatchedReviewGrant(t *testing.T) {
	f := newAgentFixture(t, false)
	f.p.ManagedHead = false // the read-only reviewer does not need repository admin access
	cli(t, f.dir, "policy", reviewPolicy)
	f.seed(v3.Event{Pull: &f.p, Snapshot: true})
	in := reviewerIntent{Request: v3.Request{Target: f.p.Target, Reviewer: "audit"}, ID: "watch"}
	take := func() reviewerIntent {
		t.Helper()
		g, err := f.c.reviewerGrant(t.Context(), in)
		if err != nil || g.Handoff != 0 {
			t.Fatalf("preview %+v: %v", g, err)
		}
		r := in
		r.Take, r.Base, r.Revision = true, g.Base, g.Revision
		return r
	}
	original := take()
	moved := f.p
	moved.BaseHead = strings.Repeat("b", 40)
	f.live.Store(&v3.Event{Pull: &moved, Snapshot: true})
	if _, err := f.c.reviewerGrant(t.Context(), original); err == nil || f.reads.Load() != 1 {
		t.Fatal("granted stale comparison base", f.reads.Load(), err)
	}
	current := take()
	g, err := f.c.reviewerGrant(t.Context(), current)
	if err != nil || g.Handoff == 0 || !g.Pending || g.Base != moved.BaseHead || f.reads.Load() != 2 {
		t.Fatalf("expected fresh grant, got %+v: %v", g, err)
	}
	repeat, err := f.c.reviewerGrant(t.Context(), current)
	if err != nil || !repeat.Replayed || !repeat.Pending || repeat.Handoff != g.Handoff || f.reads.Load() != 2 {
		t.Fatalf("expected original grant, got %+v: %v", repeat, err)
	}
}
