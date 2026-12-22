//go:build linux || darwin

package writer

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

func TestScanSuggestions(t *testing.T) {
	dir := t.TempDir()
	c, _ := startWith(t, dir, func(c *control) {
		var err error
		c.intake, err = intake.New(intake.Config{Repos: []string{"o/quiet", "o/other"}},
			func(context.Context, []string, func(string, int)) error { return nil },
			func(context.Context, string, int) error { return errors.New("unexpected read") })
		if err != nil {
			t.Fatal(err)
		}
	})
	cli(t, dir, "policy", `{"reviewers":{"audit":{"login":"audit[bot]","oss":{"stars":20}}},"rules":[]}`)
	for _, n := range []int{19, 20} {
		c.intake.RecordScan("o/quiet", github.Listing{Signals: gh.RepoSignals{Visibility: "PUBLIC", Stars: n}})
	}
	before := cli(t, dir, "status", "--suggestions", "O/Quiet")
	var repos map[string]intake.Coverage
	if err := json.Unmarshal([]byte(before), &repos); err != nil || len(repos) != 1 {
		t.Fatal(err, before)
	}
	got := repos["o/quiet"].Suggestions
	if len(got) == 0 || got[0].Reviewer != "audit" || !got[0].NewlyEligible {
		t.Fatal(before)
	}
	var view snapshot
	if json.Unmarshal([]byte(cli(t, dir, "status")), &view) != nil || view.Intake == nil ||
		len(view.Intake.Repositories) != 2 || view.Sequence != 2 || len(view.Policy.Rules)+len(view.Jobs)+len(view.Commands) != 0 ||
		len(view.Intake.Repositories["o/quiet"].Suggestions) != len(got) {
		t.Fatalf("unexpected overview: %+v", view)
	}
}

func TestRestartWithoutWatch(t *testing.T) {
	dir := t.TempDir()
	c, stop := start(t, dir)
	cli(t, dir, "rule", "set", "gate", "o/r", "--require", "codex")
	for n := 1; n <= 3; n++ {
		p := v3.Pull{Target: v3.Target{Repo: "o/r", PR: n, Head: "test"}, Closed: n == 3}
		if err := c.store.Apply(v3.Event{Pull: &p, Snapshot: n != 2}); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	c, _ = start(t, dir)
	var d v3.Decision
	if err := json.Unmarshal([]byte(cli(t, dir, "status", "o/r", "1")), &d); err != nil || !d.Unverified || d.Action != "wait" {
		t.Fatal("stale GitHub job survived a missing watch flag", d, err)
	}
	for _, body := range []string{
		`{"pull":{"repo":"o/r","pr":3,"head":"reopened"}}`,
		`{"review":{"repo":"o/r","pr":3,"head":"test","reviewer":"codex","result":"clean"}}`,
	} {
		rec := httptest.NewRecorder()
		c.local().ServeHTTP(rec, httptest.NewRequest("POST", "/api/event", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "watched") {
			t.Fatal("lost GitHub ownership of a closed job", rec.Code, rec.Body.String())
		}
	}
	if offer, err := c.offer("codex", false, ""); err != nil || offer == nil || offer.PR != 2 {
		t.Fatal("manual job lost on restart", offer, err)
	}
}

func pullResponse(withdrawn bool) string {
	const head = "1234567890123456789012345678901234567890"
	const empty = `{"nodes":[],"totalCount":0,"pageInfo":{"hasNextPage":false}}`
	review := `{"nodes":[{"fullDatabaseId":"91","author":{"__typename":"Bot","login":"chatgpt-codex-connector"},"state":"APPROVED","commit":{"oid":"` + head + `"},"submittedAt":"2025-10-02T00:00:00Z"}],"totalCount":1,"pageInfo":{"hasNextPage":false}}`
	if withdrawn {
		review = empty
	}
	return fmt.Sprintf(`{"repository":{"nameWithOwner":"o/r","viewerPermission":"ADMIN","isArchived":false,"pullRequest":{
		"number":1,"state":"OPEN","headRefName":"feature","baseRefName":"main","headRefOid":"%s","baseRefOid":"%s","updatedAt":"2025-10-02T10:00:00Z",
		"isDraft":false,"body":"","author":{"login":"member","__typename":"User"},"reviewDecision":null,"headRepository":{"nameWithOwner":"o/r"},
		"mergeStateStatus":"CLEAN","mergeable":"MERGEABLE","stack":null,"statusCheckRollup":null,
		"reviews":%s,"labels":%s,"reviewThreads":%s,"comments":%s}}}`, head, strings.Repeat("a", 40), review, empty, empty, empty)
}

func TestObservationThroughConfiguredGateway(t *testing.T) {
	var failed, withdrawn, override, skipped atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Query string }
		want := "Bearer fixture-token"
		if override.Load() {
			want = ""
		}
		if r.URL.Path != "/api/github/graphql" || r.Header.Get("Authorization") != want || json.NewDecoder(r.Body).Decode(&body) != nil || !strings.HasPrefix(body.Query, "query Observe(") {
			t.Error("unexpected gateway request")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("X-CRQ-Gateway", "1")
		if failed.Load() {
			fmt.Fprint(w, `{"errors":[{"message":"partial snapshot"}]}`)
			return
		}
		response := pullResponse(withdrawn.Load())
		if skipped.Load() {
			response = strings.Replace(response, `"body":""`, `"body":"<!-- private-skip -->"`, 1)
		}
		fmt.Fprintf(w, `{"data":%s}`, response)
	}))
	defer gateway.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "settings")
	if err := os.WriteFile(cfg, []byte("CRQ_SERVER_URL="+gateway.URL+"\nCRQ_SERVER_TOKEN=fixture-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRQ_CONFIG", cfg)
	t.Setenv("CRQ_AUTOREVIEW_SKIP_MARKER", "<!-- private-skip -->")
	// An explicitly empty URL selects the default gateway, even when a
	// config file is present. Exercise only the isolated fixture here.
	for _, key := range []string{"CRQ_SERVER_URL", "CRQ_SERVER_TOKEN"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	client, err := crq.NewGatewayClient()
	if err != nil {
		t.Fatal(err)
	}
	store, err := journal.Open(filepath.Join(dir, "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := newControl(store)
	if err := c.startIntake(intake.Config{Repos: []string{"o/r"}}, false, gatewayClient); err != nil {
		t.Fatal(err)
	}
	if err := c.policy(v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "required", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}); err != nil {
		t.Fatal(err)
	}
	observe := func(want string) uint64 {
		t.Helper()
		err := c.observe(t.Context(), client, "o/r", 1)
		if failed.Load() != (err != nil) {
			t.Fatalf("observation: %v", err)
		}
		d, err := c.decision(t.Context(), "o/r", 1, false)
		if err != nil || d.Action != want {
			t.Fatalf("want %s, got %+v %v", want, d, err)
		}
		var seq uint64
		c.store.Read(func(s *v3.State) { seq = s.Seq })
		return seq
	}
	rev := observe("done")
	if observe("done") != rev {
		t.Fatal("unchanged poll wrote another copy")
	}
	skipped.Store(true)
	observe("blocked")
	skipped.Store(false)
	observe("done")
	failed.Store(true)
	observe("wait")
	failed.Store(false)
	observe("done")
	withdrawn.Store(true)
	observe("blocked")
	// A URL override cannot inadvertently inherit the operator's token.
	t.Setenv("CRQ_SERVER_URL", gateway.URL)
	override.Store(true)
	client, err = crq.NewGatewayClient()
	if err != nil {
		t.Fatal(err)
	}
	withdrawn.Store(false)
	observe("done")
	c.store.Read(func(s *v3.State) {
		if len(s.Jobs["o/r#1"].History) != 1 {
			t.Error("restoring the original verdict duplicated the archive")
		}
	})
}

type duringRead func()

func (f duringRead) GraphQL(_ context.Context, _ string, _ map[string]any, _ any) error {
	f()
	return errors.New("read interrupted")
}

func TestFailedReadCannotInvalidateANewerHead(t *testing.T) {
	dir := t.TempDir()
	c, _ := start(t, dir)
	cli(t, dir, "rule", "set", "r", "o/r", "--require", "codex")
	cli(t, dir, "event", `{"pull":{"repo":"o/r","pr":1,"head":"old"}}`)
	change := duringRead(func() {
		cli(t, dir, "event", `{"pull":{"repo":"o/r","pr":1,"head":"new"}}`)
	})
	if c.observe(t.Context(), change, "o/r", 1) == nil {
		t.Fatal("missing read error")
	}
	offer, err := c.offer("codex", false, "")
	if err != nil || offer == nil || offer.Head != "new" {
		t.Fatalf("older read interfered with new job: %+v %v", offer, err)
	}
}

type successfulRead func()

func (f successfulRead) GraphQL(_ context.Context, _ string, _ map[string]any, out any) error {
	if f != nil {
		f()
	}
	return json.Unmarshal([]byte(pullResponse(false)), out)
}

func TestWebhookSuspendsAdmissionAndSupersedesOlderReads(t *testing.T) {
	t.Setenv("CRQ_SERVER_URL", "http://127.0.0.1:1")
	t.Setenv("CRQ_SERVER_TOKEN", "")
	store, err := journal.Open(filepath.Join(t.TempDir(), "private"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c := newControl(store)
	if err := c.policy(v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "r", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}); err != nil {
		t.Fatal(err)
	}
	secret := []byte("test")
	if err := c.startIntake(intake.Config{Repos: []string{"o/r"}, Secret: secret}, false, gatewayClient); err != nil {
		t.Fatal(err)
	}
	rule, err := parseRule([]string{"named", "o/r", "--prs", "1,2", "--require", "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.rule(rule.ID, &rule); err != nil || c.intake.Status().WebhookPending != 2 {
		t.Fatalf("named PRs did not get priority reads: %v", err)
	}
	handler := c.web("example.test")
	deliver := func(id int) {
		t.Helper()
		body := fmt.Sprintf(`{"repository":{"full_name":"o/r"},"check_run":{"id":%d,"pull_requests":[{"number":1},{"number":2}]}}`, id)
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(body))
		req := httptest.NewRequest(http.MethodPost, "http://example.test/webhook", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "check_run")
		req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusAccepted {
			t.Fatalf("delivery %d: %d", id, resp.Code)
		}
	}
	read := func(during successfulRead) {
		t.Helper()
		if err := c.observe(t.Context(), during, "o/r", 1); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		d, err := c.decision(t.Context(), "o/r", 1, false)
		if err != nil || d.Action != want {
			t.Fatalf("want %s, got %+v %v", want, d, err)
		}
	}

	read(func() { deliver(1) })
	store.Read(func(s *v3.State) {
		if s.Jobs["o/r#1"] != nil {
			t.Fatal("stale first read published a job")
		}
	})
	read(nil)
	check("done")
	if err := store.Apply(v3.Event{Pull: &v3.Pull{Target: v3.Target{Repo: "o/r", PR: 2, Head: "pending"}}}); err != nil {
		t.Fatal(err)
	}
	if offer, err := c.offer("codex", false, ""); err != nil || offer == nil || offer.PR != 2 {
		t.Fatalf("expected pending work: %+v, %v", offer, err)
	}
	deliver(2)
	check("wait")
	rec := httptest.NewRecorder()
	c.local().ServeHTTP(rec, httptest.NewRequest("POST", "/api/event", strings.NewReader(`{"pull":{"repo":"o/r","pr":1,"head":"manual","merge":"ready"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatal("manual pull superseded a watched job")
	}
	if offer, err := c.offer("codex", true, ""); err != nil || offer != nil {
		t.Fatalf("stale handoff: %+v, %v", offer, err)
	}
	read(func() { deliver(3) })
	check("wait") // even a previously unverified job cannot regain its old verdict
	read(nil)
	deliver(3)
	check("done") // a duplicate delivery cannot invalidate a later refresh
}

// A writer that cannot bind its address must not have touched its journal.
func TestFailedStartLeavesTheJournalAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	if err := serve(t.Context(), dir, []string{"--listen", taken.Addr().String()}, gatewayClient); err == nil {
		t.Fatal("served on an address that was taken")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "events.jsonl")); err == nil && len(data) > 0 {
		t.Fatalf("wrote %d bytes without starting", len(data))
	}
}
