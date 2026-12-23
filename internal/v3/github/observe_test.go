package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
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
		"baseRef": fields{"target": fields{"oid": strings.Repeat("b", 40)}},
		"state":   "OPEN", "title": "API change", "author": fields{"login": "alex", "__typename": "User"}, "stack": fields{"number": 17},
		"isDraft": false, "body": "", "reviewDecision": nil, "headRepository": fields{"nameWithOwner": "Org/App"},
		"commits":   connectionOf(fields{"commit": fields{"oid": head, "committedDate": at.Add(-2 * time.Hour)}}),
		"updatedAt": at, "mergeStateStatus": "CLEAN", "mergeable": "MERGEABLE",
		"labels": connectionOf(fields{"name": "release"}), "reviews": connectionOf(),
		"comments": connectionOf(), "reviewThreads": connectionOf(), "statusCheckRollup": nil,
	}
}

type fakeObserver struct {
	pages      []fields
	fileReads  int
	calls      int
	noStacks   bool
	permission string
}

func (c *fakeObserver) GraphQL(_ context.Context, q string, vars map[string]any, out any) error {
	if strings.Contains(q, "files(first:100)") {
		c.fileReads++
	}
	if !strings.HasPrefix(q, "query ") || c.calls >= len(c.pages) || vars["owner"] != "org" || vars["name"] != "app" || vars["number"] != 7 {
		return fmt.Errorf("unexpected query %v", vars)
	}
	if c.noStacks && strings.Contains(q, "stack { number baseRefName }") {
		return fmt.Errorf("Field 'stack' doesn't exist on type 'PullRequest'")
	}
	if c.calls == 1 && (vars["Threads"] != "cursor" || vars["skipReviews"] != true || vars["skipChecks"] != true) {
		return fmt.Errorf("unexpected cursor %v", vars)
	}
	data, err := json.Marshal(fields{"repository": fields{
		"nameWithOwner": "Org/App", "visibility": "PUBLIC", "stargazerCount": 121, "viewerPermission": c.permission, "isArchived": false,
		"licenseInfo": fields{"spdxId": "MIT"}, "defaultBranchRef": fields{"name": "feature/base"}, "pullRequest": c.pages[c.calls],
	}})
	c.calls++
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func TestObserveFileCoverage(t *testing.T) {
	rule := v3.Rule{ID: "ui", Scope: v3.Scope{Repo: "org/app"}, SuggestChecks: []v3.CheckSuggestion{{
		CheckRef: v3.CheckRef{AppSlug: "github-actions", Name: "UI"}, Paths: []string{"web/"},
	}}}
	observe := func(p fields, rules ...v3.Rule) (v3.Pull, int) {
		t.Helper()
		c := &fakeObserver{pages: []fields{p}}
		got, _, err := Observe(t.Context(), c, v3.Policy{Rules: rules}, "org/app", 7, at)
		if err != nil || got.Merge != "ready" || c.calls != 1 {
			t.Fatal(err, got)
		}
		return got, c.fileReads
	}
	p := pullPage()
	first, second := fields{"changeType": "DELETED", "path": "web/old"}, fields{"changeType": "ADDED", "path": "api/new"}
	files := connectionOf(first, second)
	p["changedFiles"], p["files"] = 2, files
	if got, n := observe(p); n != 0 || got.ChangedPaths != nil {
		t.Fatal("unrequested diff", got)
	}
	if got, n := observe(p, rule); n != 1 || !slices.Equal(got.ChangedPaths, []string{"api/new", "web/old"}) {
		t.Fatal(got)
	}
	for _, conclusion := range []string{"SKIPPED", "NEUTRAL"} {
		p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(fields{
			"__typename": "CheckRun", "name": "UI", "status": "COMPLETED", "conclusion": conclusion,
			"checkSuite": fields{"app": fields{"slug": "github-actions"}, "commit": fields{"oid": head}},
		})}
		if got, _ := observe(p, rule); len(got.Checks) != 1 || got.Checks[0].State != "pass" || got.Checks[0].Outcome() != strings.ToLower(conclusion) {
			t.Fatal("a skipped or neutral check did not retain its outcome", got)
		}
	}
	for _, edit := range []func(){
		func() { first["changeType"] = "RENAMED" },
		func() { first["changeType"] = "COPIED" },
		func() { first["changeType"] = "MODIFIED"; first["path"] = second["path"] },
		func() { first["path"] = "web/old"; p["changedFiles"] = 3 },
		func() { p["changedFiles"] = 2; files["pageInfo"] = fields{"hasNextPage": true} },
		func() { delete(p, "files") },
	} {
		edit()
		if got, n := observe(p, rule); n != 1 || got.ChangedPaths != nil {
			t.Fatal("incomplete diff may not select a subset", got)
		}
	}
}

// A page can say how old and how large it is, unless GitHub cannot count.
func TestObserveAgeAndSize(t *testing.T) {
	opened := at.Add(-48 * time.Hour)
	p := pullPage()
	p["createdAt"], p["changedFiles"], p["additions"], p["deletions"] = opened, 3, 120, 7
	got, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}}, v3.Policy{}, "org/app", 7, at)
	if err != nil || !got.Opened.Equal(opened) || got.Size == nil || *got.Size != (v3.Size{Additions: 120, Deletions: 7, Files: 3}) {
		t.Fatal(got.Opened, got.Size, err)
	}
	delete(p, "additions")
	if got, _, err = Observe(t.Context(), &fakeObserver{pages: []fields{p}}, v3.Policy{}, "org/app", 7, at); err != nil || got.Size != nil {
		t.Fatal("invented a size", got.Size, err)
	}
}

func TestObserveOptionalFileErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fields  []string
		missing bool
		wantErr bool
	}{
		{"files", []string{"files"}, false, false},
		{"missing PR", []string{"changedFiles"}, true, false},
		{"diff too large to count", []string{"additions"}, true, false},
		{"required field", []string{"files", "reviews"}, false, true},
		{"no error path", []string{""}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct{ Query string }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				page := pullPage()
				var problems []fields
				if strings.Contains(request.Query, "files(first:100)") {
					page["changedFiles"] = 1
					page["files"] = connectionOf(fields{"changeType": "ADDED", "path": "other"})
					for _, key := range tc.fields {
						if key == "additions" && !strings.Contains(request.Query, key) {
							continue
						}
						problem := fields{"message": "partial response"}
						if key != "" {
							problem["path"] = []string{"repository", "pullRequest", key}
						}
						problems = append(problems, problem)
					}
					if tc.missing && len(problems) > 0 {
						page = nil
					}
				}
				data := fields{"repository": fields{"nameWithOwner": "org/app", "isArchived": false, "pullRequest": page}}
				if err := json.NewEncoder(w).Encode(fields{"data": data, "errors": problems}); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			client, err := gh.NewGitHubViaServer(server.URL, "")
			if err != nil {
				t.Fatal(err)
			}
			policy := v3.Policy{Rules: []v3.Rule{{ID: "ui", Scope: v3.Scope{Repo: "org/app"}, SuggestChecks: []v3.CheckSuggestion{{
				CheckRef: v3.CheckRef{AppSlug: "github-actions", Name: "UI"}, Paths: []string{"web/"},
			}}}}}
			p, _, err := Observe(t.Context(), client, policy, "org/app", 7, at)
			if tc.fields[0] == "additions" { // the files are still there
				if err != nil || p.Size != nil || !slices.Equal(p.ChangedPaths, []string{"other"}) {
					t.Fatal(p, err)
				}
				return
			}
			if (err != nil) != tc.wantErr || !tc.wantErr && (p.Head != head || p.ChangedPaths != nil || p.Merge != "ready") {
				t.Fatal(p, err)
			}
		})
	}
}

func TestObserveBindsEvidenceToGitHubActorAndExactHead(t *testing.T) {
	p := pullPage()
	id := int64(4893161697)
	approved := func(kind, sha, state string) fields {
		id++
		return fields{"fullDatabaseId": fmt.Sprint(id), "author": fields{"login": "reviewer", "__typename": kind},
			"state": state, "body": "Approved.", "commit": fields{"oid": sha}, "submittedAt": at.Add(-time.Minute)}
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
		"__typename": "CheckRun", "id": "audit-run", "name": "Audit", "checkSuite": fields{"app": fields{"slug": "audit-ci"}, "commit": fields{"oid": head}},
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
	if len(reviews) != 3 || reviews[0].Reviewer != "reviewer" || reviews[1].Reviewer != "audit" || reviews[1].CheckID != "audit-run" ||
		reviews[2].Reviewer != "codex" || reviews[2].CommentID != 4567891234 || reviews[2].Body != string(body) ||
		reviews[2].URL != reportURL || !reviews[2].Observed.Equal(at) {
		t.Fatalf("evidence=%+v", reviews)
	}
}

func TestContradictorySubmissionCannotAuthorizeAFix(t *testing.T) {
	s := queueFor(t, "codex")
	p := pullPage()
	body, err := os.ReadFile("../../dialect/testdata/codex/findings-outside-diff.md")
	if err != nil {
		t.Fatal(err)
	}
	bot := fields{"__typename": "Bot", "login": "chatgpt-codex-connector"}
	stale := fields{"fullDatabaseId": 21, "state": "COMMENTED", "author": bot,
		"body": string(body), "submittedAt": at, "commit": fields{"oid": head}}
	p["reviews"] = connectionOf(stale)
	d := refresh(t, s, p)
	claim := v3.Event{At: at, Work: &v3.WorkEvent{Target: d.Pull.Target, Action: "claim", Runner: "t3", Host: "test"}}
	if d.Action != "review" || len(d.Findings) != 0 || d.Reviewers[0].Notice == nil || s.Check(claim) == nil {
		t.Fatalf("contradictory review became work: %+v", d)
	}
	p["reviews"] = connectionOf(stale, fields{"fullDatabaseId": 22, "state": "APPROVED", "author": bot,
		"submittedAt": at, "commit": fields{"oid": head}})
	p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(
		fields{"__typename": "StatusContext", "context": "build", "state": "FAILURE"},
	)}
	if d = refresh(t, s, p); d.Action != "fix" || len(d.Findings) != 0 || s.Check(claim) != nil {
		t.Fatalf("independent CI failure should permit work without including stale feedback: %+v", d)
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

func TestOnceSummariesAndLatestHeadReviews(t *testing.T) {
	s := v3.New()
	cfg := v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{{ID: "gate", Reviewers: map[string]v3.Selection{
		"greptile": {Mode: "required", Once: true},
		"codex":    {Mode: "required"},
	}}}}
	if _, err := s.Apply(v3.Event{At: at, Policy: &cfg}); err != nil {
		t.Fatal(err)
	}
	comment := func(id int, bot, file string) fields {
		t.Helper()
		body, err := os.ReadFile("../../dialect/testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		return fields{"fullDatabaseId": id, "author": fields{"__typename": "Bot", "login": bot},
			"createdAt": at.Add(-time.Hour), "updatedAt": at, "body": string(body)}
	}
	p := pullPage()
	first := comment(7, "greptile-apps", "greptile/summary-clean.md")
	last := comment(8, "chatgpt-codex-connector", "codex/clean-summary-tada.md")
	p["comments"] = connectionOf(first, last)
	const prior = "605a68e7ff137a4adc5b446074aede196d4db158"
	if d := refresh(t, s, p); d.Action != "done" || d.Pull.Prior["greptile"].Head != prior ||
		d.Reviewers[0].AnsweredHead != head || d.Reviewers[1].Status != "answered_once" {
		t.Fatalf("missing prior summary or latest answer: %+v", d)
	}
	p["comments"] = connectionOf(last)
	if d := refresh(t, s, p); len(d.Pull.Prior) != 0 || s.Next("greptile", at) == nil {
		t.Fatalf("withdrawn summary still counted: %+v", d)
	}
	p["comments"] = connectionOf(first, last)
	p["reviews"] = connectionOf(fields{
		"fullDatabaseId": 9, "state": "COMMENTED", "submittedAt": at,
		"author": fields{"__typename": "User", "login": "reviewer"},
		"commit": fields{"oid": head[:10] + strings.Repeat("f", 30)},
	})
	if d := refresh(t, s, p); d.Action == "done" || d.Reviewers[0].AnsweredHead != "" {
		t.Fatalf("ambiguous short commit counted as latest: %+v", d)
	}
	p["reviews"] = connectionOf()
	p["commits"] = connectionOf(fields{"commit": fields{"oid": head, "committedDate": at.Add(time.Minute)}})
	if d := refresh(t, s, p); d.Action == "done" || d.Reviewers[0].AnsweredHead != "" {
		t.Fatalf("a short summary predating the commit was reused: %+v", d)
	}
	delete(p, "commits")
	if d := refresh(t, s, p); d.Reviewers[0].AnsweredHead != "" {
		t.Fatal("short summary counted without a head timestamp")
	}
	p["headRefOid"] = strings.Repeat("a", 40)
	if d := refresh(t, s, p); d.Action == "done" || s.Next("codex", at) == nil || s.Next("greptile", at) != nil {
		t.Fatalf("wrong reviewer selected on push: %+v", d)
	}
	first["body"] = strings.Replace(first["body"].(string), prior, prior[:10], 1)
	if d := refresh(t, s, p); len(d.Pull.Prior) != 0 {
		t.Fatalf("short prior commit counted for once: %+v", d)
	}
}

func TestRunningSummaryMustNameTheCurrentHead(t *testing.T) {
	body, err := os.ReadFile("../../dialect/testdata/codex/review-summary-running.md")
	if err != nil {
		t.Fatal(err)
	}
	s := queueFor(t, "codex")
	p := pullPage()
	for _, commit := range []string{strings.Repeat("a", 40), head} {
		p["comments"] = connectionOf(fields{
			"fullDatabaseId": 12, "author": fields{"__typename": "Bot", "login": "chatgpt-codex-connector"},
			"body": strings.ReplaceAll(string(body), "15d9ec9", commit), "createdAt": at,
		})
		d := refresh(t, s, p)
		if (d.Reviewers[0].Status == "running") != (commit == head) || (s.Next("codex", at) != nil) != (commit != head) {
			t.Fatalf("wrong activity for %s: %+v", commit, d)
		}
	}
}

func TestSkippedAppStatusDoesNotInvalidateReviewEvidence(t *testing.T) {
	p := pullPage()
	run := fields{
		"__typename": "CheckRun", "name": "CodeRabbit", "status": "COMPLETED", "conclusion": "SKIPPED",
		"startedAt": at, "completedAt": at.Add(-time.Second),
		"checkSuite": fields{"app": fields{"slug": "coderabbitai"}, "commit": fields{"oid": head}},
	}
	p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(run)}
	s := queueFor(t, "coderabbit")
	if d := refresh(t, s, p); d.Action != "review" || len(d.Pull.Checks) != 0 || len(s.Jobs[d.Pull.Key()].History) != 0 {
		t.Fatalf("app-only skip was treated as evidence: %+v", d)
	}
	bot := s.Policy.Reviewers["greptile"]
	run["name"] = bot.CheckName
	run["checkSuite"].(fields)["app"] = fields{"slug": bot.AppSlug}
	if _, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}}, s.Policy, "org/app", 7, at); err == nil {
		t.Fatal("a configured review check finished before its start")
	}
	delete(run, "startedAt")
	delete(run, "completedAt")
	run["status"], run["conclusion"] = "QUEUED", nil
	run["checkSuite"].(fields)["createdAt"] = at
	if d := refresh(t, queueFor(t, "greptile"), p); d.Reviewers[0].Status != "running" || !d.Reviewers[0].ObservedAt.Equal(at) {
		t.Fatal("the check suite did not supply the queue time")
	}
}

func TestFailedAutomaticReviewAllowsOneHandoff(t *testing.T) {
	s := queueFor(t, "greptile")
	p := pullPage()
	p["reviews"] = connectionOf(fields{
		"fullDatabaseId": 9, "state": "APPROVED", "submittedAt": at.Add(-time.Hour),
		"author": fields{"__typename": "Bot", "login": "greptile-apps"}, "commit": fields{"oid": head},
	})
	reviewer := s.Policy.Reviewers["greptile"]
	check := fields{
		"__typename": "CheckRun", "name": reviewer.CheckName, "status": "COMPLETED", "conclusion": "FAILURE",
		"completedAt": at.Add(-time.Minute), "checkSuite": fields{"app": fields{"slug": reviewer.AppSlug}, "commit": fields{"oid": head}},
	}
	p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(check)}
	d := refresh(t, s, p)
	offer := s.Next("greptile", at)
	if d.Action != "review" || offer == nil || d.Reviewers[0].AnsweredHead != "" || len(d.Pull.Checks) != 0 {
		t.Fatalf("the failure must neither certify the old answer nor fail CI: %+v", d)
	}
	if _, err := s.Apply(v3.Event{At: at, Request: &offer.Request}); err != nil {
		t.Fatal(err)
	}
	check["completedAt"] = at
	if d := refresh(t, s, p); d.Action != "blocked" || s.Next("greptile", at) != nil {
		t.Fatalf("a second failure authorized another command: %+v", d)
	}
	delete(check, "completedAt")
	if _, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}}, s.Policy, "org/app", 7, at); err == nil {
		t.Fatal("accepted a failed reviewer check with no completion time")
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

func TestFleetExclusionsUseTheObservedPull(t *testing.T) {
	p := pullPage()
	p["author"] = fields{"login": "Updater", "__typename": "Bot"}
	p["labels"] = connectionOf(fields{"name": "release"}, fields{"name": "deferred"})
	p["body"] = "private description"
	filter := func(author, body string, labels []string) string {
		if author != "updater[bot]" || body != p["body"] || !slices.Equal(labels, []string{"deferred", "release"}) {
			t.Fatal("filter did not receive the observed author, body and labels")
		}
		return "skipped by policy"
	}
	for _, tc := range []struct {
		repo    string
		managed bool
	}{{"Org/App", true}, {"fork/App", false}, {"", false}} {
		p["headRepository"] = fields{"nameWithOwner": tc.repo}
		client := &fakeObserver{pages: []fields{p}, permission: "ADMIN"}
		pull, _, err := ObserveWith(t.Context(), client, v3.Policy{}, "org/app", 7, at, ObservationOptions{Skip: filter})
		if err != nil || pull.ManagedHead != tc.managed || pull.HeadRepo != strings.ToLower(tc.repo) || pull.SkipReason != "skipped by policy" {
			t.Fatalf("pull=%+v err=%v", pull, err)
		}
		if data, err := json.Marshal(pull); err != nil || strings.Contains(string(data), p["body"].(string)) {
			t.Fatal("PR body persisted with the exclusion")
		}
	}
	p["author"] = nil
	client := &fakeObserver{pages: []fields{p}, permission: "ADMIN"}
	if pull, _, err := ObserveWith(t.Context(), client, v3.Policy{}, "org/app", 7, at, ObservationOptions{Skip: filter}); err != nil || pull.SkipReason == "" {
		t.Fatalf("missing author escaped the filter: %+v %v", pull, err)
	}
}

// GitHub blocks the merge while a required check is only queued.
// Some reviewers fail a check of their own as long as they have findings. That
// is a reason to fix them, and none to wait for GitHub.
func TestAReviewersFailedCheckIsNoMystery(t *testing.T) {
	policy := v3.Policy{Reviewers: catalog.Reviewers()}
	bot := policy.Reviewers["codzee"]
	for _, tc := range []struct {
		name, state, verdict, build string
		merge, reason               string
		fixable                     bool
	}{
		{"its findings are open", "UNSTABLE", "FAILURE", "SUCCESS", "wait", v3.ReviewerRed + bot.CheckName, true},
		{"it still runs", "UNSTABLE", "", "SUCCESS", "wait", "GitHub has not confirmed merge readiness", false},
		{"it was cancelled", "UNSTABLE", "CANCELLED", "SUCCESS", "wait", "GitHub has not confirmed merge readiness", false},
		{"somebody has to act for it", "UNSTABLE", "ACTION_REQUIRED", "SUCCESS", "wait", "GitHub has not confirmed merge readiness", false},
		{"something else is unstable", "UNSTABLE", "SUCCESS", "SUCCESS", "wait", "GitHub has not confirmed merge readiness", false},
		{"the build failed too", "UNSTABLE", "FAILURE", "FAILURE", "fix", "CI failed: build", true},
		{"a rule asks for it", "BLOCKED", "FAILURE", "SUCCESS", "blocked", "branch protection still blocks merging (a required check, a required approval, or another rule)", false},
	} {
		run := fields{"__typename": "CheckRun", "name": bot.CheckName, "status": "COMPLETED", "conclusion": tc.verdict, "startedAt": at.Add(-time.Minute), "completedAt": at,
			"checkSuite": fields{"app": fields{"slug": bot.AppSlug}, "commit": fields{"oid": head}}}
		if tc.verdict == "" {
			run["status"], run["conclusion"], run["completedAt"] = "IN_PROGRESS", nil, nil
		}
		p := pullPage()
		p["mergeStateStatus"] = tc.state
		p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(run,
			fields{"__typename": "StatusContext", "context": dialect.CodzeeStatus, "state": "FAILURE"}, // which anybody could write
			fields{"__typename": "StatusContext", "context": "build", "state": tc.build})}
		pull, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}, permission: "ADMIN"}, policy, "org/app", 7, at)
		if err != nil || pull.Merge != tc.merge || pull.Reason != tc.reason || (pull.MayBeFixed() && !pull.ReviewBlocked) != tc.fixable || len(pull.Checks) != 1 {
			t.Errorf("%s: %s (%s), blocked %t, %v", tc.name, pull.Merge, pull.Reason, pull.ReviewBlocked, err)
		}
	}
}

func TestQueuedCheckIsNotABlocker(t *testing.T) {
	for state, want := range map[string]string{"PENDING": "wait", "SUCCESS": "blocked", "FAILURE": "blocked"} {
		p := pullPage()
		p["mergeStateStatus"] = "BLOCKED"
		p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(
			fields{"__typename": "StatusContext", "context": "build", "state": state})}
		pull, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}, permission: "ADMIN"}, v3.Policy{}, "org/app", 7, at)
		if err != nil || pull.Merge != want {
			t.Fatalf("%s: got %s (%s), want %s, %v", state, pull.Merge, pull.Reason, want, err)
		}
	}
	p := pullPage()
	p["mergeStateStatus"] = "BLOCKED"
	p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(
		fields{"__typename": "CheckRun", "name": "changes requested by release", "status": "WAITING", "checkSuite": fields{"app": fields{"slug": "github-actions"}, "commit": fields{"oid": head}}})}
	pull, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}, permission: "ADMIN"}, v3.Policy{}, "org/app", 7, at)
	if err != nil || pull.Merge != "blocked" || !strings.HasPrefix(pull.Reason, "changes requested by release ") || v3.BlockedBy(pull.Reason) != "check_needs_approval" {
		t.Fatal("waits forever for a person nobody told", pull.Merge, pull.Reason, err)
	}
}

func TestReviewBarrierTakesPrecedenceOverFailedCI(t *testing.T) {
	person := func(login, state string, when time.Time) fields {
		return fields{"author": fields{"login": login, "__typename": "User"}, "state": state, "submittedAt": when}
	}
	request := person("Sam", "CHANGES_REQUESTED", at.Add(-time.Hour))
	for _, tc := range []struct {
		name    string
		changes fields
		merge   string
		blocked string // and what the pages call it
	}{
		{"live request", fields{"reviews": connectionOf(request, person("sam", "DISMISSED", at))}, "blocked", "changes_requested"},
		{"simultaneous approval", fields{"reviews": connectionOf(request, person("sam", "APPROVED", at.Add(-time.Hour)))}, "blocked", "changes_requested"},
		{"unobserved approval", fields{"reviews": connectionOf(request, person("sam", "APPROVED", at.Add(time.Hour)))}, "blocked", "changes_requested"},
		{"new approval", fields{"reviews": connectionOf(request, person("sam", "APPROVED", at))}, "fix", ""},
		{"open discussion", fields{"reviewThreads": connectionOf(fields{"id": "1", "comments": connectionOf(fields{
			"author": fields{"__typename": "User", "login": "sam"}, "url": "https://example.org/discussion",
		})})}, "blocked", "open_threads"},
		{"branch protection", fields{"mergeStateStatus": "BLOCKED"}, "blocked", "merge_blocked"},
		{"approval required", fields{"reviewDecision": "REVIEW_REQUIRED"}, "blocked", "merge_blocked"},
		{"approval recorded", fields{"reviewDecision": "APPROVED"}, "fix", ""},
		{"conflict and failed build", fields{"mergeable": "CONFLICTING", "mergeStateStatus": "DIRTY"}, "fix", ""},
		{"changes required", fields{"reviewDecision": "CHANGES_REQUESTED"}, "blocked", "merge_blocked"},
		{"draft", fields{"isDraft": true}, "blocked", "merge_blocked"},
		{"unknown review", fields{"reviewDecision": "UNKNOWN"}, "wait", ""},
		{"unknown mergeable", fields{"mergeable": "COMPUTING"}, "wait", ""},
		{"unknown merge state", fields{"mergeStateStatus": "UNKNOWN"}, "wait", ""},
		{"missing review decision", nil, "wait", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := pullPage()
			if tc.changes == nil {
				delete(p, "reviewDecision")
			}
			for k, v := range tc.changes {
				p[k] = v
			}
			p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(
				fields{"__typename": "StatusContext", "context": "build", "state": "FAILURE"},
				fields{"__typename": "StatusContext", "context": "preview", "state": "PENDING"},
			)}
			pull, _, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}, permission: "ADMIN"}, v3.Policy{}, "org/app", 7, at)
			if err != nil || pull.Merge != tc.merge || pull.ReviewBlocked != (tc.merge != "fix") || len(pull.Checks) != 2 ||
				tc.blocked != "" && v3.BlockedBy(pull.Reason) != tc.blocked {
				t.Fatalf("pull=%+v err=%v", pull, err)
			}
			if pull.Conflict != (p["mergeable"] == "CONFLICTING") {
				t.Fatalf("failed build masked merge status: %+v", pull)
			}
		})
	}
	p := pullPage()
	p["reviewDecision"], p["mergeStateStatus"] = "REVIEW_REQUIRED", "BLOCKED"
	s := queueFor(t, "codex")
	if d := refresh(t, s, p); !d.Pull.ReviewBlocked || s.Next("codex", at) == nil {
		t.Fatalf("required approval prevented requesting a review: %+v", d)
	}
}

func TestObserveRecordsStackBaseAndIndividualChecks(t *testing.T) {
	p := pullPage()
	p["stack"] = fields{"number": 17, "baseRefName": "release"}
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
		{Name: "build", AppSlug: "ci-app", ID: "CR_b", State: "pass", PassReason: "neutral", URL: "https://github.com/org/app/runs/CR_b"},
		{Name: "deploy", State: "pending", URL: "https://ci.example/deploy"},
	}
	for range 2 {
		p["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(nodes...)}
		client := &fakeObserver{pages: []fields{p}}
		pull, _, err := Observe(t.Context(), client, v3.Policy{}, "org/app", 7, at)
		if err != nil || pull.BaseBranch != "feature/base" || pull.BaseHead != strings.Repeat("b", 40) ||
			pull.StackBase != "release" || !pull.Behind || pull.Merge != "fix" || !slices.Equal(pull.Checks, want) {
			t.Fatalf("pull=%+v err=%v", pull, err)
		}
		slices.Reverse(nodes)
	}
}

func TestObserveCleanStackWithMovedParent(t *testing.T) {
	page := pullPage()
	tip := strings.Repeat("c", 40)
	page["baseRef"] = fields{"target": fields{"oid": tip}}
	read := func() (v3.Pull, error) {
		client := &fakeObserver{pages: []fields{page}, permission: "ADMIN"}
		p, _, err := Observe(t.Context(), client, v3.Policy{}, "org/app", 7, at)
		return p, err
	}
	for _, stack := range []any{nil, fields{"number": 17, "baseRefName": "feature/base"}} {
		page["stack"] = stack
		if p, err := read(); err != nil || p.Behind || p.Merge != "ready" || p.RecordedBase != "" || p.BaseHead != page["baseRefOid"] {
			t.Fatalf("unrelated base movement: %+v %v", p, err)
		}
	}
	page["stack"] = fields{"number": 17, "baseRefName": "release"}
	if p, err := read(); err != nil || !p.Behind || p.Merge != "fix" || p.BaseHead != tip || p.RecordedBase != page["baseRefOid"] {
		t.Fatalf("missed moved parent: %+v %v", p, err)
	}
	page["reviewDecision"] = "CHANGES_REQUESTED"
	if p, err := read(); err != nil || !p.Behind || !p.ReviewBlocked || p.Merge != "blocked" {
		t.Fatalf("lost review gate: %+v %v", p, err)
	}
	page["baseRef"] = nil
	if _, err := read(); err == nil {
		t.Fatal("accepted a missing stack parent tip")
	}
	page["state"] = "CLOSED"
	if p, err := read(); err != nil || !p.Closed {
		t.Fatalf("deleted branch prevented closure: %+v %v", p, err)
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
	first["stack"], second["stack"] = fields{"number": 17, "baseRefName": "release"}, fields{"number": 17, "baseRefName": "release"}
	second["baseRef"] = fields{"target": fields{"oid": strings.Repeat("c", 40)}}
	if _, _, err := readPages(); err == nil {
		t.Fatal("accepted a stack parent that changed between pages")
	}
	second["baseRef"] = first["baseRef"]
	second["commits"] = connectionOf()
	if _, _, err := readPages(); err == nil {
		t.Fatal("commit time disappeared during pagination")
	}
	second["commits"] = first["commits"]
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
	if e, changed := s.Observation(p, reviews); changed {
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

func fencedCodex(t *testing.T, once bool) (*v3.State, func(v3.Event) uint64) {
	t.Helper()
	s := v3.New()
	apply := func(e v3.Event) uint64 {
		t.Helper()
		e.At, e.Version = at, v3.JournalVersion
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
		return s.Seq
	}
	cfg := queueFor(t, "codex").Policy
	cfg.Rules[0].Scope.Repo = "org/app"
	cfg.Rules[0].Reviewers["codex"] = v3.Selection{Mode: "required", Once: once}
	apply(v3.Event{Import: &v3.Import{
		Policy: cfg, Repos: []string{"org/app"}, Primary: "coderabbit", FenceID: "pilot", WriterHost: "host",
		SHA256: strings.Repeat("ab", 32),
	}})
	return s, apply
}

func TestFencedRefreshRetiresOnlyAuthenticatedRepliesAfterClose(t *testing.T) {
	s, apply := fencedCodex(t, false)
	heads := []string{strings.Repeat("c", 40), strings.Repeat("d", 40), head}
	p := pullPage()
	actor := fields{"__typename": "User", "login": "chatgpt-codex-connector"}
	var responses []fields
	for i, sha := range heads {
		p["headRefOid"] = sha
		p["commits"] = connectionOf(fields{"commit": fields{"oid": sha, "committedDate": at.Add(-2 * time.Hour)}})
		d := refresh(t, s, p)
		req := v3.Request{Target: d.Pull.Target, Reviewer: "codex"}
		id := apply(v3.Event{Reserve: &req})
		apply(v3.Event{Delivery: &v3.Delivery{Handoff: id, Status: "posted", CommentID: int64(82 + i), CreatedAt: at.Add(-time.Minute), Actor: "owner"}})
		responses = append(responses, fields{"fullDatabaseId": 90 + i, "author": actor, "state": "APPROVED", "submittedAt": at.Add(time.Duration(i-2) * time.Second), "commit": fields{"oid": sha}})
	}

	p["state"] = "CLOSED"
	if d := refresh(t, s, p); d.Action != "closed" || len(s.PendingReviews()) != len(heads) {
		t.Fatal("a metadata-only closure must not cancel the review", d)
	}
	p["reviews"] = connectionOf(responses...)
	if d := refresh(t, s, p); d.Action != "closed" || len(s.PendingReviews()) != len(heads) {
		t.Fatal("an unauthenticated response released the receipt", d)
	}
	actor["__typename"] = "Bot"
	responses[0]["submittedAt"] = at.Add(-time.Minute)
	body, err := os.ReadFile("../../dialect/testdata/codex/clean-summary-tada.md")
	if err != nil {
		t.Fatal(err)
	}
	p["comments"] = connectionOf(fields{
		"fullDatabaseId": 99, "author": actor, "createdAt": at.Add(-2 * time.Minute), "updatedAt": at,
		"body": strings.Replace(string(body), head[:10], heads[0], 1),
	})
	if d := refresh(t, s, p); d.Action != "closed" || len(s.PendingReviews()) != 1 || s.PendingReviews()[0].Head != heads[0] {
		t.Fatal("an unrelated or simultaneous reply or a late summary edit settled the oldest receipt", d)
	}
	responses[0]["submittedAt"] = at.Add(-2 * time.Second)
	if d := refresh(t, s, p); d.Action != "closed" || len(s.PendingReviews()) != 0 || s.NextCommand("codex", at) != nil || d.Pull.Prior["codex"].Head != heads[1] {
		t.Fatal("the closed PR did not retire all receipts or remember the latest prior answer", d)
	}
	p["title"] = "Edited"
	d := refresh(t, s, p)
	seq := s.Seq
	refresh(t, s, p)
	if d.Pull.Title != "Edited" || s.Seq != seq || len(s.Jobs[d.Pull.Key()].History) != 1 {
		t.Fatal("metadata refresh lost or duplicated the answer")
	}
}

func TestDatedSummarySettlesOnlyItsWitnessedCommand(t *testing.T) {
	fixture := func(status string) string {
		t.Helper()
		body, err := os.ReadFile("../../dialect/testdata/codex/review-summary-" + status + ".md")
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	run := func(since time.Duration) string {
		return strings.ReplaceAll(fixture("running-v1"), "2026-12-14T19:14:54.500432Z", at.Add(since).Format(time.RFC3339Nano))
	}
	done := strings.ReplaceAll(fixture("completed"), "2026-12-14T19:49:04.458235Z", at.Add(-20*time.Second).Format(time.RFC3339))
	t.Run("unsolicited once-per-PR answer", func(t *testing.T) {
		s := queueFor(t, "codex")
		s.Policy.Rules[0].Reviewers["codex"] = v3.Selection{Mode: "required", Once: true}
		p := pullPage()
		p["comments"] = connectionOf(fields{
			"author": fields{"login": "chatgpt-codex-connector", "__typename": "Bot"}, "fullDatabaseId": 17,
			"createdAt": at.Add(-time.Minute), "updatedAt": at, "body": done,
		})
		if d := refresh(t, s, p); d.Action != "done" {
			t.Fatal("a clean unsolicited answer needs no command")
		}
		next := strings.Repeat("a", 40)
		p["headRefOid"] = next
		p["commits"] = connectionOf(fields{"commit": fields{"oid": next, "committedDate": at}})
		if d := refresh(t, s, p); d.Action != "done" || d.Reviewers[0].Status != "answered_once" || d.Reviewers[0].AnsweredHead != head {
			t.Fatal("missing full-commit once-per-PR answer", d.Reviewers)
		}
	})
	for _, tc := range []struct {
		name             string
		start            string
		created, updated time.Duration
		adopt, valid     bool
	}{
		{"rerun", run(-40 * time.Second), -time.Hour, -39 * time.Second, false, true},
		{"recovered rerun", run(-40 * time.Second), -time.Hour, -39 * time.Second, true, true},
		{"late publication", run(-62 * time.Second), -59 * time.Second, -59 * time.Second, false, false},
		{"conflicting full commit", strings.Replace(run(-40*time.Second), head, "1"+head[1:], 1), -time.Hour, -39 * time.Second, false, false},
		{"legacy edit time", strings.ReplaceAll(fixture("running"), "15d9ec9", head[:7]), -time.Hour, -39 * time.Second, false, false},
		{"same second", run(-time.Minute + 250*time.Millisecond), -time.Hour, -59 * time.Second, false, false},
		{"recovered same second", run(-time.Minute + 250*time.Millisecond), -time.Hour, -59 * time.Second, true, false},
		{"no start", "", -59 * time.Second, 0, false, false},
		{"recovered no start", "", -59 * time.Second, 0, true, false},
	} {
		for _, pushed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pushed=%t", tc.name, pushed), func(t *testing.T) {
				s, apply := fencedCodex(t, !tc.valid)
				p := pullPage()
				req := v3.Request{Target: refresh(t, s, p).Pull.Target, Reviewer: "codex"}
				id := apply(v3.Event{Reserve: &req})
				post := v3.Delivery{Handoff: id, Status: "posted", CommentID: 82, CreatedAt: at.Add(-time.Minute), Actor: "owner"}
				if tc.adopt {
					apply(v3.Event{Delivery: &v3.Delivery{Handoff: id, Status: "uncertain", Reason: "lost response"}})
				} else {
					apply(v3.Event{Delivery: &post})
				}
				comment := fields{
					"author": fields{"login": "chatgpt-codex-connector", "__typename": "Bot"}, "fullDatabaseId": 17,
					"createdAt": at.Add(tc.created), "updatedAt": at.Add(tc.updated), "body": tc.start,
				}
				p["comments"] = connectionOf(comment)
				if tc.start != "" {
					refresh(t, s, p)
				}
				if pushed {
					next := strings.Repeat("a", 40)
					p["headRefOid"] = next
					p["commits"] = connectionOf(fields{"commit": fields{"oid": next, "committedDate": at.Add(-30 * time.Second)}})
				}
				comment["body"], comment["updatedAt"] = done, at
				if tc.valid && !tc.adopt {
					comment["fullDatabaseId"] = 18
					refresh(t, s, p)
					if len(s.PendingReviews()) != 1 {
						t.Fatal("an unrelated summary retired the command")
					}
					comment["fullDatabaseId"] = 17
				}
				d := refresh(t, s, p)
				if tc.adopt {
					post.Status = "adopted"
					apply(v3.Event{Delivery: &post})
					d = refresh(t, s, p)
				}
				if !tc.valid {
					if pending := s.PendingReviews(); len(pending) != 1 || pending[0].Handoff != id || d.Action == "done" {
						t.Fatal("a late or unverified run settled the command")
					}
					return
				}
				if len(s.PendingReviews()) != 0 || (s.NextCommand("codex", at) != nil) != pushed || (d.Action == "done") == pushed {
					t.Fatalf("completion did not settle just its original head (pushed=%t): %+v", pushed, d.Reviewers)
				}
			})
		}
	}
}

func TestResolvingCarriedThreadPreservesFreshReviewRound(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		s := queueFor(t, "greptile")
		s.Policy.Rules[0].Reviewers["greptile"] = v3.Selection{Mode: "required", Once: true}
		p := pullPage()
		author := fields{"__typename": "Bot", "login": "greptile-apps"}
		review := func(id int, sha string) fields {
			return fields{"fullDatabaseId": id, "author": author, "state": "COMMENTED", "submittedAt": at, "commit": fields{"oid": sha}}
		}
		thread := func(id string, parent fields) fields {
			return fields{"id": id, "comments": connectionOf(fields{
				"body": "Check this boundary", "author": author, "createdAt": at, "originalCommit": parent["commit"],
				"pullRequestReview": fields{"fullDatabaseId": parent["fullDatabaseId"], "commit": parent["commit"]},
			})}
		}
		old := review(1, strings.Repeat("a", 40))
		before := thread("before", old)
		p["reviews"], p["reviewThreads"] = connectionOf(old), connectionOf(before)
		if d := refresh(t, s, p); d.Action != "fix" {
			t.Fatalf("unfinished work from the previous head disappeared: %+v", d)
		}
		if mixed {
			fresh := review(2, head)
			current := thread("current", fresh)
			p["reviews"], p["reviewThreads"] = connectionOf(old, fresh), connectionOf(before, current)
			refresh(t, s, p)
			current["isResolved"] = true
			if d := refresh(t, s, p); d.Action != "fix" || !d.ConfirmationAfter.IsZero() {
				t.Fatalf("confirmation began while an older finding was open: %+v", d)
			}
		}
		before["isResolved"] = true
		d := refresh(t, s, p)
		if mixed {
			if d.ConfirmationAfter.IsZero() || s.Next("greptile", at) == nil {
				t.Fatalf("lost the outstanding same-head confirmation: %+v", d)
			}
		} else if d.Action != "done" || !d.ConfirmationAfter.IsZero() || s.Next("greptile", at) != nil {
			t.Fatalf("closing an earlier thread spent another once-per-PR review: %+v", d)
		}
	}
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
		{"missing draft state", fields{"isDraft": nil}, ""},
		{"missing body", fields{"body": nil}, ""},
		{"missing base branch", fields{"baseRefName": ""}, ""},
		{"missing count", fields{"reviews": fields{"nodes": []fields{}, "pageInfo": fields{"hasNextPage": false}}}, ""},
		{"duplicate comment", fields{"comments": connectionOf(fields{"fullDatabaseId": 5}, fields{"fullDatabaseId": 5})}, ""},
		{"truncated head", fields{"headRefOid": head[:9]}, ""},
		{"different tip", fields{"commits": connectionOf(fields{"commit": fields{"oid": strings.Repeat("b", 40)}})}, ""},
		{"missing tail", fields{"reviews": fields{"totalCount": 1, "nodes": []fields{}, "pageInfo": fields{}}}, ""},
		{"different commit", fields{"statusCheckRollup": fields{"commit": fields{"oid": "other"}, "contexts": connectionOf()}}, ""},
		{"stale check suite", fields{"statusCheckRollup": fields{"commit": fields{"oid": head}, "contexts": connectionOf(fields{
			"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS", "checkSuite": fields{"commit": fields{"oid": "other"}},
		})}}, ""},
		{"unknown merge status", fields{"mergeStateStatus": ""}, "wait"},
		{"unknown conclusion", fields{"statusCheckRollup": fields{"commit": fields{"oid": head}, "contexts": connectionOf(fields{
			"__typename": "CheckRun", "status": "COMPLETED", "checkSuite": fields{"commit": fields{"oid": head}},
		})}}, "wait"},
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

func TestPriorResolutionAlsoCoversACarriedRebuttal(t *testing.T) {
	body, err := os.ReadFile("../../dialect/testdata/coderabbit/reply-retained.md")
	if err != nil {
		t.Fatal(err)
	}
	s, p := queueFor(t, "coderabbit"), pullPage()
	bot := fields{"login": "coderabbitai", "__typename": "Bot"}
	review := fields{"fullDatabaseId": 9, "commit": fields{"oid": head}, "author": bot, "state": "COMMENTED", "submittedAt": at}
	thread := fields{"id": "abc", "isResolved": true,
		"comments": connectionOf(fields{"author": bot, "body": "Incorrect default", "createdAt": at, "pullRequestReview": review}),
		"latest":   connectionOf(fields{"viewerDidAuthor": true}, fields{"author": bot, "body": string(body), "createdAt": at}),
	}
	p["reviews"], p["reviewThreads"] = connectionOf(review), connectionOf(thread)
	if d := refresh(t, s, p); len(d.Findings) != 1 || d.Findings[0].ID != "thread-reply:abc" {
		t.Fatalf("missing rebuttal: %+v", d.Findings)
	}
	// The thread disappears on the first read after a push, then returns.
	next := strings.Repeat("a", 40)
	p["headRefOid"], p["reviewThreads"] = next, connectionOf()
	p["commits"] = connectionOf(fields{"commit": fields{"oid": next, "committedDate": at}})
	refresh(t, s, p)
	p["reviewThreads"] = connectionOf(thread)
	if d := refresh(t, s, p); !d.ConfirmationAfter.IsZero() || len(d.Findings) != 0 {
		t.Fatal("retiring an old reply spent the confirmation pass")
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

// Qodo keeps one comment for every run. Its date, not the comment's, says
// when it answered for an earlier commit.
func TestReusedSummaryWitnessesItsLatestRunOnAnEarlierHead(t *testing.T) {
	const reviewed = "728f536129a458a68de82b1697242b50f40afcba"
	body, err := os.ReadFile("../../dialect/testdata/v3/qodo-findings.md")
	if err != nil {
		t.Fatal(err)
	}
	run := time.Date(2026, 12, 22, 20, 3, 0, 0, time.UTC)
	p := pullPage()
	p["comments"] = connectionOf(fields{"fullDatabaseId": 7, "author": fields{"__typename": "Bot", "login": "qodo-code-review"},
		"createdAt": run.Add(-time.Hour), "updatedAt": run.Add(time.Hour), "body": string(body)})
	cfg := v3.Policy{Reviewers: catalog.Reviewers()}
	observe := func() (v3.Pull, []v3.Review) {
		t.Helper()
		pull, reviews, err := Observe(t.Context(), &fakeObserver{pages: []fields{p}, permission: "ADMIN"}, cfg, "org/app", 7, run.Add(2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return pull, reviews
	}
	pull, reviews := observe()
	if w := pull.Prior["qodo"]; len(reviews) != 0 || len(pull.Summaries) != 0 || w.Head != reviewed || !w.Observed.Equal(run) {
		t.Fatalf("prior = %+v, reviews = %+v", w, reviews)
	}
	p["headRefOid"] = reviewed
	delete(p, "commits")
	if pull, reviews = observe(); len(pull.Prior) != 0 || len(reviews) != 1 || reviews[0].Result != "findings" || reviews[0].Unbound ||
		!slices.Equal(pull.Summaries, []int64{7}) {
		t.Fatalf("current review = %+v, prior = %+v", reviews, pull.Prior)
	}
}
