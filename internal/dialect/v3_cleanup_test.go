package dialect

import (
	"os"
	"testing"
)

func TestOnlyWrittenOnceCommentsMayBeDeleted(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, test := range []struct {
		login, body string
		reused      bool
	}{
		{CodexBotLogin, read("codex/clean-summary-tada.md"), false},
		{CodexBotLogin, read("codex/review-summary-completed.md"), true},
		{CodexBotLogin, read("codex/review-summary-running.md"), true},
		{CodeRabbitLogin, "any text", true},
		{"Greptile-Apps[bot]", "any text", true},
		{"unknown[bot]", "any text", false},
	} {
		if got := V3Reused(test.login, test.body); got != test.reused {
			t.Errorf("%s reused %t, want %t", test.login, got, test.reused)
		}
	}
}
