package gh

import (
	"errors"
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

func TestReportGatewayOutcomeMustBeUnambiguous(t *testing.T) {
	op := ReportOperation{Action: "rerun", Repo: "o/r", PR: 1, Actor: "owner", Head: strings.Repeat("a", 40),
		CheckID: "CR_17", CheckName: "test", JobID: 19, RunID: 20, Attempt: 2}
	for _, tc := range []struct {
		name         string
		status       int
		result, body string
	}{
		{"ordinary proxy", 403, "", `{"status":403}`},
		{"ambiguous status", 403, "refused", `{"status":200,"status":403}`},
		{"conflicting outcome", 403, "refused", `{"status":403,"job_id":19}`},
		{"proxy failure", 502, "refused", `{"status":502}`},
		{"other attempt", 200, "confirmed", `{"action":"rerun","actor":"owner","check_id":"CR_17","job_id":19,"run_id":20,"attempt":1}`},
		{"redirect", 307, "", ""},
		{"lost", 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/replay")
				}
				w.Header().Set("X-CRQ-Report-Once", "1")
				w.Header().Set("X-CRQ-Report-Outcome", tc.result)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer gateway.Close()
			client, err := NewGitHubViaServer(gateway.URL, "test")
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := client.ApplyReportOnce(t.Context(), op)
			if !errors.Is(err, ErrReportUnconfirmed) || receipt != (ReportReceipt{}) || calls.Load() != 1 {
				t.Fatalf("receipt=%+v, attempts=%d, err=%v", receipt, calls.Load(), err)
			}
		})
	}
}

func TestReportUpdateNeverLosesArchivedText(t *testing.T) {
	const heading = "## Review status · [`aaaaaaaaaaaa`](https://github.com/o/r/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa)\n"
	const archive = "<pre><code>evidence</code></pre>"
	note, err := summary.Note("Example Model")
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
