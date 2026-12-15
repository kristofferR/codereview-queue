package v3

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSuggestedChecksReplay(t *testing.T) {
	ui := CheckSuggestion{CheckRef{"github-actions", "UI tests"}, []string{"web/", "bun.lock", "app/[slug]/page.tsx"}}
	api := CheckSuggestion{CheckRef{"ci", "API"}, []string{"api/"}}
	scope := Scope{Repo: "o/r", Label: "release"}
	until := base.Add(time.Hour)
	policy := Policy{Rules: []Rule{
		{ID: "web", Scope: scope, SuggestChecks: []CheckSuggestion{ui}, Expires: &until},
		{ID: "both", Scope: scope, SuggestChecks: []CheckSuggestion{api, ui}, Expires: &until},
	}}
	p := Pull{Target: Target{"o/r", 1, "head"}, Labels: []string{"Release"}, Merge: "fix",
		ChangedPaths: []string{"api-old/config", "web/view"},
		Checks:       []Check{{AppSlug: "other", Name: "UI tests", State: "pass"}, {AppSlug: "github-actions", Name: "UI tests", State: "fail", ID: "job"}}}
	var trace bytes.Buffer
	for _, e := range []Event{{Version: 13, At: base, Policy: &Policy{}}, {Version: 14, At: base.Add(time.Second), Policy: &policy},
		{Version: 14, At: base.Add(2 * time.Second), Pull: &p, Snapshot: true}} {
		if err := json.NewEncoder(&trace).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	data := trace.String()
	if _, err := Replay(strings.NewReader(strings.ReplaceAll(data, `"version":14`, `"version":13`))); err == nil {
		t.Fatal("old version admitted diff policy")
	}
	s, err := Replay(&trace)
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Why("o/r", 1, s.Now)
	want := SuggestedCheck{ui.CheckRef, "web", "fail", "path_match"}
	if err != nil || !slices.Equal(d.SuggestedChecks, []SuggestedCheck{want}) || d.Pull.ChangedPaths != nil || len(d.RetryChecks) > 0 {
		t.Fatal(d, err)
	}
	p.ChangedPaths = []string{"app/[slug]/page.tsx"}
	if len(policy.suggestChecks(p, base)) != 1 {
		t.Fatal("literal dynamic route")
	}
	p.ChangedPaths = []string{"bun.lock.bak", "web-other/view", "app/s/page.tsx"}
	if len(policy.suggestChecks(p, base)) != 0 {
		t.Fatal("prefix matched a sibling")
	}
	p.ChangedPaths = []string{"bun.lock"}
	if len(policy.suggestChecks(p, base)) != 1 || len(policy.suggestChecks(p, until)) != 0 {
		t.Fatal("exact path or expiry")
	}
	p.ChangedPaths = nil
	p.Checks = append(p.Checks, p.Checks[1])
	got := policy.suggestChecks(p, base)
	if len(got) != 2 || got[0].State != "multiple" || got[1].State != "not_seen" || got[1].Reason != "incomplete_diff" {
		t.Fatal(got)
	}
	p.ChangedPaths = []string{}
	entry, err := json.Marshal(p)
	if err != nil || !bytes.Contains(entry, []byte(`"changed_paths":[]`)) || len(policy.suggestChecks(p, base)) != 0 {
		t.Fatal("an empty diff is complete", err, string(entry))
	}
	for _, pattern := range []string{"", "/web", "./", "web//", "web/../api", "*.go", "web\\index"} {
		policy.Rules[0].SuggestChecks[0].Paths = []string{pattern}
		if policy.Validate() == nil {
			t.Errorf("accepted %q", pattern)
		}
	}
}
