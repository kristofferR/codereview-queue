package gh

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// repoGraph answers the batched repository query the way GitHub was seen to:
// a renamed repository under its new name, a missing one as null beside a
// NOT_FOUND error naming its alias.
type repoGraph struct {
	mu      sync.Mutex
	queries [][]string // the repository names asked for, per query
}

func (g *repoGraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	data := map[string]any{}
	var problems []map[string]any
	var asked []string
	for i := 0; ; i++ {
		name, ok := in.Variables[fmt.Sprintf("n%d", i)].(string)
		if !ok {
			break
		}
		asked = append(asked, name)
		alias := fmt.Sprintf("r%d", i)
		node := map[string]any{"nameWithOwner": "o/" + name, "isArchived": name == "archived"}
		if strings.Contains(in.Query, fmt.Sprintf("$c%d:", i)) {
			page := map[string]any{
				"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
				"nodes":    []map[string]any{{"number": 1, "title": "first", "body": "b", "isDraft": true, "author": map[string]string{"login": "dependabot"}}},
			}
			if strings.Contains(in.Query, "labels(") {
				page["nodes"].([]map[string]any)[0]["labels"] = map[string]any{"nodes": []map[string]string{{"name": "no-review"}}}
			}
			if name == "many" {
				if in.Variables[fmt.Sprintf("c%d", i)] == "CURSOR" {
					page["nodes"] = []map[string]any{{"number": 2, "title": "second", "author": nil}}
				} else {
					page["pageInfo"] = map[string]any{"hasNextPage": true, "endCursor": "CURSOR"}
				}
			}
			node["pullRequests"] = page
		}
		switch name {
		case "renamed":
			node["nameWithOwner"] = "o/Current"
		case "gone":
			data[alias] = nil
			problems = append(problems, map[string]any{"type": "NOT_FOUND", "path": []string{alias}, "message": "Could not resolve to a Repository with the name 'o/gone'."})
			continue
		case "forbidden":
			data[alias] = nil
			problems = append(problems, map[string]any{"type": "FORBIDDEN", "path": []string{alias}, "message": "Resource protected by organization SAML enforcement."})
			continue
		case "broken":
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"message": "Something went wrong while executing your query."}}})
			return
		}
		data[alias] = node
	}
	g.mu.Lock()
	g.queries = append(g.queries, asked)
	g.mu.Unlock()
	out := map[string]any{"data": data}
	if len(problems) > 0 {
		out["errors"] = problems
	}
	_ = json.NewEncoder(w).Encode(out)
}

// One renamed or deleted repository used to fail the search for it, and with it
// the pass. The lookup has to answer for each repository on its own.
func TestLookupReposAnswersForEachRepositoryOnItsOwn(t *testing.T) {
	graph := &repoGraph{}
	srv := httptest.NewServer(graph)
	defer srv.Close()
	g := NewTestClient(srv.URL, srv.Client())

	got, err := g.LookupRepos(t.Context(),
		[]string{"o/app", "o/renamed", "o/gone", "o/many", "o/archived"},
		[]string{"o/forbidden", "o/quiet"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if app := got["o/app"]; app.Name != "o/app" || len(app.PRs) != 1 || app.PRs[0].Repo != "o/app" || app.PRs[0].Author != "dependabot" ||
		!app.PRs[0].Draft || app.PRs[0].Labels != nil || app.Next != "" {
		t.Errorf("o/app = %+v", app)
	}
	if renamed := got["o/renamed"]; renamed.Name != "o/Current" || len(renamed.PRs) != 1 || renamed.PRs[0].Repo != "o/Current" {
		t.Errorf("a renamed repository must answer under its current name: %+v", renamed)
	}
	if gone := got["o/gone"]; !gone.Missing || gone.Err != nil {
		t.Errorf("a repository that does not resolve = %+v, want Missing", gone)
	}
	if forbidden := got["o/forbidden"]; forbidden.Err == nil || forbidden.Missing {
		t.Errorf("a repository GitHub refuses = %+v, want its own error and not Missing", forbidden)
	}
	if !got["o/archived"].Archived {
		t.Error("archived flag lost")
	}
	if quiet := got["o/quiet"]; quiet.Name != "o/quiet" || quiet.PRs != nil {
		t.Errorf("a name-only lookup = %+v, want the name and no pull requests", quiet)
	}

	many := got["o/many"]
	if many.Next != "CURSOR" || len(many.PRs) != 1 {
		t.Fatalf("o/many = %+v, want a first page and a cursor", many)
	}
	more, next, err := g.MoreOpenPRs(t.Context(), many.Name, many.Next, false)
	if err != nil || next != "" || len(more) != 1 || more[0].Number != 2 || more[0].Author != "" {
		t.Fatalf("second page = %+v, next = %q, err = %v", more, next, err)
	}
}

// Labels multiply the query's cost, so they are listed only when asked for.
func TestLookupReposListsLabelsOnRequest(t *testing.T) {
	srv := httptest.NewServer(&repoGraph{})
	defer srv.Close()
	g := NewTestClient(srv.URL, srv.Client())

	got, err := g.LookupRepos(t.Context(), []string{"o/app"}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if prs := got["o/app"].PRs; len(prs) != 1 || len(prs[0].Labels) != 1 || prs[0].Labels[0] != "no-review" {
		t.Fatalf("o/app pull requests = %+v, want the labels listed", prs)
	}
}

func TestDiscoverReposFetchesStampsAndOptionalSignals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Query     string
			Variables map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if !strings.Contains(in.Query, "totalCount") || !strings.Contains(in.Query, "nodes{number updatedAt baseRef{target{oid}}}") || strings.Contains(in.Query, "body") || strings.Contains(in.Query, "author") {
			t.Errorf("discovery requested extra PR fields: %s", in.Query)
		}
		if in.Variables["c0"] == "next" {
			if strings.Contains(in.Query, "stargazerCount") {
				t.Error("second page repeated the repository fields")
			}
			fmt.Fprint(w, `{"data":{"r0":{"nameWithOwner":"o/b","pullRequests":{"totalCount":2,"nodes":[{"number":3}],"pageInfo":{"hasNextPage":false}}}}}`)
			return
		}
		if strings.Count(in.Query, "visibility stargazerCount pushedAt licenseInfo{spdxId}") != 2 {
			t.Error("expected one set of repository fields per alias")
		}
		fmt.Fprint(w, `{"data":{
			"r0":{"nameWithOwner":"o/a","visibility":"PUBLIC","stargazerCount":15,"pushedAt":"2026-10-03T15:04:05Z","licenseInfo":{"spdxId":"MIT"},
				"pullRequests":{"totalCount":0,"nodes":[],"pageInfo":{"hasNextPage":false}}},
			"r1":{"nameWithOwner":"o/b","visibility":"PUBLIC","stargazerCount":42,"licenseInfo":null,
				"pullRequests":{"totalCount":2,"nodes":[{"number":2,"updatedAt":"2026-10-03T15:04:05Z","baseRef":{"target":{"oid":"abc"}}}],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}
		},"errors":[{"path":["r1","licenseInfo"],"message":"unavailable"}]}`)
	}))
	defer srv.Close()
	g := NewTestClient(srv.URL, srv.Client())
	repos, err := g.DiscoverRepos(t.Context(), []string{"o/a", "o/b"})
	a, b := repos["o/a"], repos["o/b"]
	if err != nil || a.Err != nil || a.Signals.Visibility != "PUBLIC" || a.Signals.Stars != 15 || a.Signals.License != "MIT" || a.Signals.PushedAt.Day() != 3 || len(a.PRs) != 0 {
		t.Fatalf("empty project signals = %+v, err %v", a, err)
	}
	if b.Err != nil || b.OpenCount != 2 || b.Signals.Visibility != "" || len(b.PRs) != 1 || b.PRs[0].Number != 2 || b.PRs[0].Stamp != "2026-10-03T15:04:05Z abc" || b.Next != "next" {
		t.Fatalf("optional field failure lost the PRs or kept incomplete signals: %+v", b)
	}
	more := g.MoreDiscoveredPRs(t.Context(), "o/b", b.Next)
	if more.Err != nil || more.OpenCount != 2 || len(more.PRs) != 1 || more.PRs[0].Number != 3 || more.Next != "" {
		t.Fatalf("continuation = %+v", more)
	}
}

func TestDiscoveryRetainsRenameOnConnectionError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"r0":{"nameWithOwner":"o/new","pullRequests":null}},"errors":[{"path":["r0","pullRequests"],"message":"unavailable"}]}`)
	}))
	defer srv.Close()
	got := NewTestClient(srv.URL, srv.Client()).MoreDiscoveredPRs(t.Context(), "o/old", "next")
	if got.Name != "o/new" || got.Err == nil || got.Err.Error() != "unavailable" {
		t.Fatalf("continuation lost repository identity or error: %+v", got)
	}
}

func TestDiscoveryRetriesOnlyNullRepositoriesWithoutSignals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Query     string
			Variables map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if in.Variables["n1"] == "broken" && strings.Contains(in.Query, "stargazerCount") {
			fmt.Fprint(w, `{"data":{"r0":{"nameWithOwner":"o/quiet","visibility":"PUBLIC","stargazerCount":10,"pullRequests":{"totalCount":0,"nodes":[],"pageInfo":{"hasNextPage":false}}},"r1":null},"errors":[{"path":["r1","stargazerCount"],"message":"unavailable"}]}`)
			return
		}
		if in.Variables["n1"] != nil || in.Variables["n0"] != "broken" || strings.Contains(in.Query, "visibility") || !strings.Contains(in.Query, "nodes{number updatedAt baseRef{target{oid}}}") {
			t.Errorf("unexpected retry: %s", in.Query)
		}
		fmt.Fprint(w, `{"data":{"r0":{"nameWithOwner":"o/broken","pullRequests":{"totalCount":1,"nodes":[{"number":123}],"pageInfo":{"hasNextPage":false}}}}}`)
	}))
	defer srv.Close()
	repos, err := NewTestClient(srv.URL, srv.Client()).DiscoverRepos(t.Context(), []string{"o/quiet", "o/broken"})
	got := repos["o/broken"]
	if err != nil || got.Err != nil || got.Signals.Visibility != "" || len(got.PRs) != 1 || got.PRs[0].Number != 123 || repos["o/quiet"].Signals.Stars != 10 {
		t.Fatalf("incomplete fallback: %+v %v", repos, err)
	}
}

func TestOpenPullConnectionMustBeComplete(t *testing.T) {
	for _, tc := range []struct {
		name, connection string
		valid            bool
	}{
		{"missing", "null", false},
		{"missing page info", `{"nodes":[]}`, false},
		{"missing page flag", `{"nodes":[],"pageInfo":{"endCursor":""}}`, false},
		{"missing nodes", `{"pageInfo":{"hasNextPage":false}}`, false},
		{"missing cursor", `{"nodes":[{"number":1}],"pageInfo":{"hasNextPage":true}}`, false},
		{"empty", `{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"data":{"r0":{"nameWithOwner":"o/app","pullRequests":%s},"r1":{"nameWithOwner":"o/healthy","pullRequests":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}`, tc.connection)
			}))
			defer srv.Close()
			g := NewTestClient(srv.URL, srv.Client())
			got, err := g.LookupRepos(t.Context(), []string{"o/app", "o/healthy"}, nil, false)
			if err != nil || (got["o/app"].Err == nil) != tc.valid || got["o/healthy"].Err != nil {
				t.Fatalf("lookup %+v, error %v", got, err)
			}
			if _, _, err := g.MoreOpenPRs(t.Context(), "o/app", "CURSOR", false); (err == nil) != tc.valid {
				t.Fatalf("continuation error %v, valid %t", err, tc.valid)
			}
		})
	}
}

func TestLookupReposBatchesAndFailsOnlyWhenTheQueryDoes(t *testing.T) {
	graph := &repoGraph{}
	srv := httptest.NewServer(graph)
	defer srv.Close()
	g := NewTestClient(srv.URL, srv.Client())

	var withPRs, names []string
	for i := range repoPRChunk + 2 {
		withPRs = append(withPRs, fmt.Sprintf("o/listed%d", i))
	}
	for i := range 3 {
		names = append(names, fmt.Sprintf("o/named%d", i))
	}
	got, err := g.LookupRepos(t.Context(), withPRs, names, false)
	if err != nil || len(got) != len(withPRs)+len(names) {
		t.Fatalf("answers = %d, err = %v", len(got), err)
	}
	// Ten repositories with their pull requests fill a query; the names ride
	// along with the last one instead of costing a request of their own.
	if len(graph.queries) != 2 || len(graph.queries[0]) != repoPRChunk || len(graph.queries[1]) != 5 {
		t.Fatalf("queries = %v, want one of %d and one of 5", graph.queries, repoPRChunk)
	}

	// A query that fails outright marks its own repositories and no others.
	var first []string
	for i := range repoPRChunk {
		first = append(first, fmt.Sprintf("o/ok%d", i))
	}
	split, err := g.LookupRepos(t.Context(), append(first, "o/broken", "o/after"), nil, false)
	if err != nil {
		t.Fatalf("a failed query failed the whole lookup: %v", err)
	}
	if split["o/ok0"].Name != "o/ok0" || split["o/broken"].Err == nil || split["o/after"].Err == nil {
		t.Fatalf("split lookup = ok0 %+v, broken %+v, after %+v; want the first query's answers kept and the second's marked",
			split["o/ok0"], split["o/broken"], split["o/after"])
	}
	// A malformed name is its own entry's problem, and is never sent.
	before := len(graph.queries)
	mixed, err := g.LookupRepos(t.Context(), []string{"not-a-repository", "o/app"}, nil, false)
	if err != nil || mixed["not-a-repository"].Err == nil || mixed["o/app"].Name != "o/app" {
		t.Fatalf("mixed lookup = %+v, err = %v", mixed, err)
	}
	if last := graph.queries[len(graph.queries)-1]; len(graph.queries) != before+1 || len(last) != 1 {
		t.Fatalf("queries = %v, want one more, for the well-formed name alone", graph.queries[before:])
	}
}

func TestMergedPRsReadsEachAnswerAndToleratesUnknownNumbers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Variables["n"] == "gone" {
			_, _ = w.Write([]byte(`{"data":{"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"],"message":"Could not resolve to a Repository"}]}`))
			return
		}
		if in.Variables["n"] == "partial" {
			_, _ = w.Write([]byte(`{"data":{"repository":{"p1":null}},"errors":[{"type":"SERVICE_UNAVAILABLE","path":["repository","p1"],"message":"timed out"}]}`))
			return
		}
		if !strings.Contains(in.Query, "p1:pullRequest(number:1){merged}") {
			t.Errorf("query = %s", in.Query)
		}
		_, _ = w.Write([]byte(`{"data":{"repository":{"p1":{"merged":true},"p2":{"merged":false},"p3":null}},
			"errors":[{"type":"NOT_FOUND","path":["repository","p3"],"message":"Could not resolve to a PullRequest with the number of 3."}]}`))
	}))
	defer srv.Close()
	g := NewTestClient(srv.URL, srv.Client())

	got, err := g.MergedPRs(t.Context(), "o/app", []int{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if merged, known := got[1]; !merged || !known {
		t.Errorf("#1 = %v, %v, want merged", merged, known)
	}
	if merged, known := got[2]; merged || !known {
		t.Errorf("#2 = %v, %v, want known and unmerged", merged, known)
	}
	if _, known := got[3]; known {
		t.Error("a number GitHub does not know was reported on")
	}
	if _, err := g.MergedPRs(t.Context(), "o/gone", []int{1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound for a repository that is gone", err)
	}
	// An answer that is partly missing for any other reason is not an answer:
	// reading the gap as "not merged" would be a guess.
	if _, err := g.MergedPRs(t.Context(), "o/partial", []int{1}); err == nil {
		t.Fatal("a field error other than not-found was read as an answer")
	}
}
