package autofix

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Run the installed CLI against a synthetic endpoint inside its own network
// namespace. No account, production checkout or external listener is used.
func TestCodexOfflineAdapter(t *testing.T) {
	if os.Getenv("CRQ_V3_TEST_CODEX_SANDBOX") != "1" {
		t.Skip("optional test of the installed Linux CLI")
	}
	ctx, stop := context.WithTimeout(t.Context(), 40*time.Second)
	defer stop()
	if err := checkCodexSandbox(ctx); err != nil {
		t.Fatal(err)
	}
	schema := filepath.Join(t.TempDir(), "schema.json")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{editSchema, reviewSchema} {
		if err := os.WriteFile(schema, []byte(spec), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := codexCommand(ctx, "", schema, false)
		cmd.Args = append(cmd.Args[:len(cmd.Args)-2], "--ro-bind", bin, "/fixture", "--", "/fixture", "-test.run=^TestCodexLoopbackOnly$")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated test: %s: %v", out, err)
		}
	}
}

func TestCodexLoopbackOnly(t *testing.T) {
	if os.Args[0] != "/fixture" {
		t.Skip("runs inside TestCodexOfflineAdapter")
	}
	ifs, err := net.Interfaces()
	if err != nil || len(ifs) != 1 || ifs[0].Flags&net.FlagLoopback == 0 || os.Getenv("CODEX_HOME") != "/private" {
		t.Fatal("refusing to run outside the offline fixture")
	}
	entries, err := os.ReadDir("/private")
	if err != nil || len(entries) != 0 {
		t.Fatal("expected an empty synthetic home")
	}
	if err := os.WriteFile("/private/canary", []byte("hidden-value"), 0600); err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile("/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	field, answer := "edits", `{"edits":[{"file":"test","before":"old","after":"new"}]}`
	if string(schema) == reviewSchema {
		field, answer = "reviewed", `{"result":"clean","reviewed":[1],"findings":[]}`
	}
	text, _ := json.Marshal(answer)
	var seen atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		in, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var request map[string]any
		if err != nil || json.Unmarshal(in, &request) != nil || !bytes.Contains(in, []byte("fixture-input")) ||
			!bytes.Contains(in, []byte("<special>:minimal</special>")) || bytes.Contains(in, []byte("hidden-value")) ||
			!bytes.Contains(in, []byte(field)) || r.Header.Get("Authorization") != "" || seen.Swap(true) {
			t.Error("unexpected request, authorization or permission context")
		}
		if tools, ok := request["tools"].([]any); request["tools"] != nil && (!ok || len(tools) != 0) {
			t.Error("the proposal runner offered tools to the model")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, line := range []string{
			`{"type":"response.created","response":{"id":"resp_1"}}`,
			fmt.Sprintf(`{"type":"response.output_item.done","item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":%s}]}}`, text),
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", line)
		}
	}))
	defer server.Close()
	args := codexArgs(Model{Provider: "codex", Name: "gpt-6.2-sol", Effort: "high"})
	args = slices.Insert(args, len(args)-1, "-c", `model_provider="fixture"`, "-c", fmt.Sprintf(`model_providers.fixture={name="local fixture",wire_api="responses",base_url="%s/v1"}`, server.URL))
	cmd := exec.CommandContext(t.Context(), "/usr/bin/codex", args...)
	cmd.Stdin = strings.NewReader("fixture-input")
	cmd.Stderr = os.Stderr
	data, err := runProposal(t.Context(), cmd, time.Now().Add(time.Minute))
	if string(schema) == reviewSchema {
		result, decodeErr := (ReviewInput{seen: [][]span{{{1, 1}}}}).result("local", data)
		if err != nil || !seen.Load() || decodeErr != nil || result.Result != "clean" {
			t.Fatal("CLI did not return the expected review", err, decodeErr)
		}
		return
	}
	var p Proposal
	if err != nil || !seen.Load() || p.decode(data) != nil || len(p.edits) != 1 || p.edits[0].After != "new" {
		t.Fatal("CLI did not return the expected proposal", err)
	}
}
