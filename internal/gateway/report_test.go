package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/gh/summary"
)

type testReportGateway struct {
	recordingGateway
	g *gh.GitHub
}

func (g *testReportGateway) ApplyReportOnce(ctx context.Context, op gh.ReportOperation) (gh.ReportReceipt, error) {
	return g.g.ForwardReportOnce(gh.WithCaller(ctx, CallerOf(ctx)), op)
}

func (g *testReportGateway) Forward(ctx context.Context, method, uri string, body []byte) (Response, error) {
	r, err := g.g.Forward(gh.WithCaller(ctx, CallerOf(ctx)), method, uri, body)
	return Response{Status: r.Status, Header: r.Header, Body: r.Body}, err
}

func reportOp(action string) gh.ReportOperation {
	op := gh.ReportOperation{Repo: "o/r", PR: 7, Head: strings.Repeat("a", 40), Actor: "owner", Action: action}
	if action == "rerun" {
		op.CheckID, op.CheckName, op.JobID, op.RunID, op.Attempt = "CR_17", "build / linux", 19, 20, 2
		return op
	}
	header := fmt.Sprintf("## Review status · [`%s`](https://github.com/o/r/commit/%s)\n", op.Head[:12], op.Head)
	if action != "create" {
		op.SummaryID = 31
	}
	if action == "update" {
		op.PreviousBody = summary.Stamp("o/r#7", "", "## Review status\nPrevious")
	}
	if action == "delete" || action == "minimize" {
		op.CommentID, op.BotLogin, op.BotBody = 32, "review[bot]", "Keep @user and <code> intact"
		header += "<pre><code>" + summary.Archived(op.BotBody) + "</code></pre>\n"
	}
	op.SummaryBody = summary.Stamp("o/r#7", "", header+"Review complete.")
	return op
}

type reportMap = map[string]any

func reportPageForTest(op gh.ReportOperation, mode string, after any) reportMap {
	p := reportMap{"number": 7, "headRefOid": op.Head, "state": "OPEN", "isDraft": false, "updatedAt": "2026-01-01T01:00:00Z"}
	repo := reportMap{"nameWithOwner": "o/r", "viewerPermission": "ADMIN", "isArchived": false, "pullRequest": p}
	viewer := reportMap{"login": "owner"}
	nodes := []reportMap{}
	if op.Action == "rerun" {
		nodes = append(nodes, reportMap{"__typename": "CheckRun", "id": "CR_17", "name": "build / linux", "status": "COMPLETED", "conclusion": "FAILURE",
			"checkSuite": reportMap{"app": reportMap{"slug": "github-actions"}, "commit": reportMap{"oid": op.Head}}})
		if mode == "absent from PR" {
			nodes[0]["id"] = "CR_18"
		}
	}
	if op.SummaryID > 0 || mode == "duplicate" {
		body := op.SummaryBody
		if op.Action == "update" {
			body = op.PreviousBody
		}
		nodes = append(nodes, reportMap{"__typename": "IssueComment", "id": "IC_31", "fullDatabaseId": "31", "author": reportMap{"login": "owner", "__typename": "User"},
			"viewerDidAuthor": true, "isMinimized": false, "body": body})
	}
	if op.CommentID > 0 {
		nodes = append(nodes, reportMap{"__typename": "IssueComment", "id": "IC_32", "fullDatabaseId": "32", "author": reportMap{"login": "review", "__typename": "Bot"},
			"viewerDidAuthor": false, "isMinimized": false, "body": op.BotBody})
	}
	switch mode {
	case "new head":
		p["headRefOid"] = strings.Repeat("b", 40)
	case "draft":
		p["isDraft"] = true
	case "closed":
		p["state"] = "CLOSED"
	case "no permission":
		repo["viewerPermission"] = "WRITE"
	case "switched actor":
		viewer["login"] = "other"
	case "archive edit":
		nodes[0]["body"] = "edited"
	case "edited original":
		nodes[1]["body"] = "changed"
	case "wrong bot":
		nodes[1]["author"] = reportMap{"login": "other", "__typename": "Bot"}
	case "human":
		nodes[1]["author"] = reportMap{"login": "review", "__typename": "User"}
	case "no owner":
		nodes[0]["viewerDidAuthor"] = false
	}
	total := len(nodes)
	more := total == 2 && after == nil
	if more {
		nodes = nodes[:1]
	} else if total == 2 {
		nodes = nodes[1:]
	}
	if mode == "missing page" {
		total++
	}
	page := reportMap{"totalCount": total, "nodes": nodes, "pageInfo": reportMap{"hasNextPage": more, "endCursor": "more"}}
	if op.Action == "rerun" {
		p["statusCheckRollup"] = reportMap{"commit": reportMap{"oid": op.Head}, "contexts": page}
	} else {
		p["comments"] = page
	}
	return reportMap{"data": reportMap{"viewer": viewer, "repository": repo}}
}

// reportFixture returns a client behind the gateway. directReportFixture
// returns the one that owns the credential.
func reportFixture(t *testing.T, op gh.ReportOperation, mode string) (*gh.GitHub, *atomic.Int32) {
	direct, writes := directReportFixture(t, op, mode)
	return commentClient(t, Options{GitHub: &testReportGateway{g: direct}}, "test"), writes
}

func directReportFixture(t *testing.T, op gh.ReportOperation, mode string) (*gh.GitHub, *atomic.Int32) {
	t.Helper()
	var writes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing gateway credential")
		}
		respond := func(status int, body any) { w.WriteHeader(status); _ = json.NewEncoder(w).Encode(body) }
		var body struct {
			Query, Body string
			Variables   reportMap
		}
		if r.Method != http.MethodGet && json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("missing request payload")
			return
		}
		if r.URL.Path == "/graphql" && strings.HasPrefix(body.Query, "query ReportWitness") {
			if body.Variables["owner"] != "o" || body.Variables["name"] != "r" || body.Variables["pr"] != float64(7) {
				t.Error("wrong PR")
			}
			respond(200, reportPageForTest(op, mode, body.Variables["after"]))
			return
		}
		if r.Method == http.MethodGet {
			run := reportMap{"id": 20, "run_attempt": 2, "head_sha": op.Head, "check_suite_id": 18, "status": "completed", "conclusion": "failure", "repository": reportMap{"full_name": "o/r"}}
			switch r.URL.Path {
			case "/repos/o/r/commits/" + op.Head + "/check-runs":
				if r.URL.Query().Get("check_name") != op.CheckName || r.URL.Query().Get("filter") != "latest" {
					t.Error("missing check filter")
				}
				check := reportMap{"id": 17, "node_id": "CR_17", "name": "build / linux", "status": "completed", "conclusion": "failure", "head_sha": op.Head,
					"check_suite": reportMap{"id": 18}, "app": reportMap{"slug": "github-actions"}, "details_url": "https://invalid.example/job/88"}
				if mode == "other app" {
					check["app"] = reportMap{"slug": "other"}
				}
				if mode == "passed" {
					check["conclusion"] = "success"
				}
				if mode == "same name" || mode == "ambiguous check" {
					slug := "unrelated"
					if mode == "ambiguous check" {
						slug = "github-actions"
					}
					other := reportMap{"id": 16, "node_id": "CR_16", "name": op.CheckName, "head_sha": op.Head, "app": reportMap{"slug": slug}}
					respond(200, reportMap{"total_count": 2, "check_runs": []any{other, check}})
					return
				}
				respond(200, reportMap{"total_count": 1, "check_runs": []any{check}})
			case "/repos/o/r/actions/runs":
				if r.URL.Query().Get("check_suite_id") != "18" || r.URL.Query().Get("head_sha") != op.Head {
					t.Error("missing run filter")
				}
				respond(200, reportMap{"total_count": 1, "workflow_runs": []any{run}})
			case "/repos/o/r/actions/runs/20/attempts/2/jobs":
				job := reportMap{"id": 19, "run_id": 20, "name": "build / linux", "head_sha": op.Head, "status": "completed", "conclusion": "failure",
					"check_run_url": "https://api.github.com/repos/o/r/check-runs/17"}
				if mode == "unrelated job" {
					job["check_run_url"] = "https://api.github.com/repos/o/r/check-runs/999"
				}
				jobs := []reportMap{job}
				if mode == "ambiguous job" {
					jobs = append(jobs, reportMap{"id": 99, "run_id": 20, "name": "build / linux", "head_sha": op.Head})
				}
				respond(200, reportMap{"total_count": len(jobs), "jobs": jobs})
			case "/repos/o/r/actions/runs/20":
				if mode == "new attempt" {
					run["run_attempt"] = 3
				}
				respond(200, run)
			default:
				t.Errorf("unexpected read %s", r.URL)
			}
			return
		}
		writes.Add(1)
		switch mode {
		case "lost":
			panic(http.ErrAbortHandler)
		case "redirect":
			http.Redirect(w, r, "/replay", http.StatusTemporaryRedirect)
			return
		case "error":
			http.Error(w, "private", 503)
			return
		case "throttle":
			w.Header().Set("Retry-After", "60")
			http.Error(w, "private", 429)
			return
		case "graphql error":
			respond(200, reportMap{"errors": []any{reportMap{"message": "private"}}})
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /repos/o/r/issues/7/comments", "PATCH /repos/o/r/issues/comments/31":
			if body.Body != op.SummaryBody {
				t.Error("summary content changed")
			}
			status := 200
			if r.Method == http.MethodPost {
				status = 201
			}
			if mode == "wrong receipt" {
				body.Body += "!"
			}
			respond(status, reportMap{"body": body.Body, "id": 31, "user": reportMap{"type": "User", "login": "owner"}, "issue_url": "https://api.github.com/repos/o/r/issues/7"})
		case "POST /graphql":
			if body.Variables["id"] != "IC_32" {
				t.Error("mutation targeted another comment")
			}
			if strings.Contains(body.Query, "minimizeComment(input:") {
				respond(200, reportMap{"data": reportMap{"minimizeComment": reportMap{"minimizedComment": reportMap{"id": "IC_32", "isMinimized": true}}}})
			} else if strings.Contains(body.Query, "deleteIssueComment(input:") {
				respond(200, reportMap{"data": reportMap{"deleteIssueComment": reportMap{"clientMutationId": body.Variables["receipt"]}}})
			} else {
				t.Error("unexpected mutation")
			}
		case "POST /repos/o/r/actions/jobs/19/rerun":
			respond(201, reportMap{})
		default:
			t.Errorf("unexpected write %s %s", r.Method, r.URL)
		}
	}))
	t.Cleanup(upstream.Close)
	direct := gh.NewTestClient(upstream.URL, upstream.Client())
	direct.EnableRequestLog("test")
	return direct, &writes
}

func TestReportGatewayValidatesThenWritesOnce(t *testing.T) {
	t.Run("gateway", func(t *testing.T) { testReportGatewayValidatesThenWritesOnce(t, reportFixture) })
	t.Run("direct", func(t *testing.T) { testReportGatewayValidatesThenWritesOnce(t, directReportFixture) })
}

func testReportGatewayValidatesThenWritesOnce(t *testing.T, fixture func(*testing.T, gh.ReportOperation, string) (*gh.GitHub, *atomic.Int32)) {
	for _, action := range []string{"create", "update", "minimize", "delete", "rerun"} {
		t.Run(action, func(t *testing.T) {
			op := reportOp(action)
			client, writes := fixture(t, op, "")
			if err := client.CheckReportGateway(t.Context()); err != nil {
				t.Fatal(err)
			}
			if action == "rerun" {
				job, run, err := client.ResolveReportCheck(t.Context(), op.Repo, op.Head, op.CheckID, op.CheckName)
				if err != nil || job.ID != op.JobID || run.ID != op.RunID || job.RunAttempt != op.Attempt {
					t.Fatalf("preview: %+v, %+v, %v", job, run, err)
				}
			}
			got, err := client.ApplyReportOnce(t.Context(), op)
			if err != nil || !got.Matches(op) || writes.Load() != 1 {
				t.Fatalf("receipt=%+v, writes=%d, err=%v", got, writes.Load(), err)
			}
		})
	}
}

func TestReportGatewayDisambiguatesTheActionsApp(t *testing.T) {
	op := reportOp("rerun")
	client, writes := reportFixture(t, op, "same name")
	if receipt, err := client.ApplyReportOnce(t.Context(), op); err != nil || !receipt.Matches(op) || writes.Load() != 1 {
		t.Fatalf("unrelated app blocked the attested job: writes=%d, err=%v", writes.Load(), err)
	}
}

func TestReportGatewayFollowsAnExistingSummary(t *testing.T) {
	for mode, actions := range map[string][]string{"draft": {"update"}, "closed": {"update", "minimize", "delete"}} {
		for _, action := range actions {
			op := reportOp(action)
			client, writes := reportFixture(t, op, mode)
			if receipt, err := client.ApplyReportOnce(t.Context(), op); err != nil || !receipt.Matches(op) || writes.Load() != 1 {
				t.Fatalf("%s/%s: writes=%d, err=%v", action, mode, writes.Load(), err)
			}
		}
	}
}

func TestReportGatewayRejectsStaleOrAmbiguousTargets(t *testing.T) {
	t.Run("gateway", func(t *testing.T) { testReportGatewayRejectsStaleOrAmbiguousTargets(t, reportFixture) })
	t.Run("direct", func(t *testing.T) { testReportGatewayRejectsStaleOrAmbiguousTargets(t, directReportFixture) })
}

func testReportGatewayRejectsStaleOrAmbiguousTargets(t *testing.T, fixture func(*testing.T, gh.ReportOperation, string) (*gh.GitHub, *atomic.Int32)) {
	for action, modes := range map[string][]string{
		"create": {"new head", "draft", "closed", "no permission", "switched actor", "duplicate", "missing page"},
		"update": {"archive edit", "no owner"},
		"delete": {"draft", "human", "wrong bot", "edited original", "archive edit"},
		"rerun":  {"new attempt", "passed", "absent from PR", "unrelated job", "ambiguous job", "other app", "ambiguous check"},
	} {
		for _, mode := range modes {
			t.Run(action+"/"+mode, func(t *testing.T) {
				op := reportOp(action)
				client, writes := fixture(t, op, mode)
				_, err := client.ApplyReportOnce(t.Context(), op)
				if refusal, ok := err.(*gh.CommentRefusal); !ok || !refusal.Local || refusal.Status != 409 || writes.Load() != 0 {
					t.Fatalf("writes=%d, err=%v", writes.Load(), err)
				}
			})
		}
	}
}

func TestReportGatewayAmbiguityAndThrottle(t *testing.T) {
	t.Run("gateway", func(t *testing.T) { testReportGatewayAmbiguityAndThrottle(t, reportFixture) })
	t.Run("direct", func(t *testing.T) { testReportGatewayAmbiguityAndThrottle(t, directReportFixture) })
}

func testReportGatewayAmbiguityAndThrottle(t *testing.T, fixture func(*testing.T, gh.ReportOperation, string) (*gh.GitHub, *atomic.Int32)) {
	for mode, action := range map[string]string{"lost": "rerun", "error": "create", "redirect": "update", "wrong receipt": "create", "graphql error": "delete", "throttle": "minimize"} {
		t.Run(mode, func(t *testing.T) {
			op := reportOp(action)
			client, writes := fixture(t, op, mode)
			got, err := client.ApplyReportOnce(t.Context(), op)
			if got != (gh.ReportReceipt{}) || writes.Load() != 1 {
				t.Fatalf("writes=%d, receipt=%+v", writes.Load(), got)
			}
			if mode == "throttle" {
				if refusal, ok := err.(*gh.CommentRefusal); !ok || refusal.Local || refusal.Status != 429 || !refusal.RetryAt.After(time.Now()) {
					t.Fatalf("lost throttle: %v", err)
				}
			} else if !errors.Is(err, gh.ErrReportUnconfirmed) || strings.Contains(err.Error(), "private") {
				t.Fatalf("ambiguous response: %v", err)
			}
		})
	}
}

func TestReportGatewayRequiresExplicitAuthenticationAndOneIntent(t *testing.T) {
	opts := Options{GitHub: &testReportGateway{}, Token: "test", Addr: "127.0.0.1:7777"}
	good, _ := json.Marshal(reportOp("create"))
	for _, mode := range []string{"no token", "wrong token", "read only", "browser", "extra", "duplicate", "trailing", "edited", "wrong head", "wrong repo", "injected job"} {
		t.Run(mode, func(t *testing.T) {
			o, body, token := opts, good, "test"
			switch mode {
			case "no token":
				o.Token = ""
			case "wrong token":
				token = "other"
			case "read only":
				o.ReadOnly = true
			case "extra":
				body = append([]byte(`{"url":"https://example.org",`), good[1:]...)
			case "duplicate":
				body = append([]byte(`{"action":"rerun",`), good[1:]...)
			case "trailing":
				body = append(bytes.Clone(good), '1')
			case "edited":
				body = bytes.Replace(good, []byte("Review complete."), []byte("Different text."), 1)
			case "wrong head":
				body = bytes.Replace(good, []byte(strings.Repeat("a", 40)), []byte(strings.Repeat("b", 40)), 1)
			case "wrong repo":
				body = bytes.Replace(good, []byte("o/r"), []byte("o/.."), 1)
			case "injected job":
				body = append([]byte(`{"job_id":42,`), good[1:]...)
			}
			req := httptest.NewRequest("POST", "http://localhost/api/gateway/report", bytes.NewReader(body))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-CRQ-Client", "1")
			if mode == "browser" {
				req.Header.Set("Origin", "http://localhost")
			}
			w := httptest.NewRecorder()
			New(o).Handler().ServeHTTP(w, req)
			if w.Code < 400 || w.Header().Get("X-CRQ-Report-Outcome") != "refused" {
				t.Fatalf("unexpected HTTP %d for %s", w.Code, mode)
			}
		})
	}
}
