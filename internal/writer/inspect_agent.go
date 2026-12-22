package writer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/agent"
)

// Inspection is the writer's decision, independent of checkout ownership.
// Keep private evidence, submission receipts and T3 identifiers out of it.
type agentInspection struct {
	v3.Target
	v3.Advice
	Branch            string              `json:"branch,omitempty"`
	Formerly          []string            `json:"formerly,omitempty"`
	Enabled           bool                `json:"enabled"`
	Action            string              `json:"action"`
	Reason            string              `json:"reason"`
	CheckedAt         time.Time           `json:"checked_at"`
	Unverified        bool                `json:"unverified"`
	Merge             string              `json:"merge"`
	MergeReason       string              `json:"merge_reason,omitempty"`
	Behind            bool                `json:"behind,omitempty"`
	RecordedBase      string              `json:"recorded_base,omitempty"`
	RestackOnto       *v3.Target          `json:"restack_onto,omitempty"`
	OpenFindings      int                 `json:"open_findings"`
	PendingChecks     int                 `json:"pending_checks"`
	FailedChecks      int                 `json:"failed_checks"`
	Sequence          uint64              `json:"sequence"`
	PolicyRevision    uint64              `json:"policy_revision"`
	MatchedRules      []string            `json:"matched_rules"`
	Disabled          map[string]string   `json:"disabled,omitempty"`
	Deadline          *time.Time          `json:"deadline,omitempty"`
	DeadlineRule      string              `json:"deadline_rule,omitempty"`
	ConfirmationAfter time.Time           `json:"confirmation_after,omitzero"`
	OnePass           bool                `json:"one_pass"`
	OnePassRule       string              `json:"one_pass_rule,omitempty"`
	Reviewers         []v3.ReviewerStatus `json:"reviewers"`
	Pending           []string            `json:"pending"`
	PendingReviews    []v3.Request        `json:"pending_reviews,omitempty"`
	Work              *inspectionWork     `json:"work,omitempty"`
	AutofixBlocked    string              `json:"autofix_blocked,omitempty"`
	RecheckAt         *time.Time          `json:"recheck_at,omitempty"`
}

type inspectionWork struct {
	Head       string    `json:"head"`
	Runner     string    `json:"runner"`
	Phase      string    `json:"phase"`
	Next       string    `json:"next"`
	LeaseUntil time.Time `json:"lease_until,omitzero"`
	Expired    bool      `json:"expired,omitempty"`
}

func (c *control) inspectAgentView(s *v3.State, now time.Time, repo string, pr int) (agentInspection, error) {
	d, err := s.Why(repo, pr, now)
	if err != nil {
		return agentInspection{}, err
	}
	c.dispatchStatus(&d)
	p := d.Pull
	v := agentInspection{
		Advice: v3.Advice{AdvisoryLabels: d.AdvisoryLabels, DecisionPacket: d.DecisionPacket},
		Target: p.Target, Branch: p.Branch, Formerly: s.FormerRepos(repo), Enabled: c.agentEnabled(repo), Action: d.Action, Reason: d.Reason,
		CheckedAt: d.PullUpdatedAt, Unverified: d.Unverified, Merge: p.Merge,
		Behind: p.Behind, OpenFindings: len(d.Findings), Sequence: d.Sequence, PolicyRevision: d.PolicyRevision,
		RecordedBase: p.RecordedBase, RestackOnto: d.RestackOnto,
		MatchedRules: d.MatchedRules, Disabled: d.Disabled, Deadline: d.Deadline, DeadlineRule: d.DeadlineRule,
		ConfirmationAfter: d.ConfirmationAfter, OnePass: d.OnePass, Reviewers: d.Reviewers, Pending: []string{},
		AutofixBlocked: d.AutofixBlocked, RecheckAt: d.RecheckAt,
	}
	for _, rule := range s.Policy.Rules {
		if rule.OnePass != nil && slices.Contains(d.MatchedRules, rule.ID) {
			v.OnePassRule = rule.ID
		}
	}
	for i, reviewer := range v.Reviewers {
		v.Reviewers[i].Notice, v.Reviewers[i].Handoff = nil, 0
		if reviewer.Status == "observing" || reviewer.Status == "cooldown" {
			// A blocked delivery can include raw gateway diagnostics.
			v.Reviewers[i].Reason = "waiting for review activity"
			if !reviewer.RetryAfter.IsZero() {
				v.Reviewers[i].Reason = "waiting for the retry window"
			}
		}
		if reviewer.Mode == "required" && reviewer.AnsweredHead == "" {
			v.Pending = append(v.Pending, reviewer.Name)
		}
	}
	for _, review := range s.PendingReviews() {
		if review.Repo == repo && review.PR == pr {
			v.PendingReviews = append(v.PendingReviews, review.Request)
		}
	}
	for _, check := range p.Checks {
		switch check.State {
		case "pending":
			v.PendingChecks++
		case "fail":
			v.FailedChecks++
		}
	}
	// Merge and hold explanations in the full decision can quote thread
	// URLs, check names, author names or an operator's private notes.
	open := 0
	for _, resolved := range p.Threads {
		if !resolved {
			open++
		}
	}
	switch {
	case p.ReviewBlocked || p.Merge == "blocked":
		v.MergeReason = "blocked by review or branch protection"
		if open > 0 {
			v.MergeReason += fmt.Sprintf(", unresolved review threads (%d)", open)
		}
	case open > 0:
		v.MergeReason = fmt.Sprintf("unresolved review threads (%d)", open)
	case p.Behind:
		v.MergeReason = "branch behind its base"
	case v.FailedChecks > 0:
		v.MergeReason = "failed checks"
	case v.PendingChecks > 0:
		v.MergeReason = "pending checks"
	case p.Merge != "ready":
		v.MergeReason = "merge readiness needs attention"
	}
	switch {
	case d.Hold != "" && d.Reason == "on hold: "+d.Hold:
		v.Reason = "on hold"
	case p.SkipReason != "" && d.Reason == p.SkipReason:
		v.Reason = "excluded by review policy"
	case p.Reason != "" && d.Reason == p.Reason:
		v.Reason = v.MergeReason
	}
	if w := d.Work; w != nil && !w.Acknowledged {
		v.Work = &inspectionWork{Head: w.Head, Runner: w.Runner, Phase: w.Phase, Next: w.Next, LeaseUntil: w.LeaseUntil, Expired: w.Expired}
	}
	v.clearClosedGates()
	return v, nil
}

// Retain the last observed merge state and real outstanding handoffs.
// A closed PR owes no further reviews or merge checks.
func (v *agentInspection) clearClosedGates() {
	if v.Action != "closed" {
		return
	}
	v.Pending = []string{}
	v.MergeReason = ""
	v.Deadline, v.RecheckAt = nil, nil
	for i := range v.Reviewers {
		r := &v.Reviewers[i]
		r.Deadline, r.DeadlineRule, r.NoDeadline, r.OnTimeout = nil, "", false, ""
		if r.AnsweredHead != "" || slices.Contains(v.PendingReviews, v3.Request{Target: v.Target, Reviewer: r.Name}) {
			continue
		}
		r.Status, r.Reason, r.Window = "closed", "", ""
		r.RetryAfter, r.InFlight = time.Time{}, false
	}
}

func inspectAgentCommand(ctx context.Context, link http.RoundTripper, cmd string, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "--agent" {
		return errors.New("expected --agent before the inspection target")
	}
	args = args[1:]
	line := cmd == "status" && len(args) > 0 && args[len(args)-1] == "--line"
	if line {
		args = args[:len(args)-1]
	}
	o, err := agent.Parse("feedback", args)
	if err != nil {
		return err
	}
	q := url.Values{}
	if o.PR == 0 {
		if cmd == "status" {
			return errors.New("routed status needs REPO PR")
		}
		local, err := agentLocal(ctx)
		if err != nil {
			return err
		}
		o.Repo = local.repo
		q.Set("branch", local.branch)
	} else {
		q.Set("pr", strconv.Itoa(o.PR))
	}
	if pinned := os.Getenv("CRQ_V3_ROUTE_REPO"); pinned != "" && pinned != o.Repo {
		return errors.New("agent target changed since writer selection, rerun crq")
	}
	q.Set("repo", o.Repo)
	v, err := agentRequest[agentInspection](ctx, link, "/api/agent/inspect?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if v.Repo != o.Repo && !slices.Contains(v.Formerly, o.Repo) || v.PR < 1 || o.PR != 0 && v.PR != o.PR || o.PR == 0 && v.Branch != q.Get("branch") ||
		v.Action == "" || v.CheckedAt.IsZero() {
		return errors.New("missing or mismatched v3 inspection, check the writer version and target")
	}
	v.clearClosedGates() // The client can be upgraded before the writer.
	if !line {
		return printJSON(out, v)
	}
	parts := []string{v.Key() + "@" + v.Head, v.Action, v.Reason}
	if v.Action != "closed" {
		parts = append(parts, "merge "+v.Merge)
	}
	if v.Unverified {
		parts = append(parts, "unverified")
	}
	if v.Action == "closed" && len(v.PendingReviews) != 0 {
		parts = append(parts, fmt.Sprintf("outstanding reviews %d", len(v.PendingReviews)))
	} else if len(v.Pending) != 0 {
		parts = append(parts, "pending "+strings.Join(v.Pending, ", "))
	}
	if v.Work != nil {
		parts = append(parts, v.Work.Runner+" "+v.Work.Phase)
	}
	parts = append(parts, "checked "+v.CheckedAt.UTC().Format(time.RFC3339Nano))
	text := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.Join(parts, " · "))
	_, err = fmt.Fprintln(out, strings.Join(strings.Fields(text), " "))
	return err
}
