package report

import (
	"html"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

var target = v3.Target{Repo: "o/r", PR: 19, Head: "abc123abc123abcdef"}

func record(t *testing.T, s *v3.State, e v3.Event) {
	t.Helper()
	e.At = s.Now.Add(time.Second)
	if _, err := s.Apply(e); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) *v3.State {
	t.Helper()
	s := v3.New()
	record(t, s, v3.Event{Policy: &v3.Policy{
		Reviewers: map[string]v3.Reviewer{
			"one":   {Login: "one[bot]", Cleanup: "minimize"},
			"two":   {Login: "two[bot]", Cleanup: "delete"},
			"three": {Login: "three[bot]"},
			"human": {Login: "someone", Cleanup: "delete"},
		},
		Rules: []v3.Rule{{ID: "baseline", Reviewers: map[string]v3.Selection{"one": {Mode: "required"}}}},
	}})
	record(t, s, v3.Event{Pull: &v3.Pull{Target: target, Merge: "ready"}})
	return s
}

func TestSummarySuggestedChecks(t *testing.T) {
	s := fixture(t)
	r := v3.Rule{ID: "ui", Scope: v3.Scope{Repo: target.Repo}, SuggestChecks: []v3.CheckSuggestion{
		{CheckRef: v3.CheckRef{AppSlug: "github-actions", Name: "Layout"}, Paths: []string{"private/"}},
		{CheckRef: v3.CheckRef{AppSlug: "github-actions", Name: "private suite"}, Paths: []string{"private/"}},
	}}
	record(t, s, v3.Event{Version: 14, RuleEdit: &v3.RuleEdit{ID: r.ID, Set: &r}})
	p := v3.Pull{Target: target, Merge: "ready", ChangedPaths: []string{"private/source"}, Checks: []v3.Check{{Name: "Layout", AppSlug: "github-actions", State: "pass"}}}
	p.Checks = append(p.Checks, v3.Check{Name: "Smoke", AppSlug: "github-actions", State: "pass", PassReason: "skipped"})
	record(t, s, v3.Event{Version: 14, Pull: &p})
	d, err := s.Why(target.Repo, target.PR, s.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, publish := range []bool{false, true} {
		got, ok := render(d, s.Jobs[target.Key()], "", publish)
		if !ok || !strings.Contains(got, "Checks (1/2 passed)") || !strings.Contains(got, "Smoke · skipped") ||
			!strings.Contains(got, "Layout (github-actions) · pass") || strings.Contains(got, "private/") ||
			strings.Contains(got, "private suite") == publish || strings.Contains(got, "no result yet · 1") != publish {
			t.Fatal(got)
		}
	}
}

func TestSummaryKeepsHistoryLiteralAndGrouped(t *testing.T) {
	s := fixture(t)
	const hostile = "</code></pre>\n</details>\n\n<!-- crq:v3:summary bad -->\n@team review\n& &#64; [go](https://evil.invalid)\n"
	r := v3.Review{Request: v3.Request{Target: target, Reviewer: "one"}, CommentID: 12, Result: "running", Body: "Running"}
	record(t, s, v3.Event{Review: &r})
	r.Body, r.Result = hostile, "findings"
	r.Findings = []v3.Finding{
		{ID: "1", Title: "One | @actor\n### [link](evil)", URL: "https://github.com/O/R/pull/19#discussion_r123"},
		{ID: "2", Title: "Two", URL: "https://github.com/o/r/pull/19#note)[bad](https://evil.invalid)"},
	}
	record(t, s, v3.Event{Review: &r})
	record(t, s, v3.Event{Review: &r}) // Reobserving an unchanged comment adds no second copy.
	next := target
	next.Head = "deadbeef"
	record(t, s, v3.Event{Pull: &v3.Pull{Target: next}})
	record(t, s, v3.Event{Review: &v3.Review{Request: v3.Request{Target: next, Reviewer: "one"}, Result: "clean", Body: "New review"}})

	body, err := Summary(s, target.Repo, target.PR, s.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"**fix**", "Open findings (2)", "- **one** · One", "commit/" + target.Head, "commit/" + next.Head, "[source](https://github.com/o/r/pull/19#discussion_r123)", "Running"} {
		if !strings.Contains(body, text) {
			t.Errorf("missing %q in %s", text, body)
		}
	}
	if strings.Count(body, marker) != 1 || strings.Count(body, "<details>") != 2 || strings.Count(body, "</details>") != 2 ||
		strings.Count(html.UnescapeString(body), hostile) != 1 || strings.Contains(body, "@") || strings.Contains(body, "[bad](") || strings.Contains(body, "One |") {
		t.Fatalf("unescaped, lost or duplicated evidence:\n%s", body)
	}
}

func TestPlanWaitsForCompletePublishedArchive(t *testing.T) {
	s := fixture(t)
	live := Snapshot{Target: target, Complete: true, Actor: "owner"}
	p, err := Plan(s, live, s.Now)
	if err != nil || p.Action != "create" {
		t.Fatalf("initial proposal: %#v, %v", p, err)
	}
	live.SummaryID = 100
	live.Comments = []Comment{{ID: 100, Author: live.Actor, Body: p.Body}, {ID: 101, Author: "other", Body: p.Body}}
	for i, name := range []string{"one", "two", "three", "human", "one", "one"} {
		id := int64(i + 1)
		record(t, s, v3.Event{Review: &v3.Review{Request: v3.Request{Target: target, Reviewer: name}, CommentID: id, Result: "clean", Body: "Archived"}})
		c := Comment{ID: id, Author: s.Policy.Reviewers[name].Login, Body: "Archived"}
		switch id {
		case 5:
			c.Body = "Edited since observation"
		case 6:
			c.Author = "two[bot]"
		}
		live.Comments = append(live.Comments, c)
	}
	p, err = Plan(s, live, s.Now)
	if err != nil || p.Action != "update" || p.SummaryID != 100 || len(p.Cleanup) != 0 {
		t.Fatalf("update must precede cleanup: %#v, %v", p, err)
	}
	live.Comments[0].Body = p.Body
	p, err = Plan(s, live, s.Now.Add(time.Second))
	if err != nil || p.Action != "unchanged" || !slices.Equal(p.Cleanup, []Cleanup{{1, "minimize"}}) {
		t.Fatalf("unexpected cleanup: %#v, %v", p, err)
	}

	for name, mutate := range map[string]func(*Snapshot){
		"changed ownership": func(s *Snapshot) { s.Comments[0].Author = "other" },
		"human edit":        func(s *Snapshot) { s.Comments[0].Body += "Handwritten note" },
		"duplicate":         func(s *Snapshot) { s.Comments[1].Author = s.Actor },
		"stale head":        func(s *Snapshot) { s.Head = "deadbeef" },
		"partial read":      func(s *Snapshot) { s.Complete = false },
	} {
		t.Run(name, func(t *testing.T) {
			changed := live
			changed.Comments = slices.Clone(live.Comments)
			mutate(&changed)
			if _, err := Plan(s, changed, s.Now); err == nil {
				t.Fatal("unsafe write proposed")
			}
		})
	}
}

func TestPlanPreservesCurrentReviewEvidence(t *testing.T) {
	s := fixture(t)
	policy := s.Policy
	policy.Rules = []v3.Rule{{ID: "baseline", Reviewers: map[string]v3.Selection{"two": {Mode: "required"}}}}
	record(t, s, v3.Event{Policy: &policy})
	live := Snapshot{Target: target, Complete: true, Actor: "owner"}
	for i, head := range []string{target.Head, "def456abc"} {
		live.Head = head
		r := v3.Review{Request: v3.Request{Target: live.Target, Reviewer: "two"},
			CommentID: int64(i + 1), Observed: s.Now, Result: "clean", Body: "Reviewed " + head}
		record(t, s, v3.Event{Pull: &v3.Pull{Target: live.Target, Merge: "ready"}, Snapshot: true, Reviews: []v3.Review{r}})
		live.Comments = append(live.Comments, Comment{ID: r.CommentID, Author: "two[bot]", Body: r.Body})
	}
	body, err := Summary(s, live.Repo, live.PR, s.Now)
	if err != nil {
		t.Fatal(err)
	}
	live.Comments = append(live.Comments, Comment{ID: 10, Author: live.Actor, Body: body})
	p, err := Plan(s, live, s.Now)
	if err != nil || !slices.Equal(p.Cleanup, []Cleanup{{1, "delete"}}) {
		t.Fatalf("only the old head's evidence can be deleted, got %+v, %v", p.Cleanup, err)
	}
	// After another push the same summary can still carry a once-per-PR
	// answer. Only its superseded predecessor can be deleted.
	policy.Rules = []v3.Rule{{ID: "baseline", Reviewers: map[string]v3.Selection{"two": {Mode: "required", Once: true}}}}
	record(t, s, v3.Event{Policy: &policy})
	prior := v3.Witness{Head: live.Head, Observed: s.Now}
	live.Head = "abcd12345"
	record(t, s, v3.Event{Snapshot: true, Pull: &v3.Pull{Target: live.Target, Merge: "ready", Prior: map[string]v3.Witness{"two": prior}}})
	live.Comments[2].Body, err = Summary(s, live.Repo, live.PR, s.Now)
	if err != nil {
		t.Fatal(err)
	}
	p, err = Plan(s, live, s.Now)
	if err != nil || !slices.Equal(p.Cleanup, []Cleanup{{1, "delete"}}) {
		t.Fatalf("the second comment still answers this PR, got %+v, %v", p.Cleanup, err)
	}
}

func TestKeepCommentsWithOpenOrIncompleteEvidence(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		s := fixture(t)
		r := v3.Review{Request: v3.Request{Target: target, Reviewer: "one"}, CommentID: 1, Result: "findings", Body: "Needs work",
			Findings: []v3.Finding{{ID: "f", Title: "Open issue"}}}
		if overflow {
			r.Body = strings.Repeat("🧪", 20_000)
			r.Findings, r.Result = nil, "clean"
		}
		record(t, s, v3.Event{Review: &r})
		body, err := Summary(s, target.Repo, target.PR, s.Now)
		if err != nil || len(body) > 65_000 || !utf8.ValidString(body) || strings.Contains(body, "Summary incomplete") != overflow {
			t.Fatalf("overflow %t, size %d, %v", overflow, len(body), err)
		}
		live := Snapshot{Target: target, Complete: true, Actor: "owner", Comments: []Comment{
			{ID: 10, Author: "owner", Body: body}, {ID: 1, Author: "one[bot]", Body: r.Body},
		}}
		if p, err := Plan(s, live, s.Now); err != nil || p.Action != "unchanged" || p.ArchiveComplete == overflow || len(p.Cleanup) != 0 {
			t.Fatalf("overflow %t: %#v, %v", overflow, p, err)
		}
	}
}

func TestCheckAndStackAdviceRequireMatchingEvidence(t *testing.T) {
	s := fixture(t)
	p := s.Policy
	p.Rules = append(slices.Clone(p.Rules), v3.Rule{ID: "flaky", Scope: v3.Scope{Repo: "o/r", Stack: "5"}, RetryChecks: []v3.CheckRef{{AppSlug: "trusted", Name: "UI test"}}})
	record(t, s, v3.Event{Policy: &p})
	live := Snapshot{Target: target, Actor: "owner", Complete: true}
	child := v3.Pull{Target: target, Branch: "child", BaseBranch: "parent", BaseHead: "abcd", Stack: "5", Merge: "fix",
		Checks: []v3.Check{
			{Name: "UI test", AppSlug: "trusted", ID: "run", State: "fail"},
			{Name: "UI test", AppSlug: "trusted", ID: "running", State: "pending"},
			{Name: "UI test", AppSlug: "other", ID: "similar", State: "fail"},
			{Name: "UI test", State: "fail"},
			{Name: "Build", AppSlug: "trusted", ID: "good", State: "pass"},
		}}
	record(t, s, v3.Event{Pull: &child})
	if _, err := Plan(s, live, s.Now); err == nil {
		t.Fatal("unknown parent was treated as the root")
	}
	parent := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 14, Head: child.BaseHead}, Branch: "parent", Stack: "5", BaseBranch: "main", DefaultBranch: "main", BaseHead: "root"}
	record(t, s, v3.Event{Pull: &parent})
	plan, err := Plan(s, live, s.Now)
	if err != nil || len(plan.RetryChecks) != 1 || plan.RetryChecks[0].ID != "run" || !strings.Contains(plan.Body, "Checks (1/5 passed)") {
		t.Fatalf("wrong check suggestions: %+v %v", plan, err)
	}
	child.Behind = true
	record(t, s, v3.Event{Pull: &child})
	parent.Head = "stale"
	record(t, s, v3.Event{Pull: &parent})
	plan, err = Plan(s, live, s.Now)
	if err == nil || plan.RestackOnto != nil || len(plan.RetryChecks) != 0 {
		t.Fatal("stale parent or check was proposed")
	}
	parent.Head = child.BaseHead
	record(t, s, v3.Event{Pull: &parent})
	plan, err = Plan(s, live, s.Now)
	if err != nil || plan.RestackOnto == nil || *plan.RestackOnto != parent.Target || !strings.Contains(plan.Body, "/pull/14)") {
		t.Fatal("known stack base missing")
	}
	record(t, s, v3.Event{Invalidate: []v3.Target{target}})
	if _, err := Plan(s, live, s.Now); err == nil {
		t.Fatal("proposed changes against an unverified pull")
	}
}

func TestPlanAsPreservesLegacyOwnershipAndProtectsAttribution(t *testing.T) {
	s := fixture(t)
	live := Snapshot{Target: target, Actor: "owner", Complete: true}
	plain, err := Plan(s, live, s.Now)
	if err != nil || !strings.HasPrefix(plain.Body, marker) {
		t.Fatalf("legacy plan changed: %v", err)
	}
	live.Comments = []Comment{{ID: 1, Author: live.Actor, Body: plain.Body}}
	model, err := PlanAs(s, live, s.Now, "Example Model")
	if err != nil || model.Action != Update || model.SummaryID != 1 || !strings.HasPrefix(model.Body, "> [!NOTE]\n> 🤖 **Example Model responding on behalf of Kristoffer**\n\n"+marker) {
		t.Fatalf("legacy ownership lost: %v", err)
	}
	live.Comments[0].Body = model.Body
	if p, err := PlanAs(s, live, s.Now, "Example Model"); err != nil || p.Action != "unchanged" {
		t.Fatalf("unchanged attribution not recognized: %v", err)
	}
	if _, err := PlanAs(s, live, s.Now, "Example Model\n@bot review"); err == nil {
		t.Fatal("untrusted attribution accepted")
	}
	live.Comments[0].Body = strings.Replace(model.Body, "Example Model", "Other", 1)
	if _, err := Plan(s, live, s.Now); err == nil {
		t.Fatal("edited attribution overwritten")
	}
}

func TestPlanDoesNotEvictEvidenceOnOverflow(t *testing.T) {
	s := fixture(t)
	r := v3.Review{Request: v3.Request{Target: target, Reviewer: "one"}, CommentID: 1, Result: "clean", Body: "Archived copy"}
	record(t, s, v3.Event{Review: &r})
	live := Snapshot{Target: target, Actor: "owner", Complete: true}
	p, err := Plan(s, live, s.Now)
	if err != nil || !p.ArchiveComplete {
		t.Fatal("initial archive missing")
	}
	live.Comments = []Comment{{ID: 2, Author: live.Actor, Body: p.Body}}
	r.CommentID, r.Body = 3, strings.Repeat("x", bodyLimit)
	record(t, s, v3.Event{Review: &r})
	if _, err := Plan(s, live, s.Now); err == nil {
		t.Fatal("published evidence would be dropped on overflow")
	}
}

func TestFindingLocations(t *testing.T) {
	s := fixture(t)
	const link = "https://github.com/o/r/pull/19#pullrequestreview-31"
	record(t, s, v3.Event{Review: &v3.Review{
		Request: v3.Request{Target: target, Reviewer: "one"}, Result: "findings", URL: link,
		Findings: []v3.Finding{
			{ID: "a", Title: "Check error", Path: "lib/api.go", Line: 12, URL: link},
			{ID: "b", Title: "Check error", Path: "lib/api.go", Line: 93, URL: link},
			{ID: "c", Title: "Rename", Path: "@user/<details>.go", URL: link},
		},
	}})
	for _, verified := range []bool{false, true} {
		p, err := Plan(s, Snapshot{Target: target, Actor: "owner", Complete: true, Verified: verified}, s.Now)
		if err != nil {
			t.Fatal(err)
		}
		for _, location := range []string{"lib/api.go:12", "lib/api.go:93", "&#64;\u200buser/&#60;details&#62;.go"} {
			if !strings.Contains(p.Body, location+" · [source]("+link+")") {
				t.Errorf("missing reported location %q in %s", location, p.Body)
			}
		}
	}
}

func TestPublishedReportOmitsLocalCommentsAndRulings(t *testing.T) {
	s := fixture(t)
	private := "internalDiagnostic"
	record(t, s, v3.Event{Pull: &v3.Pull{Target: target, Merge: "fix", Reason: private}})
	record(t, s, v3.Event{Review: &v3.Review{Request: v3.Request{Target: target, Reviewer: "one"},
		Result: "findings", Body: private, Findings: []v3.Finding{{ID: "old", Title: private}, {ID: "open", Title: private, Path: "local.go", Line: 21}}}})
	record(t, s, v3.Event{Resolve: &v3.Resolution{Target: target, ID: "old", Reason: private}})
	live := Snapshot{Target: target, Actor: "owner", Complete: true, Verified: true}
	p, err := PlanAs(s, live, s.Now, "Example Model Pro")
	if err != nil || strings.Contains(p.Body, private) || strings.Contains(p.Body, "local.go") || !strings.Contains(p.Body, "Open findings (1)") {
		t.Fatalf("published a local diagnostic or lost open work: %v %s", err, p.Body)
	}
}
