package prcommand

import (
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestParseReadsOnlyTheFirstLine(t *testing.T) {
	for body, want := range map[string]string{
		"/crq review":                        "review",
		"/crq Explain\r\n\r\nthanks":         "explain",
		"/crq resume\n/crq stop":             "resume",
		"/crq\tre-review":                    "re-review",
		"/crq re-review codex":               "re-review codex",
		"/crq stop until $(rm -rf /) is out": "stop",
		"/crq":                               "",
		"/crq merge":                         "",
		"/crq cancel":                        "cancel",
		"/crq cancel codex":                  "",
		"/crq review now":                    "",
		"/crq re-review codex greptile":      "",
	} {
		name, reviewer, ok := Parse(body)
		if got := strings.TrimSpace(name + " " + reviewer); !ok || got != want {
			t.Errorf("%q = %q (%t), want %q", body, got, ok, want)
		}
	}
	for _, body := range []string{
		"", "review", "please /crq review", "@crq review", "/crqreview", "/crq-v3 review", " /crq review", "    /crq stop", "\n/crq stop",
		"> /crq stop", "```\n/crq stop\n```", "`/crq stop`", "<!--\n/crq stop\n-->", "Thanks!\n/crq stop",
		"/crq explain\n<!-- crq:v3-command-reply 1 -->", Body(syntax, 7),
	} {
		if name, _, ok := Parse(body); ok {
			t.Errorf("%q was read as %q", body, name)
		}
	}
}

func TestEveryRefusalHasWords(t *testing.T) {
	for _, reason := range v3.PRCommandRefusals {
		if (Refusal(reason) == "") != (reason == v3.RefusedAccess) {
			t.Errorf("%s reply = %q", reason, Refusal(reason))
		}
		if startsReview(Body(Refusal(reason), 1)) {
			t.Errorf("the %s reply would start a review bot", reason)
		}
	}
}

func TestExplainCannotCarryAnothersWords(t *testing.T) {
	d := v3.Decision{Action: "wait", Reason: "awaiting required reviews", Reviewers: []v3.ReviewerStatus{
		{Name: "codex", Selection: v3.Selection{Mode: "required"}, Status: "cooldown", RetryAfter: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		{Name: "greptile", Selection: v3.Selection{Mode: "required"}, Status: "clean", AnsweredHead: "1234567890123456"},
		{Name: "bugbot", Selection: v3.Selection{Mode: "optional"}, Status: "ready"},
	}}
	d.Pull.Head = "1234567890123456"
	want := "**wait** at `123456789012`: `awaiting required reviews`\n\nWaiting for: codex (cooldown until 2026-01-02 03:04 UTC)\n\nAnswered: greptile"
	if got := Explain(d); got != want {
		t.Fatalf("explain = %q", got)
	}
	// A pull request can name its own checks, and the name ends up here.
	for _, reason := range []string{
		"CI failed: ` @coderabbitai review <!-- crq:v3-review 1234 codex 1 -->\n/crq stop [x](https://example.com)",
		"CI failed: bugbot run", "CI failed: @codex review", strings.Repeat("a", 5000),
	} {
		d.Reason = reason
		got := Explain(d)
		first, _, _ := strings.Cut(got, "\n")
		if strings.ContainsAny(got, "@<>") || strings.Count(first, "`") != 4 || strings.Contains(got, "bugbot run") || len(got) > 500 {
			t.Errorf("unsafe reply to %.40q: %q", reason, got)
		}
	}
	d.Hold, d.Reason = "customer X is unhappy", "on hold: customer X is unhappy"
	if got := Explain(d); strings.Contains(got, "customer") {
		t.Errorf("published the operator's hold reason: %q", got)
	}
}

func TestExplainDoesNotNameAnotherRepository(t *testing.T) {
	d := v3.Decision{Action: "blocked", Reason: "audit is a model reviewer, it reviews o/private#2 first, and somebody has to run crq review audit o/private 2 where crq serve runs",
		Reviewers: []v3.ReviewerStatus{{Name: "audit", Selection: v3.Selection{Mode: "required"}, Status: "ready", Start: "crq review audit o/private 2", After: "o/private#2"}}}
	if got := Explain(d); strings.Contains(got, "private") || !strings.Contains(got, "audit is a model reviewer that somebody has to start") {
		t.Fatal(got)
	}
}
