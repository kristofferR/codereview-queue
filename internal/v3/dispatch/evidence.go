package dispatch

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

type trigger struct {
	source       dialect.ReviewSource
	aliases      []string
	marker, body string
}

var marker = regexp.MustCompile(`^<!-- crq:v3-review ([0-9a-f]{40}(?:[0-9a-f]{24})?) ([a-z0-9-]+) [1-9][0-9]*(?: [0-9]+)? -->$`)

func (j Job) fresh(at time.Time) bool {
	return at.After(j.ConfirmationAfter) && at.After(j.After)
}

// Only an exact receipt authored by the gateway's viewer can settle
// a lost reply, even if this PR has moved on since then.
func (t trigger) reconcile(j Job, comments []github.DispatchComment) Result {
	var exact Result
	for _, c := range comments {
		if !c.Owner || !strings.Contains(c.Body, t.marker) {
			continue
		}
		if c.Body != t.body || c.Edited || exact.Status != "" || !j.fresh(c.CreatedAt) || j.Spent != nil && j.Spent(c.ID) {
			return Result{Status: Uncertain, Reason: "conflicting, edited or stale receipt marker"}
		}
		exact = receipt(Adopted, c.IssueComment)
	}
	return exact
}

// Only the writer's intact, head-specific comment can be retried. A
// free-form command adopted on the original pass has no such marker.
func (j Job) originalVerified(v github.DispatchView, now time.Time) bool {
	c := j.RetryOf
	window := dialect.V3AckWindow(j.ReviewerConfig.Login)
	if window == 0 || c.Request != j.Request || c.Handoff >= j.Handoff || c.RetryOf != 0 ||
		c.Unconfirmed() || c.Outcome.Status == Blocked || !c.Outcome.CreatedAt.Equal(j.After) ||
		!c.ConfirmationAfter.Equal(j.ConfirmationAfter) || now.Before(j.After.Add(window)) {
		return false
	}
	original := Job{Receipt: c.Receipt, ReservedAt: c.ReservedAt, After: c.After, ConfirmationAfter: c.ConfirmationAfter}
	t, ok := original.trigger()
	if !ok || t.source.Login != j.ReviewerConfig.Login {
		return false
	}
	match := t.reconcile(original, v.Comments)
	return match.Status == Adopted && match.CommentID == c.Outcome.CommentID &&
		match.CreatedAt.Equal(j.After) && strings.EqualFold(match.Actor, c.Outcome.Actor)
}

func (t trigger) prior(j Job, v github.DispatchView) Result {
	var candidate Result
	if j.RetryOf != nil {
		j.After = j.RetryOf.After // check the entire original pass for competing requests
	}
	for _, c := range v.Comments {
		command, suffix, tagged := strings.Cut(strings.TrimSpace(c.Body), "\n\n")
		if !j.fresh(c.CreatedAt) || !c.CreatedAt.After(j.AccountBack) || j.RetryOf != nil && c.ID == j.RetryOf.Outcome.CommentID {
			continue
		}
		if j.RetryOf != nil && !c.Bot && dialect.V3CompetingRequest(t.source.Login, c.Body) {
			// An instructions paragraph is part of an unmarked request.
			tagged = tagged && marker.MatchString(suffix)
		} else if !slices.Contains(t.aliases, command) {
			if c.Owner && strings.Contains(c.Body, "<!-- crq:v3-review "+j.Head+" "+t.source.Name+" ") {
				return blocked("a prior command was edited")
			}
			continue
		}
		if tagged {
			parts := marker.FindStringSubmatch(suffix)
			if parts == nil || parts[2] != t.source.Name {
				if strings.Contains(suffix, "crq:v3-review") {
					return blocked("cannot verify a previous reviewer command")
				}
				continue
			}
			if c.Owner && parts[1] != j.Head {
				if j.Once && j.ConfirmationAfter.IsZero() {
					return blocked("a once-per-PR command already exists on another head")
				}
				continue
			}
		} else if c.CreatedAt.Before(v.CommittedAt) && (!j.Once || !j.ConfirmationAfter.IsZero()) {
			continue
		}
		if !c.Owner {
			if c.Collaborator {
				return blocked("a collaborator has already requested this review")
			}
			return blocked("an existing command has no verified owner")
		}
		if j.RetryOf != nil {
			return blocked("another command already requested this review")
		}
		if j.Spent != nil && j.Spent(c.ID) {
			return blocked("an earlier request already owns this command")
		}
		if c.Edited || !tagged && (j.StartedAt.IsZero() || c.CreatedAt.Before(j.StartedAt)) {
			return blocked("an earlier command cannot be bound to this head")
		}
		if candidate.Status == "" || c.CreatedAt.After(candidate.CreatedAt) {
			candidate = receipt(Adopted, c.IssueComment)
		}
	}
	return candidate
}

func samePolicyInputs(a, b v3.Pull) bool {
	return a.Target == b.Target && a.BaseHead == b.BaseHead && a.BaseBranch == b.BaseBranch && a.DefaultBranch == b.DefaultBranch &&
		a.Author == b.Author && a.Branch == b.Branch && a.HeadRepo == b.HeadRepo && a.Stack == b.Stack && a.StackBase == b.StackBase &&
		a.Public == b.Public && a.License == b.License && a.Stars == b.Stars && slices.Equal(a.Labels, b.Labels)
}

func (j Job) eligible(v github.DispatchView, now time.Time) Result {
	switch {
	case v.Target != j.Target || j.BaseHead != "" && j.BaseHead != v.BaseHead || j.Expected != nil && !samePolicyInputs(*j.Expected, v.Pull):
		return blocked("pull request or policy inputs changed")
	case v.ObservationOnly || v.HeadRepo == "":
		return blocked("repository administration and a visible head repository are required")
	case v.Closed || v.Draft || v.SkipReason != "":
		return blocked("pull request closed, draft or excluded")
	case v.Behind:
		return blocked("the pull request needs to be updated from its base")
	case v.CommittedAt.After(now) || j.After.After(now) || j.ConfirmationAfter.After(now):
		return blocked("invalid head or review time")
	}
	return Result{}
}

func (j Job) countsSummary(c v3.ReviewSummary) bool {
	cutoff := j.ConfirmationAfter
	if j.After.After(cutoff) {
		cutoff = j.After
	}
	if j.SummaryAllowed == nil {
		return cutoff.IsZero()
	}
	return j.SummaryAllowed(c, cutoff)
}

func (j Job) authorize(v github.DispatchView, defaults crq.Config, now time.Time) Result {
	switch {
	case v.Running || j.RetryOf != nil && !v.AnsweredAt.Before(j.After):
		return blocked("reviewer already active or answered on this head")
	case j.Once && j.ConfirmationAfter.IsZero():
		if v.Prior[j.Reviewer].Head != "" || slices.ContainsFunc(v.PriorSummaries, func(c v3.ReviewSummary) bool {
			return c.Reviewer == j.Reviewer && j.countsSummary(c)
		}) {
			return blocked("reviewer already answered this PR")
		}
	}
	// The last read can see a new failed run after the writer reserved
	// this request. Its cutoff applies to older issue replies as well.
	if v.FailedAt.After(j.After) && v.FailedAt.After(v.AnsweredAt) {
		j.After = v.FailedAt
	}
	answered := v.AnsweredAt
	var running, previous time.Time
	for _, r := range v.Reviews {
		if j.RetryOf != nil && !r.Unbound && !r.Observed.Before(j.RetryOf.Outcome.CreatedAt) {
			return blocked("reviewer already active or answered on this head")
		}
		// An account cooldown can belong to another head. Its window
		// is checked separately and cannot retire activity on this one.
		if r.Unbound && r.Result == "retry" {
			continue
		}
		// A late check or summary may end activity in its original
		// pass, but cannot cancel a newer run or answer confirmation.
		if r.Result == "running" {
			if r.Observed.After(running) {
				running = r.Observed
			}
			continue
		}
		if r.DatedSummary {
			if !j.countsSummary(r.Summary()) {
				continue
			}
		} else if start := cmp.Or(r.CheckStartedAt, r.CommentCreatedAt); !start.IsZero() && !start.After(j.ConfirmationAfter) {
			if start.After(previous) {
				previous = start
			}
			continue
		}
		// ReadDispatch handles current checks and submissions separately.
		if r.CommentID == 0 {
			continue
		}
		switch {
		case !r.Unbound && r.Observed.After(answered):
			answered = r.Observed
		case r.Result == "notice" && j.fresh(r.Observed) && !r.Observed.Before(v.CommittedAt):
			if dialect.V3AccountOut(j.ReviewerConfig.Login, r.Body) && !r.Observed.After(j.AccountBack) {
				continue // the account has come back since
			}
			if j.RetryOf != nil && dialect.IsCodexReviewError(r.Body) && !dialect.IsCodexUsageLimit(r.Body) {
				continue // only the original silence timer can authorize the retry
			}
			return blocked("reviewer has responded, refresh the queue before requesting another review")
		}
	}
	terminal := answered
	if v.FailedAt.After(terminal) {
		terminal = v.FailedAt
	}
	if previous.After(terminal) {
		terminal = previous
	}
	// A failure and an answer in the same GitHub second are unordered,
	// even if the writer supplied the failure as the retry cutoff.
	tied := answered.Equal(v.FailedAt) && answered.After(j.ConfirmationAfter) && !answered.Before(j.After)
	if tied || running.After(terminal) || j.fresh(answered) || j.recentReply(v, defaults, terminal) {
		return blocked("reviewer already replied on this head")
	}
	// GitHub timestamps are only precise to the second. A command created
	// inside the cutoff second cannot be proven fresh on recovery.
	if second := now.Truncate(time.Second); !j.fresh(second) || !second.After(j.AccountBack) {
		next := now.Truncate(time.Second).Add(time.Second)
		return Result{Status: Blocked, RetryAt: &next, Reason: "waiting for a distinct command timestamp"}
	}
	if j.Mode == "selfheal" {
		if j.StartedAt.IsZero() || (!j.SeenActive && !v.Active) {
			return blocked("selfheal requires established reviewer activity and a known round start")
		}
		anchor := j.StartedAt
		if j.ConfirmationAfter.After(anchor) {
			anchor = j.ConfirmationAfter
		}
		ready := anchor.Add(j.SelfHealGrace)
		if now.Before(ready) {
			return Result{Status: Blocked, RetryAt: &ready, Reason: "selfheal grace period"}
		}
	}
	return Result{}
}

// A v2 completion reply may lack a SHA. A recent reply can suppress another
// trigger, but can never be submitted as v3 review evidence.
func (j Job) recentReply(v github.DispatchView, defaults crq.Config, answered time.Time) bool {
	classifier := dialect.Classifier{Bot: dialect.CodeRabbitLogin, CodeRabbit: dialect.CodeRabbit{
		CompletionMarker: defaults.CompletionMarker, CalibrationMarker: defaults.CalibrationMarker,
		RateLimitMarker: defaults.RateLimitMarker,
	}, CoReviewers: dialect.KnownCoReviewers()}
	for _, c := range v.Comments {
		if !c.Bot || c.User.Login != j.ReviewerConfig.Login {
			continue
		}
		ev := classifier.Classify(c.User.Login, c.Body, c.ID, c.CreatedAt, c.UpdatedAt)
		if ev.SummaryOnly {
			return true // the plan restriction survives a new head
		}
		if ev.SHA != "" && !strings.HasPrefix(j.Head, strings.ToLower(ev.SHA)) {
			continue
		}
		switch ev.Kind {
		case dialect.EvInProgress, dialect.EvCoInProgress:
			if ev.ObservedTime().After(answered) && (ev.SHA != "" || !ev.ObservedTime().Before(v.CommittedAt)) {
				return true
			}
		case dialect.EvCompletion, dialect.EvAlreadyReviewed, dialect.EvNoAction, dialect.EvCoClean, dialect.EvSkipped:
			if j.fresh(c.CreatedAt) && (ev.SHA != "" || !c.CreatedAt.Before(v.CommittedAt)) {
				return true
			}
		}
	}
	return false
}
