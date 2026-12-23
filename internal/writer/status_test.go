package writer

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestStatusSaysWhoseTurnItIs(t *testing.T) {
	f := newAgentFixture(t, true)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CODEX_THREAD_ID", "")
	f.p.Merge = "fix"
	f.seed(f.snapshot("clean"))
	status := func(args ...string) string {
		t.Helper()
		link := Socket(f.dir)
		defer link.CloseIdleConnections()
		var b bytes.Buffer
		if err := Command(t.Context(), link, f.dir, "status", args, nil, &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	f.report("fix", "next")
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	says := "Claude on " + strings.ToLower(host) + " is working on it."
	if got := status(); !strings.Contains(got, "o/r#1") || !strings.Contains(got, says) || !strings.Contains(got, "1 open, 1 agent · 1 outstanding fixes") {
		t.Fatalf("the table does not say %q:\n%s", says, got)
	}
	if got := status("o/r", "1", "--line"); !strings.Contains(got, "agent: "+says) {
		t.Fatalf("the line does not say %q:\n%s", says, got)
	}
}

func TestStatusOrder(t *testing.T) {
	now := time.Now()
	row := func(pr int, turn string, waited time.Duration, priority uint64) v3.Decision {
		d := v3.Decision{Pull: v3.Pull{Target: v3.Target{Repo: "o/r", PR: pr}}, Priority: priority, Whose: &v3.Turn{Turn: turn}}
		if waited > 0 {
			d.Whose.Since = now.Add(-waited)
		}
		return d
	}
	want := []v3.Decision{ // unknown waits come last, and a priority before any wait
		row(1, v3.TurnYou, 3*time.Hour, 0), row(2, v3.TurnYou, time.Hour, 0), row(3, v3.TurnYou, 0, 0),
		row(4, v3.TurnNobody, time.Minute, 7), row(5, v3.TurnNobody, 9*time.Hour, 0), row(6, v3.TurnParked, 0, 0),
	}
	for i, a := range want {
		for j, b := range want {
			if got := byTurn(a, b); got < 0 != (i < j) || got == 0 != (i == j) {
				t.Fatalf("%d against %d: %d", a.Pull.PR, b.Pull.PR, got)
			}
		}
	}
}

// Until crq serve is restarted after an update, it answers without a turn.
func TestStatusFromAnOlderWriter(t *testing.T) {
	var b bytes.Buffer
	old := `{"jobs":[{"action":"fix","reason":"merge conflict","pull":{"repo":"o/r","pr":7}},{"action":"closed","pull":{"repo":"o/r","pr":8,"closed":true}}]}`
	if err := statusTable([]byte(old), &b); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); !strings.Contains(got, "o/r#7  fix    merge conflict") || strings.Contains(got, "o/r#8") || !strings.Contains(got, "1 open") {
		t.Fatal(got)
	}
}
