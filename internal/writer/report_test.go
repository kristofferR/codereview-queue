//go:build linux || darwin

package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

const reportHead = "1234567890123456789012345678901234567890"
const modelName = "Example Model Pro"
const privateDiagnostic = "private diagnostic omitted from public reports"

type testReportWriter struct {
	pilotGateway
	calls, checks, revokeAt atomic.Int32
	runAttempt              atomic.Int32
	hide                    atomic.Bool
	ci                      bool
	denyWorkflow            bool
	sending, resume         chan struct{}
	onRead                  func() error
}

func (g *testReportWriter) CheckReportGateway(context.Context) error { return nil }

func (g *testReportWriter) GraphQL(ctx context.Context, q string, vars map[string]any, out any) error {
	if g.onRead != nil {
		if err := g.onRead(); err != nil {
			return err
		}
	}
	if g.hide.Load() {
		return new(pilotGateway).GraphQL(ctx, q, vars, out)
	}
	return g.pilotGateway.GraphQL(ctx, q, vars, out)
}

func (g *testReportWriter) ApplyReportOnce(ctx context.Context, op gh.ReportOperation) (gh.ReportReceipt, error) {
	if g.calls.Add(1) == 1 && g.sending != nil {
		close(g.sending)
		select {
		case <-g.resume:
		case <-ctx.Done():
			return gh.ReportReceipt{}, ctx.Err()
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !op.Valid() || op.Actor != "operator" || op.Repo != "o/r" || op.PR != 1 || op.Head != reportHead {
		return gh.ReportReceipt{}, errors.New("unexpected operation")
	}
	ack := gh.ReportReceipt{Action: op.Action, Actor: op.Actor, SummaryID: op.SummaryID, CommentID: op.CommentID,
		JobID: op.JobID, RunID: op.RunID, CheckID: op.CheckID, Attempt: op.Attempt}
	switch op.Action {
	case report.Create:
		ack.SummaryID = 711
		g.replies = append(g.replies, map[string]any{"fullDatabaseId": "711", "body": op.SummaryBody, "viewerDidAuthor": true, "isMinimized": false,
			"author": map[string]string{"login": "operator", "__typename": "User"}})
	case report.Update:
		g.replies[1]["body"] = op.SummaryBody
	case report.Minimize:
		g.replies[0]["isMinimized"] = true
	case report.Rerun:
		g.runAttempt.Add(1)
	default:
		return gh.ReportReceipt{}, errors.New("unexpected action")
	}
	if g.lose {
		return gh.ReportReceipt{}, errors.New(privateDiagnostic)
	}
	return ack, nil
}

func (g *testReportWriter) ResolveReportCheck(context.Context, string, string, string, string) (gh.ActionsJob, gh.ActionsRun, error) {
	if g.denyWorkflow {
		return gh.ActionsJob{}, gh.ActionsRun{}, errors.New(privateDiagnostic)
	}
	job := gh.ActionsJob{HeadSHA: reportHead, Name: "Lint", ID: 42, RunID: 820, RunAttempt: 1, Status: "completed", Conclusion: "failure"}
	run := gh.ActionsRun{ID: 820, RunAttempt: 1, HeadSHA: reportHead, Status: "completed", Conclusion: "failure"}
	run.Repository.FullName = "o/r"
	return job, run, nil
}

func (g *testReportWriter) GetActionsRun(context.Context, string, int64) (gh.ActionsRun, error) {
	run := gh.ActionsRun{ID: 820, RunAttempt: int(g.runAttempt.Load()) + 1, HeadSHA: reportHead}
	run.Repository.FullName = "o/r"
	return run, nil
}

func (g *testReportWriter) FindAttemptJob(context.Context, string, string, int64, int, string) (gh.ActionsJob, error) {
	return gh.ActionsJob{HeadSHA: reportHead, Name: "Lint", ID: 43, RunID: 820, RunAttempt: 2}, nil
}

func (g *testReportWriter) start(t *testing.T, dir, summaries, cleanup, reruns string) (*control, func()) {
	t.Helper()
	return startWith(t, dir, func(c *control) {
		scope := v3.Import{SHA256: strings.Repeat("1", 64), Repos: []string{"o/r"}, Primary: "audit", FenceID: "test", WriterHost: "local",
			Policy: v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]", Cleanup: "minimize"}},
				Rules: []v3.Rule{{ID: "base", Scope: v3.Scope{Repo: "o/r"}, Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}},
					RetryChecks: []v3.CheckRef{{AppSlug: "github-actions", Name: "Lint"}}}}}}
		pull := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 1, Head: reportHead}, Branch: "feature", ManagedHead: true, HeadRepo: "o/r",
			BaseHead: strings.Repeat("a", 40), BaseBranch: "main", DefaultBranch: "main", Merge: "ready", Reason: privateDiagnostic}
		if g.ci {
			pull.Merge = "fix"
			pull.Checks = []v3.Check{{AppSlug: "github-actions", Name: "Lint", ID: "check-node", State: "fail"}}
		}
		reviews := []v3.Review{{Request: v3.Request{Target: pull.Target, Reviewer: "audit"}, Body: "Published review", Result: "clean",
			CommentID: 93, Observed: time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)}}
		var fresh bool
		c.store.Read(func(s *v3.State) { fresh = s.Imported == nil })
		if fresh {
			g.replies = []map[string]any{{"fullDatabaseId": "93", "body": reviews[0].Body, "viewerDidAuthor": false, "isMinimized": false,
				"author": map[string]string{"login": "audit", "__typename": "Bot"}}}
			if err := c.store.Apply(v3.Event{Import: &scope}); err != nil {
				t.Fatal(err)
			}
			if err := c.store.Apply(v3.Event{Pull: &pull, Snapshot: true, Reviews: reviews}); err != nil {
				t.Fatal(err)
			}
		}
		c.active = &authority{scope: &scope, client: g, check: func(_ context.Context, target v3.Target, autofix bool) error {
			if target != pull.Target || autofix || g.checks.Add(1) == g.revokeAt.Load() {
				return errors.New(privateDiagnostic)
			}
			return nil
		}}
		var err error
		c.intake, err = intake.New(intake.Config{Repos: scope.Repos, WebhookPerHour: 360000},
			func(context.Context, []string, func(string, int)) error { return nil },
			func(context.Context, string, int) error {
				err := c.write(func(s *v3.State, _ time.Time) (v3.Event, error) {
					e, changed := s.Observation(pull, reviews)
					if !changed {
						return v3.Event{}, errUnchanged
					}
					return e, nil
				})
				if errors.Is(err, errUnchanged) {
					return nil
				}
				return err
			})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.configureReports(t.Context(), summaries, cleanup, reruns); err != nil {
			t.Fatal(err)
		}
	})
}

func reportCLI(t *testing.T, dir string, expectErr bool, args ...string) reportView {
	t.Helper()
	var b bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := run(ctx, append([]string{"--dir", dir, "report", "O/R", "1"}, args...), nil, &b)
	if (err != nil) != expectErr || err != nil && strings.Contains(err.Error(), privateDiagnostic) || strings.Contains(b.String(), privateDiagnostic) {
		t.Fatalf("report %v: %v, %s", args, err, b.String())
	}
	var view reportView
	if b.Len() > 0 {
		if err := json.Unmarshal(b.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
	}
	return view
}

func reportChoice(t *testing.T, v reportView, kind string, enabled bool) reportOption {
	t.Helper()
	for _, opt := range v.Actions {
		if opt.Kind == kind && opt.Enabled == enabled && opt.ValidReceipt() {
			return opt
		}
	}
	t.Fatalf("missing %s (enabled %t) in %+v", kind, enabled, v)
	return reportOption{}
}

func TestReportPermissions(t *testing.T) {
	dir := t.TempDir()
	g := new(testReportWriter)
	c, stop := g.start(t, dir, "", "", "")
	preview := reportChoice(t, reportCLI(t, dir, false, "--model", modelName), report.Create, false)
	reportCLI(t, dir, true, "--model", modelName, "--apply", preview.Digest)
	rec := httptest.NewRecorder()
	c.web("local").ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://local/api/report", strings.NewReader("{}")))
	if rec.Code == http.StatusOK || g.calls.Load() != 0 {
		t.Fatal("report enabled on dashboard or by default")
	}
	if err := run(t.Context(), []string{"--agent-gateway", "report", "o/r", "1"}, nil, io.Discard); err == nil {
		t.Fatal("report exposed via agent gateway")
	}
	stop()
	_, stop = g.start(t, dir, "o/r", "", "")
	without := reportChoice(t, reportCLI(t, dir, false), report.Create, false)
	if !without.RequiresModel {
		t.Fatal("missing attribution not flagged")
	}
	reportCLI(t, dir, true, "--apply", without.Digest)
	reportCLI(t, dir, true, "--model", "example-model-pro")
	reportCLI(t, dir, true, "--model", modelName, "--apply", preview.Digest, "--confirm", preview.Digest)
	reportCLI(t, dir, true, "--model", "Example Model Fast", "--apply", preview.Digest)
	approved := reportChoice(t, reportCLI(t, dir, false, "--model", modelName), report.Create, true)
	payload, err := json.Marshal(v3.Event{Report: &approved.ReportGrant})
	if err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"--dir", dir, "event", string(payload)}, nil, io.Discard); err == nil {
		t.Fatal("generic event endpoint bypassed report authorization")
	}
	if !strings.HasPrefix(approved.Body, "> [!NOTE]\n> 🤖 **"+modelName+" responding on behalf of Kristoffer**\n\n") || !strings.Contains(approved.Body, "Published&#32;review") {
		t.Fatal("missing attribution or evidence")
	}
	v := reportCLI(t, dir, false, "--model", modelName, "--apply", approved.Digest)
	if v.Result == nil || v.Result.Status != report.Confirmed || v.Result.SummaryID != 711 || g.calls.Load() != 1 {
		t.Fatalf("summary not confirmed: %+v", v)
	}
	cleanup := reportChoice(t, reportCLI(t, dir, false), report.Minimize, false)
	reportCLI(t, dir, true, "--apply", cleanup.Digest)
	stop()
	g.start(t, dir, "", "o/r", "")
	cleanup = reportChoice(t, reportCLI(t, dir, false), report.Minimize, true)
	v = reportCLI(t, dir, false, "--apply", cleanup.Digest)
	if v.Result == nil || v.Result.CommentID != 93 || g.calls.Load() != 2 {
		t.Fatal("independent cleanup grant failed")
	}
	if v := reportCLI(t, dir, false); len(v.Actions) != 0 {
		t.Fatal("already-minimized comment still offered")
	}
}

func TestReportRecovery(t *testing.T) {
	for _, kind := range []string{report.Create, report.Rerun} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			g := &testReportWriter{ci: kind == report.Rerun}
			g.lose = true
			_, stop := g.start(t, dir, "o/r", "", "o/r")
			model := []string{"--model", modelName}
			if g.ci {
				model = nil
			}
			a := reportChoice(t, reportCLI(t, dir, false, model...), kind, true)
			args := append(model, "--apply", a.Digest)
			v := reportCLI(t, dir, true, args...)
			if v.Result == nil || v.Result.Status != report.Uncertain || v.Receipt == 0 {
				t.Fatalf("ambiguous result lost: %+v", v)
			}
			reportCLI(t, dir, true, args...)
			stop()
			data, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
			if err != nil || bytes.Contains(data, []byte("responding on behalf")) {
				t.Fatalf("journal retained report body: %v", err)
			}
			g.start(t, dir, "", "", "")
			if next := reportCLI(t, dir, false); next.Pending == nil || next.Pending.Digest != a.Digest || len(next.Actions) != 0 {
				t.Fatal("restart lost reservation")
			}
			if !g.ci {
				g.hide.Store(true)
				reportCLI(t, dir, true, "--confirm", a.Digest)
				g.hide.Store(false)
			}
			for i := 0; i < 2; i++ {
				v = reportCLI(t, dir, false, "--confirm", a.Digest)
				if v.Result == nil || v.Result.Status != report.Confirmed || g.calls.Load() != 1 {
					t.Fatal("read recovery did not confirm exactly once")
				}
			}
			for _, action := range reportCLI(t, dir, false, model...).Actions {
				if action.Kind == kind {
					t.Fatal("completed report offered again")
				}
			}
		})
	}
}

func TestReportRevocation(t *testing.T) {
	dir := t.TempDir()
	g := new(testReportWriter)
	g.start(t, dir, "o/r", "", "")
	a := reportChoice(t, reportCLI(t, dir, false, "--model", modelName), report.Create, true)
	g.revokeAt.Store(g.checks.Load() + 2)
	v := reportCLI(t, dir, true, "--model", modelName, "--apply", a.Digest)
	if v.Result == nil || v.Result.Status != report.Blocked || g.calls.Load() != 0 {
		t.Fatalf("revoked grant sent: %+v", v)
	}
	b := reportChoice(t, reportCLI(t, dir, false, "--model", modelName), report.Create, true)
	if a.Digest == b.Digest || b.Previous != v.Receipt {
		t.Fatal("stale approval reused")
	}
	reportCLI(t, dir, true, "--model", modelName, "--apply", a.Digest)
	reportCLI(t, dir, false, "--model", modelName, "--apply", b.Digest)
	if g.calls.Load() != 1 {
		t.Fatal("did not send exactly once")
	}
}

func TestReportIndependentRerun(t *testing.T) {
	dir := t.TempDir()
	g := &testReportWriter{ci: true}
	g.start(t, dir, "", "", "o/r")
	a := reportChoice(t, reportCLI(t, dir, false), report.Rerun, true)
	g.mu.Lock()
	g.replies = append(g.replies, map[string]any{"fullDatabaseId": "711", "viewerDidAuthor": true, "isMinimized": false,
		"body": "<!-- crq:v3:summary old -->\nEdited", "author": map[string]string{"login": "operator", "__typename": "User"}})
	g.mu.Unlock()
	v := reportCLI(t, dir, false)
	if v.Summary != "unavailable" || len(v.Actions) != 1 || reportChoice(t, v, report.Rerun, true).Digest != a.Digest {
		t.Fatal("edited summary should disable only comment actions", v)
	}
	v = reportCLI(t, dir, false, "--apply", a.Digest)
	if v.Result == nil || v.Result.JobID != 42 || g.calls.Load() != 1 {
		t.Fatal("independent job was not rerun", v)
	}
}

func TestReportTargetScope(t *testing.T) {
	for _, pr := range []int{1, 2} {
		dir := t.TempDir()
		g := new(testReportWriter)
		c, _ := g.start(t, dir, "o/r", "", "")
		a := reportChoice(t, reportCLI(t, dir, false, "--model", modelName), report.Create, true)
		g.onRead = func() error {
			d, err := c.current("o/r", 1)
			if err != nil {
				return err
			}
			p := d.Pull
			p.PR = pr
			p.Title = "fresh input"
			return c.store.Apply(v3.Event{Pull: &p, Snapshot: true})
		}
		v := reportCLI(t, dir, pr == 1, "--model", modelName, "--apply", a.Digest)
		if pr == 1 && g.calls.Load() != 0 || pr == 2 && (v.Result == nil || g.calls.Load() != 1) {
			t.Fatalf("snapshot on PR %d, sent %d", pr, g.calls.Load())
		}
	}
}

func TestReportConcurrentApply(t *testing.T) {
	dir := t.TempDir()
	g := &testReportWriter{ci: true, denyWorkflow: true, sending: make(chan struct{}), resume: make(chan struct{})}
	g.start(t, dir, "o/r", "", "o/r")
	preview := reportCLI(t, dir, false, "--model", modelName)
	a := reportChoice(t, preview, report.Create, true)
	if !preview.RerunsUnavailable || len(preview.Actions) != 1 {
		t.Fatal("an inaccessible workflow should suppress only the rerun")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--dir", dir, "report", "o/r", "1", "--model", modelName, "--apply", a.Digest}, nil, io.Discard)
	}()
	select {
	case <-g.sending:
	case err := <-done:
		t.Fatalf("first send did not reserve: %v", err)
	case <-ctx.Done():
		t.Fatal("first writer did not reach gateway")
	}
	if v := reportCLI(t, dir, false); v.Pending == nil || v.Pending.Digest != a.Digest || v.Receipt == 0 {
		t.Fatal("write not reserved before gateway request")
	}
	// The effect can already be visible before the gateway write has
	// returned. A second client must not release this receipt yet.
	g.mu.Lock()
	g.replies = append(g.replies, map[string]any{"fullDatabaseId": "711", "body": a.Body, "viewerDidAuthor": true, "isMinimized": false,
		"author": map[string]string{"login": "operator", "__typename": "User"}})
	g.mu.Unlock()
	reportCLI(t, dir, true, "--confirm", a.Digest)
	g.mu.Lock()
	g.replies = g.replies[:1]
	g.mu.Unlock()
	reportCLI(t, dir, true, "--model", modelName, "--apply", a.Digest)
	close(g.resume)
	if err := <-done; err != nil || g.calls.Load() != 1 {
		t.Fatalf("expected one accepted action, got %d, %v", g.calls.Load(), err)
	}
}
