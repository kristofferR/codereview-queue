package github

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

// PreviewReport materializes the witnesses required by the single-attempt
// gateway. The writer reruns the plan and compares the selected digest before
// reserving it. Offline or previously serialized snapshots cannot be applied.
func PreviewReport(ctx context.Context, client ReportClient, live report.Snapshot, p report.Proposal) ([]report.Action, error) {
	if !live.Verified || live.Target != p.Target {
		return nil, errors.New("report requires a fresh GitHub snapshot for this head")
	}
	actions, err := commentActions(live, p)
	if err != nil {
		return nil, err
	}
	return appendChecks(ctx, client, live, p, actions)
}

func commentActions(live report.Snapshot, p report.Proposal) ([]report.Action, error) {
	if p.Action == report.Unavailable {
		if !live.Complete || live.Actor == "" || p.SummaryID != 0 || p.Body != "" || len(p.Cleanup) > 0 {
			return nil, errors.New("unexpected comments in a checks-only proposal")
		}
		return nil, nil
	}
	owned, err := live.OwnedSummary()
	if err != nil {
		return nil, err
	}
	if owned.ID != p.SummaryID {
		return nil, errors.New("summary changed since proposal")
	}
	actions := []report.Action{}
	base := report.Action{ReportGrant: v3.ReportGrant{Target: live.Target, Actor: live.Actor, SummaryID: p.SummaryID}, Body: p.Body}
	switch p.Action {
	case report.Create, report.Update:
		base.Kind, base.PreviousBody, base.View = p.Action, owned.Body, p.View
		actions = append(actions, base)
	case report.Unchanged:
		if owned.ID == 0 || owned.Body != p.Body {
			return nil, errors.New("published summary does not match proposal")
		}
	default:
		return nil, errors.New("unknown summary proposal")
	}
	if len(p.Cleanup) > 0 {
		if p.Action != report.Unchanged {
			return nil, errors.New("cleanup requires a published archive")
		}
		bots := map[int64]report.Comment{}
		for _, c := range live.Comments {
			if c.Bot && !c.Owner && !c.Minimized {
				bots[c.ID] = c
			}
		}
		for _, clean := range p.Cleanup {
			c, ok := bots[clean.CommentID]
			if !ok || clean.Action != report.Minimize && clean.Action != report.Delete {
				return nil, errors.New("invalid cleanup target")
			}
			delete(bots, c.ID)
			a := base
			a.Kind, a.CommentID, a.BotLogin, a.BotBody = clean.Action, c.ID, c.Author, c.Body
			actions = append(actions, a)
		}
		slices.SortFunc(actions, func(a, b report.Action) int { return cmp.Compare(a.CommentID, b.CommentID) })
	}
	return actions, nil
}

func appendChecks(ctx context.Context, client ReportClient, live report.Snapshot, p report.Proposal, actions []report.Action) ([]report.Action, error) {
	// A check's node ID, a check run's numeric ID, an Actions job ID and
	// a workflow run ID are distinct. Never infer one from a check URL.
	start := len(actions)
	seen := map[string]bool{}
	for _, check := range p.RetryChecks {
		if check.AppSlug != "github-actions" || check.State != "fail" || check.ID == "" ||
			strings.TrimSpace(check.Name) == "" || strings.TrimSpace(check.Rule) == "" {
			continue
		}
		if seen[check.ID] {
			return nil, errors.New("duplicate rerun target")
		}
		seen[check.ID] = true
		job, run, err := client.ResolveReportCheck(ctx, p.Repo, p.Head, check.ID, check.Name)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// An unavailable or non-rerunnable job cannot vouch for a write,
		// but the other checks and the comment have independent witnesses.
		if err != nil || job.ID <= 0 || job.RunID != run.ID || job.RunAttempt != run.RunAttempt || job.HeadSHA != p.Head || job.Name != check.Name ||
			run.ID <= 0 || run.RunAttempt <= 0 || run.HeadSHA != p.Head || !strings.EqualFold(run.Repository.FullName, p.Repo) ||
			!failedAction(job.Status, job.Conclusion) || !failedAction(run.Status, run.Conclusion) {
			continue
		}
		actions = append(actions, report.Action{ReportGrant: v3.ReportGrant{
			Target: live.Target, Kind: report.Rerun, Actor: live.Actor, Rule: check.Rule, CheckID: check.ID, CheckName: check.Name,
			JobID: job.ID, RunID: run.ID, Attempt: run.RunAttempt,
		}})
	}
	slices.SortFunc(actions[start:], func(a, b report.Action) int {
		return cmp.Or(strings.Compare(a.CheckName, b.CheckName), strings.Compare(a.CheckID, b.CheckID))
	})
	for i, a := range actions {
		if !operation(a).Valid() {
			return nil, errors.New("invalid report operation")
		}
		actions[i] = a.Seal()
	}
	return actions, nil
}

func failedAction(status, conclusion string) bool {
	return status == "completed" && (conclusion == "failure" || conclusion == "timed_out")
}

func operation(a report.Action) gh.ReportOperation {
	return gh.ReportOperation{
		Action: a.Kind, Repo: a.Repo, PR: a.PR, Head: a.Head, Actor: a.Actor,
		SummaryID: a.SummaryID, SummaryBody: a.Body, PreviousBody: a.PreviousBody,
		CommentID: a.CommentID, BotLogin: a.BotLogin, BotBody: a.BotBody,
		CheckID: a.CheckID, CheckName: a.CheckName, JobID: a.JobID, RunID: a.RunID, Attempt: a.Attempt,
	}
}

// ApplyReport accepts a single reservation. Only a definitive refusal can
// free it for another write. No transport error triggers a retry here.
func ApplyReport(ctx context.Context, client ReportClient, a report.Action, authorize func() error) (report.Result, error) {
	blocked := func(reason string, err error) (report.Result, error) {
		return report.Result{Status: report.Blocked, Reason: reason}, err
	}
	op := operation(a)
	if authorize == nil || a != a.Seal() || !a.ValidReceipt() || !op.Valid() {
		return blocked("missing authorization or invalid report action", nil)
	}
	if err := client.CheckReportGateway(ctx); err != nil {
		return blocked("single-attempt report gateway unavailable", err)
	}
	if err := authorize(); err != nil {
		return blocked("report authorization expired", err)
	}
	if err := ctx.Err(); err != nil {
		return blocked("report canceled", err)
	}
	receipt, err := client.ApplyReportOnce(ctx, op)
	if refusal, ok := err.(*gh.CommentRefusal); ok && refusal.Valid() && receipt == (gh.ReportReceipt{}) {
		return blocked(refusal.Error(), nil)
	}
	if err != nil || !receipt.Matches(op) {
		return report.Result{Status: report.Uncertain, Reason: "report outcome unconfirmed, keep the reservation"}, err
	}
	return report.Result{Status: report.Confirmed, SummaryID: receipt.SummaryID, CommentID: receipt.CommentID,
		JobID: receipt.JobID, RunID: receipt.RunID, Attempt: receipt.Attempt}, nil
}

// ConfirmReport is read-only. An effect that a complete read does not show is
// absent. That alone proves nothing, since the write may still be under way.
func ConfirmReport(ctx context.Context, client ReportClient, a report.Action) (report.Result, error) {
	unknown := report.Result{Status: report.Uncertain, Reason: "report outcome unconfirmed, keep the reservation"}
	if !a.ValidReceipt() || a != a.Receipt() && a != a.Seal() {
		return unknown, errors.New("invalid report receipt")
	}
	if a.Kind == report.Rerun {
		run, err := client.GetActionsRun(ctx, a.Repo, a.RunID)
		if err != nil || run.ID != a.RunID || run.HeadSHA != a.Head || !strings.EqualFold(run.Repository.FullName, a.Repo) ||
			run.RunAttempt <= a.Attempt {
			return unknown, err
		}
		// A sibling can advance the workflow while we are offline. Only
		// the immediate successor can witness this particular rerun.
		job, err := client.FindAttemptJob(ctx, a.Repo, a.Head, a.RunID, a.Attempt+1, a.CheckName)
		if err != nil || job.ID <= 0 || job.ID == a.JobID || job.RunID != a.RunID || job.HeadSHA != a.Head ||
			job.RunAttempt != a.Attempt+1 || job.Name != a.CheckName {
			return unknown, err
		}
		// A receipt always names the failed job that was authorized.
		return report.Result{Status: report.Confirmed, JobID: a.JobID, RunID: a.RunID, Attempt: a.Attempt}, nil
	}
	live, err := readReport(ctx, client, a.Target, true)
	if err != nil || !strings.EqualFold(live.Actor, a.Actor) {
		return unknown, err
	}
	// From here on the read is complete. What it does not show has not
	// happened, or somebody has changed it since.
	absent := report.Result{Status: report.Absent, Reason: unknown.Reason}
	live.SummaryID = a.SummaryID
	owned, err := live.OwnedSummary()
	if err != nil || !owned.Owner || report.BodyDigest(owned.Body) != a.BodyDigest {
		return absent, err
	}
	if a.Kind == report.Minimize || a.Kind == report.Delete {
		i := slices.IndexFunc(live.Comments, func(c report.Comment) bool { return c.ID == a.CommentID })
		if a.Kind == report.Delete {
			if i >= 0 {
				return absent, nil
			}
		} else if i < 0 || !live.Comments[i].Bot || !live.Comments[i].Minimized ||
			!strings.EqualFold(live.Comments[i].Author, a.BotLogin) || report.BodyDigest(live.Comments[i].Body) != a.BotDigest {
			return absent, nil
		}
	}
	return report.Result{Status: report.Confirmed, SummaryID: owned.ID, CommentID: a.CommentID}, nil
}
