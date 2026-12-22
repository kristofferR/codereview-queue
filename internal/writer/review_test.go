//go:build linux || darwin

package writer

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

func TestOfflineReviewScope(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CRQ_V3_CODEX_HOME", "")
	fixtureGit(t, "init", "-q")
	base := agentCommit(t)
	if err := os.WriteFile("change.go", []byte("private content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, "add", "change.go")
	head := agentCommit(t)
	out := cli(t, t.TempDir(), "review", "--source", ".", "--base", base, "--head", head, "--check")
	var got autofix.ReviewScope
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Head != head || got.Base != base || len(got.Files) != 1 ||
		got.Files[0] != "change.go" || strings.Contains(out, "private content") {
		t.Fatalf("unexpected review scope %s: %v", out, err)
	}
}
