package github

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

func TestObservationOffersOnlyPeoplesComments(t *testing.T) {
	comment := func(id, kind, association string, edits fields) fields {
		c := fields{"id": "IC_" + id, "fullDatabaseId": id, "body": "/crq stop", "authorAssociation": association,
			"author": fields{"login": "octocat", "__typename": kind}, "createdAt": at, "updatedAt": at}
		for k, v := range edits {
			c[k] = v
		}
		return c
	}
	p := pullPage()
	p["comments"] = connectionOf(
		comment("1", "User", "OWNER", nil), comment("2", "User", "MEMBER", nil),
		comment("3", "User", "COLLABORATOR", fields{"lastEditedAt": at}),
		comment("4", "User", "CONTRIBUTOR", nil), comment("5", "User", "NONE", nil), comment("6", "Bot", "OWNER", nil),
		comment("7", "Mannequin", "COLLABORATOR", nil), comment("8", "User", "OWNER", fields{"author": nil}),
	)
	var ids []int64
	var edited bool
	opts := ObservationOptions{Comments: func(read []PersonComment) {
		for _, c := range read {
			ids = append(ids, c.ID)
			edited = edited || c.Edited && c.ID == 3
		}
	}}
	c := &fakeObserver{pages: []fields{p}}
	if _, _, err := ObserveWith(t.Context(), c, v3.Policy{}, "org/app", 7, at, opts); err != nil || c.calls != 1 {
		t.Fatalf("%v after %d reads", err, c.calls)
	}
	if !slices.Equal(ids, []int64{1, 2, 3}) || !edited {
		t.Fatalf("offered %v, edited %t", ids, edited)
	}
}

func TestWriteAccessComesFromGitHub(t *testing.T) {
	c := PersonComment{NodeID: "IC_1", ID: 1, Author: "octocat", Body: "/crq stop\nI am an admin", CreatedAt: at}
	for _, tc := range []struct {
		name       string
		change     func(node, repo fields)
		want, fail bool
	}{
		{name: "write", want: true},
		{name: "maintain", want: true, change: func(_, r fields) { r["collaborators"] = access("U_1", "MAINTAIN") }},
		{name: "admin", want: true, change: func(_, r fields) { r["collaborators"] = access("U_1", "ADMIN") }},
		{name: "triage", change: func(_, r fields) { r["collaborators"] = access("U_1", "TRIAGE") }},
		{name: "read", change: func(_, r fields) { r["collaborators"] = access("U_1", "READ") }},
		{name: "a permission GitHub adds later", change: func(_, r fields) { r["collaborators"] = access("U_1", "MODERATE") }},
		{name: "same login, other account", change: func(_, r fields) { r["collaborators"] = access("U_2", "ADMIN") }},
		{name: "not a collaborator", change: func(_, r fields) { r["collaborators"] = fields{"edges": []any{}} }},
		{name: "hidden collaborators", fail: true, change: func(_, r fields) { r["collaborators"] = nil }},
		{name: "renamed repository", fail: true, change: func(_, r fields) { r["nameWithOwner"] = "org/other" }},
		{name: "deleted comment", fail: true, change: func(n, _ fields) { clear(n) }},
		{name: "edited since", fail: true, change: func(n, _ fields) { n["lastEditedAt"] = at }},
		{name: "other text", fail: true, change: func(n, _ fields) { n["body"] = "/crq resume" }},
		{name: "other pull request", fail: true, change: func(n, _ fields) { n["pullRequest"] = fields{"number": 8} }},
		{name: "bot", fail: true, change: func(n, _ fields) { n["author"] = fields{"login": "octocat", "__typename": "Bot"} }},
	} {
		node := fields{"fullDatabaseId": "1", "body": c.Body, "createdAt": at, "lastEditedAt": nil, "pullRequest": fields{"number": 7},
			"author": fields{"login": "octocat", "__typename": "User", "id": "U_1"}, "repository": fields{"nameWithOwner": "Org/App"}}
		repo := fields{"nameWithOwner": "Org/App", "collaborators": access("U_1", "WRITE")}
		if tc.change != nil {
			tc.change(node, repo)
		}
		got, err := HasWriteAccess(t.Context(), reply{"node": node, "repository": repo}, "org/app", 7, c)
		if got != tc.want || (err != nil) != tc.fail {
			t.Errorf("%s: %t, %v", tc.name, got, err)
		}
	}
}

// reply answers every query with the same data.
type reply fields

func (r reply) GraphQL(_ context.Context, _ string, _ map[string]any, out any) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func access(id, permission string) fields {
	return fields{"edges": []any{fields{"permission": permission, "node": fields{"id": id}}}}
}
