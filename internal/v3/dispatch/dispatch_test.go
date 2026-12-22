package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

type data = map[string]any

func page(nodes ...data) data {
	if nodes == nil {
		nodes = []data{}
	}
	return data{"nodes": nodes, "totalCount": len(nodes), "pageInfo": data{"hasNextPage": false}}
}

type fakeClient struct {
	repo, pull  data
	body        string
	probe, post error
	sends       int
	reactions   []gh.Reaction
	reactionErr error
}

func (f *fakeClient) GraphQL(_ context.Context, q string, vars map[string]any, out any) error {
	if !strings.HasPrefix(q, "query ") || !strings.Contains(q, "viewerDidAuthor") || !strings.Contains(q, "lastEditedAt") ||
		!strings.Contains(q, "committedDate") && !strings.HasPrefix(q, "query RecoverReviewCommand(") ||
		vars["owner"] != "org" || vars["name"] != "app" || vars["number"] != 7 {
		return errors.New("unexpected query")
	}
	raw, err := json.Marshal(data{"repository": f.repo, "viewer": data{"login": "operator"}})
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (f *fakeClient) CheckCommentGateway(context.Context) error { return f.probe }

func (f *fakeClient) ListCommentReactions(_ context.Context, repo string, id int64) ([]gh.Reaction, error) {
	if repo != "org/app" || id != 501 {
		return nil, errors.New("unexpected reaction target")
	}
	return f.reactions, f.reactionErr
}

func (f *fakeClient) PostIssueCommentOnce(_ context.Context, repo string, pr int, body string) (gh.IssueComment, error) {
	f.sends++
	if repo != "org/app" || pr != 7 {
		return gh.IssueComment{}, errors.New("unexpected target")
	}
	f.body = body
	c := gh.IssueComment{ID: 812, Body: body, CreatedAt: time.Now().UTC()}
	c.User.Login = "operator"
	f.pull["comments"] = page(comment(body, c.CreatedAt))
	return c, f.post
}

func comment(body string, at time.Time) data {
	return data{"fullDatabaseId": "812", "author": data{"login": "operator", "__typename": "User"}, "viewerDidAuthor": true,
		"body": body, "createdAt": at, "updatedAt": at}
}

func fixture(name string) (Job, *fakeClient) {
	target := v3.Target{Repo: "org/app", PR: 7, Head: strings.Repeat("a", 40)}
	offer := v3.Offer{Request: v3.Request{Target: target, Reviewer: name}, ReviewerConfig: catalog.Reviewers()[name]}
	now := time.Now().UTC().Truncate(time.Second)
	j := Job{Receipt: v3.Receipt{Offer: offer, Handoff: 12}, Mode: "always", Actor: "Operator",
		StartedAt: now.Add(-20 * time.Minute), BaseHead: strings.Repeat("b", 40)}
	p := data{
		"number": 7, "headRefOid": target.Head, "headRefName": "feature", "baseRefOid": j.BaseHead, "baseRefName": "main",
		"headRepository": data{"nameWithOwner": target.Repo}, "stack": nil, "state": "OPEN", "author": data{"login": "alex", "__typename": "User"},
		"body": "", "isDraft": false, "updatedAt": now, "mergeStateStatus": "CLEAN", "mergeable": "MERGEABLE", "reviewDecision": nil,
		"commits": data{"nodes": []data{{"commit": data{"oid": target.Head, "committedDate": now.Add(-time.Hour)}}}},
		"labels":  page(), "reviews": page(), "comments": page(), "reviewThreads": page(), "statusCheckRollup": nil,
	}
	f := &fakeClient{pull: p, repo: data{"nameWithOwner": target.Repo, "viewerPermission": "ADMIN", "isArchived": false,
		"defaultBranchRef": data{"name": "main"}, "pullRequest": p}}
	return j, f
}

func allow() error { return nil }

func TestPolicyAliasUsesCanonicalReceipt(t *testing.T) {
	j, f := fixture("codex")
	j.Reviewer = "assistant"
	j.ReviewerConfig.Login = strings.ToUpper(j.ReviewerConfig.Login)
	j.ReservedAt = time.Now().UTC()
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || !strings.Contains(f.body, " "+j.Head+" codex 12 ") {
		t.Fatalf("aliased dispatch: %+v, %v, body %q", r, err, f.body)
	}
	j.Recover = true
	if r, err := Execute(t.Context(), f, j, nil); err != nil || r.Status != Adopted || r.CommentID != 812 {
		t.Fatalf("alias recovery: %+v, %v", r, err)
	}
	j.Handoff++
	j.Recover = false
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Adopted || f.sends != 1 {
		t.Fatalf("alias duplicated a prior command: %+v, %v", r, err)
	}
}

func TestContradictoryReceiptKeepsReservation(t *testing.T) {
	j, f := fixture("codex")
	f.post = &gh.CommentRefusal{Status: 422}
	if r, err := Execute(t.Context(), f, j, allow); err == nil || r.Status != Uncertain || f.sends != 1 {
		t.Fatalf("both a created comment and a refusal: %+v, %v", r, err)
	}
}

func TestLostResponseReconcilesOnlyExactOwnedReceipt(t *testing.T) {
	j, f := fixture("codex")
	j.ReservedAt = time.Now().UTC()
	f.post = errors.New("lost response")
	r, err := Execute(t.Context(), f, j, allow)
	if err == nil || r.Status != Uncertain || f.sends != 1 || !strings.HasPrefix(f.body, j.ReviewerConfig.Command+"\n\n") {
		t.Fatalf("ambiguous result = %+v, %v, body %q", r, err, f.body)
	}
	j.Recover, j.Mode = true, "never"
	f.probe = errors.New("read only")
	f.pull["state"] = "CLOSED"
	for _, test := range []struct {
		name string
		edit func(data)
		want string
	}{
		{"same", func(c data) {}, Adopted},
		{"other actor", func(c data) { c["author"] = data{"login": "visitor", "__typename": "User"} }, Uncertain},
		{"missing viewer witness", func(c data) { c["viewerDidAuthor"] = false }, Uncertain},
		{"edited", func(c data) { c["body"] = "changed " + f.body }, Uncertain},
		{"same-second edit", func(c data) { c["lastEditedAt"] = c["createdAt"] }, Uncertain},
		{"other receipt", func(c data) { c["body"] = strings.Replace(f.body, " 12 ", " 11 ", 1) }, Uncertain},
		{"unmarked", func(c data) { c["body"] = j.ReviewerConfig.Command }, Uncertain},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := comment(f.body, time.Now().UTC())
			test.edit(c)
			f.pull["comments"] = page(c)
			r, err := Execute(t.Context(), f, j, nil)
			if err != nil || r.Status != test.want || r.Status == Adopted && (r.CommentID != 812 || r.Actor != "operator") || f.sends != 1 {
				t.Fatalf("recovery = %+v, %v, sends=%d", r, err, f.sends)
			}
		})
	}
	f.pull["comments"] = page(comment(f.body, time.Now().UTC()))
	j.ReservedAt = j.ReservedAt.Add(-time.Second)
	if r, _ := Execute(t.Context(), f, j, nil); r.Status != Uncertain || f.sends != 1 {
		t.Fatal("reimported journal reused an unrelated command with the same sequence")
	}
	j.Recover, j.Replayed = false, true
	f.pull["state"], f.pull["comments"] = "OPEN", page()
	if r, _ := Execute(t.Context(), f, j, allow); r.Status != Uncertain || f.sends != 1 {
		t.Fatal("replayed receipt was reusable")
	}
}

func TestDispatchFences(t *testing.T) {
	for name, change := range map[string]func(*Job, *fakeClient){
		"mode":              func(j *Job, _ *fakeClient) { j.Mode = "never" },
		"unknown trigger":   func(j *Job, _ *fakeClient) { j.Mode = "auto" },
		"actor":             func(j *Job, _ *fakeClient) { j.Actor = "other" },
		"wrong reviewer":    func(j *Job, _ *fakeClient) { j.ReviewerConfig.Login = dialect.GreptileLogin },
		"command injection": func(j *Job, _ *fakeClient) { j.ReviewerConfig.Command += "\nsecond command" },
		"stale head":        func(j *Job, _ *fakeClient) { j.Head = strings.Repeat("c", 40) },
		"base changed":      func(j *Job, _ *fakeClient) { j.BaseHead = strings.Repeat("c", 40) },
		"no receipt":        func(j *Job, _ *fakeClient) { j.Handoff = 0 },
		"renamed":           func(_ *Job, f *fakeClient) { f.repo["nameWithOwner"] = "org/new" },
		"permissions":       func(_ *Job, f *fakeClient) { f.repo["viewerPermission"] = "WRITE" },
		"archived":          func(_ *Job, f *fakeClient) { f.repo["isArchived"] = true },
		"draft":             func(_ *Job, f *fakeClient) { f.pull["isDraft"] = true },
		"closed":            func(_ *Job, f *fakeClient) { f.pull["state"] = "CLOSED" },
		"behind":            func(_ *Job, f *fakeClient) { f.pull["mergeStateStatus"] = "BEHIND" },
		"skip marker":       func(_ *Job, f *fakeClient) { f.pull["body"] = "<!-- crq:skip-autoreview -->" },
		"skip author":       func(_ *Job, f *fakeClient) { f.pull["author"] = data{"login": "dependabot", "__typename": "Bot"} },
		"skip label": func(j *Job, f *fakeClient) {
			j.SkipLabels = map[string]bool{"skip": true}
			f.pull["labels"] = page(data{"name": "Skip"})
		},
		"policy drift": func(j *Job, f *fakeClient) {
			j.Expected = &v3.Pull{Target: j.Target, BaseHead: j.BaseHead, BaseBranch: "main", DefaultBranch: "main", HeadRepo: j.Repo, Branch: "feature", Author: "alex"}
			f.pull["labels"] = page(data{"name": "new"})
		},
		"incomplete":  func(_ *Job, f *fakeClient) { f.pull["comments"] = data{"totalCount": 1} },
		"old gateway": func(_ *Job, f *fakeClient) { f.probe = errors.New("no capability") },
	} {
		t.Run(name, func(t *testing.T) {
			j, f := fixture("codex")
			change(&j, f)
			if r, err := Execute(t.Context(), f, j, allow); r.Status != Blocked || f.sends != 0 {
				t.Fatalf("dispatch = %+v, %v, sends=%d", r, err, f.sends)
			}
		})
	}
	j, f := fixture("codex")
	stale := errors.New("reservation expired")
	if r, err := Execute(t.Context(), f, j, func() error { return stale }); r.Status != Blocked || !errors.Is(err, stale) || f.sends != 0 {
		t.Fatalf("stale reservation = %+v, %v", r, err)
	}
}

func TestDatedSummaryAtDispatch(t *testing.T) {
	body, err := os.ReadFile("../../dialect/testdata/codex/review-summary-completed.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		start time.Duration
		want  string
	}{
		{"unsolicited", 0, Blocked}, {"confirmation", 0, Posted}, {"retry", 0, Posted},
		{"same second", 250 * time.Millisecond, Posted}, {"witnessed", 2 * time.Second, Blocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, f := fixture("codex")
			cutoff := j.StartedAt.Add(time.Minute)
			switch tc.name {
			case "confirmation", "same second", "witnessed":
				j.ConfirmationAfter = cutoff
			case "retry":
				j.After = cutoff
			}
			completed := cutoff.Add(time.Minute)
			s := v3.New()
			if _, err := s.Apply(v3.Event{At: j.StartedAt, Policy: &v3.Policy{Reviewers: catalog.Reviewers()}}); err != nil {
				t.Fatal(err)
			}
			p := v3.Pull{Target: j.Target}
			e := v3.Event{At: completed, Version: v3.JournalVersion, Pull: &p, Snapshot: true}
			if tc.start != 0 {
				e.Reviews = []v3.Review{{Request: j.Request, CommentID: 812, DatedSummary: true, Result: "running", Observed: cutoff.Add(tc.start)}}
			}
			if _, err := s.Apply(e); err != nil {
				t.Fatal(err)
			}
			j.SummaryAllowed = func(c v3.ReviewSummary, after time.Time) bool { return s.SummaryAllowed(j.Key(), c, after) }
			report := strings.NewReplacer("4d9e8bca82123456789012345678901234567890", j.Head, "4d9e8bc", j.Head[:7],
				"2026-12-14T19:49:04.458235Z", completed.Format(time.RFC3339)).Replace(string(body))
			c := comment(report, cutoff.Add(time.Second))
			c["author"] = data{"__typename": "Bot", "login": dialect.NormalizeBotName(j.ReviewerConfig.Login)}
			c["updatedAt"], c["viewerDidAuthor"] = completed, false
			f.pull["comments"] = page(c)
			if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != tc.want || (tc.want == Posted) != (f.sends == 1) {
				t.Fatalf("unexpected decision on a dated reply: %+v, %v", r, err)
			}
		})
	}
}

func TestPriorCommandsAndRetry(t *testing.T) {
	j, f := fixture("codex")
	co, _ := dialect.CoReviewerByName("codex")
	at := j.StartedAt.Add(time.Minute)
	f.pull["comments"] = page(comment(co.TriggerAliases[0], at))
	j.Spent = func(id int64) bool { return id == 812 }
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("spent command = %+v, %v", r, err)
	}
	j.Spent = nil
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Adopted || r.CommentID != 812 || f.sends != 0 {
		t.Fatalf("adoption = %+v, %v", r, err)
	}
	j.After = at
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || f.sends != 1 {
		t.Fatalf("retry = %+v, %v", r, err)
	}
	j.Handoff++
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Adopted || f.sends != 1 {
		t.Fatalf("second reservation = %+v, %v", r, err)
	}
	j.Once = true
	f.pull["comments"] = page(comment(strings.Replace(f.body, j.Head, strings.Repeat("c", 40), 1), at.Add(time.Minute)))
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 1 {
		t.Fatalf("old head once = %+v, %v", r, err)
	}
}

func TestConfirmationRequiresFreshEvidence(t *testing.T) {
	j, f := fixture("coderabbit")
	body, err := os.ReadFile("../../dialect/testdata/coderabbit/completion-reply.md")
	if err != nil {
		t.Fatal(err)
	}
	at := j.StartedAt.Add(time.Minute)
	c := comment(string(body), at)
	c["author"] = data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "Bot"}
	c["viewerDidAuthor"] = false
	f.pull["comments"] = page(c)
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("completion = %+v, %v", r, err)
	}
	j.ConfirmationAfter = at.Add(time.Minute)
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || f.sends != 1 ||
		!strings.HasPrefix(f.body, dialect.ConfirmationReviewCommand(j.ReviewerConfig.Login, j.ReviewerConfig.Command)+"\n\n") {
		t.Fatalf("confirmation = %+v, %v, %q", r, err, f.body)
	}
}

func TestSelfHealRequiresBotActivityAndConfiguredGrace(t *testing.T) {
	j, f := fixture("greptile")
	j.Reviewer = "quality"
	j.Mode = "selfheal"
	prior := data{"fullDatabaseId": "37", "author": data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "User"},
		"state": "APPROVED", "submittedAt": j.StartedAt, "commit": data{"oid": strings.Repeat("c", 40)}}
	f.pull["reviews"] = page(prior)
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("spoofed reviewer = %+v, %v", r, err)
	}
	prior["author"].(data)["__typename"] = "Bot"
	j.Once = true
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("once = %+v, %v", r, err)
	}
	j.Once = false
	j.SelfHealGrace = 30 * time.Minute
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || r.RetryAt == nil || !r.RetryAt.Equal(j.StartedAt.Add(j.SelfHealGrace)) || f.sends != 0 {
		t.Fatalf("grace = %+v, %v", r, err)
	}
	j.SelfHealGrace = 0
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || f.sends != 1 {
		t.Fatalf("selfheal = %+v, %v", r, err)
	}
}

func TestConfirmationPreservesOnlyLiveReviewerActivity(t *testing.T) {
	j, f := fixture("codex")
	at := j.StartedAt.Add(time.Minute)
	j.ConfirmationAfter = at.Add(4 * time.Minute)
	body, err := os.ReadFile("../../dialect/testdata/codex/review-summary-running.md")
	if err != nil {
		t.Fatal(err)
	}
	actor := data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "Bot"}
	c := comment(strings.ReplaceAll(string(body), "15d9ec9", j.Head[:7]), at)
	c["author"], c["viewerDidAuthor"] = actor, false
	f.pull["comments"] = page(c)
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("live review = %+v, %v", r, err)
	}
	f.pull["reviews"] = page(data{"fullDatabaseId": "17", "author": actor, "state": "APPROVED", "submittedAt": at.Add(time.Minute), "commit": data{"oid": j.Head}})
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || f.sends != 1 {
		t.Fatalf("completed before confirmation = %+v, %v", r, err)
	}
}

func TestPriorRefusalCannotEndAnActiveReview(t *testing.T) {
	j, _ := fixture("coderabbit")
	now := time.Now().UTC()
	j.ConfirmationAfter = now.Add(-time.Minute)
	reset := now.Add(-time.Hour)
	v := github.DispatchView{Reviews: []v3.Review{
		{Result: "running", Observed: reset.Add(-3 * time.Minute)},
		{Result: "retry", Unbound: true, CommentID: 1, RefusedRun: &v3.RefusedRun{Head: strings.Repeat("e", 40), ID: "other"},
			CommentCreatedAt: reset.Add(-2 * time.Minute), Observed: reset.Add(-time.Minute), RetryAt: &reset},
	}}
	if got := j.authorize(v, crq.Config{}, now); got.Status != Blocked {
		t.Fatalf("the earlier head's refusal allowed a duplicate command: %+v", got)
	}
}

func TestConfirmationUsesCheckStart(t *testing.T) {
	for _, tc := range []struct {
		start time.Duration
		want  string
	}{{-time.Second, Posted}, {0, Posted}, {time.Second, Blocked}} {
		j, f := fixture("bugbot")
		j.ConfirmationAfter = j.StartedAt.Add(time.Minute)
		run := reviewerCheck(j, "SUCCESS", j.ConfirmationAfter.Add(time.Minute))
		run["startedAt"], run["title"] = j.ConfirmationAfter.Add(tc.start), "No issues found"
		f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(run)}
		if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != tc.want || (f.sends == 1) != (tc.want == Posted) {
			t.Fatalf("start relative to confirmation %s: %+v, %v", tc.start, r, err)
		}
	}
}

func TestConfirmationPreservesOverlappingChecks(t *testing.T) {
	j, f := fixture("bugbot")
	j.ConfirmationAfter = j.StartedAt.Add(time.Minute)
	done := reviewerCheck(j, "SUCCESS", j.ConfirmationAfter.Add(time.Minute))
	done["title"] = "No issues found"
	live := reviewerCheck(j, "", time.Time{})
	live["id"], live["status"], live["startedAt"] = "newer", "IN_PROGRESS", j.ConfirmationAfter.Add(-time.Second)
	f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(live, done)}
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("overlapping check: %+v, %v", r, err)
	}
}

func TestMissingCheckStartUsesCompletionInsteadOfSuite(t *testing.T) {
	j, f := fixture("bugbot")
	j.ConfirmationAfter = j.StartedAt.Add(time.Minute)
	done := reviewerCheck(j, "SUCCESS", j.ConfirmationAfter.Add(time.Minute))
	done["title"], done["startedAt"] = "No issues found", nil
	done["checkSuite"].(data)["createdAt"] = j.StartedAt
	f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(done)}
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("check without its own start: %+v, %v", r, err)
	}
}

func TestLateSummaryOnlySettlesEarlierActivity(t *testing.T) {
	body, err := os.ReadFile("../../dialect/testdata/greptile/summary-clean.md")
	if err != nil {
		t.Fatal(err)
	}
	j, f := fixture("greptile")
	j.ConfirmationAfter = j.StartedAt.Add(time.Minute)
	check := reviewerCheck(j, "", time.Time{})
	check["status"] = "IN_PROGRESS"
	f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(check)}
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("unanswered check: %+v, %v", r, err)
	}
	old := dialect.V3ReviewedCommit(j.ReviewerConfig.Login, string(body))
	c := comment(strings.ReplaceAll(string(body), old, j.Head), j.StartedAt)
	c["author"], c["viewerDidAuthor"] = data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "Bot"}, false
	c["updatedAt"] = j.ConfirmationAfter.Add(time.Minute)
	f.pull["comments"] = page(c)
	check["startedAt"] = j.ConfirmationAfter.Add(time.Second)
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("newer check: %+v, %v", r, err)
	}
	check["startedAt"] = j.StartedAt
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || f.sends != 1 {
		t.Fatalf("completed earlier check: %+v, %v", r, err)
	}
}

func TestCommandCooldownUsesBodyTime(t *testing.T) {
	body, err := os.ReadFile("../../dialect/testdata/coderabbit/command-quota.md")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, edited := range []bool{false, true} {
		j, f := fixture("coderabbit")
		c := comment(string(body), now.Add(-2*time.Hour))
		c["author"], c["viewerDidAuthor"] = data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "Bot"}, false
		c["updatedAt"] = now
		if edited {
			c["lastEditedAt"] = now.Add(-time.Minute)
		}
		f.pull["comments"] = page(c)
		r, err := Execute(t.Context(), f, j, allow)
		if edited {
			if err != nil || r.Status != Blocked || !r.ReviewerUntil.Equal(now.Add(59*time.Minute)) || f.sends != 0 {
				t.Fatalf("body edit lost its reset: %+v %v", r, err)
			}
		} else if err != nil || r.Status != Posted || f.sends != 1 {
			t.Fatalf("metadata renewed an old cooldown: %+v %v", r, err)
		}
	}
}

func TestDispatchFreshCheckAndCooldown(t *testing.T) {
	j, f := fixture("greptile")
	j.Mode = "selfheal"
	run := data{"__typename": "CheckRun", "id": "x", "name": j.ReviewerConfig.CheckName, "status": "IN_PROGRESS", "startedAt": j.StartedAt,
		"checkSuite": data{"app": data{"slug": j.ReviewerConfig.AppSlug}, "commit": data{"oid": j.Head}}}
	f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(run)}
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("active check = %+v, %v", r, err)
	}
	run["status"], run["completedAt"] = "COMPLETED", j.StartedAt.Add(time.Minute)
	for _, conclusion := range []string{"SKIPPED", "ACTION_REQUIRED", "UNRECOGNIZED"} {
		run["conclusion"] = conclusion
		if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
			t.Fatalf("%s check = %+v, %v", conclusion, r, err)
		}
	}
	run["conclusion"] = "FAILURE"
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || f.sends != 1 {
		t.Fatalf("failed check = %+v, %v", r, err)
	}

	j, f = fixture("coderabbit")
	body, err := os.ReadFile("../../dialect/testdata/coderabbit/rate-limit-no-window.md")
	if err != nil {
		t.Fatal(err)
	}
	c := comment(string(body), j.StartedAt)
	c["author"], c["viewerDidAuthor"] = data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "Bot"}, false
	f.pull["comments"] = page(c)
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || r.RetryAt == nil || f.sends != 0 {
		t.Fatalf("cooldown = %+v, %v", r, err)
	}
}

// Live dispatch must validate the entire observation. Recovery needs only a
// complete, authenticated walk of the original PR's issue comments.
func TestReceiptSurvivesInvalidCheckTimesAndHeadAdvance(t *testing.T) {
	j, f := fixture("greptile")
	j.ReservedAt = j.StartedAt
	cmd, _ := j.trigger()
	matching := comment(cmd.body, j.StartedAt.Add(time.Minute))
	f.pull["comments"] = page(matching)
	check := reviewerCheck(j, "SUCCESS", j.StartedAt.Add(-time.Second))
	f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(check)}
	if r, err := Execute(t.Context(), f, j, allow); err == nil || r.Status != Blocked || f.sends != 0 {
		t.Fatalf("live request used inconsistent check times: %+v, %v", r, err)
	}
	j.Recover = true
	if r, err := Execute(t.Context(), f, j, nil); err != nil || r.Status != Adopted || f.sends != 0 {
		t.Fatalf("unrelated check stranded the receipt: %+v, %v", r, err)
	}
	next := j.Target
	next.Head = strings.Repeat("c", 40)
	j.Expected = &v3.Pull{Target: next}
	f.pull["headRefOid"] = next.Head
	first := page(matching)
	first["totalCount"] = 2
	first["pageInfo"] = data{"hasNextPage": true, "endCursor": "next"}
	f.pull["comments"] = first
	other := comment("unrelated", j.StartedAt)
	other["fullDatabaseId"] = "813"
	tail := page(other)
	tail["totalCount"] = 2
	pager := &receiptPager{fakeClient: f, tail: tail}
	if r, err := Execute(t.Context(), pager, j, nil); err != nil || r.Status != Adopted || r.CommentID != 812 || pager.pages != 2 || f.sends != 0 {
		t.Fatalf("did not reconcile across the push: %+v, %v, pages %d", r, err, pager.pages)
	}
	f.pull["comments"], pager.pages = first, 0
	other["fullDatabaseId"] = "812"
	if r, err := Execute(t.Context(), pager, j, nil); err == nil || r.Status != Uncertain || f.sends != 0 {
		t.Fatalf("repeated row hid a missing comment: %+v, %v", r, err)
	}
}

type receiptPager struct {
	*fakeClient
	tail  data
	pages int
}

func (p *receiptPager) GraphQL(ctx context.Context, q string, vars map[string]any, out any) error {
	if strings.Contains(q, "statusCheckRollup") || strings.Contains(q, "committedDate") {
		return errors.New("unrelated evidence unavailable")
	}
	p.pages++
	if vars["Comments"] == "next" {
		p.pull["comments"] = p.tail
	}
	return p.fakeClient.GraphQL(ctx, q, vars, out)
}

func reviewerCheck(j Job, conclusion string, at time.Time) data {
	slug, name := j.ReviewerConfig.AppSlug, j.ReviewerConfig.CheckName
	if j.ReviewerConfig.Login == dialect.CodeRabbitLogin {
		slug, name = dialect.NormalizeBotName(dialect.CodeRabbitLogin), j.Reviewer
	}
	return data{"__typename": "CheckRun", "id": "run", "status": "COMPLETED", "name": name, "conclusion": conclusion,
		"startedAt": j.StartedAt, "completedAt": at, "checkSuite": data{"app": data{"slug": slug}, "commit": data{"oid": j.Head}}}
}

func TestNewestAutomaticFailureCanSelfHeal(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		approval               time.Duration
		pending, once, confirm bool
		want                   string
	}{
		{"older approval", time.Minute, false, false, false, Posted},
		{"simultaneous approval", 2 * time.Minute, false, false, false, Blocked},
		{"later approval", 3 * time.Minute, false, false, false, Blocked},
		{"pending review", time.Minute, true, false, false, Blocked},
		{"prior head answered once", time.Minute, false, true, false, Blocked},
		{"explicit confirmation", time.Minute, false, true, true, Posted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, f := fixture("greptile")
			j.Mode, j.Once = "selfheal", tc.once
			if tc.confirm {
				j.ConfirmationAfter = j.StartedAt.Add(90 * time.Second)
			}
			actor := data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "Bot"}
			reviews := []data{{"fullDatabaseId": "6", "author": actor, "state": "APPROVED", "submittedAt": j.StartedAt.Add(tc.approval), "commit": data{"oid": j.Head}}}
			if tc.pending {
				reviews = append(reviews, data{"fullDatabaseId": "7", "author": actor, "state": "PENDING", "commit": data{"oid": j.Head}})
			}
			if tc.once {
				reviews = append(reviews, data{"fullDatabaseId": "8", "author": actor, "state": "APPROVED", "submittedAt": j.StartedAt, "commit": data{"oid": strings.Repeat("d", 40)}})
			}
			f.pull["reviews"] = page(reviews...)
			failed := reviewerCheck(j, "FAILURE", j.StartedAt.Add(2*time.Minute))
			if tc.approval == 2*time.Minute || tc.once {
				j.After = j.StartedAt.Add(2 * time.Minute) // writer already observed this failure
			}
			f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(failed)}
			if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != tc.want || (tc.want == Posted) != (f.sends == 1) {
				t.Fatalf("result = %+v, %v, sends=%d", r, err, f.sends)
			}
		})
	}
}

func TestAutomaticReviewDisabledStillAllowsAnExplicitRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		want string
	}{
		{"review-skipped-auto-reviews-disabled", time.Minute, Posted},
		{"completion-reply", time.Minute, Blocked},
		{"summary-only-free-plan", -2 * time.Hour, Blocked},
		{"review-skipped-too-many-files", time.Minute, Blocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, f := fixture("coderabbit")
			run := reviewerCheck(j, "SKIPPED", j.StartedAt.Add(-time.Second))
			f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(run)}
			raw, err := os.ReadFile("../../dialect/testdata/coderabbit/" + tc.name + ".md")
			if err != nil {
				t.Fatal(err)
			}
			body := string(raw)
			if tc.want == Posted {
				// The corpus captured two independent notices in one comment.
				// Remove the separate summary-only footer in the eligible case.
				body, _, _ = strings.Cut(body, "\n---\n")
			}
			if sha := dialect.ReviewSkippedHeadSHA(body); sha != "" {
				body = strings.ReplaceAll(body, sha, j.Head)
			}
			c := comment(body, j.StartedAt.Add(tc.age))
			c["author"], c["viewerDidAuthor"] = data{"login": dialect.NormalizeBotName(dialect.CodeRabbitLogin), "__typename": "Bot"}, false
			f.pull["comments"] = page(c)
			if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != tc.want || (tc.want == Posted) != (f.sends == 1) {
				t.Fatalf("result = %+v, %v, sends=%d", r, err, f.sends)
			}
		})
	}
}

func TestSilentRetryFinalObservation(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile("../../dialect/testdata/codex/" + name + ".md")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	notice, limit := read("review-error"), read("usage-limit")
	running, completed := read("review-summary-running-v1"), read("review-summary-completed")
	for _, tc := range []struct {
		name string
		want string
	}{
		{"only old summary", Posted}, {"transient error", Posted}, {"error during review", Blocked},
		{"usage limit", Blocked}, {"missing receipt", Blocked}, {"edited receipt", Blocked},
		{"same-second edit", Blocked}, {"instructions", Blocked},
		{"other owner", Blocked}, {"another request", Blocked}, {"reaction", Blocked}, {"reaction read failed", Blocked},
		{"late submission", Blocked}, {"completion without start", Blocked}, {"lost retry response", Uncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, f := fixture("codex")
			j.ReservedAt = j.StartedAt
			first, _ := j.trigger()
			posted := j.StartedAt.Add(time.Second)
			j.RetryOf = &v3.Command{Receipt: j.Receipt, ReservedAt: j.ReservedAt,
				Outcome: &v3.Delivery{Handoff: j.Handoff, Status: Posted, CommentID: 501, Actor: "operator", CreatedAt: posted}}
			j.Handoff, j.After, j.ReservedAt = 24, posted, posted.Add(15*time.Minute)
			j.Spent = func(id int64) bool { return id == 501 }
			original := comment(first.body, posted)
			original["fullDatabaseId"] = "501"
			comments := []data{original}
			actor := data{"login": dialect.NormalizeBotName(j.ReviewerConfig.Login), "__typename": "Bot"}
			at := posted.Add(time.Minute)
			add := func(id, body string) {
				bot := comment(body, at)
				bot["fullDatabaseId"], bot["author"], bot["viewerDidAuthor"] = id, actor, false
				comments = append(comments, bot)
			}
			here := strings.NewReplacer("4d9e8bca82123456789012345678901234567890", j.Head, "4d9e8bc", j.Head[:7],
				"2026-12-14T19:49:04.458235Z", at.Format(time.RFC3339),
				"2026-12-14T19:14:54.500432Z", at.Format(time.RFC3339))
			switch tc.name {
			case "only old summary":
				add("503", completed)
			case "transient error":
				add("503", notice)
			case "error during review":
				add("503", notice)
				add("504", here.Replace(running))
			case "usage limit":
				add("503", limit)
			case "missing receipt":
				comments = nil
			case "edited receipt":
				original["updatedAt"] = at
			case "same-second edit":
				original["lastEditedAt"] = posted
			case "other owner":
				original["viewerDidAuthor"] = false
			case "another request":
				comments = append(comments, comment(j.ReviewerConfig.Command, posted))
			case "instructions":
				co, _ := dialect.CoReviewerByName(j.ReviewerConfig.Login)
				other := comment(co.TriggerAliases[0]+"\n\nPlease focus on the updated files.", at)
				other["viewerDidAuthor"], other["authorAssociation"] = false, "COLLABORATOR"
				other["author"] = data{"login": "teammate", "__typename": "User"}
				comments = append(comments, other)
			case "reaction":
				var ack gh.Reaction
				ack.User.Login, ack.Content = j.ReviewerConfig.Login, "eyes"
				f.reactions = []gh.Reaction{ack}
			case "reaction read failed":
				f.reactionErr = errors.New("interrupted")
			case "late submission":
				f.pull["reviews"] = page(data{"fullDatabaseId": "17", "author": actor, "state": "APPROVED", "submittedAt": at, "commit": data{"oid": j.Head}})
			case "completion without start":
				add("503", here.Replace(completed))
			case "lost retry response":
				f.post = errors.New("lost reply")
			}
			f.pull["comments"] = page(comments...)
			result, err := Execute(t.Context(), f, j, allow)
			if result.Status != tc.want || (err != nil) != (tc.name == "reaction read failed" || tc.want == Uncertain) ||
				(f.sends == 1) != (tc.want != Blocked) || f.sends > 1 {
				t.Fatalf("unexpected retry: %+v, %v, sends=%d", result, err, f.sends)
			}
			if tc.want == Uncertain {
				j.Recover = true
				comments = append(comments, comment(f.body, time.Now().UTC()))
				f.pull["comments"] = page(comments...)
				if got, err := Execute(t.Context(), f, j, nil); err != nil || got.Status != Adopted || got.CommentID != 812 || f.sends != 1 {
					t.Fatalf("did not reconcile only the new receipt: %+v, %v", got, err)
				}
			}
		})
	}
}

// What a reviewer said while its account was out, and the request it could
// not serve, must not stop the first request after the account came back.
func TestReturnedAccountCanBeAsked(t *testing.T) {
	fixtures := func(name string) string {
		body, err := os.ReadFile("../../dialect/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	for _, name := range []string{"codex", "greptile"} {
		notice := map[string]string{"codex": "codex/usage-limit.md", "greptile": "greptile/credits-exhausted.md"}[name]
		j, f := fixture(name)
		refused := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
		old := comment(j.ReviewerConfig.Command+"\n\n<!-- crq:v3-review "+j.Head+" "+name+" 4 5 -->", refused.Add(-time.Minute))
		old["fullDatabaseId"] = "501"
		login := strings.TrimSuffix(j.ReviewerConfig.Login, "[bot]")
		f.pull["comments"] = page(old, data{"fullDatabaseId": "502", "author": data{"login": login, "__typename": "Bot"},
			"body": fixtures(notice), "createdAt": refused, "updatedAt": refused})
		j.Spent = func(id int64) bool { return id == 501 }
		if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
			t.Fatalf("%s was asked while its account is out: %+v, %v", name, r, err)
		}
		j.AccountBack = refused.Add(-time.Second)
		if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked || f.sends != 0 {
			t.Fatalf("%s: a refusal after the return did not count: %+v, %v", name, r, err)
		}
		j.AccountBack = refused
		if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted || f.sends != 1 {
			t.Fatalf("%s was not asked again: %+v, %v", name, r, err)
		}
	}
}

func TestReturnedAccountIgnoresItsBillingCheck(t *testing.T) {
	j, f := fixture("macroscope")
	var run struct {
		Name   string
		Output struct{ Title, Summary string }
	}
	raw, err := os.ReadFile("../../dialect/testdata/macroscope/check-correctness-skipped-billing.json")
	if err == nil {
		err = json.Unmarshal(raw, &run)
	}
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)
	check := reviewerCheck(j, "SKIPPED", at)
	check["name"], check["title"], check["summary"] = run.Name, run.Output.Title, run.Output.Summary
	f.pull["statusCheckRollup"] = data{"commit": data{"oid": j.Head}, "contexts": page(check)}
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Blocked {
		t.Fatalf("a billing check did not count: %+v, %v", r, err)
	}
	j.AccountBack = at
	if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != Posted {
		t.Fatalf("a billing check from before the return still blocks: %+v, %v", r, err)
	}
}

// Qodo answers in an issue comment. An answer that lands after the writer
// reserved the request still has to stop the command.
func TestPublishedReviewStopsARedundantCommand(t *testing.T) {
	const reviewed = "f1c8ee86757429fbc5ca5222fa4c493ee98a2953"
	for file, want := range map[string]string{"qodo-clean.md": Blocked, "qodo-billing.md": Posted} {
		body, err := os.ReadFile("../../dialect/testdata/v3/" + file)
		if err != nil {
			t.Fatal(err)
		}
		j, f := fixture("qodo-oss")
		at := j.StartedAt.Add(time.Minute)
		c := comment(strings.NewReplacer(reviewed, j.Head, "Dec 22, 2026 20:20 UTC", at.UTC().Format("Jan 2, 2006 15:04 UTC")).Replace(string(body)), at)
		c["author"] = data{"__typename": "Bot", "login": dialect.NormalizeBotName(j.ReviewerConfig.Login)}
		c["viewerDidAuthor"] = false
		f.pull["comments"] = page(c)
		j.AccountBack = at.Add(time.Second) // an ended subscription was renewed
		if r, err := Execute(t.Context(), f, j, allow); err != nil || r.Status != want || (want == Posted) != (f.sends == 1) {
			t.Errorf("%s: %+v, %v", file, r, err)
		}
	}
}
