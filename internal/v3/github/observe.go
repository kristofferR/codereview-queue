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
		BaseBranch: s.BaseRefName, BaseHead: s.BaseRefOID, DefaultBranch: s.DefaultBranchRef.Name, Behind: s.MergeStateStatus == "BEHIND",
		ManagedHead: s.ViewerPermission == "ADMIN" && !s.IsArchived && !s.stackUnavailable &&
			strings.EqualFold(s.HeadRepository.NameWithOwner, repo) && (s.StackNumber == 0 || s.DefaultBranchRef.Name != ""),
		ObservationOnly: s.ViewerPermission != "ADMIN",
		Public:          s.Visibility == "PUBLIC", Stars: s.StargazerCount, License: s.LicenseInfo.SPDXID,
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
		head  string
		at    time.Time
	}
	submitted := map[int64]submission{}
	prior := func(name, head string, observed time.Time) {
		if !objectID.MatchString(head) || head == p.Head || observed.IsZero() || observed.After(now) {
			return
		}
		if p.Prior == nil {
			p.Prior = map[string]v3.Witness{}
		}
		if previous := p.Prior[name]; observed.After(previous.Observed) || observed.Equal(previous.Observed) && head < previous.Head {
			p.Prior[name] = v3.Witness{Head: head, Observed: observed}
		}
	}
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
			if objectID.MatchString(r.Commit.OID) && !r.SubmittedAt.IsZero() && !r.SubmittedAt.After(now) {
				switch r.State {
				case "APPROVED", "COMMENTED", "CHANGES_REQUESTED":
					submitted[id] = submission{login, r.Commit.OID, r.SubmittedAt}
				}
			}
			in := gh.Review{ID: id, CommitID: r.Commit.OID, Body: r.Body, HTMLURL: r.URL, State: r.State, SubmittedAt: r.SubmittedAt}
			in.User.Login, in.User.Type = login, r.Author.Type
			target := p.Target
			target.Head = r.Commit.OID
			if result, ok := catalog.Submitted(policy, target, in); ok {
				if target.Head == p.Head {
					reviews = append(reviews, result)
				} else {
					prior(result.Reviewer, target.Head, r.SubmittedAt)
				}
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
		id, err := root.PullRequestReview.FullDatabaseID.Int64()
		parent := submitted[id]
		bound := err == nil && parent.login == login && strings.TrimSpace(root.Body) != ""
		finding := v3.Finding{
			ID: "thread:" + t.ID, Title: cmp.Or(dialect.ReviewTitleFor(login, root.Body), "Unresolved review thread"),
			URL: root.URL, Path: root.Path, Line: cmp.Or(root.Line, root.OriginalLine),
		}
		if t.IsOutdated || cmp.Or(root.OriginalCommit.OID, root.PullRequestReview.Commit.OID) != p.Head ||
			root.PullRequestReview.Commit.OID != "" && root.PullRequestReview.Commit.OID != p.Head {
			if bound && parent.head == cmp.Or(root.OriginalCommit.OID, root.PullRequestReview.Commit.OID) {
				prior(name, parent.head, parent.at)
			}
			if !t.IsResolved {
				finding.Title = "Earlier head · " + finding.Title
				reviews = append(reviews, v3.Review{
					Request: v3.Request{Target: p.Target, Reviewer: name}, Unbound: true,
					Result: "findings", Observed: root.CreatedAt, Body: root.Body, URL: root.URL, Findings: []v3.Finding{finding},
				})
			}
			continue
		}
		// A draft comment can predate publication by hours. Only a live,
		// matching submission can answer the review, even after resolution.
		if reply, ok := followup(t, login, name, p.Target); ok {
			reply.Findings[0].Path, reply.Findings[0].Line = finding.Path, finding.Line
			reviews = append(reviews, reply)
		}
		bound = bound && parent.head == p.Head
		if t.IsResolved && !bound {
			continue
		}
		observed := root.CreatedAt
		if bound {
			observed = parent.at
		}
		reviews = append(reviews, v3.Review{
			Request: v3.Request{Target: p.Target, Reviewer: name},
			Result:  "findings", Observed: observed, Unbound: !bound, Body: root.Body, URL: root.URL,
			Findings: []v3.Finding{finding},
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
	p.Merge, p.Reason = s.merge(gate)
	return p, reviews, nil
}

// Keep a rebuttal separate from GitHub's actual thread state. Observing
// the reply while open proves that a subsequent resolution covers it.
func followup(t thread, login, name string, target v3.Target) (v3.Review, bool) {
	if len(t.Latest.Nodes) != 2 || !t.Latest.Nodes[0].ViewerDidAuthor {
		return v3.Review{}, false
	}
	reply := t.Latest.Nodes[1]
	if reply.Author.botLogin() != login || strings.TrimSpace(reply.Body) == "" {
		return v3.Review{}, false
	}
	verdict := dialect.ClassifyDeclineReply(reply.Body)
	if verdict == dialect.ReplyWithdrawn {
		return v3.Review{}, false
	}
	return v3.Review{
		Request: v3.Request{Target: target, Reviewer: name},
		Result:  "findings", Observed: reply.CreatedAt, Unbound: true, Body: reply.Body, URL: reply.URL,
		Findings: []v3.Finding{{ID: "thread-reply:" + t.ID, Title: verdict.TitlePrefix() + dialect.TitleOf(reply.Body), URL: reply.URL}},
	}, true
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
	case s.Mergeable == "" || s.Mergeable == "UNKNOWN" || s.MergeStateStatus == "" || s.MergeStateStatus == "UNKNOWN":
		return "wait", "GitHub has not confirmed merge readiness"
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
