// Package shadow compares two saved observations. A completed v2 round is
// review bookkeeping, not evidence of clean findings or the merge gate.
package shadow

import (
	"cmp"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

// Snapshot reads the comparison fields from crq-v3 status.
type Snapshot struct {
	Now            time.Time      `json:"now"`
	Sequence       uint64         `json:"sequence"`
	PolicyRevision uint64         `json:"policy_revision"`
	Jobs           []v3.Decision  `json:"jobs"`
	Policy         v3.Policy      `json:"policy"`
	Intake         *intake.Status `json:"intake"`
}

// Keep the record suitable for repeated collection. In particular, omit
// finding text, titles, operator notes, credentials and lease identities.
type Report struct {
	At             time.Time           `json:"at"`
	Repo           string              `json:"repo,omitempty"`
	V2Revision     int64               `json:"v2_revision"`
	V2Written      *time.Time          `json:"v2_written,omitempty"`
	V3Sequence     uint64              `json:"v3_sequence"`
	PolicyRevision uint64              `json:"policy_revision"`
	Coverage       Coverage            `json:"coverage"`
	V2Phases       map[state.Phase]int `json:"v2_phases"`
	V2Work         map[string]int      `json:"v2_work"`
	SlotHeld       bool                `json:"v2_slot_held"`
	Counts         map[string]int      `json:"counts"`
	Rows           []Row               `json:"rows"`
	Alerts         []Alert             `json:"alerts"`
}

type Coverage struct {
	Repositories int  `json:"repositories"`
	Open         int  `json:"open"`
	Observed     int  `json:"observed"`
	Unobserved   int  `json:"unobserved"`
	Unverified   int  `json:"unverified"`
	ReadFailures int  `json:"read_failures"`
	Incomplete   int  `json:"incomplete"`
	Blocked      bool `json:"blocked"`
	V2Newer      bool `json:"v2_newer,omitempty"`
}

type Row struct {
	Key        string      `json:"key"`
	V2Phase    state.Phase `json:"v2_phase,omitempty"`
	V2Head     string      `json:"v2_head,omitempty"`
	V2Work     []string    `json:"v2_work,omitempty"`
	V3Head     string      `json:"v3_head,omitempty"`
	HeadMatch  string      `json:"head_match,omitempty"`
	ReadFailed bool        `json:"read_failed,omitempty"`
	Excluded   bool        `json:"excluded,omitempty"`
	Action     string      `json:"action,omitempty"`
	Merge      string      `json:"merge,omitempty"`
	Findings   int         `json:"findings"`
	Reviewers  []Reviewer  `json:"reviewers,omitempty"`
	Comparison string      `json:"comparison"`
}

type Reviewer struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Once     bool   `json:"once,omitempty"`
	Stage    int    `json:"stage,omitempty"`
	V2       string `json:"v2"`
	V3       string `json:"v3"`
}

type Alert struct {
	Key      string `json:"key"`
	Code     string `json:"code"`
	Reviewer string `json:"reviewer,omitempty"`
}

// Compare uses only the recorded sample time, even when inspecting expired
// leases. Missing observations and different heads are never agreements.
func Compare(old *state.State, now Snapshot, repo string) (Report, error) {
	if old == nil || old.Version != state.SchemaVersion || old.Rev < 0 || old.Rounds == nil {
		return Report{}, errors.New("expected a v2 schema 7 state export")
	}
	if now.Now.IsZero() || now.Jobs == nil || now.Policy.Reviewers == nil || now.Policy.Validate() != nil {
		return Report{}, errors.New("expected a v3 status snapshot with a valid policy")
	}
	if repo != "" && !v3.ValidRepo(repo) {
		return Report{}, errors.New("invalid repository filter")
	}
	inScope := func(name string) bool { return repo == "" || repo == name }
	r := Report{
		At: now.Now, Repo: repo, V2Revision: old.Rev, V2Written: old.UpdatedAt,
		V3Sequence: now.Sequence, PolicyRevision: now.PolicyRevision,
		V2Phases: map[state.Phase]int{}, V2Work: map[string]int{},
		Counts: map[string]int{}, Rows: []Row{}, Alerts: []Alert{},
	}
	jobs := map[string]v3.Decision{}
	open := map[string]int{}
	var failures map[string]string
	if now.Intake != nil {
		failures = now.Intake.ReadFailures
	}
	for _, d := range now.Jobs {
		p := d.Pull
		if !inScope(p.Repo) {
			continue
		}
		_, duplicate := jobs[p.Key()]
		if duplicate || d.Sequence != now.Sequence || d.PolicyRevision != now.PolicyRevision || !validDecision(d, now.Policy) {
			return Report{}, errors.New("invalid, duplicate or inconsistent v3 decision")
		}
		jobs[p.Key()] = d
		if d.Unverified {
			r.Coverage.Unverified++
		}
		if !p.Closed {
			open[p.Repo]++
			if _, failed := failures[p.Key()]; !d.Unverified && !failed {
				r.Coverage.Observed++
			}
		}
	}
	c := &r.Coverage
	c.V2Newer = r.V2Written != nil && r.V2Written.After(r.At)
	if s := now.Intake; s != nil {
		c.Blocked = s.BlockedBy != "" || s.BlockedUntil.After(now.Now)
		for name, scan := range s.Repositories {
			if !inScope(name) {
				continue
			}
			if !v3.ValidRepo(name) || scan.Open < 0 {
				return Report{}, errors.New("invalid intake coverage")
			}
			c.Repositories++
			c.Open += scan.Open
			c.Unobserved += max(0, scan.Open-open[name])
			if scan.Issue != "" || scan.CompleteAt.IsZero() || scan.CompleteAt.Before(scan.ScannedAt) || open[name] > scan.Open {
				c.Incomplete++
			}
			delete(open, name)
		}
		// A job may survive a writer restart that dropped its watch.
		c.Incomplete += len(open)
		for key := range s.ReadFailures {
			name, _, _ := strings.Cut(key, "#")
			if inScope(name) {
				c.ReadFailures++
				if _, ok := jobs[key]; !ok {
					jobs[key] = v3.Decision{}
				}
			}
		}
	}

	// A live v2 owner may survive a push and archive eviction. Keep these
	// records visible even while discovery has not found the PR.
	work := map[string][]string{}
	add := func(key, kind string) {
		name, _, _ := strings.Cut(key, "#")
		if !inScope(name) {
			return
		}
		if !slices.Contains(work[key], kind) {
			work[key] = append(work[key], kind)
			r.V2Work[kind]++
		}
		if _, ok := jobs[key]; !ok {
			jobs[key] = v3.Decision{}
		}
	}
	for key, round := range old.Rounds {
		if key != state.Key(round.Repo, round.PR) || !v3.ValidRepo(strings.ToLower(round.Repo)) || round.PR < 1 || round.Head != "" && !id.MatchString(round.Head) ||
			!round.Active() && round.Phase != state.PhaseAbandoned && round.Phase != state.PhaseExpired && round.Phase != state.PhaseCompleted {
			return Report{}, errors.New("invalid v2 round")
		}
		if inScope(strings.ToLower(round.Repo)) {
			r.V2Phases[round.Phase]++
		}
		if round.Active() {
			add(key, "review")
		}
		if round.DispatchHeld(now.Now) {
			add(key, "autofix")
		}
	}
	for _, round := range old.Archive {
		if round.DispatchHeld(now.Now) {
			add(state.Key(round.Repo, round.PR), "autofix")
		}
	}
	for key, claim := range old.Dispatches {
		if claim.Live(now.Now) {
			add(key, "autofix")
		}
	}
	for key, claim := range old.WorkClaims {
		if claim.Live(now.Now) {
			add(key, "interactive")
		}
	}
	r.SlotHeld = old.SlotHeld(now.Now)
	if old.FireSlot != nil && r.SlotHeld {
		add(old.FireSlot.Key, "fire_slot")
	}
	for key := range old.Holds {
		add(key, "hold")
	}

	for _, key := range slices.Sorted(maps.Keys(jobs)) {
		name, number, _ := strings.Cut(key, "#")
		pr, err := strconv.Atoi(number)
		if !v3.ValidRepo(name) || err != nil || pr < 1 || state.Key(name, pr) != key {
			return Report{}, errors.New("invalid v2 job key")
		}
		round := old.Rounds[key]
		d := jobs[key]
		row := Row{
			Key: key, V2Phase: round.Phase, V2Head: round.Head, V2Work: work[key],
			V3Head: d.Pull.Head, Action: d.Action, Merge: d.Pull.Merge, Findings: len(d.Findings),
			Excluded: d.Pull.SkipReason != "",
		}
		_, row.ReadFailed = failures[key]
		switch {
		case d.Unverified:
			row.Comparison = "unverified"
		case row.ReadFailed:
			row.Comparison = "read_failed"
		case c.V2Newer:
			// A later export may have overwritten the round for this head.
			row.Comparison = "v2_newer"
		case d.Pull.Head == "":
			row.Comparison = "v2_only"
		default:
			row.Comparison = r.compareJob(&row, old, round, d, now.Policy)
		}
		r.Rows = append(r.Rows, row)
		r.Counts[row.Comparison]++
	}
	return r, nil
}

var id = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,79}$`)

func validDecision(d v3.Decision, policy v3.Policy) bool {
	p := d.Pull
	if !v3.ValidRepo(p.Repo) || p.PR < 1 || !id.MatchString(p.Head) {
		return false
	}
	switch d.Action {
	case "done", "closed", "fix", "blocked", "wait", "advance", "review":
	default:
		return false
	}
	switch p.Merge {
	case "", "ready", "fix", "blocked", "wait":
	default:
		return false
	}
	seen := map[string]bool{}
	for _, status := range d.Reviewers {
		_, known := policy.Reviewers[status.Name]
		if !known || seen[status.Name] || !id.MatchString(status.Status) || status.Mode != "optional" && status.Mode != "required" {
			return false
		}
		seen[status.Name] = true
	}
	return true
}

func (r *Report) compareJob(row *Row, old *state.State, round state.Round, d v3.Decision, policy v3.Policy) string {
	alert := func(code, reviewer string) { r.Alerts = append(r.Alerts, Alert{row.Key, code, reviewer}) }
	row.HeadMatch = headMatch(round.Head, d.Pull.Head)
	same := row.HeadMatch == "exact" || row.HeadMatch == "prefix"
	held := slices.Contains(row.V2Work, "hold")
	owned := slices.Contains(row.V2Work, "interactive") || slices.Contains(row.V2Work, "autofix")
	if held && d.Hold == "" && !d.Pull.Closed {
		alert("v2_hold_missing", "")
	}
	if owned && (d.Work != nil && !d.Work.Acknowledged || d.Action == "fix" && d.AutofixBlocked == "") {
		alert("overlapping_fixes", "")
	}
	primary := login(cmp.Or(strings.TrimSpace(old.Fleet.Env["CRQ_BOT"]), dialect.CodeRabbitLogin))
	policyChanged := !d.Pull.Closed && changedRequirements(old, d, policy, primary, r.At, alert)
	required, answers, matched := 0, 0, 0
	confirmationMissing, waived := false, false
	for _, status := range d.Reviewers {
		name := login(policy.Reviewers[status.Name].Login)
		evidence := v2Evidence(old, round, same, d, name, primary, r.At)
		row.Reviewers = append(row.Reviewers, Reviewer{status.Name, status.Mode == "required", status.Once, status.Stage, evidence, status.Status})
		confirmed := evidence == "current" || status.Once && evidence == "pr_answer" && d.ConfirmationAfter.IsZero()
		if d.Action == "review" && status.Status == "ready" && (confirmed || evidence == "requested") {
			alert("possible_duplicate_request", status.Name)
		}
		if status.Mode != "required" {
			waived = waived || policy.TimeoutWaiver(d, status, r.At)
			continue
		}
		required++
		if answered(status, d, r.At) {
			answers++
			if same && round.ConfirmationAfter != nil && !status.ObservedAt.After(*round.ConfirmationAfter) {
				confirmationMissing = true
				alert("v2_confirmation_not_observed", status.Name)
			}
			if confirmed {
				matched++
			} else if d.Action == "done" && same {
				alert("done_without_v2_witness", status.Name)
			}
		} else if same && round.Phase == state.PhaseCompleted && !d.Pull.Closed && d.Pull.SkipReason == "" {
			if confirmed {
				alert("v2_witness_absent_in_v3", status.Name)
			} else {
				alert("v2_complete_missing_answer", status.Name)
			}
		}
	}
	if d.Action == "done" {
		if required == 0 && !waived || answers != required || d.Pull.Merge != "ready" || d.Pull.Closed || d.Pull.Draft || d.Pull.Behind || d.Pull.SkipReason != "" || d.Hold != "" || row.Findings != 0 {
			alert("inconsistent_done", "")
		}
		if !same {
			alert("done_without_matching_round", "")
		} else if round.Active() || owned || slices.Contains(row.V2Work, "fire_slot") {
			alert("done_during_v2_work", "")
		}
	}
	switch {
	case d.Pull.Closed:
		return "closed"
	case held || d.Hold != "":
		return "held"
	case d.Pull.SkipReason != "":
		return "excluded"
	case round.Phase == "":
		return "v3_only"
	case row.HeadMatch == "unknown":
		return "unknown_head"
	case !same:
		return "different_heads"
	case d.Pull.Draft:
		return "draft"
	case waived:
		return "policy_difference"
	case required == 0:
		return "no_review_gate"
	case policyChanged:
		return "policy_difference"
	case confirmationMissing:
		return "v2_confirmation_pending"
	case round.Phase == state.PhaseCompleted:
		switch {
		case round.ReviewersChanged:
			return "v2_reviewers_changed"
		case answers < required:
			return "v3_missing_answers"
		case matched < required:
			return "v2_missing_evidence"
		case row.Findings > 0:
			return "open_findings"
		case d.Pull.Merge != "ready" || d.Pull.Behind:
			return "merge_gate"
		case d.Action != "done":
			return "v3_" + d.Action
		default:
			return "reviews_agree"
		}
	case answers == required:
		return "v3_answered_first"
	case round.Phase == state.PhaseExpired || round.Phase == state.PhaseAbandoned:
		return "v2_stopped"
	default:
		return "both_pending"
	}
}

func answered(status v3.ReviewerStatus, d v3.Decision, at time.Time) bool {
	if status.ObservedAt.IsZero() || status.ObservedAt.After(at) {
		return false
	}
	switch status.Status {
	case "clean", "findings":
		return status.AnsweredHead == d.Pull.Head && (status.Handoff != 0 || status.ObservedAt.After(d.ConfirmationAfter))
	case "answered_once":
		return status.Once && status.AnsweredHead != "" && status.AnsweredHead != d.Pull.Head && d.ConfirmationAfter.IsZero()
	}
	return false
}

func login(raw string) string {
	return dialect.NormalizeBotName(strings.ToLower(strings.TrimSpace(raw)))
}

// Compare explicit v2 gates only. Host-local defaults are absent from the
// export and cannot safely be reconstructed from a completed round.
func changedRequirements(old *state.State, d v3.Decision, policy v3.Policy, primary string, at time.Time, alert func(string, string)) bool {
	ov, _ := old.RepoOverride(d.Pull.Repo)
	required, known := old.Fleet.Required, old.Fleet.SetRequired
	if ov.SetRequired {
		required, known = ov.Required, true
	}
	gates := map[string]bool{}
	if known {
		for _, raw := range required {
			name := login(raw)
			if name != primary || !ov.PrimaryOff {
				gates[name] = true
			}
		}
	}
	changed := false
	for _, s := range d.Reviewers {
		name := login(policy.Reviewers[s.Name].Login)
		if name == primary && ov.PrimaryOff {
			alert("v2_primary_disabled", s.Name)
			changed = true
		}
		if s.Mode == "required" || policy.SummaryWaiver(d, s, at) || policy.TimeoutWaiver(d, s, at) {
			if known && !gates[name] {
				alert("additional_v3_requirement", s.Name)
				changed = true
			}
			delete(gates, name)
			if ov.SetOnce && s.Once != slices.ContainsFunc(ov.Once, func(raw string) bool { return login(raw) == name }) {
				alert("review_once_changed", s.Name)
				changed = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(gates)) {
		reviewer := ""
		for id, cfg := range policy.Reviewers {
			if login(cfg.Login) == name {
				reviewer = id
				break
			}
		}
		alert("missing_v3_requirement", reviewer)
		changed = true
	}
	return changed
}

var sha = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// A v2 prefix supports a comparison only. It can never become a v3 verdict.
func headMatch(short, full string) string {
	switch {
	case short == "":
		return "unknown"
	case short == full:
		return "exact"
	case len(short) >= 7 && len(short) < len(full) && sha.MatchString(full) && dialect.SHAPrefixMatch(short, full):
		return "prefix"
	default:
		return "different"
	}
}

// Only a head-bound answer on the current round can certify a normal
// review. The durable PR-wide index also includes evicted, older answers.
func v2Evidence(old *state.State, round state.Round, same bool, d v3.Decision, name, primary string, at time.Time) string {
	if name == "" {
		return "worker_only"
	}
	p := d.Pull
	co := round.Co(name)
	available := func(t *time.Time) bool { return t != nil && !t.IsZero() && !t.After(at) }
	hasAnswer := func(r state.Round) bool {
		return available(r.Co(name).AnsweredAt) || login(r.PrimaryAnsweredBy) == name && available(r.PrimaryAnsweredAt)
	}
	if same {
		after := d.ConfirmationAfter
		if round.ConfirmationAfter != nil && round.ConfirmationAfter.After(after) {
			after = *round.ConfirmationAfter
		}
		fresh := func(t *time.Time) bool { return available(t) && t.After(after) }
		answered := login(round.PrimaryAnsweredBy) == name
		if answered && fresh(round.PrimaryAnsweredAt) || fresh(co.AnsweredAt) {
			return "current"
		}
		if fresh(co.CommandedAt) || fresh(co.ClaimedAt) || co.CommandID != 0 && co.CommandedAt == nil && after.IsZero() ||
			name == primary && round.CommandID != 0 && !round.CoOnly && (fresh(round.FiredAt) || round.FiredAt == nil && after.IsZero()) {
			return "requested"
		}
		for _, post := range round.PostedCommands {
			if login(post.Bot) == name && post.ID != 0 && !post.At.After(at) && (post.At.After(after) || after.IsZero()) {
				return "requested"
			}
		}
		if hasAnswer(round) {
			return "pre_confirmation"
		}
		if !co.ActivityCarried && fresh(co.SeenActiveAt) {
			return "activity"
		}
		if !after.IsZero() {
			return "no_fresh_answer"
		}
	}
	// ReviewerAnswered also accepts evidence recorded after this sample.
	prAnswer, activity := old.CoAnswers[p.Key()][name], old.CoActivity[p.Key()][name]
	if available(&prAnswer) || hasAnswer(round) || slices.ContainsFunc(old.Archive, func(r state.Round) bool {
		return state.Key(r.Repo, r.PR) == p.Key() && hasAnswer(r)
	}) {
		return "pr_answer"
	}
	if available(co.SeenActiveAt) || available(&activity) {
		return "pr_activity"
	}
	return "unknown"
}
