package github

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

type editObserver struct {
	fakeObserver
	history fields
	next    fields
	reads   int
}

func (f *editObserver) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	if query != reviewEdits {
		return f.fakeObserver.GraphQL(ctx, query, vars, out)
	}
	f.reads++
	if vars["id"] != "node" || f.history == nil {
		return errors.New("missing comment history")
	}
	page := f.history
	if vars["Edits"] == "page2" {
		page = f.next
	}
	b, err := json.Marshal(fields{"node": page})
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// Put the original revision behind a full first page of newer edits.
func (f *editObserver) pageHistory(last, run, original fields) {
	rows := []fields{last, run}
	created := original["editedAt"].(time.Time)
	for i := 23; i > 0; i-- {
		rows = append(rows, fields{"editor": original["editor"], "editedAt": created.Add(time.Duration(i) * time.Minute), "diff": "older summary"})
	}
	first, second := connectionOf(rows...), connectionOf(original)
	first["totalCount"], second["totalCount"] = 26, 26
	first["pageInfo"] = fields{"hasNextPage": true, "endCursor": "page2"}
	f.history["userContentEdits"] = first
	f.next = fields{"fullDatabaseId": f.history["fullDatabaseId"], "userContentEdits": second}
}

func TestReusedCleanSummaryNeedsTheExactPrecedingRun(t *testing.T) {
	data, err := os.ReadFile("../../dialect/testdata/coderabbit/review-closed.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Prefix, Progress string }
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../dialect/testdata/v3/coderabbit-coverage.md")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ReplaceAll(string(raw), "59292d929593d82fb9fd6507b33ced826c5e10ba", head)
	progress := fixture.Prefix + strings.ReplaceAll(fixture.Progress, "HEAD", head)
	policy := v3.Policy{Reviewers: catalog.Reviewers()}
	bot := fields{"__typename": "Bot", "login": policy.Reviewers["coderabbit"].Login}
	created, started := at.Add(-time.Hour), at.Add(-time.Minute)
	cutoff := started.Add(-time.Minute)
	for _, test := range []string{"verified", "cached", "no request", "cosmetic", "other edit", "second page", "different node", "wrong commit", "same second", "history gap", "changed on server"} {
		t.Run(test, func(t *testing.T) {
			page := pullPage()
			page["comments"] = connectionOf(fields{"id": "node", "fullDatabaseId": "47", "author": bot, "createdAt": created,
				"updatedAt": at, "lastEditedAt": at.Add(-time.Second), "body": body})
			latest := fields{"editor": bot, "editedAt": at.Add(-time.Second), "diff": body}
			run := fields{"editor": bot, "editedAt": started, "diff": progress}
			original := fields{"editor": bot, "editedAt": created, "diff": "older summary"}
			history := connectionOf(latest, run, original)
			var next fields
			opts := ObservationOptions{SummaryTiming: func(v3.Review) (time.Time, time.Time) { return cutoff, time.Time{} }}
			want, reads := time.Time{}, 1
			switch test {
			case "verified":
				want = started
			case "cached":
				want, reads = started, 0
				opts.SummaryTiming = func(v3.Review) (time.Time, time.Time) { return time.Time{}, started }
			case "no request":
				reads = 0
				opts.SummaryTiming = v3.New().SummaryTiming
			case "cosmetic":
				run["diff"] = body + "\n"
			case "other edit":
				history = connectionOf(latest, run, fields{"editor": bot, "editedAt": cutoff.Add(time.Second), "diff": "older summary "}, original)
				want = started
			case "second page", "different node":
				history = connectionOf(latest, run)
				history["totalCount"], history["pageInfo"] = 3, fields{"hasNextPage": true, "endCursor": "page2"}
				more := connectionOf(original)
				more["totalCount"] = 3
				next = fields{"fullDatabaseId": "47", "userContentEdits": more}
				reads = 2
				if test == "second page" {
					want = started
				} else {
					next["fullDatabaseId"] = "48"
				}
			case "wrong commit":
				run["diff"] = strings.ReplaceAll(progress, head, strings.Repeat("c", 40))
			case "same second":
				run["editedAt"] = cutoff.Add(500 * time.Millisecond)
			case "history gap":
				history["totalCount"] = 4
			case "changed on server":
				latest["diff"] = body + " "
			}
			f := &editObserver{fakeObserver: fakeObserver{pages: []fields{page}}, history: fields{"fullDatabaseId": "47", "userContentEdits": history}, next: next}
			_, rs, err := ObserveWith(t.Context(), f, policy, "org/app", 7, at, opts)
			if err != nil || f.reads != reads || len(rs) != 1 || rs[0].Result != "clean" ||
				!rs[0].Observed.Equal(at.Add(-time.Second)) || !rs[0].SummaryStartedAt.Equal(want) {
				t.Fatalf("got %v, reads %d, err %v", rs, f.reads, err)
			}
		})
	}
}

func TestClosedFailureNeedsAnExactPriorRun(t *testing.T) {
	b, err := os.ReadFile("../../dialect/testdata/coderabbit/review-closed.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Prefix, Failure, Commit, Progress, Footer string }
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	policy := v3.Policy{Reviewers: catalog.Reviewers()}
	bot := fields{"__typename": "Bot", "login": policy.Reviewers["coderabbit"].Login}
	created, start := at.Add(-time.Hour), at.Add(-time.Minute)
	failure := fixture.Prefix + fixture.Failure + strings.ReplaceAll(fixture.Commit, "HEAD", head)
	progress := fixture.Prefix + strings.ReplaceAll(fixture.Progress, "HEAD", head)
	for _, test := range []string{"closed", "merged", "long history", "earlier run", "no walkthrough", "wrong prior head", "open", "other head", "quoted", "fenced head", "wrong run", "foreign", "same second", "reused", "gap", "uncertain", "app check", "legacy status", "pending review"} {
		t.Run(test, func(t *testing.T) {
			page := pullPage()
			page["state"] = "CLOSED"
			var c v3.Command
			c.Request = v3.Request{Target: v3.Target{Repo: "org/app", PR: 7, Head: head}, Reviewer: "coderabbit"}
			c.ReservedAt = start.Add(-time.Minute)
			c.Outcome = &v3.Delivery{Status: "posted", CreatedAt: c.ReservedAt.Add(time.Second)}
			latest := fields{"editor": bot, "editedAt": at, "diff": failure}
			run := fields{"editor": bot, "editedAt": start, "diff": progress}
			original := fields{"editor": bot, "editedAt": created, "diff": "original summary"}
			history := connectionOf(latest, run, original)
			check := func(row fields) {
				page["statusCheckRollup"] = fields{"commit": fields{"oid": head}, "contexts": connectionOf(row)}
			}
			switch test {
			case "no walkthrough", "wrong prior head":
				latest["diff"] = fixture.Prefix + fixture.Failure + fixture.Footer
				if test == "wrong prior head" {
					run["diff"] = strings.ReplaceAll(progress, head, strings.Repeat("c", 40))
				}
			case "pending review":
				page["reviews"] = connectionOf(fields{"fullDatabaseId": "70", "author": bot, "state": "PENDING", "commit": fields{"oid": head}})
			case "app check":
				check(fields{"__typename": "CheckRun", "id": "check", "name": "CodeRabbit", "status": "IN_PROGRESS",
					"checkSuite": fields{"app": fields{"slug": "coderabbitai"}, "commit": fields{"oid": head}}})
			case "legacy status":
				check(fields{"__typename": "StatusContext", "context": "CodeRabbit", "state": "PENDING"})
			case "merged":
				page["state"] = "MERGED"
			case "open":
				page["state"] = "OPEN"
			case "other head":
				latest["diff"] = strings.ReplaceAll(failure, head, strings.Repeat("c", 40))
			case "quoted":
				latest["diff"] = "```\n" + failure + "\n```"
			case "fenced head":
				latest["diff"] = strings.Replace(failure, "\nAssessment\n", "\n```\nAssessment\n", 1) + "\n```"
			case "wrong run":
				run["diff"] = strings.ReplaceAll(progress, head, head[:9])
			case "foreign":
				run["editor"] = fields{"__typename": "User", "login": bot["login"]}
			case "same second":
				c.Outcome.CreatedAt = start
			case "reused":
				original["diff"] = progress
			case "gap":
				history["totalCount"] = 4
			case "uncertain":
				c.Outcome.Status = "uncertain"
			}
			page["comments"] = connectionOf(fields{"id": "node", "fullDatabaseId": "47", "author": bot, "createdAt": created, "updatedAt": at, "body": latest["diff"]})
			f := &editObserver{fakeObserver: fakeObserver{pages: []fields{page}}, history: fields{"fullDatabaseId": "47", "userContentEdits": history}}
			if test == "long history" || test == "earlier run" {
				if test == "earlier run" {
					original["diff"] = progress
				}
				f.pageHistory(latest, run, original)
			}
			pull, rs, err := ObserveWith(t.Context(), f, policy, "org/app", 7, at, ObservationOptions{Pending: []v3.Command{c}})
			if pull.Merged != (test == "merged") {
				t.Fatal("cannot tell a merge from a closure", pull.Merged)
			}
			if err != nil || len(rs) != 1 || rs[0].Result != "notice" || !rs[0].Unbound || rs[0].RetryAt != nil {
				t.Fatal("cancellation became a review or a cooldown", err, rs)
			}
			proof := rs[0].RefusedRun
			if (test == "app check" || test == "legacy status" || test == "pending review") && f.reads > 0 {
				t.Fatal("fetched cancellation proof despite active reviewer")
			}
			if test == "closed" || test == "merged" || test == "no walkthrough" || test == "long history" {
				if proof == nil || proof.Head != head || proof.ID == "" || !proof.IntroducedAt.Equal(start) {
					t.Fatal("missing run proof", proof)
				}
			} else if proof != nil {
				t.Fatal("unverified cancellation", proof)
			}
		})
	}
}

func TestRefusalUsesFirstAuthenticatedRevisionOfRun(t *testing.T) {
	b, err := os.ReadFile("../../dialect/testdata/coderabbit/refused-review-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Start, Details string }
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	body := fixture.Start + "\n" + fixture.Details
	policy := v3.Policy{Reviewers: catalog.Reviewers()}
	bot := fields{"__typename": "Bot", "login": policy.Reviewers["coderabbit"].Login}
	created, first := at.Add(-time.Hour), at.Add(-time.Minute)
	comment := fields{"id": "node", "fullDatabaseId": "47", "author": bot, "createdAt": created, "updatedAt": at, "body": body}
	var c v3.Command
	c.Request = v3.Request{Target: v3.Target{Repo: "org/app", PR: 7, Head: "f605fda0021909cc6de227411c5dd03b38eaab75"}, Reviewer: "coderabbit"}
	c.ReservedAt = first.Add(-time.Minute)
	c.Outcome = &v3.Delivery{CreatedAt: c.ReservedAt.Add(time.Second)}
	for _, test := range []string{"authenticated", "long history", "earlier refusal", "first read failed", "unrelated", "before post", "uncertain", "cosmetic", "missing", "foreign editor", "redacted", "changed", "unavailable", "wrong comment", "unordered", "delayed update", "mismatched edit"} {
		t.Run(test, func(t *testing.T) {
			page := pullPage()
			comment := maps.Clone(comment)
			page["comments"] = connectionOf(comment)
			last := fields{"editor": bot, "editedAt": at, "diff": body}
			intro := fields{"editor": bot, "editedAt": first, "diff": body + "\n"}
			original := fields{"editor": bot, "editedAt": created, "diff": "original summary"}
			history := connectionOf(last, intro, original)
			f := &editObserver{fakeObserver: fakeObserver{pages: []fields{page}}, history: fields{"fullDatabaseId": "47", "userContentEdits": history}}
			candidate := c
			wantReads, wantReviews := 1, 1
			switch test {
			case "delayed update", "mismatched edit":
				comment["lastEditedAt"] = at.Add(-time.Second)
				if test == "delayed update" {
					last["editedAt"] = comment["lastEditedAt"]
				}
			case "long history", "earlier refusal":
				if test == "earlier refusal" {
					original["diff"] = body
				}
				f.pageHistory(last, intro, original)
				wantReads = 2
			case "first read failed":
				wantReviews = 2
				before := fields{"id": "missing", "fullDatabaseId": "45", "author": bot, "createdAt": created, "updatedAt": first, "body": strings.ReplaceAll(body, "9989d924-", "aa89d924-")}
				page["comments"] = connectionOf(before, comment)
				wantReads = 2
			case "unrelated":
				candidate.PR++
				wantReads = 0
			case "before post":
				candidate.Outcome = &v3.Delivery{CreatedAt: at}
				wantReads = 0
			case "uncertain":
				candidate.Outcome = &v3.Delivery{Status: "uncertain"}
				wantReads = 0
			case "cosmetic":
				original["diff"] = body
			case "missing":
				history["totalCount"] = 4
			case "foreign editor":
				intro["editor"] = fields{"__typename": "User", "login": bot["login"]}
			case "redacted":
				intro["deletedAt"] = at
			case "changed":
				last["diff"] = body + " new"
			case "unavailable":
				f.history = nil
			case "wrong comment":
				f.history["fullDatabaseId"] = "48"
			case "unordered":
				intro["editedAt"] = at
			}
			_, rs, err := ObserveWith(context.Background(), f, policy, "org/app", 7, at, ObservationOptions{Pending: []v3.Command{candidate}})
			if err != nil || len(rs) != wantReviews || rs[len(rs)-1].RefusedRun == nil || rs[len(rs)-1].RetryAt == nil || f.reads != wantReads {
				t.Fatalf("missing notice or wrong read count: reviews=%d reads=%d err=%v", len(rs), f.reads, err)
			}
			want := time.Time{}
			if test == "authenticated" || test == "long history" || test == "first read failed" || test == "delayed update" {
				want = first
			}
			if got := rs[len(rs)-1].RefusedRun.IntroducedAt; !got.Equal(want) {
				t.Fatalf("introduction=%v want %v", got, want)
			}
		})
	}
}
