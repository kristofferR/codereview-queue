// Package dispatch executes an already reserved GitHub reviewer command.
// The writer owns admission, account pacing, receipts and recovery. Nothing
// here creates a reservation or retries a write.
package dispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

type Client interface {
	github.Observer
	CheckCommentGateway(context.Context) error
	ListCommentReactions(context.Context, string, int64) ([]gh.Reaction, error)
	PostIssueCommentOnce(context.Context, string, int, string) (gh.IssueComment, error)
}

type Job struct {
	v3.Receipt
	RetryOf               *v3.Command
	Expected              *v3.Pull
	BaseHead, Actor, Mode string
	ReservedAt            time.Time
	Spent                 func(commentID int64) bool
	SummaryAllowed        func(v3.ReviewSummary, time.Time) bool
	// A reissued request may only reuse evidence after its latest
	// retry/confirmation cutoff. StartedAt anchors self-healing.
	After, ConfirmationAfter, StartedAt time.Time
	// AccountBack is when the reviewer's account last came back. Requests and
	// refusals up to then say nothing about whether it can review now.
	AccountBack               time.Time
	SelfHealGrace             time.Duration
	SeenActive, Once, Recover bool
	Skip                      func(author, body string, labels []string) string
	SkipAuthors, SkipLabels   map[string]bool
	SkipMarker                string
	Removed                   []v3.Command // earlier requests whose comments the writer deleted
}

const (
	Posted    = "posted"
	Adopted   = "adopted"
	Blocked   = "blocked"
	Uncertain = "uncertain"
)

type Result struct {
	Status          string     `json:"status"`
	CommentID       int64      `json:"comment_id,omitempty"`
	CreatedAt       time.Time  `json:"created_at,omitzero"`
	Actor           string     `json:"actor,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	RetryAt         *time.Time `json:"retry_at,omitempty"`
	GatewayThrottle bool       `json:"gateway_throttle,omitempty"`
	ReviewerUntil   time.Time  `json:"reviewer_until,omitzero"`
}

func blocked(reason string) Result { return Result{Status: Blocked, Reason: reason} }

func receipt(status string, c gh.IssueComment) Result {
	return Result{Status: status, CommentID: c.ID, CreatedAt: c.CreatedAt, Actor: c.User.Login}
}

// A reaction shows engagement only. Missing pages cannot prove silence.
func Acknowledged(ctx context.Context, client Client, repo, login string, ids ...int64) (int64, error) {
	var incomplete error
	for _, id := range ids {
		reactions, err := client.ListCommentReactions(ctx, repo, id)
		if err != nil {
			incomplete = errors.New("incomplete reaction observation")
			continue
		}
		for _, reaction := range reactions {
			if strings.EqualFold(reaction.User.Login, login) {
				return id, nil
			}
		}
	}
	return 0, incomplete
}

var sha = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// SupportsCommand checks a policy before transferring ownership. The policy
// key is local to the queue. Only a GitHub bot login identifies a sender.
func SupportsCommand(cfg v3.Reviewer) bool {
	_, ok := catalogTrigger(cfg)
	return ok
}

func catalogTrigger(cfg v3.Reviewer) (trigger, bool) {
	if cfg.Command == "" {
		return trigger{}, false
	}
	for _, source := range dialect.V3Sources() {
		if !strings.EqualFold(source.Login, cfg.Login) || source.Command == "" ||
			cfg.AppSlug != "" && cfg.AppSlug != source.AppSlug || cfg.CheckName != "" && cfg.CheckName != source.CheckName {
			continue
		}
		commands := []string{source.Command, dialect.ConfirmationReviewCommand(source.Login, source.Command)}
		if co, ok := dialect.CoReviewerByName(source.Login); ok {
			commands = append(commands, co.TriggerAliases...)
		}
		if !slices.Contains(commands, cfg.Command) {
			break
		}
		return trigger{source: source, aliases: commands}, true
	}
	return trigger{}, false
}

func (j Job) trigger() (trigger, bool) {
	t, ok := catalogTrigger(j.ReviewerConfig)
	if !ok || !v3.ValidRepo(j.Repo) || j.PR < 1 || !sha.MatchString(j.Head) || j.Handoff == 0 || strings.TrimSpace(j.Reviewer) == "" {
		return trigger{}, false
	}
	command := j.ReviewerConfig.Command
	if !j.ConfirmationAfter.IsZero() {
		command = dialect.ConfirmationReviewCommand(t.source.Login, command)
	}
	// Sequences are unique within a journal. The reservation time
	// distinguishes the same sequence after a rollback and reimport.
	var stamp int64
	if !j.ReservedAt.IsZero() {
		stamp = j.ReservedAt.UnixNano()
	}
	t.marker = fmt.Sprintf("<!-- crq:v3-review %s %s %d %d -->", j.Head, t.source.Name, cmp.Or(j.Marked, j.Handoff), stamp)
	t.body = command + "\n\n" + t.marker
	return t, true
}

func (j Job) filter(defaults crq.Config) func(string, string, []string) string {
	if j.Skip != nil {
		return j.Skip
	}
	if j.SkipAuthors != nil {
		defaults.SkipAuthors = j.SkipAuthors
	}
	if j.SkipMarker != "" {
		defaults.SkipMarker = j.SkipMarker
	}
	return func(author, body string, labels []string) string {
		if defaults.SkipAuthors[dialect.NormalizeBotName(strings.ToLower(author))] || defaults.SkipsReview(body) {
			return "the PR author or body excludes review"
		}
		for _, label := range labels {
			if j.SkipLabels[strings.ToLower(strings.TrimSpace(label))] {
				return "the PR has a skip label"
			}
		}
		return ""
	}
}

// Execute returns Blocked only when no comment could have been created. On Uncertain
// retain the reservation and reconcile it read-only with Recover. GitHub's
// comment API has no atomic head condition, so check the writer one last
// time after all reads and immediately before sending the command.
func Execute(ctx context.Context, client Client, j Job, revalidate func() error) (Result, error) {
	recovering := j.Recover || j.Replayed
	failure := func(reason string, err error) (Result, error) {
		r := blocked(reason)
		if recovering {
			r.Status = Uncertain
		}
		return r, err
	}
	t, ok := j.trigger()
	if !ok {
		return failure("invalid target, receipt or reviewer command", nil)
	}
	if recovering {
		comments, err := github.ReceiptComments(ctx, client, j.Target, j.Actor)
		if err != nil {
			return failure("could not verify receipt comments", errors.New("incomplete receipt observation"))
		}
		if result := t.reconcile(j, comments); result.Status != "" {
			return result, nil
		}
		return failure("no matching command found, keep the receipt reserved", nil)
	}
	if j.Mode != "always" && j.Mode != "selfheal" || j.SelfHealGrace < 0 {
		return blocked("reviewer trigger mode does not authorize a command"), nil
	}
	if revalidate == nil {
		return blocked("missing reservation check"), nil
	}
	if err := client.CheckCommentGateway(ctx); err != nil {
		return blocked("single-attempt gateway unavailable"), err
	}
	defaults, err := crq.BuildConfig(nil)
	if err != nil {
		return failure("could not load review defaults", err)
	}
	// A policy key can be an alias. Keep it for accounting and evidence,
	// but always use the authenticated catalog identity for comparisons.
	j.ReviewerConfig.Login = t.source.Login
	offer := j.Offer
	offer.ReviewerConfig.AppSlug, offer.ReviewerConfig.CheckName = t.source.AppSlug, t.source.CheckName
	view, err := github.ReadDispatch(ctx, client, offer, j.ConfirmationAfter, j.AccountBack, j.filter(defaults))
	if err != nil {
		return failure("could not verify GitHub evidence", errors.New("incomplete dispatch observation"))
	}
	j.remember(&view)
	// Cooldowns learned on the final read must survive competing reasons
	// to defer this particular PR, including an intervening head change.
	now := time.Now().UTC()
	until := now
	for _, r := range view.Reviews {
		if r.Reviewer == j.Reviewer && r.Result == "retry" && r.RetryAt != nil && r.RetryAt.After(until) {
			until = *r.RetryAt
		}
	}
	// A cooldown vetoes a new send, never adoption of an existing receipt.
	finish := func(r Result) (Result, error) {
		if until.After(now) {
			r.ReviewerUntil = until
		}
		return r, nil
	}
	if j.Actor != "" && !strings.EqualFold(j.Actor, view.Viewer) {
		return finish(blocked("gateway actor changed"))
	}
	if result := t.reconcile(j, view.Comments); result.Status != "" {
		return finish(result)
	}
	if result := j.eligible(view, now); result.Status != "" {
		return finish(result)
	}
	if j.RetryOf != nil && !j.originalVerified(view, now) {
		return finish(blocked("could not verify the original review request"))
	}
	if result := t.prior(j, view); result.Status != "" {
		return finish(result)
	}
	if until.After(now) {
		return finish(Result{Status: Blocked, RetryAt: &until, Reason: "reviewer cooldown"})
	}
	if result := j.authorize(view, defaults, now); result.Status != "" {
		return result, nil
	}
	if j.RetryOf != nil {
		id, err := Acknowledged(ctx, client, j.Repo, t.source.Login, j.RetryOf.Outcome.CommentID)
		if err != nil {
			return blocked("could not verify reviewer acknowledgement"), err
		}
		if id != 0 {
			return blocked("reviewer acknowledged the original command"), nil
		}
	}
	if err := revalidate(); err != nil {
		return blocked("reservation no longer eligible"), err
	}
	if err := ctx.Err(); err != nil {
		return blocked("dispatch canceled"), err
	}
	c, err := client.PostIssueCommentOnce(ctx, j.Repo, j.PR, t.body)
	if refusal, ok := err.(*gh.CommentRefusal); ok && refusal.Valid() && c == (gh.IssueComment{}) {
		result := blocked(refusal.Error())
		if !refusal.RetryAt.IsZero() {
			result.RetryAt, result.GatewayThrottle = &refusal.RetryAt, true
		} else if refusal.Status == http.StatusUnauthorized || refusal.Status == http.StatusForbidden {
			// A token or permission may change without a new PR snapshot.
			// Let the writer journal its ordinary transient-error delay.
			return result, refusal
		}
		return result, nil
	}
	if err != nil || c.ID < 1 || c.Body != t.body || !strings.EqualFold(c.User.Login, view.Viewer) ||
		!j.fresh(c.CreatedAt) || c.CreatedAt.After(time.Now()) || j.Spent != nil && j.Spent(c.ID) {
		return Result{Status: Uncertain, Reason: "could not confirm comment creation, reconcile the receipt"}, errors.New("unconfirmed reviewer command")
	}
	return receipt(Posted, c), nil
}
