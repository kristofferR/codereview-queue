package dialect

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGoldenV3CommentReviews(t *testing.T) {
	for _, tc := range []struct {
		file, login, head, result, completed string
		findings                             []Finding
	}{
		{"v3/qodo-clean.md", QodoOSSLogin, "f1c8ee86757429fbc5ca5222fa4c493ee98a2953", "clean", "2026-12-22T20:20:00Z", nil},
		{"v3/qodo-compact-clean.md", QodoLogin, "d9a83f3ea44ff99efee2ff7fb85d55dbc485a1cd", "clean", "2026-12-22T20:14:00Z", nil},
		{"v3/qodo-resolved.md", QodoOSSLogin, "a9a93ba1d2a25c20b0e77f29a5cc32385c8ea089", "clean", "2026-12-22T14:04:00Z", nil},
		// The text is the same as a clean review. Only the mode differs.
		{"v3/qodo-skipped.md", QodoLogin, "ad6fc4c06df087dfcabe42b675f20db7cdf36340", "unavailable", "2026-12-22T15:31:00Z", nil},
		{"v3/qodo-findings.md", QodoLogin, "728f536129a458a68de82b1697242b50f40afcba", "findings", "2026-12-22T20:03:00Z", []Finding{
			{Title: "Old gateway still serves the new listener without its rules", Path: "internal/provider/sidecar_resource.go", Line: 877}}},
		// Its history says "no issues found" about an earlier commit.
		{"v3/qodo-history.md", QodoOSSLogin, "290c68e98ed2bc1e66e0c5e78bf227c95ab731ff", "findings", "2026-12-22T19:53:00Z", []Finding{
			{Title: "Add-follower step expects a refusal the fixture no longer gives", Path: "apps/mobile/maestro/failure-notice.yaml", Line: 71}}},
		{"v3/codzee-summary.md", CodzeeLogin, "6f7263b93af91d66b67a5faa7e05d729af7b6bef", "findings", "", []Finding{
			{Severity: SeverityMajor, Title: "Undisclosed switch to a different backend host", Path: "frontend/src/App.jsx", Line: 13}}},
		{"v3/panto-suggestion.md", PantoLogin, "65c8137b10568f42550b89c98ed6b7a2c6e80ff1", "findings", "", []Finding{
			{Title: "Add a brief comment in the PR or directly above the top-level permissions block stating the intent and the tracked ti..."}}},
		// Inline findings accompanied this completion, which never says so.
		{"v3/panto-completed.md", PantoLogin, "", "", "", nil},
		{"v3/qodo-billing.md", QodoLogin, "", "", "", nil},
		{"v3/codzee-limit.md", CodzeeLogin, "", "", "", nil},
		{"v3/gitar-paused.md", GitarLogin, "", "", "", nil},
	} {
		t.Run(tc.file, func(t *testing.T) {
			body := readGolden(t, tc.file)
			for _, text := range []string{body, strings.ReplaceAll(body, "\n", "\r\n")} {
				got := V3CommentReview(tc.login, text)
				var completed string
				if !got.Completed.IsZero() {
					completed = got.Completed.Format(time.RFC3339)
				}
				if got.Head != tc.head || got.Result != tc.result || completed != tc.completed || !slices.Equal(got.Findings, tc.findings) {
					t.Fatalf("got %+v", got)
				}
			}
			for _, login := range []string{tc.login, CodexBotLogin} {
				text := "> " + strings.ReplaceAll(body, "\n", "\n> ")
				if login != tc.login {
					text = body
				}
				if got := V3CommentReview(login, text); got.Head != "" {
					t.Errorf("accepted a quotation or another bot: %+v", got)
				}
			}
		})
	}
}

// A finding that is missing from the list only counts as closed if the whole
// list could be read.
func TestV3CommentReviewKnowsWhenTheListIsComplete(t *testing.T) {
	qodo, codzee := readGolden(t, "v3/qodo-findings.md"), readGolden(t, "v3/codzee-summary.md")
	row := codzee[strings.Index(codzee, codzeeOpen):]
	row = row[:strings.Index(row, "\n")+1]
	threadRow := codzeeOpen + " 🔶 Major | Confirmed | Another | [`a.go:1`](https://github.com/o/r/pull/1#discussion_r1) |\n"
	for _, tc := range []struct {
		name, login, body, result string
		complete                  bool
	}{
		{"qodo", QodoLogin, qodo, "findings", true},
		{"qodo clean", QodoOSSLogin, readGolden(t, "v3/qodo-clean.md"), "clean", true},
		{"qodo all resolved", QodoOSSLogin, readGolden(t, "v3/qodo-resolved.md"), "clean", true},
		{"qodo counts more", QodoLogin, strings.Replace(qodo, "Bugs (1)", "Bugs (2)", 1), "findings", false},
		{"qodo numbering gap", QodoLogin, strings.Replace(qodo, "<summary>  1.", "<summary>  2.", 1), "findings", false},
		{"qodo skipped", QodoLogin, readGolden(t, "v3/qodo-skipped.md"), "unavailable", false},
		{"codzee", CodzeeLogin, codzee, "findings", true},
		{"codzee threads only", CodzeeLogin, strings.Replace(codzee, row, threadRow, 1), "", true},
		{"codzee nothing open", CodzeeLogin, strings.Replace(codzee, row, "", 1), "", true},
		{"codzee unreadable row", CodzeeLogin, strings.Replace(codzee, row, row+codzeeOpen+" something new |\n", 1), "findings", false},
		{"codzee truncated", CodzeeLogin, codzee[:strings.Index(codzee, "- **Reviewed up to")], "", false},
		{"panto never edits", PantoLogin, readGolden(t, "v3/panto-suggestion.md"), "findings", false},
	} {
		if got := V3CommentReview(tc.login, tc.body); got.Result != tc.result || got.Complete != tc.complete {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

func TestV3QodoRejectsUnreadableVerdicts(t *testing.T) {
	clean := readGolden(t, "v3/qodo-clean.md")
	i := strings.Index(clean, "Review updated until")
	run := clean[i : i+strings.Index(clean[i:], "\n")+1]
	for name, body := range map[string]string{
		"two runs":         clean + run,
		"no run":           strings.Replace(clean, run, "", 1),
		"unknown mode":     strings.Replace(clean, "🧠 Deep", "🧪 Trial", 1),
		"short commit":     strings.Replace(clean, "/commit/f1c8ee86757429fbc5ca5222fa4c493ee98a2953\"", "/commit/f1c8ee8\"", 1),
		"impossible date":  strings.Replace(clean, "Dec 22, 2026", "Dec 32, 2026", 1),
		"no verdict":       strings.Replace(clean, "Great, no issues found!", "Something else", 1),
		"unlisted finding": strings.Replace(clean, "Bugs (0)", "Bugs (1)", 1),
	} {
		if body == clean {
			t.Fatalf("%s: the fixture did not change", name)
		}
		if got := V3CommentReview(QodoOSSLogin, body); got.Head != "" {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
}

func TestGoldenV3VendorNotices(t *testing.T) {
	for _, tc := range []struct {
		file, login, text string
		accountOut        bool
	}{
		{"v3/qodo-billing.md", QodoLogin, "trial or subscription ended", true},
		{"v3/codzee-trial.md", CodzeeLogin, "trial is used up", true},
		// One repository's share can run out before the account's does.
		{"v3/codzee-limit.md", CodzeeLogin, "repository or the account", false},
		{"v3/codzee-recent.md", CodzeeLogin, "within 30 minutes", false},
		{"v3/gitar-free.md", GitarLogin, "no code review", true},
		// The allowance belongs to one author. Others can still get reviews.
		{"v3/gitar-limit.md", GitarLogin, "this pull request author", false},
		{"v3/gitar-paused.md", GitarLogin, "paused automatic reviews", false},
		{"v3/panto-ask.md", PantoLogin, "`/review`", false},
		{"v3/qodo-clean.md", QodoOSSLogin, "", false},
		{"v3/panto-completed.md", PantoLogin, "", false},
	} {
		body := readGolden(t, tc.file)
		got := V3Notice(tc.login, body)
		if !strings.Contains(got, tc.text) || (got == "") != (tc.text == "") || V3AccountOut(tc.login, body) != tc.accountOut {
			t.Errorf("%s: %q, account out %v", tc.file, got, V3AccountOut(tc.login, body))
		}
		if V3Notice(CodexBotLogin, body) != "" || V3AccountOut(CodexBotLogin, body) {
			t.Errorf("%s: accepted from another bot", tc.file)
		}
	}
}

func TestGoldenV3CodzeeSeverity(t *testing.T) {
	for file, want := range map[string]ReviewLabels{
		"v3/codzee-minor.md":  {Category: "Bug", Severity: SeverityMinor, Scale: "Minor"},
		"v3/codzee-inline.md": {Category: "Bug", Severity: SeverityMajor, Scale: "Major"},
		// Its heading and its note on the merge gate both say "critical".
		"v3/codzee-summary.md": {Severity: SeverityMajor, Scale: "Major"},
	} {
		body := readGolden(t, file)
		for _, text := range []string{body, strings.ReplaceAll(body, "\n", "\r\n")} {
			if got := ReviewLabelsFor(CodzeeLogin, text); got != want {
				t.Errorf("%s: %+v", file, got)
			}
			if got := SeverityFor(CodzeeLogin, text); got != want.Severity {
				t.Errorf("%s: severity %q", file, got)
			}
		}
	}
}

func TestGoldenV3ThreadTitles(t *testing.T) {
	for file, want := range map[string]struct{ login, title string }{
		"v3/qodo-inline.md":   {QodoLogin, "Old gateway still serves the new listener without its rules"},
		"v3/gitar-inline.md":  {GitarLogin, "Quality: README edited although the task file says not to"},
		"v3/codzee-inline.md": {CodzeeLogin, "Pay button text is nearly invisible."},
		"v3/codzee-minor.md":  {CodzeeLogin, "average raises ZeroDivisionError on empty basket."},
	} {
		if got := ReviewTitleFor(want.login, readGolden(t, file)); got != want.title {
			t.Errorf("%s: %q", file, got)
		}
	}
}
