package gh

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const mergeUUID = "630b9d5e-3f2a-4f7e-8b0c-2d5f9a8c1e42"

func mergeOp() MergeOperation {
	return MergeOperation{Repo: "o/r", PR: 7, Head: strings.Repeat("a", 40), Base: "main", Method: "squash"}
}

// mergeFixture is a clean pull request. edit changes what GitHub shows, and
// reply is GitHub's answer to the merge itself.
func mergeFixture(t *testing.T, edit func(repo, pull map[string]any), reply http.HandlerFunc) (*GitHub, *atomic.Int32) {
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
	return NewTestClient(upstream.URL, upstream.Client()), &writes
}

func acceptMerge(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"status":"pending","details":{"message":"Merge request enqueued.","uuid":"` + mergeUUID + `"}}`))
}

func TestMergeSendsTheExactCommitOnce(t *testing.T) {
	client, writes := mergeFixture(t, nil, acceptMerge)
	receipt, err := client.MergeOnce(t.Context(), mergeOp())
	if err != nil || receipt.Request != mergeUUID || writes.Load() != 1 {
		t.Fatalf("receipt %+v, writes %d, err %v", receipt, writes.Load(), err)
	}
}

// GitHub names the merge already pending. A direct merge of this commit is the
// one we want, whoever asked. Another commit or a merge queue is not.
func TestMergeAdoptsThePendingMergeOfTheSameCommit(t *testing.T) {
	for _, tc := range []struct{ head, action, want string }{
		{mergeOp().Head, "direct_merge", mergeUUID},
		{strings.Repeat("b", 40), "direct_merge", ""},
		{mergeOp().Head, "default", ""},
		{mergeOp().Head, "merge_queue", ""},
	} {
		client, writes := mergeFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "pending", "details": map[string]string{
				"uuid": mergeUUID, "expected_head_sha": tc.head, "merge_action": tc.action}})
		})
		receipt, err := client.MergeOnce(t.Context(), mergeOp())
		if _, refused := err.(*MergeRefusal); receipt.Request != tc.want || refused != (tc.want == "") || writes.Load() != 1 {
			t.Fatalf("%s at %s: %+v, %v", tc.action, tc.head, receipt, err)
		}
	}
}

func TestMergeRechecksGitHubFirst(t *testing.T) {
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
			client, writes := mergeFixture(t, edit, acceptMerge)
			_, err := client.MergeOnce(t.Context(), mergeOp())
			if refusal, ok := err.(*MergeRefusal); !ok || refusal.Reason == "" || writes.Load() != 0 {
				t.Fatalf("writes %d, err %v", writes.Load(), err)
			}
		})
	}
}

func TestMergeSeparatesRefusalFromDoubt(t *testing.T) {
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
			client, writes := mergeFixture(t, nil, func(w http.ResponseWriter, _ *http.Request) {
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
			refusal, refused := err.(*MergeRefusal)
			if receipt != (MergeReceipt{}) || writes.Load() != 1 || refused != tc.refused || !refused && !errors.Is(err, ErrMergeUnconfirmed) ||
				strings.Contains(err.Error(), "private") || tc.status == 429 && !refusal.RetryAt.After(time.Now()) {
				t.Fatalf("receipt %+v, writes %d, err %v", receipt, writes.Load(), err)
			}
		})
	}
}
