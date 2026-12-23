package github

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

// Observe returns a pull and its evidence together, suitable for one journal
// record. A partial observation cannot be used to mark a job ready.
func Observe(ctx context.Context, client Observer, policy v3.Policy, repo string, pr int, now time.Time) (v3.Pull, []v3.Review, error) {
	return ObserveWith(ctx, client, policy, repo, pr, now, ObservationOptions{})
}

type ObservationOptions struct {
	// Repo is told GitHub's ID of the repository that was read, and refuses
	// one that only has the same name.
	Repo          func(id int64) error
	Skip          func(author, body string, labels []string) string
	Pending       []v3.Command
	SummaryTiming func(v3.Review) (cutoff, recovered time.Time)
	Comments      func([]PersonComment) // from the same read, in GitHub's order
}

// ObserveWith evaluates fleet exclusions against the same snapshot
// as the review evidence. The PR body never enters the journal.
func ObserveWith(ctx context.Context, client Observer, policy v3.Policy, repo string, pr int, now time.Time, opts ObservationOptions) (v3.Pull, []v3.Review, error) {
	if !v3.ValidRepo(repo) || pr <= 0 {
		return v3.Pull{}, nil, fmt.Errorf("invalid observation target")
	}
	needsStack := slices.ContainsFunc(policy.Rules, func(rule v3.Rule) bool {
		return rule.Scope.Repo == repo && rule.Scope.Stack != "" && (rule.Expires == nil || now.Before(*rule.Expires))
	})
	withFiles := slices.ContainsFunc(policy.Rules, func(rule v3.Rule) bool {
		return len(rule.SuggestChecks) != 0 && rule.Scope.Repo == repo &&
			(len(rule.Scope.PRs) == 0 || slices.Contains(rule.Scope.PRs, pr)) && (rule.Expires == nil || now.Before(*rule.Expires))
	})
	s, err := read(ctx, client, repo, pr, needsStack, withFiles)
	if err != nil {
		return v3.Pull{}, nil, err
	}
	if opts.Repo != nil && s.repository.DatabaseID != 0 {
		if err := opts.Repo(s.repository.DatabaseID); err != nil {
			return v3.Pull{}, nil, err
		}
	}
	p, reviews, err := s.observe(repo, policy, now, opts.Skip)
	if err == nil && s.paths != nil && !p.Draft && !p.Closed && p.SkipReason == "" && slices.ContainsFunc(policy.Rules, func(rule v3.Rule) bool {
		return len(rule.SuggestChecks) != 0 && rule.Matches(p, now)
	}) {
		p.ChangedPaths = s.paths
	}
	if err == nil && len(opts.Pending) != 0 {
		s.verifyRefusals(ctx, client, reviews, opts.Pending, now)
	}
	if err == nil && opts.SummaryTiming != nil {
		s.verifySummaries(ctx, client, reviews, opts)
	}
	if err == nil && opts.Comments != nil {
		opts.Comments(s.personComments())
	}
	return p, reviews, err
}

func (s snapshot) pull(repo string, skip func(author, body string, labels []string) string) (v3.Pull, error) {
	p := v3.Pull{
		Target: v3.Target{Repo: repo, PR: s.Number, Head: s.HeadRefOID},
		Title:  s.Title, Author: cmp.Or(s.Author.botLogin(), s.Author.Login), Branch: s.HeadRefName,
		HeadRepo:   strings.ToLower(s.HeadRepository.NameWithOwner),
		BaseBranch: s.BaseRefName, BaseHead: s.BaseRefOID, DefaultBranch: s.DefaultBranchRef.Name, Behind: s.MergeStateStatus == "BEHIND",
		Conflict: s.Mergeable == "CONFLICTING" || s.MergeStateStatus == "DIRTY",
		ManagedHead: s.ViewerPermission == "ADMIN" && !s.archived && !s.stackUnavailable &&
			strings.EqualFold(s.HeadRepository.NameWithOwner, repo) && (s.StackNumber == 0 || s.DefaultBranchRef.Name != ""),
		ObservationOnly: s.ViewerPermission != "ADMIN",
		Public:          s.Visibility == "PUBLIC", Stars: s.StargazerCount, License: s.LicenseInfo.SPDXID,
		Closed: s.archived || s.State != "OPEN", Merged: s.State == "MERGED", Draft: s.draft || s.MergeStateStatus == "DRAFT",
		Opened: s.CreatedAt, Size: s.size,
	}
	if s.StackNumber > 0 {
		p.Stack, p.StackBase = strconv.Itoa(s.StackNumber), s.StackBase
		if s.stackTip != "" && s.stackTip != p.BaseHead {
			p.RecordedBase, p.BaseHead, p.Behind = p.BaseHead, s.stackTip, true
		}
	}
	for _, l := range s.labels.Nodes {
		if l.Name == "" {
			return v3.Pull{}, fmt.Errorf("missing label name")
		}
		p.Labels = append(p.Labels, l.Name)
	}
	slices.Sort(p.Labels)
	if p.Author == "" || s.Author.Type == "" {
		p.SkipReason = "GitHub could not identify the pull request author"
	} else if skip != nil {
		p.SkipReason = skip(p.Author, s.body, p.Labels)
	}
	return p, nil
}

func (s snapshot) observe(repo string, policy v3.Policy, now time.Time, skip func(author, body string, labels []string) string) (v3.Pull, []v3.Review, error) {
	p, err := s.pull(repo, skip)
	if err != nil {
		return v3.Pull{}, nil, err
	}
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
	gate := MergeSeen{State: strings.ToLower(s.MergeStateStatus)}
	var reviews []v3.Review
	// Reviewers' own checks are no CI. One that failed only because its findings
	// are open is named in red, unless another one still runs or failed for a
	// reason of its own.
	red, unclear := "", false
	ownCheck := func(c check, findings bool) {
		switch ci := c.ci(); {
		case ci.State == CIFail && findings:
			red = cmp.Or(red, ci.Name)
		case ci.State != CIPass:
			unclear = true
		}
	}
	for _, c := range s.checks.Nodes {
		var fact v3.Check
		if c.Type == "CheckRun" {
			run := c.run()
			if run.HeadSHA != p.Head {
				return v3.Pull{}, nil, fmt.Errorf("check run does not match the observed head")
			}
			if run.App.Slug != "" && catalog.ReviewerCheck(policy, run) {
				if catalog.CheckOwner(policy, run) == "" {
					ownCheck(c, false)
					continue // app-only statuses have no review or CI verdict
				}
				if run.Status == "completed" && (run.CompletedAt.IsZero() || run.CompletedAt.Before(run.StartedAt) || run.CompletedAt.After(now)) ||
					run.Status != "completed" && (run.StartedAt.IsZero() || run.StartedAt.After(now)) {
					return v3.Pull{}, nil, fmt.Errorf("unverifiable reviewer check time")
				}
				ownCheck(c, catalog.CheckReported(policy, run))
				if r, ok := catalog.Check(policy, p.Target, run); ok {
					r.CheckID = c.ID
					reviews = append(reviews, r)
				}
				continue
			}
			fact.AppSlug, fact.ID = run.App.Slug, c.ID
			if c.Status == "COMPLETED" && (c.Conclusion == "NEUTRAL" || c.Conclusion == "SKIPPED") {
				fact.PassReason = strings.ToLower(c.Conclusion)
			}
		} else if c.Type == "StatusContext" && catalog.ReviewerCheck(policy, gh.CheckRun{Name: c.Context}) {
			// Anybody who can push may write one, so it proves nothing. At most it
			// repeats the check, or says that a review still runs.
			unclear = unclear || c.ci().State == CIPending
			continue
		}
		ci := c.ci()
		gate.CI = append(gate.CI, ci)
		fact.Name, fact.State, fact.URL = ci.Name, string(ci.State), ci.URL
		p.Checks = append(p.Checks, fact)
	}
	slices.SortFunc(p.Checks, func(a, b v3.Check) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.AppSlug, b.AppSlug), cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.URL, b.URL), cmp.Compare(a.Outcome(), b.Outcome()))
	})
	// A bot may have answered while a PR was closing. Keep authenticating
	// those replies so a closed PR can retire its outstanding receipt.
	// A repeated row can hide a different row while totalCount still agrees.
	for _, msgs := range [][]message{s.reviews.Nodes, s.comments.Nodes} {
		ids := make(map[json.Number]bool)
		for _, m := range msgs {
			if m.FullDatabaseID != "" {
				if ids[m.FullDatabaseID] {
					return v3.Pull{}, nil, fmt.Errorf("repeated review or comment ID")
				}
				ids[m.FullDatabaseID] = true
			}
		}
	}

	changeRequests := map[string]time.Time{}
	type submission struct {
		login string
		head  string
		at    time.Time
	}
	submitted := map[int64]submission{}
	priorHeads := make(map[string]map[string]time.Time)
	prior := func(name, head string, observed time.Time) {
		if !objectID.MatchString(head) || head == p.Head || observed.IsZero() || observed.After(now) {
			return
		}
		if priorHeads[name] == nil {
			priorHeads[name] = make(map[string]time.Time)
		}
		if observed.After(priorHeads[name][head]) {
			priorHeads[name][head] = observed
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
			if objectID.MatchString(r.Commit.OID) && !r.SubmittedAt.IsZero() && !r.SubmittedAt.After(now) &&
				dialect.V3ReviewMatches(login, r.Body, r.Commit.OID) {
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
				} else if !result.Unbound {
					prior(result.Reviewer, target.Head, r.SubmittedAt)
				}
			}
		} else {
			// Dismissal changes the affected review in place. Dismissing a
			// different review cannot withdraw an outstanding objection.
			login := strings.ToLower(r.Author.Login)
			switch r.State {
			case "CHANGES_REQUESTED":
				changeRequests[login] = r.SubmittedAt
			case "APPROVED":
				if request := changeRequests[login]; login != "" && r.Author.Type == "User" &&
					!request.IsZero() && r.SubmittedAt.After(request) && !r.SubmittedAt.After(now) {
					delete(changeRequests, login)
				}
			case "PENDING", "DISMISSED", "COMMENTED":
			default:
				return v3.Pull{}, nil, fmt.Errorf("unknown review state %q", r.State)
			}
		}
	}
	for login := range changeRequests {
		gate.ChangesRequested = append(gate.ChangesRequested, cmp.Or(login, "an unknown reviewer"))
	}
	slices.Sort(gate.ChangesRequested)
	known := s.knownCommits()
	summaries := make([]string, len(s.comments.Nodes))
	for i, c := range s.comments.Nodes {
		summaries[i] = dialect.V3ReviewedCommit(c.Author.botLogin(), c.Body)
		got := dialect.V3CommentReview(c.Author.botLogin(), c.Body)
		if got.Result == "clean" || got.Result == "findings" {
			summaries[i] = cmp.Or(summaries[i], got.Head)
		}
		if id, err := c.FullDatabaseID.Int64(); err == nil && got.Complete && got.Head == p.Head {
			p.Summaries = append(p.Summaries, id)
		}
		if objectID.MatchString(summaries[i]) {
			known[summaries[i]] = true
		}
	}
	for i, c := range s.comments.Nodes {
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
		sha, target := summaries[i], p.Target
		if objectID.MatchString(sha) {
			target.Head = sha
		}
		if result, ok := catalog.Comment(policy, target, in); ok {
			// Reactions update metadata without changing the completion or
			// restarting a countdown. Run-specific refusals have their own
			// edit-history checks for settling delivered commands.
			cooldown := result.RetryAt != nil && result.RefusedRun == nil
			if login == dialect.CodeRabbitLogin && (cooldown || result.Result == "clean" && !c.LastEditedAt.IsZero()) {
				written := cmp.Or(c.LastEditedAt, c.CreatedAt)
				if written.IsZero() || written.Before(c.CreatedAt) || written.After(c.UpdatedAt) {
					return v3.Pull{}, nil, fmt.Errorf("invalid review comment edit time")
				}
				if cooldown {
					until := written.Add(result.RetryAt.Sub(result.Observed))
					result.RetryAt = &until
				}
				result.Observed = written
			}
			// A review can leave only an editable summary. Rebuild the
			// once-per-PR witness from the still-visible full commit each time.
			if !result.Unbound && target.Head != p.Head {
				if result.DatedSummary {
					p.PriorSummaries = append(p.PriorSummaries, result.Summary())
				} else {
					// Edits to a legacy summary cannot prove another run.
					// Without a creation time, the summary dates its own run.
					prior(result.Reviewer, target.Head, cmp.Or(result.CommentCreatedAt, result.Observed))
				}
				continue
			}
			if result.Result == "clean" && sha != "" && sha != p.Head {
				if !known.unique(sha) || len(s.Commits.Nodes) != 1 || s.Commits.Nodes[0].Commit.CommittedDate.IsZero() ||
					result.Observed.Before(s.Commits.Nodes[0].Commit.CommittedDate) {
					continue
				}
			}
			result.Target = p.Target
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
		bound := err == nil && parent.login == login && strings.TrimSpace(root.Body) != "" &&
			(root.PullRequestReview.Commit.OID == "" || root.PullRequestReview.Commit.OID == parent.head)
		finding := v3.Finding{
			ID: "thread:" + t.ID, Title: cmp.Or(dialect.ReviewTitleFor(login, root.Body), "Unresolved review thread"),
			URL: root.URL, Path: root.Path, Line: cmp.Or(root.Line, root.OriginalLine),
		}
		if t.IsOutdated || cmp.Or(root.OriginalCommit.OID, root.PullRequestReview.Commit.OID) != p.Head ||
			root.PullRequestReview.Commit.OID != "" && root.PullRequestReview.Commit.OID != p.Head {
			if bound && parent.head != p.Head && parent.head == cmp.Or(root.OriginalCommit.OID, root.PullRequestReview.Commit.OID) {
				prior(name, parent.head, parent.at)
				if t.IsResolved {
					if p.PriorResolutions == nil {
						p.PriorResolutions = make(map[string]string)
					}
					p.PriorResolutions[finding.ID] = name
				}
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
	reviews = catalog.Unique(reviews)
	for _, r := range reviews {
		if r.Observed.IsZero() || r.Observed.After(now) {
			return v3.Pull{}, nil, fmt.Errorf("invalid observation time for %s", r.Reviewer)
		}
	}
	for name, heads := range priorHeads {
		if p.Prior == nil {
			p.Prior = make(map[string]v3.Witness)
		}
		var latest v3.Witness
		for head, observed := range heads {
			if observed.After(latest.Observed) || observed.Equal(latest.Observed) && head < latest.Head {
				latest.Head, latest.Observed = head, observed
			}
		}
		delete(heads, latest.Head)
		if len(heads) > 0 {
			latest.OtherHeads = heads
		}
		p.Prior[name] = latest
	}
	slices.SortStableFunc(reviews, func(a, b v3.Review) int {
		return cmp.Or(a.Observed.Compare(b.Observed), cmp.Compare(a.Reviewer, b.Reviewer), cmp.Compare(a.URL, b.URL))
	})
	if unclear {
		red = ""
	}
	p.Merge, p.Reason, p.ReviewBlocked = s.merge(gate, p.Behind, red)
	return p, reviews, nil
}

type commitsSeen map[string]bool

// Short summary hashes are useful only when they distinguish the current
// head from other commits visible in this pull request.
func (s snapshot) knownCommits() commitsSeen {
	known := commitsSeen{s.HeadRefOID: true, s.BaseRefOID: true}
	if s.stackTip != "" {
		known[s.stackTip] = true
	}
	for _, review := range s.reviews.Nodes {
		if objectID.MatchString(review.Commit.OID) {
			known[review.Commit.OID] = true
		}
	}
	for _, t := range s.threads.Nodes {
		for _, root := range t.Comments.Nodes {
			for _, sha := range []string{root.OriginalCommit.OID, root.PullRequestReview.Commit.OID} {
				if objectID.MatchString(sha) {
					known[sha] = true
				}
			}
		}
	}
	return known
}

func (known commitsSeen) unique(prefix string) bool {
	found := false
	for sha := range known {
		if strings.HasPrefix(sha, prefix) {
			if found {
				return false
			}
			found = true
		}
	}
	return found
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
	// A queued check can lack a start. The suite can establish activity,
	// but its creation is never the start of a completed review.
	if r.StartedAt.IsZero() && r.Status != "completed" {
		r.StartedAt = c.CheckSuite.CreatedAt
	}
	r.App.Slug, r.Output.Title, r.Output.Summary = c.CheckSuite.App.Slug, c.Title, c.Summary
	return r
}

func (c check) ci() CISeen {
	ci := CISeen{Name: c.Name, URL: c.URL, State: CIPending}
	switch c.Type {
	case "CheckRun":
		if c.Status == "COMPLETED" {
			switch c.Conclusion {
			case "SUCCESS", "NEUTRAL", "SKIPPED":
				ci.State = CIPass
			case "FAILURE", "TIMED_OUT", "STARTUP_FAILURE", "CANCELLED", "ACTION_REQUIRED", "STALE":
				ci.State = CIFail
			}
		}
	case "StatusContext":
		ci.Name, ci.URL = c.Context, c.TargetURL
		switch c.State {
		case "SUCCESS":
			ci.State = CIPass
		case "FAILURE", "ERROR":
			ci.State = CIFail
		}
	default:
		ci.Name = "unknown check type"
	}
	ci.Name = cmp.Or(ci.Name, "unnamed check")
	return ci
}

// awaitsApproval names a check that only a person can let through, such as a
// deployment to a protected environment.
func (s snapshot) awaitsApproval() string {
	for _, c := range s.checks.Nodes {
		if c.Type == "CheckRun" && c.Status == "WAITING" {
			return cmp.Or(c.Name, "a check")
		}
	}
	return ""
}

// GitHub must explicitly agree that the PR is clean, including protections
// such as required checks which haven't produced any status context yet.
// red is a reviewer's own check that failed for its findings alone.
func (s snapshot) merge(seen MergeSeen, behind bool, red string) (string, string, bool) {
	g := MergeGate(seen)
	// A failing check identifies work but cannot authorize automated fixes
	// while a person or a repository rule still blocks publication.
	switch {
	case g.Blocked != "":
		return "blocked", g.Blocked, true
	case s.draft:
		return "blocked", "the pull request is a draft", true
	case s.reviewDecision == "CHANGES_REQUESTED" || s.reviewDecision == "REVIEW_REQUIRED":
		return "blocked", "GitHub requires reviewer approval", true
	case s.MergeStateStatus == "BLOCKED" && s.awaitsApproval() != "":
		return "blocked", s.awaitsApproval() + " waits for someone to approve it", true
	case s.MergeStateStatus == "BLOCKED" && g.Wait != "" && len(g.Failed) == 0:
		return "wait", g.Wait, true // a required check may only be late
	case s.MergeStateStatus == "BLOCKED":
		return "blocked", "branch protection still blocks merging", true
	case s.reviewDecision != "" && s.reviewDecision != "APPROVED":
		return "wait", "GitHub has not confirmed the review decision", true
	case s.Mergeable != "MERGEABLE" && s.Mergeable != "CONFLICTING":
		return "wait", "GitHub has not confirmed merge readiness", true
	}
	switch s.MergeStateStatus {
	case "CLEAN", "HAS_HOOKS", "UNSTABLE", "DIRTY", "BEHIND":
	default:
		return "wait", "GitHub has not confirmed merge readiness", true
	}
	switch {
	case len(g.Failed) > 0:
		return "fix", "CI failed: " + g.Failed[0].Name, false
	case g.Conflict || s.Mergeable == "CONFLICTING":
		return "fix", "merge conflict", false
	case g.Behind || behind:
		return "fix", "branch is behind its base", false
	case g.Wait != "":
		return "wait", g.Wait, false
	case s.Mergeable == "MERGEABLE" && (s.MergeStateStatus == "CLEAN" || s.MergeStateStatus == "HAS_HOOKS"):
		return "ready", "", false
	case s.Mergeable == "MERGEABLE" && s.MergeStateStatus == "UNSTABLE" && red != "":
		return "wait", v3.ReviewerRed + red, false
	default:
		return "wait", "GitHub has not confirmed merge readiness", true
	}
}
