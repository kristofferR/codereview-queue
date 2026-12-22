package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

type testMergeGateway struct {
	recordingGateway
	g *gh.GitHub
}

func (g *testMergeGateway) MergeOnce(ctx context.Context, op gh.MergeOperation) (gh.MergeReceipt, error) {
	return g.g.ForwardMergeOnce(ctx, op)
}

const mergeUUID = "630b9d5e-3f2a-4f7e-8b0c-2d5f9a8c1e42"

func mergeOp() gh.MergeOperation {
	return gh.MergeOperation{Repo: "o/r", PR: 7, Head: strings.Repeat("a", 40), Base: "main", Method: "squash"}
}

// bothPaths runs a test through the gateway and in the process that owns the
// GitHub credential itself.
func bothPaths(t *testing.T, test func(t *testing.T, hop bool)) {
	t.Run("gateway", func(t *testing.T) { test(t, true) })
	t.Run("direct", func(t *testing.T) { test(t, false) })
}

// mergeFixture is a clean pull request. edit changes what GitHub shows, and
// reply is GitHub's answer to the merge itself.
func mergeFixture(t *testing.T, hop bool, edit func(repo, pull map[string]any), reply http.HandlerFunc) (*gh.GitHub, *atomic.Int32) {
	t.Helper()
	var writes atomic.Int32
	op := mergeOp()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			pull := map[string]any{"number": 7, "state": "OPEN", "isDraft": false, "headRefOid": op.Head, "baseRefName": "main",
				"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": nil, "stack": nil,
				"headRepository": map[string]any{"nameWithOwner": "O/R"}}
			repo := map[string]any{"nameWithOwner": "O/R", "isArchived": false, "defaultBranchRef": map[string]any{"name": "main"},
				"mergeCommitAllowed": false, "squashMergeAllowed": true, "rebaseMergeAllowed": false, "pullRequest": pull}
			if edit != nil {
				edit(repo, pull)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repo}})
			return
		}
		writes.Add(1)
		var body map[string]any
		if r.Method != http.MethodPut || r.URL.Path != "/repos/o/r/pulls/7/merge-async" || r.Header.Get("Authorization") != "Bearer test-token" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 4 || body["sha"] != op.Head || body["merge_method"] != "squash" ||
			body["merge_action"] != "direct_merge" || body["bypass_rules"] != false {
			t.Errorf("merge is not bound to the reviewed commit and GitHub's rules: %s %s %v", r.Method, r.URL, body)
		}
		reply(w, r)
	}))
	t.Cleanup(upstream.Close)
	client := gh.NewTestClient(upstream.URL, upstream.Client())
	if hop {
		client = commentClient(t, Options{GitHub: &testMergeGateway{g: client}}, "test")
	}
	return client, &writes
}

func acceptMerge(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"status":"pending","details":{"message":"Merge request enqueued.","uuid":"` + mergeUUID + `"}}`))
}

func TestMergeGatewaySendsTheExactCommitOnce(t *testing.T) {
	bothPaths(t, testMergeGatewaySendsTheExactCommitOnce)
}

func testMergeGatewaySendsTheExactCommitOnce(t *testing.T, hop bool) {
	client, writes := mergeFixture(t, hop, nil, acceptMerge)
	if err := client.CheckMergeGateway(t.Context()); err != nil {
		t.Fatal(err)
	}
	receipt, err := client.MergeOnce(t.Context(), mergeOp())
	if err != nil || receipt.Request != mergeUUID || writes.Load() != 1 {
		t.Fatalf("receipt %+v, writes %d, err %v", receipt, writes.Load(), err)
	}
}

// GitHub names the merge already pending. A direct merge of this commit is the
// one we want, whoever asked. Another commit or a merge queue is not.
func TestMergeGatewayAdoptsThePendingMergeOfTheSameCommit(t *testing.T) {
	bothPaths(t, testMergeGatewayAdoptsThePendingMergeOfTheSameCommit)
}

func testMergeGatewayAdoptsThePendingMergeOfTheSameCommit(t *testing.T, hop bool) {
	for _, tc := range []struct{ head, action, want string }{
		{mergeOp().Head, "direct_merge", mergeUUID},
		{strings.Repeat("b", 40), "direct_merge", ""},
		{mergeOp().Head, "default", ""},
		{mergeOp().Head, "merge_queue", ""},
	} {
		client, writes := mergeFixture(t, hop, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "pending", "details": map[string]string{
				"uuid": mergeUUID, "expected_head_sha": tc.head, "merge_action": tc.action}})
		})
		receipt, err := client.MergeOnce(t.Context(), mergeOp())
		if _, refused := err.(*gh.MergeRefusal); receipt.Request != tc.want || refused != (tc.want == "") || writes.Load() != 1 {
			t.Fatalf("%s at %s: %+v, %v", tc.action, tc.head, receipt, err)
		}
	}
}

func TestMergeGatewayRechecksGitHubFirst(t *testing.T) {
	bothPaths(t, testMergeGatewayRechecksGitHubFirst)
}

func testMergeGatewayRechecksGitHubFirst(t *testing.T, hop bool) {
	for name, edit := range map[string]func(repo, pull map[string]any){
		"new head":          func(_, p map[string]any) { p["headRefOid"] = strings.Repeat("b", 40) },
		"draft":             func(_, p map[string]any) { p["isDraft"] = true },
		"closed":            func(_, p map[string]any) { p["state"] = "CLOSED" },
		"retargeted":        func(_, p map[string]any) { p["baseRefName"] = "release" },
		"default renamed":   func(r, _ map[string]any) { r["defaultBranchRef"] = map[string]any{"name": "trunk"} },
		"fork":              func(_, p map[string]any) { p["headRepository"] = map[string]any{"nameWithOwner": "x/r"} },
		"stack":             func(_, p map[string]any) { p["stack"] = map[string]any{"number": 3} },
		"unknown stack":     func(_, p map[string]any) { delete(p, "stack") },
		"unknown review":    func(_, p map[string]any) { delete(p, "reviewDecision") },
		"approval missing":  func(_, p map[string]any) { p["reviewDecision"] = "REVIEW_REQUIRED" },
		"protected":         func(_, p map[string]any) { p["mergeStateStatus"] = "BLOCKED" },
		"failing check":     func(_, p map[string]any) { p["mergeStateStatus"] = "UNSTABLE" },
		"not computed":      func(_, p map[string]any) { p["mergeable"] = "UNKNOWN" },
		"archived":          func(r, _ map[string]any) { r["isArchived"] = true },
		"method disallowed": func(r, _ map[string]any) { r["squashMergeAllowed"] = false },
	} {
		t.Run(name, func(t *testing.T) {
			client, writes := mergeFixture(t, hop, edit, acceptMerge)
			_, err := client.MergeOnce(t.Context(), mergeOp())
			if refusal, ok := err.(*gh.MergeRefusal); !ok || refusal.Reason == "" || writes.Load() != 0 {
				t.Fatalf("writes %d, err %v", writes.Load(), err)
			}
		})
	}
}

func TestMergeGatewaySeparatesRefusalFromDoubt(t *testing.T) {
	bothPaths(t, testMergeGatewaySeparatesRefusalFromDoubt)
}

func testMergeGatewaySeparatesRefusalFromDoubt(t *testing.T, hop bool) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		refused bool
	}{
		"not mergeable": {400, `{"status":"failed"}`, true}, "forbidden": {403, "private", true}, "missing": {404, "", true},
		"not allowed": {405, "private", true}, "already pending": {409, "{}", true}, "invalid": {422, "", true}, "throttled": {429, "", true},
		"already merged": {200, `{"status":"merged"}`, false}, "server error": {502, "private", false}, "redirect": {307, "", false},
		"no request id": {202, `{"status":"pending"}`, false}, "lost": {0, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			client, writes := mergeFixture(t, hop, nil, func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				if tc.status == 429 {
					w.Header().Set("Retry-After", "60")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			receipt, err := client.MergeOnce(t.Context(), mergeOp())
			refusal, refused := err.(*gh.MergeRefusal)
			if receipt != (gh.MergeReceipt{}) || writes.Load() != 1 || refused != tc.refused || !refused && !errors.Is(err, gh.ErrMergeUnconfirmed) ||
				strings.Contains(err.Error(), "private") || tc.status == 429 && !refusal.RetryAt.After(time.Now()) {
				t.Fatalf("receipt %+v, writes %d, err %v", receipt, writes.Load(), err)
			}
		})
	}
}

func TestMergeGatewayOnlyServesTheWriter(t *testing.T) {
	good, _ := json.Marshal(mergeOp())
	for name, tc := range map[string]struct {
		opts   Options
		token  string
		header string
		body   string
	}{
		"no token":  {opts: Options{}, token: "test", body: string(good)},
		"wrong":     {opts: Options{Token: "test"}, token: "other", body: string(good)},
		"read only": {opts: Options{Token: "test", ReadOnly: true}, token: "test", body: string(good)},
		"browser":   {opts: Options{Token: "test"}, token: "test", header: "Origin", body: string(good)},
		"extra":     {opts: Options{Token: "test"}, token: "test", body: strings.TrimSuffix(string(good), "}") + `,"bypass_rules":true}`},
		"repeated":  {opts: Options{Token: "test"}, token: "test", body: strings.TrimSuffix(string(good), "}") + `,"pr":8}`},
		"no commit": {opts: Options{Token: "test"}, token: "test", body: `{"repo":"o/r","pr":7,"head":"","base":"main","method":"squash"}`},
	} {
		t.Run(name, func(t *testing.T) {
			tc.opts.GitHub, tc.opts.Addr = &testMergeGateway{}, "127.0.0.1:7777" // a nil client panics if reached
			r := httptest.NewRequest(http.MethodPost, "/api/gateway/merge", strings.NewReader(tc.body))
			r.Host, r.RemoteAddr = "127.0.0.1:7777", "127.0.0.1:9999"
			r.Header.Set("X-CRQ-Client", "1")
			r.Header.Set("Authorization", "Bearer "+tc.token)
			if tc.header != "" {
				r.Header.Set(tc.header, "https://example.com")
			}
			w := httptest.NewRecorder()
			New(tc.opts).Handler().ServeHTTP(w, r)
			if w.Code != http.StatusConflict || w.Header().Get("X-CRQ-Merge-Outcome") != "refused" {
				t.Fatalf("status %d, %s", w.Code, w.Body)
			}
		})
	}
}
