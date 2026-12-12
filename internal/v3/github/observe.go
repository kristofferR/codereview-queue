package github

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/engine"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

// Observe returns a pull and its evidence together, suitable for one journal
// record. A partial observation cannot be used to mark a job ready.
func Observe(ctx context.Context, client Observer, policy v3.Policy, repo string, pr int, now time.Time) (v3.Pull, []v3.Review, error) {
	if !v3.ValidRepo(repo) || pr <= 0 {
		return v3.Pull{}, nil, fmt.Errorf("invalid observation target")
	}
	needsStack := slices.ContainsFunc(policy.Rules, func(rule v3.Rule) bool {
		return rule.Scope.Repo == repo && rule.Scope.Stack != "" && (rule.Expires == nil || now.Before(*rule.Expires))
	})
	s, err := read(ctx, client, repo, pr, needsStack)
	if err != nil {
		return v3.Pull{}, nil, err
	}
	p := v3.Pull{
		Target: v3.Target{Repo: repo, PR: pr, Head: s.HeadRefOID},
		Title:  s.Title, Author: s.Author.Login, Branch: s.HeadRefName,
		BaseBranch: s.BaseRefName, BaseHead: s.BaseRefOID, Behind: s.MergeStateStatus == "BEHIND",
		Public: s.Visibility == "PUBLIC", Stars: s.StargazerCount, License: s.LicenseInfo.SPDXID,
		Closed: s.IsArchived || s.State != "OPEN", Draft: s.IsDraft,
	}
	if s.StackNumber > 0 {
		p.Stack = strconv.Itoa(s.StackNumber)
	}
	for _, l := range s.labels.Nodes {
		if l.Name == "" {
			return v3.Pull{}, nil, fmt.Errorf("missing label name")
		}
		p.Labels = append(p.Labels, l.Name)
	}
	slices.Sort(p.Labels)
	if len(s.threads.Nodes) > 0 {
		p.Threads = make(map[string]bool, len(s.threads.Nodes))
		for _, t := range s.threads.Nodes {
			id := "thread:" + t.ID
			if _, exists := p.Threads[id]; t.ID == "" || exists {
				return v3.Pull{}, nil, fmt.Errorf("missing or repeated review thread ID")
			}
			p.Threads[id] = t.IsResolved
		}
	}
	gate := engine.MergeSeen{State: strings.ToLower(s.MergeStateStatus)}
	var reviews []v3.Review
	for _, c := range s.checks.Nodes {
		var fact v3.Check
		if c.Type == "CheckRun" {
			run := c.run()
			if run.HeadSHA != p.Head {
				return v3.Pull{}, nil, fmt.Errorf("check run does not match the observed head")
			}
			if r, ok := catalog.Check(policy, p.Target, run); ok {
				reviews = append(reviews, r)
			}
			if run.App.Slug != "" && catalog.ReviewerCheck(policy, run) {
				continue
			}
			fact.AppSlug, fact.ID = run.App.Slug, c.ID
		} else if c.Type == "StatusContext" && catalog.ReviewerCheck(policy, gh.CheckRun{Name: c.Context}) {
			continue
		}
		ci := c.ci()
		gate.CI = append(gate.CI, ci)
		fact.Name, fact.State, fact.URL = ci.Name, string(ci.State), ci.URL
		p.Checks = append(p.Checks, fact)
	}
	slices.SortFunc(p.Checks, func(a, b v3.Check) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.AppSlug, b.AppSlug), cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.URL, b.URL), cmp.Compare(a.State, b.State))
	})
	if p.Closed {
		return p, nil, nil
	}

	decisions := map[string]string{}
	type submission struct {
		login string
		at    time.Time
	}
	submitted := map[int64]submission{}
	slices.SortStableFunc(s.reviews.Nodes, func(a, b message) int { return a.SubmittedAt.Compare(b.SubmittedAt) })
	for _, r := range s.reviews.Nodes {
		if r.State == "" {
			return v3.Pull{}, nil, fmt.Errorf("missing review state")
		}
		if login := r.Author.botLogin(); login != "" {
			id, err := r.FullDatabaseID.Int64()
			if err != nil || id < 1 {
				return v3.Pull{}, nil, fmt.Errorf("missing bot review ID")
			}
			if r.Commit.OID == p.Head && !r.SubmittedAt.IsZero() && !r.SubmittedAt.After(now) {
				switch r.State {
				case "APPROVED", "COMMENTED", "CHANGES_REQUESTED":
					submitted[id] = submission{login, r.SubmittedAt}
				}
			}
			in := gh.Review{ID: id, CommitID: r.Commit.OID, Body: r.Body, HTMLURL: r.URL, State: r.State, SubmittedAt: r.SubmittedAt}
			in.User.Login, in.User.Type = login, r.Author.Type
			if result, ok := catalog.Submitted(policy, p.Target, in); ok {
				reviews = append(reviews, result)
			}
		} else if r.Author.Login != "" || r.State == "CHANGES_REQUESTED" {
			// Neither a comment nor an approval by an unidentified author
			// cancels a prior request for changes.
			switch r.State {
			case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
				decisions[r.Author.Login] = r.State
			}
		}
	}
	for login, state := range decisions {
		if state == "CHANGES_REQUESTED" {
			gate.ChangesRequested = append(gate.ChangesRequested, cmp.Or(login, "an unknown reviewer"))
		}
	}
	slices.Sort(gate.ChangesRequested)
	for _, c := range s.comments.Nodes {
		login := c.Author.botLogin()
		if login == "" {
			continue
		}
		id, err := c.FullDatabaseID.Int64()
		if err != nil || id < 1 {
			return v3.Pull{}, nil, fmt.Errorf("missing bot comment ID")
		}
		in := gh.IssueComment{ID: id, Body: c.Body, URL: c.URL, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
		in.User.Login = login
		if result, ok := catalog.Comment(policy, p.Target, in); ok {
			reviews = append(reviews, result)
		}
	}
	for _, t := range s.threads.Nodes {
		if len(t.Comments.Nodes) != 1 {
			if t.IsResolved {
				continue
			}
			return v3.Pull{}, nil, fmt.Errorf("unreadable review thread")
		}
		root := t.Comments.Nodes[0]
		login := root.Author.botLogin()
		name, ok := catalog.ByLogin(policy, login)
		if !ok {
			if !t.IsResolved {
				gate.PersonThreads = append(gate.PersonThreads, root.URL)
			}
			continue
		}
		// GitHub rebases a thread's position onto later heads. An unresolved
		// older thread blocks readiness but cannot answer the new review.
		if t.IsOutdated || cmp.Or(root.OriginalCommit.OID, root.PullRequestReview.Commit.OID) != p.Head ||
			root.PullRequestReview.Commit.OID != "" && root.PullRequestReview.Commit.OID != p.Head {
			if !t.IsResolved {
				p.Merge, p.Reason = "fix", "unresolved thread on an earlier head: "+root.URL
			}
			continue
		}
		// A draft comment can predate publication by hours. Only a live,
		// matching submission can answer the review, even after resolution.
		id, err := root.PullRequestReview.FullDatabaseID.Int64()
		parent := submitted[id]
		bound := err == nil && parent.login == login && strings.TrimSpace(root.Body) != ""
		if t.IsResolved && !bound {
			continue
		}
		observed := root.CreatedAt
		if bound {
			observed = parent.at
		}
		title := cmp.Or(dialect.ReviewTitleFor(login, root.Body), "Unresolved review thread")
		reviews = append(reviews, v3.Review{
			Request: v3.Request{Target: p.Target, Reviewer: name},
			Result:  "findings", Observed: observed, Unbound: !bound, Body: root.Body, URL: root.URL,
			Findings: []v3.Finding{{ID: "thread:" + t.ID, Title: title, URL: root.URL}},
		})
	}
	for _, r := range reviews {
		if r.Observed.IsZero() || r.Observed.After(now) {
			return v3.Pull{}, nil, fmt.Errorf("invalid observation time for %s", r.Reviewer)
		}
	}
	slices.SortStableFunc(reviews, func(a, b v3.Review) int {
		return cmp.Or(a.Observed.Compare(b.Observed), cmp.Compare(a.Reviewer, b.Reviewer), cmp.Compare(a.URL, b.URL))
	})
	if p.Merge == "" {
		p.Merge, p.Reason = s.merge(gate)
	}
	return p, reviews, nil
}

func (a actor) botLogin() string {
	if a.Type != "Bot" || a.Login == "" {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(a.Login), "[bot]") + "[bot]"
}

func (c check) run() gh.CheckRun {
	r := gh.CheckRun{
		Name: c.Name, Status: strings.ToLower(c.Status), Conclusion: strings.ToLower(c.Conclusion),
		HeadSHA: c.CheckSuite.Commit.OID, HTMLURL: c.URL, StartedAt: c.StartedAt, CompletedAt: c.CompletedAt,
	}
	if r.StartedAt.IsZero() {
		r.StartedAt = c.CheckSuite.CreatedAt
	}
	r.App.Slug, r.Output.Title, r.Output.Summary = c.CheckSuite.App.Slug, c.Title, c.Summary
	return r
}

func (c check) ci() engine.CISeen {
	ci := engine.CISeen{Name: c.Name, URL: c.URL, State: engine.CIPending}
	switch c.Type {
	case "CheckRun":
		if c.Status == "COMPLETED" {
			switch c.Conclusion {
			case "SUCCESS", "NEUTRAL", "SKIPPED":
				ci.State = engine.CIPass
			default:
				ci.State = engine.CIFail
			}
		}
	case "StatusContext":
		ci.Name, ci.URL = c.Context, c.TargetURL
		switch c.State {
		case "SUCCESS":
			ci.State = engine.CIPass
		case "FAILURE", "ERROR":
			ci.State = engine.CIFail
		}
	default:
		ci.Name = "unknown check type"
	}
	ci.Name = cmp.Or(ci.Name, "unnamed check")
	return ci
}

// GitHub must explicitly agree that the PR is clean, including protections
// such as required checks which haven't produced any status context yet.
func (s snapshot) merge(seen engine.MergeSeen) (string, string) {
	g := engine.MergeGate(seen)
	switch {
	case len(g.Failed) > 0:
		return "fix", "CI failed: " + g.Failed[0].Name
	case g.Conflict || s.Mergeable == "CONFLICTING":
		return "fix", "merge conflict"
	case g.Behind:
		return "fix", "branch is behind its base"
	case g.Blocked != "":
		return "blocked", g.Blocked
	case s.ReviewDecision == "CHANGES_REQUESTED" || s.ReviewDecision == "REVIEW_REQUIRED":
		return "blocked", "GitHub requires reviewer approval"
	case g.Wait != "":
		return "wait", g.Wait
	case s.Mergeable == "MERGEABLE" && (s.MergeStateStatus == "CLEAN" || s.MergeStateStatus == "HAS_HOOKS"):
		return "ready", ""
	default:
		return "wait", "GitHub has not confirmed merge readiness"
	}
}
