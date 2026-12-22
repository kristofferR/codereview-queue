package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/config"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

// One process answers for the gateway, the agents and the dashboard, each
// under its own rules, and its own reads go out through the same client.
func TestServeIsOneProcess(t *testing.T) {
	var direct, forwarded atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/pulls/7" {
			forwarded.Add(1)
			io.WriteString(w, `{"number":7}`)
			return
		}
		direct.Add(1)
		http.Error(w, `{"message":"no"}`, http.StatusNotFound)
	}))
	defer github.Close()
	client := gh.NewTestClient(github.URL, github.Client())
	client.EnableRequestLog("serve")

	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []v3.Event{
		{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "default", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}},
		{Repo: &v3.RepoSettings{Repo: "o/r"}},
	} {
		if err := store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	listen, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.New(map[string]string{"CRQ_V3_WEBHOOK_SECRET": "hook"}, map[string]string{"CRQ_SERVER_TOKEN": "secret", "CRQ_HOST": "box"})
	var opts writer.Options
	flags := flag.NewFlagSet("", flag.ContinueOnError)
	opts.Register(flags)
	// This journal was not made here, so it could be a copy.
	refused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := serve(t.Context(), cfg, client, refused, nil, dir, opts); err == nil || !strings.Contains(err.Error(), "--take-over") {
		t.Fatalf("acts with a journal from elsewhere: %v", err)
	}
	if err := flags.Parse([]string{"--take-over"}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(dir)) // a relative path has to work for agents too
	dir = filepath.Base(dir)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, client, listen, []string{"crq.example.test"}, dir, opts) }()

	get := func(path, host string, header map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+listen.Addr().String()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	trusted := map[string]string{"X-CRQ-Client": "1", "Authorization": "Bearer secret"}

	if code, body := get("/", "crq.example.test", nil); code != http.StatusOK || !strings.Contains(body, "Code Review Queue") {
		t.Fatalf("dashboard: %d", code)
	}
	if code, _ := get("/api/overview", "evil.test", nil); code != http.StatusForbidden {
		t.Fatalf("a rebound name read the queue: %d", code)
	}
	code, body := get("/api/overview", "", nil)
	var overview struct {
		Active []string `json:"active"`
	}
	if err := json.Unmarshal([]byte(body), &overview); code != http.StatusOK || err != nil || len(overview.Active) != 1 || overview.Active[0] != "o/r" {
		t.Fatalf("overview: %d %.200s", code, body)
	}
	if code, _ := get("/api/github/repos/o/r/pulls/7", "", nil); code != http.StatusForbidden || forwarded.Load() != 0 {
		t.Fatalf("the gateway forwarded for a browser: %d", code)
	}
	if code, body := get("/api/github/repos/o/r/pulls/7", "", trusted); code != http.StatusOK || body != `{"number":7}` {
		t.Fatalf("gateway: %d %s", code, body)
	}
	if code, body := get("/api/gateway/health", "", trusted); code != http.StatusOK || !strings.Contains(body, `"ok": true`) {
		t.Fatalf("health: %d %s", code, body)
	}
	// The agent route reaches the writer, which tries to read this one now.
	if code, body := get("/api/gateway/writer/agent/inspect?repo=o/r&pr=7", "", trusted); !strings.Contains(body, "has not been read yet") {
		t.Fatalf("agent route: %d %s", code, body)
	}
	// Another machine with the token manages the same settings.
	if code, body := get("/api/gateway/writer/repos", "", trusted); code != http.StatusOK || !strings.Contains(body, `"repo":"o/r"`) {
		t.Fatalf("settings from another machine: %d %s", code, body)
	}
	if code, _ := get("/api/gateway/writer/repos", "", map[string]string{"X-CRQ-Client": "1"}); code != http.StatusUnauthorized {
		t.Fatalf("settings without the token: %d", code)
	}
	// The settings file turns webhooks on, and only signed ones count.
	if resp, err := http.Post("http://"+listen.Addr().String()+"/webhook", "application/json", strings.NewReader("{}")); err != nil || resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an unsigned webhook: %v %v", resp, err)
	}
	// No page may offer the writer's control operations.
	if code, _ := get("/api/policy", "", nil); code == http.StatusOK {
		t.Fatal("the dashboard serves control operations")
	}
	seen := func() bool {
		return slices.ContainsFunc(client.Requests(0).Rows, func(r gh.RequestRow) bool { return r.Caller == "v3-discovery" })
	}
	for i := 0; !seen() && i < 200; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !seen() || direct.Load() == 0 {
		t.Fatalf("the writer never looked at GitHub: %+v", client.Requests(0).Rows)
	}

	// A journal has one writer. The loser gives its address back.
	second, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := serve(ctx, cfg, client, second, nil, dir, opts); err == nil {
		t.Fatal("two writers share a journal")
	}
	if again, err := net.Listen("tcp", second.Addr().String()); err != nil {
		t.Fatalf("the address is still taken: %v", err)
	} else {
		again.Close()
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
	// Both locks are free again, so a restart can take over.
	again, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}
