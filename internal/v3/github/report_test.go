package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

var reportTarget = v3.Target{Repo: "org/app", PR: 7, Head: head}

type reportFake struct {
	pages                []fields
	writes               []gh.ReportOperation
	reply                gh.ReportReceipt
	writeErr, gatewayErr error
	job                  gh.ActionsJob
	run                  gh.ActionsRun
	lookups              int
}

func reportPage(nodes ...fields) fields {
	return fields{
		"viewer": fields{"login": "owner"},
		"repository": fields{
			"nameWithOwner": "Org/App", "isArchived": false, "viewerPermission": "ADMIN",
			"pullRequest": fields{
				"number": 7, "headRefOid": head, "state": "OPEN", "isDraft": false, "updatedAt": at, "comments": connectionOf(nodes...),
			},
		},
	}
}

func issue(id int64, login, kind, body string) fields {
	return fields{"fullDatabaseId": fmt.Sprint(id), "author": fields{"login": login, "__typename": kind},
		"body": body, "isMinimized": false, "viewerDidAuthor": login == "owner"}
}

func (f *reportFake) GraphQL(_ context.Context, query string, vars map[string]any, out any) error {
	if query != reportQuery || strings.Contains(query, "reviewThreads") || vars["owner"] != "org" || vars["name"] != "app" || vars["number"] != 7 {
		return errors.New("unexpected report query")
	}
	index := 0
	if vars["Comments"] == "next" {
		index = 1
	}
	if len(f.pages) <= index {
		return errors.New("missing page")
	}
	data, err := json.Marshal(f.pages[index])
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (f *reportFake) CheckReportGateway(context.Context) error { return f.gatewayErr }

func (f *reportFake) ApplyReportOnce(_ context.Context, op gh.ReportOperation) (gh.ReportReceipt, error) {
	f.writes = append(f.writes, op)
	return f.reply, f.writeErr
}

func (f *reportFake) ResolveReportCheck(_ context.Context, repo, sha, id, name string) (gh.ActionsJob, gh.ActionsRun, error) {
	f.lookups++
	if repo != "org/app" || sha != head || id != "check-node" || name != "Lint" {
		return gh.ActionsJob{}, gh.ActionsRun{}, errors.New("unexpected check")
	}
	return f.job, f.run, nil
}
func (f *reportFake) GetActionsRun(_ context.Context, repo string, id int64) (gh.ActionsRun, error) {
	if repo != "org/app" || id != 63 {
		return gh.ActionsRun{}, errors.New("unexpected run")
	}
	return f.run, nil
}
func (f *reportFake) FindAttemptJob(_ context.Context, repo, sha string, id int64, attempt int, name string) (gh.ActionsJob, error) {
	if repo != "org/app" || sha != head || id != 63 || attempt != 3 || name != "Lint" {
		return gh.ActionsJob{}, errors.New("unexpected attempt")
	}
	return f.job, nil
}

func TestReportSnapshotRequiresCompleteStableIssueComments(t *testing.T) {
	first, last := reportPage(issue(12, "reviewer", "Bot", "Evidence")), reportPage(issue(5423123456, "owner", "User", "Note"))
	pr := func(p fields) fields { return p["repository"].(fields)["pullRequest"].(fields) }
	page := func(p fields) fields { return pr(p)["comments"].(fields) }
	page(first)["totalCount"], page(last)["totalCount"] = 2, 2
	page(first)["pageInfo"] = fields{"hasNextPage": true, "endCursor": "next"}
	maps.Copy(pr(first), fields{"baseRefName": "main", "changedFiles": 1, "additions": 4, "deletions": 2,
		"files":   fields{"nodes": []fields{{"path": "a.go", "changeType": "MODIFIED", "additions": 4, "deletions": 2}}},
		"commits": fields{"totalCount": 9, "nodes": []fields{{"commit": fields{"oid": head, "messageHeadline": "fix: a"}}}}})
	c := &reportFake{pages: []fields{first, last}}
	live, err := ReadReport(t.Context(), c, reportTarget)
	want := &report.Change{Base: "main", Files: 1, Additions: 4, Deletions: 2, Commits: 9,
		Paths: []report.File{{Path: "a.go", Kind: "MODIFIED", Additions: 4, Deletions: 2}}, Latest: []report.Commit{{Head: head, Title: "fix: a"}}}
	if !reflect.DeepEqual(live.Change, want) {
		t.Fatalf("incorrect change summary: %+v", live.Change)
	}
	if err != nil || !live.Complete || !live.Verified || len(live.Comments) != 2 || !live.Comments[0].Bot ||
		live.Comments[0].Author != "reviewer[bot]" || live.Comments[1].ID != 5423123456 || !live.Comments[1].Owner {
		t.Fatalf("incorrect viewer, pagination or author: %+v %v", live, err)
	}
	for name, mutate := range map[string]func(fields){
		"viewer":           func(p fields) { p["viewer"] = fields{"login": "other"} },
		"permission":       func(p fields) { p["repository"].(fields)["viewerPermission"] = "WRITE" },
		"archived unknown": func(p fields) { delete(p["repository"].(fields), "isArchived") },
		"head":             func(p fields) { pr(p)["headRefOid"] = strings.Repeat("a", 40) },
		"metadata":         func(p fields) { pr(p)["updatedAt"] = at.Add(time.Second) },
		"partial":          func(p fields) { page(p)["totalCount"] = 3 },
		"duplicate":        func(p fields) { page(p)["nodes"] = []fields{issue(12, "owner", "User", "Note")} },
		"unverified owner": func(p fields) { page(p)["nodes"].([]fields)[0]["viewerDidAuthor"] = false },
	} {
		t.Run(name, func(t *testing.T) {
			bad := reportPage(issue(32, "owner", "User", "Note"))
			page(bad)["totalCount"] = 2
			mutate(bad)
			c.pages[1] = bad
			if _, err := ReadReport(t.Context(), c, reportTarget); err == nil {
				t.Fatal("accepted inconsistent issue comments")
			}
		})
	}
}

func reportPreview(t *testing.T, s *v3.State, c *reportFake, now time.Time) []report.Action {
	t.Helper()
	live, err := ReadReport(t.Context(), c, reportTarget)
	if err != nil {
		t.Fatal(err)
	}
	p, err := report.Plan(s, live, now)
	if err != nil {
		t.Fatal(err)
	}
	actions, err := PreviewReport(t.Context(), c, live, p)
	if err != nil {
		t.Fatal(err)
	}
	return actions
}

func TestReportCreateAndUpdateRequireStableApprovalAndReadOnlyRecovery(t *testing.T) {
	s := queueFor(t, "audit")
	if _, err := s.Apply(v3.Event{At: at, Pull: &v3.Pull{Target: reportTarget, Merge: "ready"}}); err != nil {
		t.Fatal(err)
	}
	c := &reportFake{pages: []fields{reportPage()}}
	first := reportPreview(t, s, c, at)[0]
	later := reportPreview(t, s, c, at.Add(29*time.Minute))[0]
	if first.Kind != report.Create || first.Digest == "" || first != later || !strings.HasPrefix(first.Body, "<!-- crq:v3:summary ") {
		t.Fatal("digest changed with an unchanged decision")
	}
	if expired := reportPreview(t, s, c, at.Add(31*time.Minute))[0]; expired.Digest == first.Digest {
		t.Fatal("deadline passed without invalidating the old approval")
	}
	offline := report.Snapshot{Target: reportTarget, Complete: true, Actor: "owner"}
	plan, err := report.Plan(s, offline, at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PreviewReport(t.Context(), c, offline, plan); err == nil {
		t.Fatal("offline plan admitted to the operational path")
	}
	approve := func() error { return nil }
	tampered := first
	tampered.Actor = "different"
	if r, _ := ApplyReport(t.Context(), c, tampered, approve); r.Status != report.Blocked {
		t.Fatal("changed action executed")
	}
	if r, _ := ApplyReport(t.Context(), c, first, func() error { return errors.New("stale") }); r.Status != report.Blocked {
		t.Fatal("stale reservation executed")
	}
	if r, _ := ApplyReport(t.Context(), c, first, nil); r.Status != report.Blocked {
		t.Fatal("approval skipped")
	}
	c.gatewayErr = errors.New("offline")
	if r, _ := ApplyReport(t.Context(), c, first, approve); r.Status != report.Blocked || len(c.writes) != 0 {
		t.Fatal("offline gateway sent a write")
	}
	c.gatewayErr = nil
	c.writeErr = errors.New("reply lost")
	if r, _ := ApplyReport(t.Context(), c, first, approve); r.Status != report.Uncertain || len(c.writes) != 1 || c.writes[0].SummaryBody != first.Body {
		t.Fatal("lost response retried or released")
	}
	pending := first.Receipt()
	if pending.Body != "" || !pending.ValidReceipt() {
		t.Fatal("unsafe receipt")
	}
	mutated := pending
	mutated.BodyDigest = report.BodyDigest("different")
	if r, err := ConfirmReport(t.Context(), c, mutated); err == nil || r.Status != report.Uncertain {
		t.Fatal("changed receipt accepted")
	}
	if r, _ := ConfirmReport(t.Context(), c, pending); r.Status != report.Absent {
		t.Fatal("absence treated as an outcome")
	}
	spoof := issue(88, "other", "User", first.Body)
	c.pages = []fields{reportPage(spoof)}
	if r, _ := ConfirmReport(t.Context(), c, pending); r.Status != report.Absent {
		t.Fatal("another user's comment adopted")
	}
	mine := issue(89, "owner", "User", first.Body)
	c.pages = []fields{reportPage(spoof, mine)}
	if r, err := ConfirmReport(t.Context(), c, pending); err != nil || r.Status != report.Confirmed || r.SummaryID != 89 || len(c.writes) != 1 {
		t.Fatalf("create not recovered: %+v %v", r, err)
	}
	if actions := reportPreview(t, s, c, at); len(actions) != 0 {
		t.Fatal("proposed duplicate create")
	}
	review := v3.Review{Request: v3.Request{Target: reportTarget, Reviewer: "audit"}, Result: "clean", Body: "@somebot review"}
	if _, err := s.Apply(v3.Event{At: at, Review: &review}); err != nil {
		t.Fatal(err)
	}
	update := reportPreview(t, s, c, at)[0]
	if update.Kind != report.Update || update.SummaryID != 89 || update.PreviousBody != first.Body || update.Digest == first.Digest || strings.Contains(update.Body, "@somebot") {
		t.Fatal("wrong summary update")
	}
	c.writeErr = nil
	c.reply = gh.ReportReceipt{Actor: "owner", Action: "update", SummaryID: 89}
	if r, err := ApplyReport(t.Context(), c, update, approve); err != nil || r.Status != report.Confirmed || len(c.writes) != 2 || c.writes[1].PreviousBody != first.Body {
		t.Fatalf("update failed: %+v %v", r, err)
	}
	if r, _ := ConfirmReport(t.Context(), c, update.Receipt()); r.Status != report.Absent {
		t.Fatal("old body adopted")
	}
	mine["body"] = update.Body + "edited"
	if r, _ := ConfirmReport(t.Context(), c, update.Receipt()); r.Status != report.Absent {
		t.Fatal("an edited summary confirmed the update")
	}
	page := c.pages
	c.pages = nil
	if r, _ := ConfirmReport(t.Context(), c, update.Receipt()); r.Status != report.Uncertain {
		t.Fatal("a failed read says nothing about the effect")
	}
	c.pages = page
	mine["body"] = update.Body
	if r, err := ConfirmReport(t.Context(), c, update.Receipt()); err != nil || r.Status != report.Confirmed || len(c.writes) != 2 {
		t.Fatalf("update not recovered: %+v %v", r, err)
	}
}

func TestReportCleanupRequiresPublishedEvidenceAndTypedBot(t *testing.T) {
	s := v3.New()
	record := func(e v3.Event) {
		t.Helper()
		e.At = at
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	record(v3.Event{Policy: &v3.Policy{
		Reviewers: map[string]v3.Reviewer{"old": {Login: "old[bot]", Cleanup: "delete"}, "current": {Login: "current[bot]", Cleanup: "minimize"}},
		Rules:     []v3.Rule{{ID: "base", Reviewers: map[string]v3.Selection{"current": {Mode: "required"}}}},
	}})
	prev := reportTarget
	prev.Head = strings.Repeat("c", 40)
	for _, r := range []v3.Review{
		{Request: v3.Request{Target: prev, Reviewer: "old"}, Result: "clean", Body: "@review #1", CommentID: 12},
		{Request: v3.Request{Target: reportTarget, Reviewer: "current"}, Result: "clean", Body: "Current text", CommentID: 11},
	} {
		record(v3.Event{Pull: &v3.Pull{Target: r.Target, Merge: "ready"}})
		record(v3.Event{Review: &r})
	}
	old, current := issue(12, "old", "Bot", "@review #1"), issue(11, "current", "Bot", "Current text")
	c := &reportFake{pages: []fields{reportPage(old, current)}}
	create := reportPreview(t, s, c, at)
	if len(create) != 1 || create[0].Kind != report.Create {
		t.Fatal("cleanup proposed before archive")
	}
	archive := issue(34, "owner", "User", create[0].Body)
	c.pages = []fields{reportPage(archive, old, current)}
	actions := reportPreview(t, s, c, at)
	if len(actions) != 2 || actions[0].Kind != report.Minimize || actions[1].Kind != report.Delete {
		t.Fatalf("expected stable cleanup: %+v", actions)
	}
	for _, a := range actions {
		if a.Body != create[0].Body || a.SummaryID != 34 || a.BotBody == "" || a.Receipt().BotBody != "" || a.Receipt().Body != "" {
			t.Fatal("invalid cleanup witnesses")
		}
		c.writeErr = &gh.CommentRefusal{Status: 409, Local: true}
		if r, _ := ApplyReport(t.Context(), c, a, func() error { return nil }); r.Status != report.Blocked {
			t.Fatal("definitive gateway refusal kept a reservation")
		}
		if r, _ := ConfirmReport(t.Context(), c, a.Receipt()); r.Status != report.Absent {
			t.Fatal("visible bot comment treated as cleaned up")
		}
	}
	current["isMinimized"] = true
	c.pages = []fields{reportPage(archive, current)}
	for _, a := range actions {
		if r, err := ConfirmReport(t.Context(), c, a.Receipt()); err != nil || r.Status != report.Confirmed || r.CommentID != a.CommentID || r.SummaryID != 34 {
			t.Fatalf("cleanup did not reconcile: %+v %v", r, err)
		}
	}
	if actions := reportPreview(t, s, c, at); len(actions) > 0 {
		t.Fatal("cleanup proposed twice")
	}
	current["body"] = "Changed after approval"
	if r, _ := ConfirmReport(t.Context(), c, actions[0].Receipt()); r.Status != report.Absent {
		t.Fatal("altered minimized comment adopted")
	}
	c.pages = []fields{reportPage(archive, issue(12, "old[bot]", "User", "@review #1"))}
	if actions := reportPreview(t, s, c, at); len(actions) > 0 {
		t.Fatal("login suffix alone permitted deletion")
	}
	archive["isMinimized"] = true
	if r, _ := ConfirmReport(t.Context(), c, actions[1].Receipt()); r.Status != report.Absent {
		t.Fatal("hidden archive accepted")
	}
}

func TestReportRerunRequiresExactFailedJobAndNextMatchingAttempt(t *testing.T) {
	s := queueFor(t, "audit")
	cfg := s.Policy
	cfg.Rules[0].Scope.Repo = reportTarget.Repo
	cfg.Rules[0].RetryChecks = []v3.CheckRef{{AppSlug: "github-actions", Name: "Lint"}, {AppSlug: "third-party", Name: "Lint"}}
	if _, err := s.Apply(v3.Event{At: at, Policy: &cfg}); err != nil {
		t.Fatal(err)
	}
	pull := v3.Pull{Target: reportTarget, Merge: "fix", Checks: []v3.Check{
		{Name: "Lint", AppSlug: "github-actions", ID: "check-node", State: "fail", URL: "https://example.invalid/jobs/99"},
		{Name: "Lint", AppSlug: "third-party", ID: "spoof", State: "fail"},
		{Name: "Other", AppSlug: "github-actions", ID: "unselected", State: "fail"},
	}}
	if _, err := s.Apply(v3.Event{At: at, Pull: &pull}); err != nil {
		t.Fatal(err)
	}
	c := &reportFake{
		pages: []fields{reportPage()},
		job:   gh.ActionsJob{ID: 42, HeadSHA: head, RunID: 63, RunAttempt: 2, Name: "Lint", Status: "completed", Conclusion: "failure"},
		run:   gh.ActionsRun{ID: 63, HeadSHA: head, RunAttempt: 2, Status: "completed", Conclusion: "failure"},
	}
	c.run.Repository.FullName = "Org/App"
	actions := reportPreview(t, s, c, at)
	if len(actions) != 2 || c.lookups != 1 || len(c.writes) > 0 {
		t.Fatalf("expected only one safe rerun: %+v", actions)
	}
	a := actions[1]
	if a.Kind != report.Rerun || a.Rule != "base" || a.CheckID != "check-node" || a.JobID != 42 || a.RunID != 63 || a.Attempt != 2 {
		t.Fatalf("wrong run witness: %+v", a)
	}
	approve := func() error { return nil }
	if r, _ := ApplyReport(t.Context(), c, a.Receipt(), approve); r.Status != report.Blocked || len(c.writes) != 0 {
		t.Fatal("durable reservation reusable as approval")
	}
	c.writeErr = &gh.CommentRefusal{Status: 503}
	if r, _ := ApplyReport(t.Context(), c, a, approve); r.Status != report.Uncertain || len(c.writes) != 1 || c.writes[0].JobID != 42 {
		t.Fatal("ambiguous response lost reservation")
	}
	if r, _ := ConfirmReport(t.Context(), c, a.Receipt()); r.Status != report.Uncertain {
		t.Fatal("original attempt counted as new")
	}
	live, err := ReadReport(t.Context(), c, reportTarget)
	if err != nil {
		t.Fatal(err)
	}
	p, err := report.Plan(s, live, at)
	if err != nil {
		t.Fatal(err)
	}
	for _, conclusion := range []string{"success", "cancelled"} {
		c.job.Conclusion = conclusion
		if options, err := PreviewReport(t.Context(), c, live, p); err != nil || len(options) != 1 || options[0].Kind != report.Create {
			t.Errorf("%s job should leave only the summary, got %d options, %v", conclusion, len(options), err)
		}
	}
	unavailable := v3.RetryCheck{Check: v3.Check{ID: "inaccessible", AppSlug: "github-actions", Name: "Other", State: "fail"}, Rule: "base"}
	p.RetryChecks = append([]v3.RetryCheck{unavailable}, p.RetryChecks...)
	c.job.Conclusion = "failure"
	if options, err := PreviewReport(t.Context(), c, live, p); err != nil || len(options) != 2 || options[1].CheckID != "check-node" {
		t.Errorf("unavailable job suppressed an unrelated action, got %d options, %v", len(options), err)
	}
	c.run.RunAttempt = 3
	c.job.ID, c.job.RunAttempt, c.job.Name = 45, 3, "Sibling"
	if r, _ := ConfirmReport(t.Context(), c, a.Receipt()); r.Status != report.Uncertain {
		t.Fatal("sibling attempt adopted")
	}
	c.job.Name = "Lint"
	if r, err := ConfirmReport(t.Context(), c, a.Receipt()); err != nil || r.Status != report.Confirmed || r.JobID != 42 || r.RunID != 63 || r.Attempt != 2 || len(c.writes) != 1 {
		t.Fatalf("next matching attempt not adopted: %+v %v", r, err)
	}
	c.run.RunAttempt = 4
	if r, err := ConfirmReport(t.Context(), c, a.Receipt()); err != nil || r.Status != report.Confirmed || r.Attempt != 2 {
		t.Fatal("newer workflow obscured the original rerun", r, err)
	}
	c.job.RunAttempt = 4
	if r, _ := ConfirmReport(t.Context(), c, a.Receipt()); r.Status != report.Uncertain {
		t.Fatal("a later attempt supplied the missing proof")
	}
}
