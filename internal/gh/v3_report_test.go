package gh

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh/summary"
)

func TestReportGraphQLThrottleNeverReplaysMutation(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Unix()+120, 10))
		_, _ = w.Write([]byte(`{"data":{},"errors":[{"type":"RATE_LIMITED"}]}`))
	}))
	defer upstream.Close()
	g := NewTestClient(upstream.URL, upstream.Client())
	first, err := g.writeOnce(t.Context(), http.MethodPost, g.graphBase, []byte("{}"), "test-token")
	if err != nil || first.Status != 200 || calls.Load() != 1 {
		t.Fatalf("ambiguous GraphQL reply was treated as proof: %v", err)
	}
	_, err = g.writeOnce(t.Context(), http.MethodPost, g.graphBase, []byte("{}"), "test-token")
	if refusal, ok := err.(*CommentRefusal); !ok || !refusal.Local || refusal.Status != 429 || calls.Load() != 1 {
		t.Fatalf("throttle not shared: %v, requests=%d", err, calls.Load())
	}
}

func TestReportUpdateNeverLosesArchivedText(t *testing.T) {
	const heading = "## Review status · [`aaaaaaaaaaaa`](https://github.com/o/r/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa)\n"
	const archive = "<pre><code>evidence</code></pre>"
	note, err := summary.Note("Example Model", "")
	if err != nil {
		t.Fatal(err)
	}
	op := ReportOperation{Action: "update", Repo: "o/r", PR: 1, Actor: "owner", Head: strings.Repeat("a", 40), SummaryID: 42,
		PreviousBody: summary.Stamp("o/r#1", "", heading+archive), SummaryBody: summary.Stamp("o/r#1", note, heading+"new")}
	if op.Valid() {
		t.Fatal("accepted an update dropping the only public copy of a comment")
	}
	for prologue, text := range map[string]string{"": "new\n", note: summary.Described + "\n"} {
		op.SummaryBody = summary.Stamp("o/r#1", prologue, heading+text+archive)
		if !op.Valid() {
			t.Fatalf("retained archive rejected after %q", prologue)
		}
		other := map[string]string{"": note, note: ""}[prologue]
		if op.SummaryBody = summary.Stamp("o/r#1", other, heading+text+archive); op.Valid() {
			t.Fatalf("accepted %q with the prologue %q", text, other)
		}
	}
	op.SummaryBody = summary.Stamp("o/r#1", "", heading+"new\n"+archive)
	for _, hidden := range []string{"<!--\n" + archive + "\n-->", "<!--" + archive + "-->", "<script>\n" + archive + "\n</script>", "```\n" + archive + "\n```", "<details>\n<summary>\n" + archive + "\n</summary>\n</details>"} {
		bad := op
		bad.SummaryBody = summary.Stamp("o/r#1", "", heading+hidden)
		if bad.Valid() {
			t.Errorf("hid the only archive during an update in %q", hidden)
		}
		bad.Action, bad.PreviousBody, bad.BotLogin, bad.BotBody, bad.CommentID = "delete", "", "review[bot]", "evidence", 43
		if bad.Valid() {
			t.Errorf("used a hidden archive to delete evidence in %q", hidden)
		}
	}
	op.Action, op.PreviousBody, op.BotLogin, op.BotBody, op.CommentID = "delete", "", "review[bot]", "different", 43
	if op.Valid() {
		t.Fatal("accepted deletion without the exact archived content")
	}
}
