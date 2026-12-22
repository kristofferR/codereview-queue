//go:build linux || darwin

package writer

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestAgentInspectionPolicyAndPendingWork(t *testing.T) {
	f := newAgentFixture(t, true)
	once := true
	rule := v3.Rule{ID: "campaign", OnePass: &once, Reviewers: map[string]v3.Selection{
		"codex": {Mode: "required", Once: true}, "greptile": {Mode: "required"}, "coderabbit": {Mode: "off"},
	}}
	if err := f.c.rule(rule.ID, &rule); err != nil {
		t.Fatal(err)
	}
	f.p.Prior = map[string]v3.Witness{"codex": {Head: "prior", Observed: time.Now().UTC()}}
	f.p.Merge, f.p.Reason = "wait", "waiting on CI"
	f.p.Checks = []v3.Check{{Name: "build", State: "pending", URL: "PRIVATE"}}
	f.seed(f.snapshot(""))
	cli(t, f.dir, "take", "greptile")
	before, err := f.c.current("o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	got := cli(t, f.dir, "why", "--agent")
	if status := cli(t, f.dir, "status", "--agent", "O/R", "1"); status != got {
		t.Fatalf("status and inferred why differ: %s / %s", status, got)
	}
	var v agentInspection
	if err := json.Unmarshal([]byte(got), &v); err != nil || !v.Enabled || v.Action != before.Action || v.Reason != before.Reason ||
		!v.CheckedAt.Equal(before.PullUpdatedAt) || v.Merge != "wait" || v.PendingChecks != 1 ||
		v.Head != f.p.Head || !v.OnePass || v.OnePassRule != "campaign" || v.Disabled["coderabbit"] != "campaign" ||
		len(v.Reviewers) != 2 || v.Reviewers[0].AnsweredHead != "prior" || !v.Reviewers[0].Once ||
		v.Reviewers[0].Rule != "campaign" || v.Reviewers[0].Status != "answered_once" ||
		!slices.Equal(v.Pending, []string{"greptile"}) || len(v.PendingReviews) != 1 || v.PendingReviews[0].Reviewer != "greptile" ||
		strings.Contains(got, "PRIVATE") || strings.Contains(got, `"handoff"`) {
		t.Fatalf("inspection: %s (%v)", got, err)
	}
	line := cli(t, f.dir, "status", "--agent", "o/r", "1", "--line")
	if strings.Contains(line, "\n") || !strings.Contains(line, "pending greptile") ||
		!strings.Contains(line, v.CheckedAt.Format(time.RFC3339Nano)) || !strings.Contains(line, v.Head) {
		t.Fatal(line)
	}
	after, _ := f.c.current("o/r", 1)
	if after.Sequence != before.Sequence || f.reads.Load() != 0 {
		t.Fatal("inspection changed the journal or triggered a refresh")
	}
}

func TestAgentInspectionClosedPR(t *testing.T) {
	f := newAgentFixture(t, true)
	cli(t, f.dir, "rule", "set", "later", "o/r", "--require", "greptile", "--stage", "1")
	f.seed(f.snapshot(""))
	cli(t, f.dir, "take", "codex")
	f.p.Closed, f.p.Merge = true, "wait"
	f.seed(f.snapshot(""))
	for _, outstanding := range []int{1, 0} {
		raw := cli(t, f.dir, "why", "--agent", "o/r", "1")
		var got agentInspection
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Action != "closed" || len(got.Pending) != 0 ||
			len(got.PendingReviews) != outstanding || got.MergeReason != "" {
			t.Fatalf("closed PR should only report actual reviews in progress: %s (%v)", raw, err)
		}
		if len(got.Reviewers) != 2 || got.Reviewers[1].Status != "closed" || got.Reviewers[1].Reason != "" ||
			outstanding == 1 && got.Reviewers[0].Status != "requested" ||
			outstanding == 0 && got.Reviewers[0].Status != "clean" {
			t.Fatalf("misleading closed-PR scheduling state: %+v", got.Reviewers)
		}
		line := cli(t, f.dir, "status", "--agent", "o/r", "1", "--line")
		if strings.Contains(line, "pending codex") || strings.Contains(line, "merge wait") ||
			strings.Contains(line, "outstanding reviews 1") != (outstanding == 1) {
			t.Fatal(line)
		}
		if outstanding == 1 {
			f.seed(f.snapshot("clean"))
		}
	}
}

func TestAgentInspectionWithoutOwnership(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.findings("PRIVATE", "one"))
	f.report("fix", "next")
	before, _ := f.c.current("o/r", 1)
	reads := f.reads.Load()
	got := cli(t, f.dir, "why", "--agent", "o/r", "1")
	var v agentInspection
	if err := json.Unmarshal([]byte(got), &v); err != nil || v.Action != "wait" || v.OpenFindings != 1 || v.Work == nil ||
		v.Work.Runner != "manual" || v.Work.Next != before.Work.Next || v.Sequence != before.Sequence || f.reads.Load() != reads ||
		strings.Contains(got, "PRIVATE") || strings.Contains(got, "receipt") || strings.Contains(got, "Check this condition") {
		t.Fatalf("inspection resumed a claim or exposed private feedback: %s (%v)", got, err)
	}
	f.reject("needs REPO PR", "status", "--agent", "--line")
	f.reject("unknown", "why", "--agent", "o/r", "1", "--receipt", "2")
	t.Setenv("CRQ_V3_ROUTE_REPO", "another/repo")
	f.reject("agent target changed", "why", "--agent")
}

func TestAgentInspectionMovedStackParent(t *testing.T) {
	f := newAgentFixture(t, true)
	parent := f.p
	parent.PR, parent.Branch, parent.Stack, parent.StackBase = 2, "parent", "7", "main"
	parent.Head = strings.Repeat("b", 40)
	f.p.Stack, f.p.StackBase, f.p.BaseBranch = parent.Stack, parent.StackBase, parent.Branch
	f.p.RecordedBase, f.p.BaseHead, f.p.Behind, f.p.Merge = f.p.BaseHead, parent.Head, true, "fix"
	f.seed(v3.Event{Pull: &parent, Snapshot: true})
	f.seed(f.snapshot(""))
	var v agentInspection
	got := cli(t, f.dir, "why", "--agent", "o/r", "1")
	if err := json.Unmarshal([]byte(got), &v); err != nil || v.Action != "fix" || v.Unverified ||
		v.RestackOnto == nil || *v.RestackOnto != parent.Target || v.RecordedBase != f.p.RecordedBase {
		t.Fatalf("stack parent missing: %s %v", got, err)
	}
	onto := parent.Key() + "@" + parent.Head
	if line := cli(t, f.dir, "status", "--agent", "o/r", "1", "--line"); !strings.Contains(line, onto) {
		t.Fatal(line)
	}
	if r := f.report("", "feedback"); len(r.Findings) != 1 || r.Findings[0].Kind != "branch_behind" || !strings.Contains(r.Findings[0].Title, onto) {
		t.Fatal(r.Findings)
	}
	top := f.p
	top.PR, top.Branch, top.Head = 3, "top", strings.Repeat("c", 40)
	top.BaseBranch, top.BaseHead = f.p.Branch, f.p.Head
	f.seed(v3.Event{Pull: &top, Snapshot: true})
	d, err := f.c.current("o/r", top.PR)
	if err != nil || !d.Unverified || d.Action != "wait" || d.RestackOnto != nil || !strings.Contains(d.Reason, f.p.Key()) {
		t.Fatalf("descendant did not wait for the first outdated layer: %+v %v", d, err)
	}
	if r := (agentView{Decision: d}).feedback(); r.Status != "waiting" || len(r.Findings) != 0 {
		t.Errorf("asked to restack a later layer first: %+v", r.Findings)
	}
	top.Checks = []v3.Check{{Name: "test", State: "fail"}}
	f.seed(v3.Event{Pull: &top, Snapshot: true})
	d, err = f.c.current("o/r", top.PR)
	if err != nil {
		t.Fatal(err)
	}
	if r := (agentView{Decision: d}).feedback(); r.Status != "waiting" || len(r.Findings) != 1 || r.Findings[0].Kind != "ci_check" {
		t.Errorf("failed CI on a waiting layer: %s %+v", r.Status, r.Findings)
	}
	top.BaseHead = strings.Repeat("d", 40) // the parent has just been restacked
	f.seed(v3.Event{Pull: &top, Snapshot: true})
	if d, err := f.c.current("o/r", top.PR); err != nil || d.Action != "wait" ||
		!strings.Contains(d.Reason, "refresh") || !strings.Contains(d.Reason, f.p.Key()) {
		t.Errorf("relied on superseded parent: %q %v", d.Reason, err)
	}
	cli(t, f.dir, "hold", parent.Repo, "2", parent.Head, "--reason", "PRIVATE hold reason")
	if d, _ := f.c.current("o/r", top.PR); strings.Contains(d.Reason, "on hold") {
		t.Fatal("trusted a stale parent relationship", d.Reason)
	}
	top.BaseHead = f.p.Head
	f.seed(v3.Event{Pull: &top, Snapshot: true})
	got = cli(t, f.dir, "why", "--agent", "o/r", "3")
	var held agentInspection
	if err := json.Unmarshal([]byte(got), &held); err != nil || held.Action != "wait" || !held.Unverified ||
		!strings.Contains(held.Reason, parent.Key()+" is on hold") || strings.Contains(got, "PRIVATE") || held.DecisionPacket != nil {
		t.Fatalf("expected held ancestor with no private reason or duplicate ruling: %s %v", got, err)
	}
}

func TestAgentInspectionOmitsPrivateReasons(t *testing.T) {
	f := newAgentFixture(t, true)
	cli(t, f.dir, "rule", "set", "web", "o/r", "--suggest-check", "github-actions:PRIVATE", "--paths", "web/")
	f.p.Merge, f.p.Reason = "fix", "unresolved thread at https://example.invalid/PRIVATE"
	f.p.Threads = map[string]bool{"thread:one": false, "thread:two": true}
	f.seed(f.snapshot("clean"))
	check := func(expected string) {
		t.Helper()
		for _, out := range []string{cli(t, f.dir, "why", "--agent", "o/r", "1"), cli(t, f.dir, "status", "--agent", "o/r", "1", "--line")} {
			if strings.Contains(out, "PRIVATE") || !strings.Contains(out, expected) {
				t.Errorf("unexpected inspection output %q", out)
			}
		}
	}
	check("unresolved review threads (1)")
	f.p.Merge, f.p.Reason, f.p.ReviewBlocked = "blocked", "changes requested by PRIVATE", true
	f.p.Threads = nil
	f.p.Checks = []v3.Check{{Name: "PRIVATE", State: "fail"}}
	f.seed(f.snapshot("clean"))
	check("blocked by review or branch protection")
	cli(t, f.dir, "hold", "o/r", "1", f.p.Head, "--reason", "PRIVATE operator note")
	check("on hold")
	var v agentInspection
	if err := json.Unmarshal([]byte(cli(t, f.dir, "why", "--agent", "o/r", "1")), &v); err != nil ||
		v.DecisionPacket == nil || v.DecisionPacket.Kind != "hold" || len(v.AdvisoryLabels) != 1 {
		t.Fatal("missing guidance for the hold", v, err)
	}
	f.p.Stack, f.p.BaseBranch = "2", "missing"
	f.seed(f.snapshot("clean"))
	if current, err := f.c.current("o/r", 1); err != nil || !current.Unverified || !strings.Contains(current.Reason, "PRIVATE") {
		t.Fatalf("expected a held job with an unverified parent, got %+v %v", current, err)
	}
	check("on hold")
}

func TestAgentInspectionRejectsUnexpectedReplies(t *testing.T) {
	t.Setenv("CRQ_V3_ROUTE_REPO", "")
	for _, body := range []string{
		`{"pull":{"repo":"o/r","pr":1},"action":"done","fix_evidence":[{"body":"PRIVATE"}]}`,
		`{"repo":"o/other","pr":1,"action":"done","checked_at":"2026-12-10T12:30:00Z"}`,
	} {
		tr := testTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != "GET" || req.URL.RequestURI() != "/api/agent/inspect?pr=1&repo=o%2Fr" {
				t.Fatalf("unexpected inspection request: %s", req.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		var out strings.Builder
		if err := inspectAgentCommand(t.Context(), tr, "why", []string{"--agent", "o/r", "1"}, &out); err == nil || out.Len() != 0 {
			t.Fatalf("accepted unexpected writer reply: %s", out.String())
		}
	}
}
