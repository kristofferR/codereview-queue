package github

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

type fields = map[string]any

const head = "4d9e8bca82123456789012345678901234567890"

var at = time.Date(2026, 12, 11, 1, 0, 0, 0, time.UTC)

func connectionOf(nodes ...fields) fields {
	if nodes == nil {
		nodes = []fields{}
	}
	return fields{"nodes": nodes, "totalCount": len(nodes), "pageInfo": fields{"hasNextPage": false}}
}

func pullPage() fields {
	return fields{
		"number": 7, "headRefOid": head, "headRefName": "feature/api", "baseRefOid": strings.Repeat("b", 40), "baseRefName": "feature/base",
		"state": "OPEN", "title": "API change", "author": fields{"login": "alex"}, "stack": fields{"number": 17},
		"updatedAt": at, "mergeStateStatus": "CLEAN", "mergeable": "MERGEABLE",
		"labels": connectionOf(fields{"name": "release"}), "reviews": connectionOf(),
		"comments": connectionOf(), "reviewThreads": connectionOf(), "statusCheckRollup": nil,
	}
}

type fakeObserver struct {
	pages      []fields
	calls      int
	noStacks   bool
	permission string
}

func (c *fakeObserver) GraphQL(_ context.Context, q string, vars map[string]any, out any) error {
	if !strings.HasPrefix(q, "query ") || c.calls >= len(c.pages) || vars["owner"] != "org" || vars["name"] != "app" || vars["number"] != 7 {
		return fmt.Errorf("unexpected query %v", vars)
	}
	if c.noStacks && strings.Contains(q, "stack { number }") {
		return fmt.Errorf("Field 'stack' doesn't exist on type 'PullRequest'")
	}
	if c.calls == 1 && (vars["Threads"] != "cursor" || vars["skipReviews"] != true || vars["skipChecks"] != true) {
		return fmt.Errorf("unexpected cursor %v", vars)
	}
	data, err := json.Marshal(fields{"repository": fields{
		"nameWithOwner": "Org/App", "visibility": "PUBLIC", "stargazerCount": 121, "viewerPermission": c.permission,
		"licenseInfo": fields{"spdxId": "MIT"}, "defaultBranchRef": fields{"name": "feature/base"}, "pullRequest": c.pages[c.calls],
	}})
	c.calls++
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func TestObserveBindsEvidenceToGitHubActorAndExactHead(t *testing.T) {
	p := pullPage()
	approved := func(kind, sha, state string) fields {
		return fields{"fullDatabaseId": "4893161697", "author": fields{"login": "reviewer", "__typename": kind},
			"state": state, "commit": fields{"oid": sha}, "submittedAt": at.Add(-time.Minute)}
	}
	p["reviews"] = connectionOf(
		approved("Bot", head[:9]+"123", "APPROVED"),
		approved("User", head, "APPROVED"),
		approved("Bot", head, "COMMENTED"),
		approved("Bot", head, "APPROVED"),
	)
	body, err := os.ReadFile("../../dialect/testdata/codex/clean-summary-tada.md")
	if err != nil {
		t.Fatal(err)
	}
	const reportURL = "https://github.com/org/app/pull/7#issuecomment-4567891234"
	p["comments"] = connectionOf(fields{
		"fullDatabaseId": 4567891234, "author": fields{"login": "chatgpt-codex-connector", "__typename": "Bot"},
		"createdAt": at.Add(-time.Hour), "updatedAt": at, "body": string(body), "url": reportURL,
	})
	p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(fields{
		"__typename": "CheckRun", "name": "Audit", "checkSuite": fields{"app": fields{"slug": "audit-ci"}, "commit": fields{"oid": head}},
		"status": "COMPLETED", "conclusion": "SUCCESS", "completedAt": at.Add(-30 * time.Second),
	})}
	cfg := v3.Policy{Reviewers: catalog.Reviewers()}
	cfg.Reviewers["reviewer"] = v3.Reviewer{Login: "reviewer[bot]"}
	cfg.Reviewers["audit"] = v3.Reviewer{Login: "audit[bot]", AppSlug: "audit-ci", CheckName: "Audit"}
	client := &fakeObserver{pages: []fields{p}}
	pull, reviews, err := Observe(t.Context(), client, cfg, "org/app", 7, at)
	if err != nil {
		t.Fatal(err)
	}
	if client.calls != 1 || pull.Head != head || pull.Merge != "ready" || pull.Stack != "17" || pull.Branch != "feature/api" ||
		pull.Behind || len(pull.Checks) != 0 ||
		pull.License != "MIT" || !pull.Public || pull.Stars != 121 || !reflect.DeepEqual(pull.Labels, []string{"release"}) {
		t.Fatalf("calls=%d pull=%+v", client.calls, pull)
	}
	if len(reviews) != 3 || reviews[0].Reviewer != "reviewer" || reviews[1].Reviewer != "audit" ||
		reviews[2].Reviewer != "codex" || reviews[2].CommentID != 4567891234 || reviews[2].Body != string(body) ||
		reviews[2].URL != reportURL || !reviews[2].Observed.Equal(at) {
		t.Fatalf("evidence=%+v", reviews)
	}
}

func TestOnceNeedsALivePriorSubmission(t *testing.T) {
	p := pullPage()
	prior := strings.Repeat("d", 40)
	approval := fields{"fullDatabaseId": "456", "author": fields{"login": "example", "__typename": "Bot"}, "state": "APPROVED", "commit": fields{"oid": prior}, "submittedAt": at.Add(-time.Hour)}
	p["reviews"] = connectionOf(approval)
	cfg := v3.Policy{Reviewers: map[string]v3.Reviewer{"bot": {Login: "example[bot]", Command: "review"}}, Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{"bot": {Mode: "required", Once: true}}}}}
	s := v3.New()
	if _, err := s.Apply(v3.Event{At: at, Policy: &cfg}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ state, action string }{{"APPROVED", "done"}, {"DISMISSED", "review"}} {
		approval["state"] = tc.state
		pull, reviews, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}, permission: "ADMIN"}, cfg, "org/app", 7, at)
		if err != nil || len(reviews) != 0 {
			t.Fatalf("old answer counted on current head: %v %v", reviews, err)
		}
		if _, err = s.Apply(v3.Event{At: at, Pull: &pull, Reviews: reviews, Snapshot: true}); err != nil {
			t.Fatal(err)
		}
		d, err := s.Why("org/app", 7, at)
		if err != nil || d.Action != tc.action || d.Action == "done" && d.Reviewers[0].AnsweredHead != prior {
			t.Fatalf("after %s: %+v %v", tc.state, d, err)
		}
	}
}

func TestWatchedCommandsRequireRepositoryAdministration(t *testing.T) {
	for _, permission := range []string{"", "WRITE", "ADMIN"} {
		t.Run(permission, func(t *testing.T) {
			p := pullPage()
			p["stack"] = nil
			p["headRepository"] = fields{"nameWithOwner": "org/app"}
			cfg := v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}
			pull, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}, permission: permission}, cfg, "org/app", 7, at)
			if err != nil {
				t.Fatal(err)
			}
			s := v3.New()
			for _, e := range []v3.Event{{At: at, Policy: &cfg}, {At: at, Pull: &pull, Snapshot: true}} {
				if _, err := s.Apply(e); err != nil {
					t.Fatal(err)
				}
			}
			admin := permission == "ADMIN"
			if (s.Next("codex", at) != nil) != admin || pull.ManagedHead != admin {
				t.Fatalf("wrong dispatch permission %+v", pull)
			}
		})
	}
}

func TestObserveRecordsStackBaseAndIndividualChecks(t *testing.T) {
	p := pullPage()
	p["mergeStateStatus"] = "BEHIND"
	checkRun := func(id, conclusion string) fields {
		return fields{
			"__typename": "CheckRun", "id": id, "name": "build", "status": "COMPLETED", "conclusion": conclusion,
			"checkSuite": fields{"app": fields{"slug": "ci-app"}, "commit": fields{"oid": head}},
			"url":        "https://github.com/org/app/runs/" + id,
		}
	}
	nodes := []fields{
		{"__typename": "StatusContext", "context": "deploy", "state": "PENDING", "targetUrl": "https://ci.example/deploy"},
		checkRun("CR_b", "NEUTRAL"), checkRun("CR_a", "FAILURE"),
	}
	want := []v3.Check{
		{Name: "build", AppSlug: "ci-app", ID: "CR_a", State: "fail", URL: "https://github.com/org/app/runs/CR_a"},
		{Name: "build", AppSlug: "ci-app", ID: "CR_b", State: "pass", URL: "https://github.com/org/app/runs/CR_b"},
		{Name: "deploy", State: "pending", URL: "https://ci.example/deploy"},
	}
	for range 2 {
		p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(nodes...)}
		client := &fakeObserver{pages: []fields{p}}
		pull, _, err := Observe(t.Context(), client, v3.Policy{}, "org/app", 7, at)
		if err != nil || pull.BaseBranch != "feature/base" || pull.BaseHead != strings.Repeat("b", 40) ||
			!pull.Behind || pull.Merge != "fix" || !slices.Equal(pull.Checks, want) {
			t.Fatalf("pull=%+v err=%v", pull, err)
		}
		slices.Reverse(nodes)
	}
}

func TestObservePagedThreadsAndHeadDrift(t *testing.T) {
	first, second := pullPage(), pullPage()
	first["reviewThreads"] = fields{"totalCount": 2, "pageInfo": fields{"hasNextPage": true, "endCursor": "cursor"},
		"nodes": []fields{{"id": "resolved", "isResolved": true}}}
	root := fields{
		"body": "Check this boundary", "author": fields{"__typename": "Bot", "login": "reviewer"},
		"path": "pkg/boundary.go", "originalLine": 29,
		"originalCommit": fields{"oid": head}, "createdAt": at,
	}
	second["reviewThreads"] = fields{"totalCount": 2, "pageInfo": fields{"hasNextPage": false}, "nodes": []fields{
		{"id": "thread-id", "comments": connectionOf(root)},
	}}
	cfg := v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "reviewer[bot]"}}}
	readPages := func() (v3.Pull, []v3.Review, error) {
		client := &fakeObserver{pages: []fields{first, second}}
		return Observe(t.Context(), client, cfg, "org/app", 7, at)
	}
	pull, reviews, err := readPages()
	if err != nil || len(reviews) != 1 || reviews[0].Result != "findings" || reviews[0].Findings[0].ID != "thread:thread-id" {
		t.Fatalf("thread result=%+v err=%v", reviews, err)
	}
	if !reflect.DeepEqual(pull.Threads, map[string]bool{"thread:resolved": true, "thread:thread-id": false}) {
		t.Fatalf("thread states=%v", pull.Threads)
	}
	first["reviewThreads"].(fields)["totalCount"] = 3
	if _, _, err := readPages(); err == nil {
		t.Fatal("a thread vanished during pagination")
	}
	first["reviewThreads"].(fields)["totalCount"] = 2
	root["pullRequestReview"] = fields{"commit": fields{"oid": head}}
	root["originalCommit"] = fields{"oid": strings.Repeat("b", 40)}
	if pull, reviews, err := readPages(); err != nil || len(reviews) != 1 || !reviews[0].Unbound || pull.Merge != "ready" ||
		reviews[0].Findings[0].Path != "pkg/boundary.go" || reviews[0].Findings[0].Line != 29 {
		t.Fatalf("old thread answered for a new head, pull=%+v reviews=%+v err=%v", pull, reviews, err)
	}
	first["mergeStateStatus"], second["mergeStateStatus"] = "UNKNOWN", "UNKNOWN"
	if p, rs, err := readPages(); err != nil || p.Merge != "wait" || len(rs) != 1 || !rs[0].Unbound {
		t.Fatal("stale discussion replaced an unknown merge gate", p, rs, err)
	}
	second["headRefOid"] = strings.Repeat("a", 40)
	if pull, reviews, err := readPages(); err == nil || len(reviews) != 0 || len(pull.Threads) != 0 {
		t.Fatalf("mixed-head reads returned %+v err=%v", reviews, err)
	}
}

func queueFor(t *testing.T, required string) *v3.State {
	t.Helper()
	cfg := v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{
		{ID: "base", Reviewers: map[string]v3.Selection{required: {Mode: "required"}}},
	}}
	cfg.Reviewers["audit"] = v3.Reviewer{Login: "reviewer[bot]"}
	s := v3.New()
	if _, err := s.Apply(v3.Event{At: at, Policy: &cfg}); err != nil {
		t.Fatal(err)
	}
	return s
}

func refresh(t *testing.T, s *v3.State, page fields) v3.Decision {
	t.Helper()
	p, reviews, err := Observe(t.Context(), &fakeObserver{pages: []fields{page}, permission: "ADMIN"}, s.Policy, "org/app", 7, at)
	if err != nil {
		t.Fatal(err)
	}
	if e, changed := s.Jobs[p.Key()].Observation(p, reviews); changed {
		e.At = at
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.Why(p.Repo, p.PR, at)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestResolvedThreadKeepsOnlyTheSubmittedAnswer(t *testing.T) {
	s := queueFor(t, "audit")
	p := pullPage()
	author := fields{"__typename": "Bot", "login": "reviewer"}
	review := fields{"fullDatabaseId": "4893161697", "author": author, "state": "COMMENTED", "submittedAt": at, "commit": fields{"oid": head}}
	thread := fields{"id": "root", "comments": connectionOf(fields{
		"body": "Check this boundary", "author": author, "createdAt": at.Add(-20 * time.Minute), "originalCommit": fields{"oid": head},
		"pullRequestReview": fields{"fullDatabaseId": "4893161697", "commit": fields{"oid": head}},
	})}
	p["reviews"], p["reviewThreads"] = connectionOf(review), connectionOf(thread)
	for _, step := range []struct {
		resolved bool
		action   string
	}{{false, "fix"}, {true, "wait"}, {false, "fix"}} {
		thread["isResolved"] = step.resolved
		d := refresh(t, s, p)
		history := s.Jobs[d.Pull.Key()].History
		if len(history) != 1 || !history[0].Observed.Equal(at) || d.Action != step.action {
			t.Fatalf("resolved=%t decision=%+v", step.resolved, d)
		}
	}
	thread["isResolved"] = true
	// The draft comment existed before the deadline, but the review was
	// submitted afterwards. Only the submission can answer the gate.
	late := v3.New()
	start := at.Add(-40 * time.Minute)
	if _, err := late.Apply(v3.Event{At: start, Policy: &s.Policy}); err != nil {
		t.Fatal(err)
	}
	if _, err := late.Apply(v3.Event{At: start, Pull: &v3.Pull{Target: s.Jobs["org/app#7"].Pull.Target}}); err != nil {
		t.Fatal(err)
	}
	if d := refresh(t, late, p); d.Action != "advance" || d.Reviewers[0].Status != "timed_out" {
		t.Fatalf("draft creation time counted as submission: %+v", d)
	}
	review["state"] = "DISMISSED"
	if d := refresh(t, s, p); d.Action == "done" {
		t.Fatalf("dismissed review still counted: %+v", d)
	}
	review["state"], review["commit"] = "COMMENTED", fields{"oid": strings.Repeat("a", 40)}
	if d := refresh(t, s, p); d.Action == "done" {
		t.Fatalf("stale review counted: %+v", d)
	}
}

func TestStandaloneCommentBlocksWithoutAnsweringForTheHead(t *testing.T) {
	body, err := os.ReadFile("../../dialect/testdata/greptile/additional-comments.md")
	if err != nil {
		t.Fatal(err)
	}
	p := pullPage()
	p["reviews"] = connectionOf(fields{
		"fullDatabaseId": 11, "author": fields{"__typename": "Bot", "login": "reviewer"},
		"state": "APPROVED", "submittedAt": at, "commit": fields{"oid": head},
	})
	p["comments"] = connectionOf(fields{
		"fullDatabaseId": 22, "author": fields{"__typename": "Bot", "login": "greptile-apps"},
		"createdAt": at, "body": string(body), "url": "https://github.com/org/app/pull/7#issuecomment-22",
	}, fields{
		"fullDatabaseId": 23, "author": fields{"__typename": "User", "login": "greptile-apps"},
		"createdAt": at, "body": string(body), "url": "https://github.com/org/app/pull/7#issuecomment-23",
	})
	for _, tc := range []struct{ required, afterResolution string }{{"audit", "wait"}, {"greptile", "review"}} {
		s := queueFor(t, tc.required)
		d := refresh(t, s, p)
		if d.Action != "fix" || len(d.Findings) != 1 || d.Findings[0].ID != "comment:22:body" {
			t.Fatalf("required=%s decision=%+v", tc.required, d)
		}
		resolution := v3.Resolution{Target: d.Pull.Target, ID: d.Findings[0].ID, Reason: "handled"}
		if _, err := s.Apply(v3.Event{At: at, Resolve: &resolution}); err != nil {
			t.Fatal(err)
		}
		if d := refresh(t, s, p); d.Action != tc.afterResolution {
			t.Fatalf("required=%s after resolution=%+v", tc.required, d)
		}
	}
}

func TestOlderHostCannotIgnoreStackRule(t *testing.T) {
	p := pullPage()
	delete(p, "stack")
	client := &fakeObserver{pages: []fields{p}, noStacks: true}
	cfg := v3.Policy{Rules: []v3.Rule{{Scope: v3.Scope{Repo: "org/app", Stack: "17"}}}}
	if _, _, err := Observe(t.Context(), client, cfg, "org/app", 7, at); err == nil {
		t.Fatal("stack requirement silently ignored")
	}
	if _, _, err := Observe(t.Context(), client, v3.Policy{}, "org/app", 7, at); err != nil {
		t.Fatal(err)
	}
}

func TestObserveRequiresCompleteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changes fields
		want    string
	}{
		{"no stack or checks", fields{"stack": nil}, "ready"},
		{"missing connection", fields{"reviews": nil}, ""},
		{"missing base branch", fields{"baseRefName": ""}, ""},
		{"missing count", fields{"reviews": fields{"nodes": []fields{}, "pageInfo": fields{"hasNextPage": false}}}, ""},
		{"truncated head", fields{"headRefOid": head[:9]}, ""},
		{"missing tail", fields{"reviews": fields{"totalCount": 1, "nodes": []fields{}, "pageInfo": fields{}}}, ""},
		{"different commit", fields{"statusCheckRollup": fields{"commit": fields{"oid": "other"}, "contexts": connectionOf()}}, ""},
		{"stale check suite", fields{"statusCheckRollup": fields{"commit": fields{"oid": head}, "contexts": connectionOf(fields{
			"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS", "checkSuite": fields{"commit": fields{"oid": "other"}},
		})}}, ""},
		{"unknown merge status", fields{"mergeStateStatus": ""}, "wait"},
		{"pending status", fields{"statusCheckRollup": fields{"commit": fields{"oid": head}, "contexts": connectionOf(fields{
			"__typename": "StatusContext", "context": "preview", "state": "PENDING",
		})}}, "wait"},
		{"failing check", fields{"statusCheckRollup": fields{"commit": fields{"oid": head}, "contexts": connectionOf(fields{
			"__typename": "CheckRun", "name": "tests", "status": "COMPLETED", "conclusion": "FAILURE", "checkSuite": fields{"commit": fields{"oid": head}},
		})}}, "fix"},
		{"human thread", fields{"reviewThreads": connectionOf(fields{"id": "1", "comments": connectionOf(fields{
			"author": fields{"__typename": "User", "login": "reviewer"}, "url": "https://github.com/org/app/pull/7#discussion",
		})})}, "blocked"},
		{"change request", fields{"reviews": connectionOf(fields{"state": "CHANGES_REQUESTED", "author": fields{"login": "alex"}, "submittedAt": at.Add(-time.Hour)},
			fields{"state": "COMMENTED", "author": fields{"login": "alex"}, "submittedAt": at})}, "blocked"},
		{"unknown submitters", fields{"reviews": connectionOf(fields{"state": "CHANGES_REQUESTED", "submittedAt": at.Add(-time.Hour)},
			fields{"state": "APPROVED", "submittedAt": at})}, "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pullPage()
			for k, v := range tc.changes {
				p[k] = v
			}
			client := &fakeObserver{pages: []fields{p}}
			pull, _, err := Observe(t.Context(), client, v3.Policy{}, "org/app", 7, at)
			if (err != nil) != (tc.want == "") || pull.Merge != tc.want {
				t.Fatalf("got merge=%q, err=%v", pull.Merge, err)
			}
		})
	}
}

func TestDeclineReplyRequiresOurCommentAndTheOriginalBot(t *testing.T) {
	for _, tc := range []struct {
		file               string
		ours, current, fix bool
	}{
		{"reply-accepted-tradeoff.md", true, true, false},
		{"reply-acknowledged-follow-up.md", true, true, false},
		{"reply-retained.md", true, true, true},
		{"reply-retained.md", false, true, false},
		{"reply-retained.md", true, false, false},
	} {
		p := pullPage()
		body, err := os.ReadFile("../../dialect/testdata/coderabbit/" + tc.file)
		if err != nil {
			t.Fatal(err)
		}
		bot := fields{"login": "coderabbitai", "__typename": "Bot"}
		thread := fields{"id": "abc", "isResolved": true, "isOutdated": !tc.current,
			"comments": connectionOf(fields{"author": bot, "createdAt": at.Add(-time.Hour), "originalCommit": fields{"oid": head}}),
			"latest":   connectionOf(fields{"viewerDidAuthor": tc.ours}, fields{"author": bot, "body": string(body), "createdAt": at}),
		}
		p["reviewThreads"] = connectionOf(thread)
		s := queueFor(t, "coderabbit")
		d := refresh(t, s, p)
		if (d.Action == "fix") != tc.fix || d.Action == "done" || len(d.Findings) > 1 {
			t.Fatalf("%s: %+v", tc.file, d)
		}
		if tc.fix {
			r := v3.Resolution{Target: d.Pull.Target, ID: d.Findings[0].ID, Reason: "rebuttal addressed"}
			if _, err := s.Apply(v3.Event{At: at, Resolve: &r}); err != nil || refresh(t, s, p).Action != "review" {
				t.Fatal("could not settle a rebuttal on a resolved thread", err)
			}
			s = queueFor(t, "coderabbit")
			thread["isResolved"] = false
			if d := refresh(t, s, p); len(d.Findings) != 1 || d.Findings[0].ID != "thread:abc" {
				t.Fatalf("expected only the open thread: %+v", d)
			}
			thread["isResolved"] = true
			if d := refresh(t, s, p); d.Action != "review" || len(d.Findings) != 0 || d.ConfirmationAfter.IsZero() {
				t.Fatalf("old reply overrode a later GitHub resolution: %+v", d)
			}
		}
	}
}
