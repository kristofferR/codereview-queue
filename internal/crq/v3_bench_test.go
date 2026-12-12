package crq

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

func BenchmarkV2Observe(b *testing.B) {
	const repo, pr, sha = "example/app", 42, "abcdef1234567890abcdef1234567890abcdef12"
	const previous = "1111111111222222222233333333334444444444"
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cfg, err := BuildConfig(map[string]string{"CRQ_COBOTS": "codex,bugbot,macroscope,greptile"})
	if err != nil {
		b.Fatal(err)
	}
	corpus := func(path string) string {
		b.Helper()
		raw, err := os.ReadFile(filepath.Join("..", "dialect", "testdata", path))
		if err != nil {
			b.Fatal(err)
		}
		return string(raw)
	}
	f := replayFixture{gh: newFakeGitHub(), bot: cfg.Bot}
	f.openPull(repo, pr, sha)
	f.setCommitDate(sha, now.Add(-10*time.Minute))
	f.botComment(repo, pr, 1, corpus("coderabbit/rate-limit-fair-usage.md"), now.Add(-2*time.Hour))
	f.botComment(repo, pr, 2, corpus("coderabbit/review-skipped-auto-reviews-disabled.md"), now.Add(-time.Hour))
	for i := range 24 {
		at := now.Add(-time.Duration(35-i) * time.Minute)
		f.humanComment(repo, pr, int64(i+3), "Updated the test plan.", at)
	}
	fired, answered := now.Add(-9*time.Minute), now.Add(-3*time.Minute)
	f.humanComment(repo, pr, 27, cfg.ReviewCommand, fired)
	f.botComment(repo, pr, 28, corpus("coderabbit/review-in-progress.md"), fired.Add(time.Minute))
	f.botComment(repo, pr, 29, corpus("coderabbit/completion-reply.md"), answered)
	f.codexComment(repo, pr, 30, corpus("codex/clean-summary-tada.md"), answered)
	f.botReview(repo, pr, 31, previous, now.Add(-time.Hour))
	f.codexReview(repo, pr, 32, previous, now.Add(-time.Hour))
	f.shellReview(repo, pr, 33, sha, fired.Add(time.Minute))
	f.shellReview(repo, pr, 34, sha, fired.Add(2*time.Minute))
	f.codexReview(repo, pr, 35, sha, answered)
	rv := gh.Review{
		ID: 36, CommitID: sha, State: "COMMENTED", SubmittedAt: answered,
		Body: corpus("coderabbit/findings-outside-diff-summary.md"),
	}
	rv.User.Login = cfg.Bot
	key := fakeKey(repo, pr)
	f.gh.reviews[key] = append(f.gh.reviews[key], rv)
	var run gh.CheckRun
	if err := json.Unmarshal([]byte(corpus("bugbot/check-clean.json")), &run); err != nil {
		b.Fatal(err)
	}
	run.HeadSHA, run.StartedAt, run.CompletedAt = sha, fired, answered
	runs := []gh.CheckRun{run}
	for i := range 9 {
		runs = append(runs, gh.CheckRun{
			Name: fmt.Sprintf("ci/test-%d", i), HeadSHA: sha, Status: "completed",
			Conclusion: "success", CompletedAt: answered,
		})
	}
	f.gh.setCheckRuns(sha, runs...)

	// Pre-encode GitHub's response so the timed loop pays for decoding only.
	var threads []map[string]any
	primary := corpus("coderabbit/finding-with-also-applies-trailer.md")
	secondary := corpus("bugbot/inline-finding-high.md")
	for i := range 20 {
		login, body := cfg.Bot, primary
		if i >= 18 {
			login, body = bugbotLogin, secondary
		}
		threads = append(threads, threadNode(fmt.Sprint(i), i%2 == 0, login, "file.go", i+1, int64(i+100), body, answered))
	}
	data, err := json.Marshal(map[string]any{"repository": map[string]any{
		"pullRequest": map[string]any{"reviewThreads": map[string]any{"nodes": threads}},
	}})
	if err != nil {
		b.Fatal(err)
	}
	f.gh.graphQL = func(query string, vars map[string]any, out any) error {
		if strings.Contains(query, "reviewThreads") {
			return json.Unmarshal(data, out)
		}
		return noForcePush(query, vars, out)
	}

	st := DefaultState(cfg)
	r := Round{Repo: repo, PR: pr, Head: sha[:9], Phase: PhaseReviewing, FiredAt: &fired, CommandID: 27}
	st.PutRound(r)
	svc := NewService(cfg, f.gh, NewMemoryStore(cfg), nil)
	svc.now = func() time.Time { return now }
	queued := Round{Repo: repo, PR: pr, Head: sha[:9], Phase: PhaseQueued}
	for _, round := range []Round{r, queued} {
		b.Run(string(round.Phase), func(b *testing.B) {
			for b.Loop() {
				if _, err := svc.observe(b.Context(), cfg, repo, pr, &round, nil, nil, now); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("Feedback", func(b *testing.B) {
		for b.Loop() {
			report, err := svc.FeedbackReadOnlyIn(b.Context(), st, repo, pr)
			if err != nil || len(report.Findings) == 0 {
				b.Fatalf("expected findings, got %d (%v)", len(report.Findings), err)
			}
		}
	})
}

func BenchmarkV2Config(b *testing.B) {
	env := map[string]string{"CRQ_COBOTS": "codex,bugbot,macroscope"}
	for i := range 60 {
		env[fmt.Sprintf("OTHER_%d", i)] = "value"
	}
	cfg, err := BuildConfig(env)
	if err != nil {
		b.Fatal(err)
	}
	st := DefaultState(cfg)
	svc := NewService(cfg, newFakeGitHub(), NewMemoryStore(cfg), nil)
	var repos [50]string
	for i := range repos {
		repos[i] = fmt.Sprintf("example/service-%02d", i)
	}
	for _, variant := range []string{"Defaults", "FleetEnv"} {
		if variant == "FleetEnv" {
			st.Fleet.Env = map[string]string{"CRQ_TIDY": "1", "CRQ_SETTLE": "90s"}
		}
		b.Run(variant, func(b *testing.B) {
			for b.Loop() {
				for _, repo := range repos {
					_ = svc.ConfigIn(st, repo)
					_ = svc.EnrollmentIn(st, repo)
					_ = svc.SolverIn(st, repo)
				}
			}
		})
	}
}
