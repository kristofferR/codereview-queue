package github

import (
	"context"
	"encoding/json"
	"errors"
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
	reads   int
}

func (f *editObserver) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	if query != refusalEdits {
		return f.fakeObserver.GraphQL(ctx, query, vars, out)
	}
	f.reads++
	if vars["id"] != "node" || f.history == nil {
		return errors.New("missing comment history")
	}
	b, err := json.Marshal(fields{"node": f.history})
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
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
	for _, test := range []string{"authenticated", "first read failed", "unrelated", "before post", "uncertain", "cosmetic", "missing", "foreign editor", "redacted", "changed", "unavailable", "wrong comment", "unordered"} {
		t.Run(test, func(t *testing.T) {
			page := pullPage()
			page["comments"] = connectionOf(comment)
			last := fields{"editor": bot, "editedAt": at, "diff": body}
			intro := fields{"editor": bot, "editedAt": first, "diff": body + "\n"}
			original := fields{"editor": bot, "editedAt": created, "diff": "original summary"}
			history := connectionOf(last, intro, original)
			f := &editObserver{fakeObserver: fakeObserver{pages: []fields{page}}, history: fields{"fullDatabaseId": "47", "userContentEdits": history}}
			candidate := c
			wantReads := 1
			switch test {
			case "first read failed":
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
			_, rs, err := ObserveWithFilter(context.Background(), f, policy, "org/app", 7, at, nil, candidate)
			if err != nil || len(rs) != max(wantReads, 1) || rs[len(rs)-1].RefusedRun == nil || rs[len(rs)-1].RetryAt == nil || f.reads != wantReads {
				t.Fatalf("missing notice or wrong read count: reviews=%d reads=%d err=%v", len(rs), f.reads, err)
			}
			want := time.Time{}
			if test == "authenticated" || test == "first read failed" {
				want = first
			}
			if got := rs[len(rs)-1].RefusedRun.IntroducedAt; !got.Equal(want) {
				t.Fatalf("introduction=%v want %v", got, want)
			}
		})
	}
}
