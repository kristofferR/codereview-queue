package dialect

import (
	"strings"
	"testing"
	"time"
)

func TestGoldenV3Comments(t *testing.T) {
	now := time.Date(2026, 12, 11, 1, 15, 28, 0, time.UTC)
	const covered = "59292d929593d82fb9fd6507b33ced826c5e10ba"
	for _, tc := range []struct {
		file, login, head, result string
		wait                      time.Duration
	}{
		{"v3/coderabbit-limit.md", CodeRabbitLogin, covered, "retry", 16 * time.Minute},
		{"coderabbit/rate-limit-bold-window.md", CodeRabbitLogin, covered, "retry", 41 * time.Minute},
		{"coderabbit/rate-limit-no-window.md", CodeRabbitLogin, covered, "retry", time.Hour},
		{"v3/coderabbit-coverage.md", CodeRabbitLogin, covered, "clean", 0},
		{"v3/coderabbit-coverage.md", CodeRabbitLogin, "deadbeef", "", 0},
		{"coderabbit/no-actionable-comments.md", CodeRabbitLogin, covered, "", 0},
		{"coderabbit/completion-reply.md", CodeRabbitLogin, covered, "", 0},
		{"coderabbit/review-in-progress.md", CodeRabbitLogin, "def567899", "running", 0},
		{"coderabbit/review-skipped-too-many-files.md", CodeRabbitLogin, "56150a0423a243224b03f355c3a3ba6941011b5b", "unavailable", 0},
		{"coderabbit/review-skipped-too-many-files.md", CodeRabbitLogin, covered, "", 0},
		{"coderabbit/review-skipped-auto-reviews-disabled.md", CodeRabbitLogin, covered, "", 0},
		{"codex/clean-summary-tada.md", CodexBotLogin, "4d9e8bca8254", "clean", 0},
		{"codex/clean-summary-tada.md", CodexBotLogin, "4d9e8bc", "", 0},
		{"codex/clean-summary-legacy.md", CodexBotLogin, "4d9e8bca8254", "", 0},
		{"greptile/summary-clean.md", GreptileLogin, "605a68e7ff137a4adc5b446074aede196d4db158", "clean", 0},
	} {
		t.Run(tc.file, func(t *testing.T) {
			body := readGolden(t, tc.file)
			result, reset := V3Comment(tc.login, body, tc.head, now)
			if result != tc.result || (reset == nil) != (tc.wait == 0) || reset != nil && !reset.Equal(now.Add(tc.wait)) {
				t.Fatalf("result %q reset %v, want %q after %v", result, reset, tc.result, tc.wait)
			}
		})
	}
	notice := "Review limit reached … Next included review available in 11 minutes"
	if got, reset := V3Comment(CodeRabbitLogin, notice, covered, now); got != "retry" || reset == nil || !reset.Equal(now.Add(12*time.Minute)) {
		t.Errorf("countdown without safety margin: %q reset %v", got, reset)
	}
	// A stale marker in the editable summary must not beat newer activity.
	clean := readGolden(t, "v3/coderabbit-coverage.md")
	for _, body := range []string{
		clean + readGolden(t, "coderabbit/review-in-progress.md"),
		strings.Replace(clean, covered, "deadbeef", 1),
		clean + clean,
	} {
		if result, _ := V3Comment(CodeRabbitLogin, body, covered, now); result == "clean" {
			t.Error("ambiguous or stale coverage counted as clean")
		}
	}
}

func TestV3CompetingRequest(t *testing.T) {
	for _, body := range []string{"@codex security review", "@codex review\n\nFocus on tests."} {
		if !V3CompetingRequest(CodexBotLogin, body) || V3CompetingRequest(GreptileLogin, body) {
			t.Fatalf("wrong reviewer for %q", body)
		}
	}
	if V3CompetingRequest(CodexBotLogin, "Thanks for the @codex review") {
		t.Fatal("prose mistaken for a competing request")
	}
}

func TestV3CheckRejectsNonZeroCount(t *testing.T) {
	summary := "AI review completed with 1 review. 10 issues found across 1 file (changes from recent commits)."
	if V3Check(CubicLogin, "", "AI review completed", summary, "completed", "success") == CheckDoneClean {
		t.Error("nonzero issue count counted as clean")
	}
}

func TestV3CodexReviewCompletion(t *testing.T) {
	const head = "4d9e8bca82123456789012345678901234567890"
	const stamp = "2026-12-14T19:49:04.458235Z"
	at := time.Date(2026, 12, 14, 19, 49, 4, 458235000, time.UTC)
	clean := readGolden(t, "codex/review-summary-completed.md")
	for _, body := range []string{
		clean,
		strings.ReplaceAll(strings.Replace(clean, "PR opened", "New commits", 1), "\n", "\r\n"),
		strings.Replace(clean, "PR opened", "Manual request", 1),
		strings.Replace(clean, "Your team has set up Codex", "You have set up Codex", 1),
	} {
		sha, completed := CodexReviewCompletion(body)
		if sha != head || !completed.Equal(at) || V3ReviewedCommit(CodexBotLogin, body) != head {
			t.Fatalf("got %q completed %v, want %q at %v", sha, completed, head, at)
		}
		if result, _ := V3Comment(CodexBotLogin, body, head, at.Add(time.Hour)); result != "clean" {
			t.Errorf("completed review classified %q", result)
		}
	}
	for _, other := range []string{head[:7], head[:39] + "1", head + "a"} {
		if result, _ := V3Comment(CodexBotLogin, clean, other, at); result != "" {
			t.Errorf("accepted %q as %q", other, head)
		}
	}

	lines := strings.Split(clean, "\n")
	state, row := lines[1], lines[10]
	for name, body := range map[string]string{
		"quoted":             "> " + clean,
		"partial":            strings.Join(lines[:11], "\n"),
		"state only":         codexReviewSummaryMarker + "\n" + state,
		"duplicate state":    strings.Replace(clean, state, state+"\n"+state, 1),
		"duplicate status":   strings.Replace(clean, `"status":"completed"`, `"status":"running","status":"completed"`, 1),
		"unknown version":    strings.Replace(clean, "state:v1", "state:v2", 1),
		"security only":      strings.NewReplacer("code_review", "security_review", "security_review", "code_review").Replace(clean),
		"security running":   strings.Replace(clean, `"status":null`, `"status":"running"`, 1),
		"running":            strings.Replace(clean, `"completed"`, `"running"`, 1),
		"findings":           strings.Replace(clean, `"has_any_findings":false`, `"has_any_findings":true`, 1),
		"unresolved":         strings.Replace(clean, `"has_unresolved_findings":false`, `"has_unresolved_findings":true`, 1),
		"missing flag":       strings.Replace(clean, `"has_any_findings":false,`, "", 1),
		"null flag":          strings.Replace(clean, `"has_unresolved_findings":false`, `"has_unresolved_findings":null`, 1),
		"abbreviated":        strings.Replace(clean, head, head[:7], 1),
		"non-hex":            strings.Replace(clean, head, head[:39]+"z", 1),
		"mismatched commit":  strings.Replace(clean, "`4d9e8bc`", "`4d9e8bd`", 1),
		"wrong row":          strings.Replace(clean, "**Code Review**", "**Security Review**", 1),
		"duplicate row":      strings.Replace(clean, row, row+"\n"+row, 1),
		"inconsistent times": strings.Replace(clean, stamp, "2026-12-15T00:00:00Z", 1),
		"malformed time":     strings.ReplaceAll(clean, stamp, "2026-12-32T00:00:00Z"),
		"mixed activity":     clean + readGolden(t, "codex/review-summary-running.md"),
		"mixed formats":      readGolden(t, "codex/clean-summary-tada.md") + strings.TrimPrefix(clean, codexReviewSummaryMarker),
	} {
		t.Run(name, func(t *testing.T) {
			if sha, when := CodexReviewCompletion(body); sha != "" || !when.IsZero() {
				t.Fatalf("accepted %q at %v", sha, when)
			}
			if result, _ := V3Comment(CodexBotLogin, body, head, at); result == "clean" || V3ReviewedCommit(CodexBotLogin, body) != "" {
				t.Fatal("ambiguous review counted as clean")
			}
		})
	}
}

func TestV3ConflictingCommitMarkersCannotAnswer(t *testing.T) {
	codex := readGolden(t, "codex/clean-summary-tada.md")
	greptile := readGolden(t, "greptile/summary-clean.md")
	running := readGolden(t, "codex/review-summary-running.md")
	const prior = "605a68e7ff137a4adc5b446074aede196d4db158"
	for _, tc := range []struct {
		login, body, head string
	}{
		{CodexBotLogin, codex + strings.ReplaceAll(codex, "4d9e8bca82", "0123456789"), "4d9e8bca82"},
		{CodexBotLogin, codex + running, "4d9e8bca82"},
		{CodexBotLogin, codex + readGolden(t, "codex/review-error.md"), "4d9e8bca82"},
		{GreptileLogin, greptile + strings.ReplaceAll(greptile, prior, strings.Repeat("a", 40)), prior},
		{GreptileLogin, greptile + readGolden(t, "greptile/credits-exhausted.md"), prior},
	} {
		if result, _ := V3Comment(tc.login, tc.body, tc.head, time.Time{}); result == "clean" || V3ReviewedCommit(tc.login, tc.body) != "" {
			t.Fatalf("accepted ambiguous evidence for %s", tc.login)
		}
	}
	twoRuns := running + strings.ReplaceAll(running, "15d9ec9", "75d9ec9")
	if result, _ := V3Comment(CodexBotLogin, twoRuns, "75d9ec9", time.Time{}); result != "running" {
		t.Fatal("ignored a later running row for the current head")
	}
}

func TestGoldenV3UnboundFinding(t *testing.T) {
	body := readGolden(t, "greptile/additional-comments.md")
	want := "Missing required imports timedelta and dt_util for the brew_now service"
	if title := V3UnboundFinding(GreptileLogin, body); title != want {
		t.Fatalf("got %q, want %q", title, want)
	}
	for _, other := range []string{
		strings.Replace(body, "(1)", "(0)", 1),
		"> " + body,
		readGolden(t, "greptile/summary-findings.md"),
		readGolden(t, "greptile/credits-exhausted.md"),
	} {
		if title := V3UnboundFinding(GreptileLogin, other); title != "" {
			t.Errorf("non-actionable or duplicate finding: %q", title)
		}
	}
}

func TestCustomCorpusCannotOverrideBuiltInReviewers(t *testing.T) {
	body := readGolden(t, "v3/copilot-uncertain.md")
	for _, source := range V3Sources() {
		if V3CustomCleanReview(strings.ToUpper(source.Login), body, []string{body}) {
			t.Errorf("custom corpus overrode %s", source.Name)
		}
	}
}

func TestGoldenV3SubmittedReviews(t *testing.T) {
	for _, tc := range []struct {
		file, login string
		clean       bool
	}{
		{"v3/cubic-clean.md", CubicLogin, true},
		{"v3/cubic-addressed.md", CubicLogin, true},
		{"v3/cubic-confidence.md", CubicLogin, true},
		{"v3/cubic-findings.md", CubicLogin, false},
		{"v3/sourcery-clean.md", SourceryLogin, true},
		{"v3/sourcery-findings.md", SourceryLogin, false},
		{"v3/copilot-clean.md", CopilotLogin, true},
		{"v3/copilot-uncertain.md", CopilotLogin, false},
		{"coderabbit/no-actionable-comments.md", CodeRabbitLogin, true},
	} {
		if got := V3CleanReview(tc.login, readGolden(t, tc.file)); got != tc.clean {
			t.Errorf("%s: clean = %t, want %t", tc.file, got, tc.clean)
		}
	}
}
