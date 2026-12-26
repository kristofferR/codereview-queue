package writer

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

type agentFinding struct {
	dialect.Finding
	Kind     string `json:"kind"`
	Reviewer string `json:"reviewer,omitempty"`
	Head     string `json:"head,omitempty"`
	CheckID  string `json:"check_id,omitempty"`
}

// A client can compare exact refs without parsing the human-readable reason.
// The target is valid only while the checkout and remote still match.
type agentPush struct {
	Remote       string `json:"remote"`
	Ref          string `json:"ref"`
	ExpectedHead string `json:"expected_head"`
	Commit       string `json:"commit"`
}

// Expose the v2 agent fields alongside the v3 decision. Include shared
// review bodies only once in fix_evidence, even for many findings.
type agentReport struct {
	agentView
	v3.Target
	Action    string         `json:"action,omitempty"`
	Push      *agentPush     `json:"push,omitempty"`
	Status    string         `json:"status"`
	Reason    string         `json:"reason"`
	Converged bool           `json:"converged"`
	CheckedAt time.Time      `json:"checked_at"`
	Findings  []agentFinding `json:"findings"`
	Pending   []string       `json:"pending,omitempty"`
	// Dismissed is how many findings on this commit somebody has ruled on.
	// The answer to a dismissal lists their IDs in its place.
	Dismissed       any             `json:"dismissed,omitempty"`
	ReviewedBy      map[string]bool `json:"reviewed_by"`
	LocalHead       string          `json:"local_head,omitempty"`
	LocalWork       bool            `json:"local_work"`
	LocalWorkReason string          `json:"local_work_reason,omitempty"`
	RecheckAfter    *time.Time      `json:"recheck_after,omitempty"`
	Hint            string          `json:"hint,omitempty"` // what to do differently next time
}

func (v agentView) feedback() agentReport {
	r := agentReport{agentView: v, Target: v.Pull.Target, Status: v.Action, Reason: v.Reason,
		Converged: v.Action == "done", CheckedAt: v.PullUpdatedAt, Findings: []agentFinding{}, ReviewedBy: make(map[string]bool)}
	ruled := 0
	for _, r := range v.Resolutions {
		if r.Head == v.Pull.Head {
			ruled++
		}
	}
	switch {
	case len(v.Dismissed) > 0:
		r.Dismissed = v.Dismissed
	case ruled > 0 && len(v.Already) == 0:
		r.Dismissed = ruled
	}
	for _, reviewer := range v.Reviewers {
		if reviewer.Mode != "required" {
			continue
		}
		answered := reviewer.AnsweredHead != ""
		r.ReviewedBy[cmp.Or(v.Logins[reviewer.Name], reviewer.Name)] = answered
		if !answered {
			r.Pending = append(r.Pending, reviewer.Name)
		}
	}
	by := make(map[v3.Finding]v3.Review)
	r.FixEvidence = nil
	for _, review := range v.FixEvidence {
		if len(review.Findings) > 1 {
			r.FixEvidence = append(r.FixEvidence, review)
		}
		for _, f := range review.Findings {
			by[f] = review
		}
	}
	for _, f := range v.Findings {
		review := by[f]
		bot := cmp.Or(v.Logins[review.Reviewer], review.Reviewer)
		body := f.Title
		if len(review.Findings) == 1 && review.Body != "" {
			body = review.Body
		}
		row := agentFinding{Reviewer: review.Reviewer, Head: f.Head, Kind: "finding", Finding: dialect.Finding{
			ID: f.ID, Bot: bot, Title: f.Title, Body: body, URL: f.URL, Path: f.Path, Line: f.Line, Commit: f.Head,
			Severity: dialect.SeverityFor(bot, body), Source: "worker", CreatedAt: review.Observed}}
		kind, value, _ := strings.Cut(f.ID, ":")
		id, _, _ := strings.Cut(value, ":")
		switch kind {
		case "thread", "thread-reply":
			if resolved, known := v.Pull.Threads["thread:"+id]; known {
				row.Kind, row.Source = kind, "review_comment"
				if !resolved && kind == "thread" {
					row.Source, row.ThreadID = "review_thread", id
				}
			}
		case "review", "comment":
			if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 {
				row.Kind = kind
				if kind == "review" {
					row.ReviewID, row.Source = n, "review_body"
				} else {
					row.CommentID, row.Source = n, "issue_comment"
				}
			}
		}
		r.Findings = append(r.Findings, row)
	}
	gate := func(kind, title, url, id string) {
		r.Findings = append(r.Findings, agentFinding{Kind: kind, Head: r.Head, CheckID: id, Finding: dialect.Finding{
			Bot: "ci", Severity: "major", Title: title, Body: title, Commit: r.Head, URL: url, Source: kind}})
	}
	for _, check := range v.Pull.Checks {
		if check.State == "fail" {
			gate("ci_check", "CI check failed: "+check.Name, check.URL, check.ID)
		}
	}
	if v.Pull.Behind && !v.Unverified {
		title := "Branch is behind its base"
		if onto := v.RestackOnto; onto != nil {
			title += ", restack onto " + onto.Key() + "@" + onto.Head
		}
		gate("branch_behind", title, "", "")
	}
	if v.Pull.Conflict || v.Pull.Merge == "fix" && v.Pull.Reason == "merge conflict" {
		gate("merge_conflict", "Merge conflict", "", "")
	}
	switch {
	case r.Converged:
		r.Status = "converged"
	case v.Unverified && v.Pull.Stack != "" && v.Action == "wait":
		r.Status = "waiting"
	case len(r.Findings) > 0:
		r.Status = "feedback"
	case v.Action == "wait" || v.Action == "review":
		r.Status = "waiting"
	default:
		r.Status = "held"
	}
	return r
}

func (v agentView) plan(local agentCheckout) agentReport {
	r := v.feedback()
	r.LocalHead, r.Action, r.Status = local.head, v.Action, v.Action
	switch {
	case local.dirty:
		r.LocalWork, r.LocalWorkReason = true, "uncommitted changes"
	case local.head != v.Pull.Head:
		r.LocalWork, r.LocalWorkReason = true, "unpublished commits"
	}
	switch {
	case !v.Enabled:
		r.Action, r.Reason = "blocked", "agent work disabled for this repository, use feedback to inspect the observation"
	case v.Work != nil && !v.Work.Acknowledged && v.Work.Host == local.host && v.Work.Runner == "manual" && v.Receipt == 0:
		r.Action, r.Reason = "blocked", "supply the manual --receipt for this checkout"
	case v.Action == "review" || v.Action == "wait":
		r.Action = "wait"
	case v.Action == "fix" && v.Receipt == 0:
		r.Action, r.Reason = "blocked", "a manual receipt is required to fix this head"
	case v.Action == "fix" && (v.Work == nil || !v.Work.CoversFindings || !r.LocalWork):
		r.Action = "fix"
	case v.Action == "done" && !r.LocalWork:
		r.Action = "done"
	case v.Action == "fix" || v.Action == "done":
		switch {
		case len(r.Pending) != 0 && v.CancelledAt.IsZero():
			r.Action, r.Reason = v.pendingAction()
		case v.Pull.Merge == "blocked" || v.Pull.ReviewBlocked || v.Pull.Behind:
			r.Action, r.Reason = "blocked", "resolve the merge blocker before pushing"
		case !v.Pull.MayBeFixed():
			r.Action, r.Reason = "hold", "wait for GitHub to confirm merge readiness"
		case local.dirty:
			r.Action, r.Reason = "fix", "verify and commit the local changes, then rerun next before pushing"
		case v.Receipt != 0 && (v.Work == nil || v.Work.Receipt != v.Receipt || v.Work.CancelRequested ||
			v.Work.Expired || v.Work.Commit != local.head || v.Work.Dirty):
			r.Action, r.Reason = "blocked", "the active manual receipt must confirm this clean commit before pushing"
		default:
			r.Action, r.Reason = "push", fmt.Sprintf("push only %s to origin branch %s without force if its head is still %s, then rerun next", local.head, v.Pull.Branch, v.Pull.Head)
			for _, check := range v.Pull.Checks {
				if check.State == "pending" {
					r.Action, r.Reason = "hold", "wait for pending CI"
				}
			}
		}
	default:
		r.Action = "blocked"
	}
	if r.Action == "wait" && r.LocalWork {
		r.Action = "hold"
	}
	if r.Action == "push" {
		r.Push = &agentPush{Remote: "origin", Ref: "refs/heads/" + v.Pull.Branch, ExpectedHead: v.Pull.Head, Commit: local.head}
	}
	if r.Action == "hold" || r.Action == "wait" {
		wake := v.Now.Add(v3.WorkLease / 2)
		if v.RecheckAt != nil && v.RecheckAt.Before(wake) {
			wake = *v.RecheckAt
		}
		if v.Receipt != 0 && v.Work != nil {
			if beat := agentHeartbeat(v.Work); beat.After(v.Now) && beat.Before(wake) {
				wake = beat
			}
		}
		r.RecheckAfter = &wake
	}
	r.Converged = r.Action == "done"
	return r
}

// A fix can take precedence over a missed review. Check the remaining
// publication gates only after the checkpoint covers the assignment.
func (v agentView) pendingAction() (string, string) {
	for _, reviewer := range v.Reviewers {
		if reviewer.Mode != "required" || reviewer.AnsweredHead != "" {
			continue
		}
		switch reviewer.Status {
		case "timed_out":
			return "blocked", "review deadline passed for " + reviewer.Name + ", inspect the policy and outstanding reviews"
		case "budget":
			return "blocked", "review budget prevents a request to " + reviewer.Name
		case "unavailable":
			if a := reviewer.Account; a != nil {
				return "blocked", reviewer.Name + " " + reviewer.Reason + ", restore it with " + a.Restore
			}
			return "blocked", "required reviewer " + reviewer.Name + " is unavailable"
		}
	}
	if r := v.ToStart(); r != nil && v.OnlyToStart {
		return "blocked", "before this can be pushed, somebody has to run " + r.Start + " where crq serve runs"
	}
	return "hold", "wait for all required reviews"
}
