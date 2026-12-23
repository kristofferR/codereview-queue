package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RepoSignals are optional public-project facts from the discovery query.
// An empty visibility means the query could not establish the facts.
type RepoSignals struct {
	Visibility string    `json:"visibility"`
	Stars      int       `json:"stars"`
	License    string    `json:"license,omitempty"`
	PushedAt   time.Time `json:"pushed_at,omitzero"`
}

// RepoState is what a batched lookup learned about one repository.
type RepoState struct {
	// Name is the repository's current owner/name. GitHub follows a rename or a
	// transfer, so it differs from the name asked for when the repository moved.
	Name string
	// ID is GitHub's own and survives a rename.
	ID int64
	// Missing means GitHub does not resolve the name for this credential: the
	// repository was deleted, or it is no longer visible. The two look the same.
	Missing  bool
	Archived bool
	Signals  RepoSignals
	// PRs are the open pull requests, most recently updated first, for a
	// repository that was listed with them.
	PRs []SearchPR
	// OpenCount is the total across all pages, requested only by discovery.
	OpenCount int
	// Next continues PRs past the first page through MoreOpenPRs; "" when the
	// list is complete.
	Next string
	// Err is a failure GitHub reported for this repository alone. The others in
	// the lookup are unaffected.
	Err error
}

// Lookups are batched: one query answers for many repositories, where the
// search API needs one request each from an allowance of thirty a minute.
const (
	// repoPRChunk bounds the repositories listed with pull requests per query,
	// since each can return a hundred bodies.
	repoPRChunk = 10
	// repoNameChunk bounds the repositories per query altogether.
	repoNameChunk = 50
)

const repoPRFields = ` pullRequests(states:OPEN,first:100,after:$c%d,orderBy:{field:UPDATED_AT,direction:DESC}){%spageInfo{hasNextPage endCursor} nodes{number%s}}`

// prLabelFields lists each pull request's labels. Asked for only on request:
// a connection under every listed pull request multiplies the query's GraphQL
// cost about tenfold, for a filter most fleets never configure.
const prLabelFields = ` labels(first:100){nodes{name}}`

type repoLookup struct {
	repo      string
	prs       bool
	labels    bool
	cursor    string
	discovery bool
	signals   bool
}

type repoNode struct {
	DatabaseID     int64  `json:"databaseId"`
	NameWithOwner  string `json:"nameWithOwner"`
	IsArchived     bool   `json:"isArchived"`
	Visibility     string
	StargazerCount *int
	PushedAt       time.Time
	LicenseInfo    struct{ SPDXID string }
	PullRequests   *struct {
		TotalCount *int `json:"totalCount"`
		PageInfo   *struct {
			HasNextPage *bool  `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []struct {
			Number  int    `json:"number"`
			Title   string `json:"title"`
			Body    string `json:"body"`
			IsDraft bool   `json:"isDraft"`
			Updated string `json:"updatedAt"`
			BaseRef struct {
				Target struct {
					OID string `json:"oid"`
				} `json:"target"`
			} `json:"baseRef"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
			Labels *struct {
				Nodes []struct {
					Name string `json:"name"`
				} `json:"nodes"`
			} `json:"labels"`
		} `json:"nodes"`
	} `json:"pullRequests"`
}

// LookupRepos resolves repositories by name in as few requests as it can, and
// lists the open pull requests of the ones in withPRs — with their labels when
// withLabels is set. The result is keyed by the names as given.
//
// A repository that was renamed answers under its new name, and one that no
// longer exists answers Missing — neither fails the lookup, which is the point:
// searching by name fails outright for both, and one stale name then costs
// every other repository its scan. A query that fails for another reason marks
// its own repositories with the error and the rest are still asked; only a
// throttle or an unreachable gateway fails the call.
func (g *GitHub) LookupRepos(ctx context.Context, withPRs, namesOnly []string, withLabels bool) (map[string]RepoState, error) {
	lookups := make([]repoLookup, 0, len(withPRs)+len(namesOnly))
	for _, repo := range withPRs {
		lookups = append(lookups, repoLookup{repo: repo, prs: true, labels: withLabels})
	}
	for _, repo := range namesOnly {
		lookups = append(lookups, repoLookup{repo: repo})
	}
	return g.lookupRepos(ctx, lookups)
}

// DiscoverRepos collects repository signals and open PR numbers together.
// Each selected PR gets its own authoritative read, so listing bodies here
// would transfer them twice. Its Stamp says whether that read is due.
func (g *GitHub) DiscoverRepos(ctx context.Context, repos []string) (map[string]RepoState, error) {
	lookups := make([]repoLookup, 0, len(repos))
	for _, repo := range repos {
		lookups = append(lookups, repoLookup{repo: repo, prs: true, discovery: true, signals: true})
	}
	return g.lookupRepos(ctx, lookups)
}

func (g *GitHub) lookupRepos(ctx context.Context, lookups []repoLookup) (map[string]RepoState, error) {
	out := make(map[string]RepoState, len(lookups))
	for len(lookups) > 0 {
		n, listed := 0, 0
		for n < len(lookups) && n < repoNameChunk && (!lookups[n].prs || listed < repoPRChunk) {
			if lookups[n].prs {
				listed++
			}
			n++
		}
		if err := g.lookupRepoChunk(ctx, lookups[:n], out); err != nil {
			// A throttle or a lost gateway is everyone's: stop. Anything else is
			// this query's failure, and the answers already in hand — and the
			// queries still to come — are worth more than a clean error.
			if IsThrottled(err) || IsServerUnreachable(err) || ctx.Err() != nil {
				return nil, err
			}
			for _, lookup := range lookups[:n] {
				if _, answered := out[lookup.repo]; !answered {
					out[lookup.repo] = RepoState{Err: err}
				}
			}
		}
		lookups = lookups[n:]
	}
	return out, nil
}

// MoreDiscoveredPRs preserves a rename or archival between pages, even
// when the final page has no PRs that would reveal the change.
func (g *GitHub) MoreDiscoveredPRs(ctx context.Context, repo, cursor string) RepoState {
	out := map[string]RepoState{}
	if err := g.lookupRepoChunk(ctx, []repoLookup{{repo: repo, prs: true, discovery: true, cursor: cursor}}, out); err != nil {
		return RepoState{Err: err}
	}
	return out[repo]
}

// MoreOpenPRs returns the next page of a repository's open pull requests, and
// the cursor for the one after it.
func (g *GitHub) MoreOpenPRs(ctx context.Context, repo, cursor string, withLabels bool) ([]SearchPR, string, error) {
	out := map[string]RepoState{}
	if err := g.lookupRepoChunk(ctx, []repoLookup{{repo: repo, prs: true, labels: withLabels, cursor: cursor}}, out); err != nil {
		return nil, "", err
	}
	state := out[repo]
	if state.Err != nil {
		return nil, "", state.Err
	}
	if state.Missing {
		return nil, "", ErrNotFound
	}
	if state.Archived {
		// Archived since the first page: nothing in it can be reviewed now.
		return nil, "", nil
	}
	return state.PRs, state.Next, nil
}

func (g *GitHub) lookupRepoChunk(ctx context.Context, lookups []repoLookup, out map[string]RepoState) error {
	// A name that is not owner/name is that entry's problem, like every other
	// way one repository can be wrong: it must not cost the rest their answer.
	wellFormed := lookups[:0:0]
	for _, lookup := range lookups {
		owner, name, ok := strings.Cut(lookup.repo, "/")
		if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			out[lookup.repo] = RepoState{Err: fmt.Errorf("repository %q is not owner/name", lookup.repo)}
			continue
		}
		wellFormed = append(wellFormed, lookup)
	}
	if lookups = wellFormed; len(lookups) == 0 {
		return nil
	}
	var declared, selected strings.Builder
	variables := map[string]any{}
	for i, lookup := range lookups {
		owner, name, _ := strings.Cut(lookup.repo, "/")
		fmt.Fprintf(&declared, "$o%d:String!,$n%d:String!,", i, i)
		variables[fmt.Sprintf("o%d", i)], variables[fmt.Sprintf("n%d", i)] = owner, name
		fields := ""
		if lookup.prs {
			fmt.Fprintf(&declared, "$c%d:String,", i)
			count, details := "", " title body isDraft author{login}"
			if lookup.discovery {
				// Neither adds to the price of the query.
				count, details = "totalCount ", " updatedAt baseRef{target{oid}}"
				if lookup.signals {
					fields = " visibility stargazerCount pushedAt licenseInfo{spdxId}"
				}
			} else if lookup.labels {
				details += prLabelFields
			}
			fields += fmt.Sprintf(repoPRFields, i, count, details)
			if lookup.cursor != "" {
				variables[fmt.Sprintf("c%d", i)] = lookup.cursor
			}
		}
		fmt.Fprintf(&selected, "r%d:repository(owner:$o%d,name:$n%d){databaseId nameWithOwner isArchived%s}\n", i, i, i, fields)
	}
	query := "query(" + strings.TrimSuffix(declared.String(), ",") + "){\n" + selected.String() + "}"
	body, err := marshalBody(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	resp, _, err := g.graphQLResponse(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &APIError{Method: http.MethodPost, URL: g.graphBase, Status: resp.StatusCode, Body: string(b)}
	}
	// Decoded here rather than through GraphQL: that treats any error as the
	// whole query failing, and a repository that is gone arrives as an error
	// beside the data for every other one.
	var envelope struct {
		Data   map[string]*repoNode `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Path    []any  `json:"path"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return err
	}
	failed := map[string]RepoState{}
	missingSignals := map[string]bool{}
	for _, problem := range envelope.Errors {
		alias := ""
		if len(problem.Path) > 0 {
			alias, _ = problem.Path[0].(string)
		}
		var index int
		if _, err := fmt.Sscanf(alias, "r%d", &index); err != nil || index < 0 || index >= len(lookups) {
			// Not about one repository: the query itself failed.
			return errors.New(problem.Message)
		}
		// An optional field must never prevent the queue from discovering
		// PRs. Suppress suggestions for this repository until a clean read.
		if lookups[index].signals && len(problem.Path) > 1 {
			switch problem.Path[1] {
			case "visibility", "stargazerCount", "licenseInfo", "pushedAt":
				missingSignals[alias] = true
				continue
			}
		}
		if problem.Type == "NOT_FOUND" && len(problem.Path) == 1 {
			failed[alias] = RepoState{Missing: true}
		} else if _, seen := failed[alias]; !seen {
			failed[alias] = RepoState{Err: errors.New(problem.Message)}
		}
	}
	var retry []repoLookup
	for i, lookup := range lookups {
		alias := fmt.Sprintf("r%d", i)
		node := envelope.Data[alias]
		if state, bad := failed[alias]; bad {
			if lookup.discovery && node != nil && !state.Missing {
				state.Name = node.NameWithOwner
			}
			out[lookup.repo] = state
			continue
		}
		if node == nil {
			// A failed non-null field can null the entire repository. Ask
			// for just its PR numbers once, without repeating healthy aliases.
			if missingSignals[alias] {
				lookup.signals = false
				retry = append(retry, lookup)
				continue
			}
			out[lookup.repo] = RepoState{Err: fmt.Errorf("github returned nothing for %s", lookup.repo)}
			continue
		}
		state := RepoState{ID: node.DatabaseID, Name: node.NameWithOwner, Archived: node.IsArchived}
		if lookup.discovery && state.Archived {
			out[lookup.repo] = state
			continue
		}
		if lookup.signals && !missingSignals[alias] && node.Visibility != "" && node.StargazerCount != nil && *node.StargazerCount >= 0 {
			state.Signals = RepoSignals{Visibility: node.Visibility, Stars: *node.StargazerCount, License: node.LicenseInfo.SPDXID, PushedAt: node.PushedAt}
		}
		if lookup.prs && (node.PullRequests == nil || node.PullRequests.PageInfo == nil ||
			lookup.discovery && (node.PullRequests.TotalCount == nil || *node.PullRequests.TotalCount < 0) ||
			node.PullRequests.PageInfo.HasNextPage == nil || node.PullRequests.Nodes == nil ||
			*node.PullRequests.PageInfo.HasNextPage && node.PullRequests.PageInfo.EndCursor == "") {
			state.Err = fmt.Errorf("github returned an incomplete pull connection for %s", lookup.repo)
			out[lookup.repo] = state
			continue
		}
		if lookup.discovery {
			state.OpenCount = *node.PullRequests.TotalCount
		}
		if lookup.prs {
			for _, pr := range node.PullRequests.Nodes {
				author := ""
				if pr.Author != nil {
					author = pr.Author.Login
				}
				var labels []string
				if pr.Labels != nil {
					for _, label := range pr.Labels.Nodes {
						labels = append(labels, label.Name)
					}
				}
				state.PRs = append(state.PRs, SearchPR{Repo: node.NameWithOwner, Number: pr.Number, Author: author,
					Title: pr.Title, Body: pr.Body, Draft: pr.IsDraft, Labels: labels, Stamp: strings.TrimSpace(pr.Updated + " " + pr.BaseRef.Target.OID)})
			}
			if *node.PullRequests.PageInfo.HasNextPage {
				state.Next = node.PullRequests.PageInfo.EndCursor
			}
		}
		out[lookup.repo] = state
	}
	if len(retry) != 0 {
		return g.lookupRepoChunk(ctx, retry, out)
	}
	return nil
}

// mergedChunk bounds the pull requests one MergedPRs query asks about.
const mergedChunk = 100

// MergedPRs reports which of a repository's pull requests have merged, a
// hundred to a query. A number GitHub does not know is absent from the answer.
func (g *GitHub) MergedPRs(ctx context.Context, repo string, prs []int) (map[int]bool, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("repository %q is not owner/name", repo)
	}
	out := make(map[int]bool, len(prs))
	for len(prs) > 0 {
		chunk := prs[:min(len(prs), mergedChunk)]
		prs = prs[len(chunk):]
		var selected strings.Builder
		for _, pr := range chunk {
			fmt.Fprintf(&selected, "p%d:pullRequest(number:%d){merged}\n", pr, pr)
		}
		body, err := marshalBody(map[string]any{
			"query":     "query($o:String!,$n:String!){repository(owner:$o,name:$n){\n" + selected.String() + "}}",
			"variables": map[string]any{"o": owner, "n": name},
		})
		if err != nil {
			return nil, err
		}
		resp, _, err := g.graphQLResponse(ctx, body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, &APIError{Method: http.MethodPost, URL: g.graphBase, Status: resp.StatusCode, Body: string(b)}
		}
		// A pull request number GitHub does not know arrives as an error beside
		// the answers for the rest, so the envelope is read here.
		var envelope struct {
			Data struct {
				Repository map[string]*struct {
					Merged bool `json:"merged"`
				} `json:"repository"`
			} `json:"data"`
			Errors []struct {
				Type    string `json:"type"`
				Path    []any  `json:"path"`
				Message string `json:"message"`
			} `json:"errors"`
		}
		err = json.NewDecoder(resp.Body).Decode(&envelope)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		// Not found is an answer: the repository is gone, or that number was
		// never a pull request. Anything else means some of this was not
		// answered at all, and reading the gaps as "not merged" would be a guess.
		for _, problem := range envelope.Errors {
			if problem.Type != "NOT_FOUND" {
				return nil, errors.New(problem.Message)
			}
		}
		if envelope.Data.Repository == nil {
			return nil, ErrNotFound
		}
		for _, pr := range chunk {
			if node := envelope.Data.Repository[fmt.Sprintf("p%d", pr)]; node != nil {
				out[pr] = node.Merged
			}
		}
	}
	return out, nil
}
