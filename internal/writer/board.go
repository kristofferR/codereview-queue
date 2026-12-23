package writer

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

// What the dashboard's pages read. docs/v3-dashboard-api.md explains every
// field, and testdata/dashboard has an example of every answer.

type boardView struct {
	Now       time.Time      `json:"now"`
	Revision  uint64         `json:"revision"`
	Settings  uint64         `json:"settings_revision"`
	Host      string         `json:"host"`
	Counts    map[string]int `json:"counts"`
	Pulls     []pullRow      `json:"pulls"`
	Reviewers []reviewerRow  `json:"reviewers"`
	Agents    []agentRow     `json:"agents"`
	Notices   []notice       `json:"notices"`
}

type pullRow struct {
	Key    string    `json:"key"`
	Repo   string    `json:"repo"`
	PR     int       `json:"pr"`
	Title  string    `json:"title"`
	Author string    `json:"author"`
	URL    string    `json:"url"`
	Branch string    `json:"branch"`
	Base   string    `json:"base"`
	Head   string    `json:"head"`
	Size   *v3.Size  `json:"size,omitempty"`
	Opened time.Time `json:"opened,omitzero"`
	Closed bool      `json:"closed,omitempty"`
	Merged bool      `json:"merged,omitempty"`
	*v3.Turn
	Reading   bool            `json:"reading,omitempty"`
	Next      *nextStep       `json:"next,omitempty"`
	Priority  bool            `json:"priority,omitempty"`
	Hold      *holdRow        `json:"hold,omitempty"`
	Cancelled time.Time       `json:"cancelled,omitzero"` // the round of this commit
	Findings  int             `json:"findings"`
	Problems  []string        `json:"problems"`
	Agent     *agentClaim     `json:"agent,omitempty"`
	Reviewers []reviewerState `json:"reviewers"`
	Actions   []action        `json:"actions"`
}

type nextStep struct {
	Who  string    `json:"who"`
	What string    `json:"what"` // ask, answer, deadline, merge or claim_ends
	At   time.Time `json:"at"`
}

type holdRow struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since,omitzero"`
}

type agentClaim struct {
	Name    string    `json:"name,omitempty"`
	Machine string    `json:"machine,omitempty"`
	Runner  string    `json:"runner"`
	Receipt uint64    `json:"receipt"`
	Phase   string    `json:"phase"`
	Since   time.Time `json:"since,omitzero"`
	Seen    time.Time `json:"seen"`
	Until   time.Time `json:"until,omitzero"`
	Thread  string    `json:"thread,omitempty"`
	Log     bool      `json:"log,omitempty"` // see serveLog
}

type agentRow struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	agentClaim
}

// reviewerState is one reviewer on one pull request.
type reviewerState struct {
	Name       string           `json:"name"`
	Title      string           `json:"title"`
	Mode       string           `json:"mode"`
	State      string           `json:"state"`
	Since      time.Time        `json:"since,omitzero"`
	AsksAt     time.Time        `json:"asks_at,omitzero"`
	Expected   time.Time        `json:"expected,omitzero"`
	Overdue    bool             `json:"overdue,omitempty"`
	Deadline   *time.Time       `json:"deadline,omitempty"`
	LateAction v3.TimeoutAction `json:"late_action,omitempty"`
	Findings   int              `json:"findings"`
}

// reviewerRow is one reviewer as a whole.
type reviewerRow struct {
	Name    string      `json:"name"`
	Title   string      `json:"title"`
	State   string      `json:"state"` // ready, busy, limited or out
	Until   time.Time   `json:"until,omitzero"`
	Usual   *usual      `json:"usual,omitempty"`
	Slots   int         `json:"slots"`
	Busy    int         `json:"busy"`
	Waiting int         `json:"waiting"`
	Out     []outageRow `json:"accounts_out"`
}

type usual struct {
	Median  int `json:"median_seconds"`
	Slow    int `json:"slow_seconds"`
	Samples int `json:"samples"`
}

type outageRow struct {
	Owner    string    `json:"owner"`
	Since    time.Time `json:"since"`
	Reason   string    `json:"reason"`
	Evidence string    `json:"evidence,omitempty"`
	ByHand   bool      `json:"by_hand"`
}

type notice struct {
	Code     string    `json:"code"`
	Level    string    `json:"level"` // bad or warn
	Text     string    `json:"text"`
	Until    time.Time `json:"until,omitzero"`
	Repo     string    `json:"repo,omitempty"`
	Key      string    `json:"key,omitempty"`
	Reviewer string    `json:"reviewer,omitempty"`
}

// board is one moment of the queue, with what every row needs to know of the
// others.
type board struct {
	s     *v3.State
	now   time.Time
	all   []v3.Decision // open ones only, explained
	paces map[string]v3.Pace
	plan  map[string][]v3.Planned
	asks  map[v3.Request]v3.Planned

	refused map[string]refusal

	host      string
	fixerRuns func(repo string) bool
	allowed   *fixerStatus
	fleetRuns bool // the fixer that allowed is about
}

func (c *control) board(s *v3.State, now time.Time) *board {
	b := &board{s: s, now: now, paces: map[string]v3.Pace{}, refused: c.refusals(), host: c.host, fixerRuns: c.fixerRuns, allowed: c.fixerStatus()}
	b.fleetRuns = b.allowed.runs(c.dir)
	for _, d := range s.Decisions(now) {
		if !d.Pull.Closed {
			c.explainWith(s, &d, now, b.refused)
			b.all = append(b.all, d)
		}
	}
	slices.SortStableFunc(b.all, byTurn)
	b.plan, b.asks = s.Plan(now), map[v3.Request]v3.Planned{}
	for name, list := range b.plan {
		for i := range list {
			if _, refused := b.refused[name]; refused { // until it goes through
				list[i].Start, list[i].End = time.Time{}, time.Time{}
			}
			b.asks[list[i].Request] = list[i]
		}
	}
	return b
}

func (b *board) pace(name string) v3.Pace {
	p, ok := b.paces[name]
	if !ok {
		p = b.s.Pace(name)
		b.paces[name] = p
	}
	return p
}

func (c *control) boardRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/dashboard", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) { return c.boardView(s, now), nil })
	})
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) { return c.settingsView(s, now), nil })
	})
	mux.HandleFunc("GET /api/pr/{owner}/{name}/{pr}", func(w http.ResponseWriter, r *http.Request) {
		pr, _ := strconv.Atoi(r.PathValue("pr"))
		repo := strings.ToLower(r.PathValue("owner") + "/" + r.PathValue("name"))
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			return c.pullPage(s, v3.Key(s.CurrentRepo(repo), pr), now)
		})
	})
}

func (c *control) boardView(s *v3.State, now time.Time) boardView {
	b := c.board(s, now)
	view := boardView{Now: now, Revision: s.Seq, Settings: s.SettingsRevision(), Host: c.host, Counts: map[string]int{"open": len(b.all)},
		Pulls: []pullRow{}, Agents: []agentRow{}, Reviewers: b.reviewers(), Notices: c.notices(b)}
	for _, turn := range v3.Turns {
		view.Counts[turn] = 0
	}
	for _, d := range b.all {
		row := b.row(d)
		view.Counts[row.Turn.Turn]++
		view.Pulls = append(view.Pulls, row)
		if row.Agent != nil {
			view.Agents = append(view.Agents, agentRow{row.Key, row.Title, *row.Agent})
		}
	}
	return view
}

func (b *board) row(d v3.Decision) pullRow {
	p, j := d.Pull, b.s.Jobs[d.Pull.Key()]
	row := pullRow{
		Key: p.Key(), Repo: p.Repo, PR: p.PR, Title: p.Title, Author: p.Author, URL: fmt.Sprintf("https://github.com/%s/pull/%d", p.Repo, p.PR),
		Branch: p.Branch, Base: p.BaseBranch, Head: p.Head, Size: p.Size, Opened: p.Opened, Closed: p.Closed, Merged: p.Merged,
		Turn: d.Whose, Reading: j.Unverified, Priority: d.Priority != 0, Findings: len(d.Findings), Problems: problems(d), Agent: claimOf(d.Work),
		Reviewers: []reviewerState{},
	}
	row.Cancelled = d.CancelledAt
	if j.Hold != "" {
		row.Hold = &holdRow{Reason: j.Hold, Since: j.HeldAt()}
	}
	filed := map[string]map[string]bool{}
	open := map[string]bool{}
	for _, f := range d.Findings {
		open[f.ID] = true
	}
	for _, r := range j.History {
		for _, f := range r.Findings {
			if open[f.ID] {
				if filed[r.Reviewer] == nil {
					filed[r.Reviewer] = map[string]bool{}
				}
				filed[r.Reviewer][f.ID] = true
			}
		}
	}
	modes := map[string]string{} // as the rules say, also for one crq went on without
	for _, choice := range b.s.Policy.Choices(p, b.now) {
		modes[choice.Name] = choice.Mode
	}
	for _, r := range d.Reviewers {
		state := b.state(d, r)
		state.Mode, state.Findings = cmp.Or(modes[r.Name], r.Mode), len(filed[r.Name])
		row.Reviewers = append(row.Reviewers, state)
	}
	row.Next, row.Actions = b.next(row), b.actions(d, row)
	return row
}

// problems lists what else is wrong with a pull request that waits for
// something else.
func problems(d v3.Decision) []string {
	out := []string{}
	add := func(code string, there bool) {
		if there && (d.Whose == nil || d.Whose.Code != code) {
			out = append(out, code)
		}
	}
	add("findings", len(d.Findings) > 0)
	add("conflict", d.Pull.Conflict)
	add("check_failed", slices.ContainsFunc(d.Pull.Checks, func(c v3.Check) bool { return c.State == "fail" }))
	add("behind", d.Pull.Behind)
	return out
}

func claimOf(w *v3.WorkStatus) *agentClaim {
	if w == nil || w.Acknowledged {
		return nil
	}
	a := &agentClaim{Name: w.Agent, Machine: w.Machine, Runner: w.Runner, Receipt: w.Receipt, Phase: w.Phase,
		Since: w.Claimed, Seen: w.Updated, Until: w.LeaseUntil, Thread: w.ThreadID}
	if w.Runner != "manual" {
		a.Machine = w.Host
	}
	return a
}

func (b *board) state(d v3.Decision, r v3.ReviewerStatus) reviewerState {
	out := reviewerState{Name: r.Name, Title: v3.ReviewerTitle(r.Name)}
	req := v3.Request{Target: d.Pull.Target, Reviewer: r.Name}
	switch r.Status {
	case "clean", "findings":
		out.State, out.Since = r.Status, r.ObservedAt
	case "answered_once":
		out.State, out.Since = "answered_before", r.ObservedAt
	case "running":
		out.State, out.Since = "running", cmp.Or(r.ObservedAt, r.RequestedAt)
	case "requested":
		out.State, out.Since = "asked", r.RequestedAt
	case "timed_out":
		if out.State = "late"; r.Due(d.Deadline) != nil {
			out.Since = *r.Due(d.Deadline)
		}
	case "stalled":
		out.State, out.Since = "silent", r.RequestedAt
	case "unavailable", "waived":
		out.State, out.Since = "unavailable", r.ObservedAt
		if r.Account != nil {
			out.State, out.Since = "out", r.Account.Since
		}
	case "not_asked":
		out.State = "refused"
	case "budget", "skipped", "summary_only":
		out.State = r.Status
	case "ready", "cooldown", "capacity":
		p, planned := b.asks[req]
		out.AsksAt, out.Expected = p.Start, p.End
		switch {
		case !planned: // nobody asks while it is held, a draft or already done
			out.State = "idle"
		case r.Limited():
			out.State = "limited"
		default:
			out.State = "queued"
		}
	case "waiting":
		out.State = "queued"
	case "cancelled":
		out.State = "idle"
	default: // observing: crq cannot ask it, or has to look first
		if out.State = "idle"; r.Mode == "required" {
			out.State = "awaited"
		}
	}
	if out.State == "running" || out.State == "asked" {
		out.Expected, out.Overdue = b.s.Expected(req, b.pace(r.Name), b.now)
	}
	if r.Mode == "required" && r.AnsweredHead == "" && !d.Pull.Closed {
		if out.Deadline = r.Deadline; out.Deadline != nil { // one that waits for an earlier stage has none yet
			if out.LateAction = r.OnTimeout; out.LateAction == "" && r.MustAnswer {
				out.LateAction = v3.TimeoutHalt
			}
		}
	}
	return out
}

// next is the soonest thing that is known to happen by itself.
func (b *board) next(row pullRow) *nextStep {
	if row.Turn == nil {
		return nil
	}
	switch row.Turn.Turn {
	case v3.TurnAgent:
		if row.Agent != nil && !row.Agent.Until.IsZero() {
			return &nextStep{"agent", "claim_ends", row.Agent.Until}
		}
	case v3.TurnReviewer:
		var first *nextStep
		consider := func(who, what string, at time.Time) {
			if at.After(b.now) && (first == nil || at.Before(first.At)) {
				first = &nextStep{who, what, at}
			}
		}
		for _, r := range row.Reviewers {
			if r.Mode != "required" && row.Code != "reviewer_optional" {
				continue
			}
			if r.AsksAt.IsZero() {
				consider(r.Name, "answer", r.Expected)
			}
			consider(r.Name, "ask", r.AsksAt)
			if r.Deadline != nil {
				consider("crq", "deadline", *r.Deadline)
			}
		}
		if row.Code == "reviewer_optional" {
			_, latest := b.s.MergeNote(row.Key, b.now)
			consider("crq", "merge", latest)
		}
		return first
	case v3.TurnGitHub:
		if row.Code == "auto_merge" { // refused before, or at once
			_, at := b.s.MergeNote(row.Key, b.now)
			return &nextStep{"crq", "merge", cmp.Or(at, b.now)}
		}
	}
	return nil
}

// inUse has the reviewers that some rule asks.
func inUse(s *v3.State, now time.Time) map[string]bool {
	used := map[string]bool{}
	for _, rule := range s.Policy.Rules {
		if rule.Expires != nil && !now.Before(*rule.Expires) {
			continue
		}
		for name, sel := range rule.Reviewers {
			used[name] = used[name] || sel.Mode != "off"
		}
	}
	return used
}

// reviewers lists everyone a rule asks for.
func (b *board) reviewers() []reviewerRow {
	used := inUse(b.s, b.now)
	owners := []string{}
	for _, r := range b.s.Repos() {
		if owner, _, _ := strings.Cut(r.Repo, "/"); !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
	}
	out := []reviewerRow{}
	for _, name := range slices.Sorted(maps.Keys(b.s.Policy.Reviewers)) {
		if !used[name] {
			continue
		}
		cfg := b.s.Policy.Reviewers[name]
		row := reviewerRow{Name: name, Title: v3.ReviewerTitle(name), State: "ready", Usual: usualOf(b.pace(name)),
			Slots: cfg.Slots, Busy: b.s.Busy(name, b.now), Waiting: len(b.plan[name]), Out: outagesOf(b.s, name)}
		switch until := b.s.Until[name]; {
		case len(owners) > 0 && !slices.ContainsFunc(owners, func(owner string) bool {
			return !slices.ContainsFunc(row.Out, func(o outageRow) bool { return o.Owner == owner })
		}):
			row.State = "out"
		case until.After(b.now):
			row.State, row.Until = "limited", until
		case cfg.Slots > 0 && row.Busy >= cfg.Slots:
			row.State = "busy"
		}
		out = append(out, row)
	}
	return out
}

func usualOf(p v3.Pace) *usual {
	if p.Median == 0 {
		return nil
	}
	return &usual{Median: int(p.Median.Seconds()), Slow: int(p.Slow.Seconds()), Samples: p.Samples}
}

func outagesOf(s *v3.State, name string) []outageRow {
	out := []outageRow{}
	outages := s.Outages()
	for _, key := range slices.Sorted(maps.Keys(outages)) {
		if o := outages[key]; o.Reviewer == name {
			out = append(out, outageRow{Owner: o.Owner, Since: o.Since, Reason: o.Meaning(s.Policy.Reviewers[name].Login), Evidence: o.Evidence, ByHand: o.Manual})
		}
	}
	return out
}

// notices are what a person should know that no single row says.
func (c *control) notices(b *board) []notice {
	out, s, now := []notice{}, b.s, b.now
	if c.intake != nil {
		st := c.intake.Status()
		if st.BlockedUntil.After(now) {
			out = append(out, notice{Code: "github_paused", Level: "bad", Text: "GitHub is not read for now: " + cmp.Or(st.BlockedBy, "its allowance is used up") + ".", Until: st.BlockedUntil})
		}
		for _, repo := range slices.Sorted(maps.Keys(st.Repositories)) {
			if issue := st.Repositories[repo].Issue; issue != "" {
				out = append(out, notice{Code: "scan_failed", Level: "bad", Text: "crq cannot list the pull requests of " + repo + ": " + issue + ".", Repo: repo})
			}
		}
		for _, key := range slices.Sorted(maps.Keys(st.ReadFailures)) {
			out = append(out, notice{Code: "read_failed", Level: "warn", Text: "crq could not read " + key + ": " + st.ReadFailures[key] + ".", Key: key})
		}
	}
	used := inUse(s, now)
	for _, name := range slices.Sorted(maps.Keys(s.Policy.Reviewers)) {
		if !used[name] {
			continue
		}
		for _, o := range outagesOf(s, name) {
			out = append(out, notice{Code: "account_out", Level: "warn", Reviewer: name,
				Text: v3.ReviewerTitle(name) + " cannot review for " + o.Owner + ": " + o.Reason + "."})
		}
	}
	if f := c.fixer(s); len(f.Repositories) > 0 && !f.Running {
		out = append(out, notice{Code: "no_fixer", Level: "warn", Text: "No fixer runs on " + c.host + ", so nothing is fixed unattended."})
	}
	for _, name := range slices.Sorted(maps.Keys(b.refused)) {
		out = append(out, notice{Code: "reviewer_refused", Level: "bad", Reviewer: name, Text: "crq cannot ask " + v3.ReviewerTitle(name) + ". Run crq why on a pull request that waits for it."})
	}
	return out
}

type pullPage struct {
	Now         time.Time      `json:"now"`
	Revision    uint64         `json:"revision"`
	Pull        pullRow        `json:"pull"`
	Body        pullBody       `json:"body"`
	Summary     *changeSummary `json:"summary,omitempty"`
	Findings    []findingRow   `json:"findings"`
	Dismissed   []dismissal    `json:"dismissed"`
	Checks      []checkRow     `json:"checks"`
	Rounds      []roundRow     `json:"rounds"`
	RoundsLimit int            `json:"rounds_limit,omitempty"`
	Rules       []ruleRow      `json:"rules"`
	Fixes       []fixRow       `json:"fixes"`
	Log         []activityItem `json:"log"`
}

// fixRow is one unattended fix.
type fixRow struct {
	v3.Fix
	Log bool `json:"log,omitempty"`
}

type findingRow struct {
	report.Finding
	Actions []action `json:"actions"`
}

type pullBody struct {
	Labels    []string   `json:"labels"`
	Stack     string     `json:"stack,omitempty"`
	Merge     mergeState `json:"merge"`
	AutoMerge string     `json:"auto_merge,omitempty"`
}

type mergeState struct {
	State  string `json:"state,omitempty"` // ready, wait, fix or blocked
	Reason string `json:"reason,omitempty"`
}

type changeSummary struct {
	Before string   `json:"before,omitempty"`
	After  string   `json:"after,omitempty"`
	Points []string `json:"points,omitempty"`
	By     string   `json:"by"`
}

type dismissal struct {
	ID     string `json:"id"`
	Commit string `json:"commit"`
	Reason string `json:"reason"`
}

type checkRow struct {
	Name  string `json:"name"`
	App   string `json:"app,omitempty"`
	State string `json:"state"` // pass, skipped, neutral, pending or fail
	URL   string `json:"url,omitempty"`
}

type roundRow struct {
	Commit    string      `json:"commit"`
	Number    int         `json:"number"`
	Current   bool        `json:"current,omitempty"`
	Started   time.Time   `json:"started,omitzero"`
	Cancelled time.Time   `json:"cancelled,omitzero"`
	Reviews   []reviewRow `json:"reviews"`
}

type reviewRow struct {
	Reviewer string    `json:"reviewer"`
	Asked    time.Time `json:"asked,omitzero"`
	Started  time.Time `json:"started,omitzero"`
	Answered time.Time `json:"answered,omitzero"`
	State    string    `json:"state"`
	Findings int       `json:"findings"`
	URL      string    `json:"url,omitempty"`
}

type ruleRow struct {
	ID      string     `json:"id"`
	Scope   v3.Scope   `json:"scope"`
	Gives   []string   `json:"gives"`
	Expires *time.Time `json:"expires,omitempty"`
}

// pageLog is how much of what happened comes with the page itself.
const pageLog = 50

// verdicts are the states of a review that is part of the history.
var verdicts = map[string]string{"": "asked", "running": "running", "clean": "clean", "findings": "findings",
	"retry": "limited", "unavailable": "unavailable", "failed": "unavailable"}

func (c *control) pullPage(s *v3.State, key string, now time.Time) (*pullPage, error) {
	j := s.Jobs[key]
	if j == nil {
		return nil, errUnknown
	}
	d, err := s.Why(j.Pull.Repo, j.Pull.PR, now)
	if err != nil {
		return nil, err
	}
	b := &board{s: s, now: now, paces: map[string]v3.Pace{}}
	if !j.Pull.Closed { // its times depend on the whole queue
		b = c.board(s, now)
		c.explainWith(s, &d, now, b.refused)
	}
	p := d.Pull
	note, _ := s.MergeNote(key, now)
	page := &pullPage{Now: now, Revision: s.Seq, Pull: b.row(d), Findings: []findingRow{}, RoundsLimit: d.MaxReviewRounds,
		Body:      pullBody{Labels: append([]string{}, p.Labels...), Stack: p.Stack, Merge: mergeState{p.Merge, p.Reason}, AutoMerge: note},
		Dismissed: []dismissal{}, Checks: []checkRow{}, Rounds: []roundRow{}, Rules: []ruleRow{}, Fixes: []fixRow{}}
	for _, f := range j.Fixes() {
		f.Threads = nil // the findings of the page say more
		page.Fixes = append(page.Fixes, fixRow{f, c.hasLog(f.Receipt)})
	}
	if a := page.Pull.Agent; a != nil {
		a.Log = c.hasLog(a.Receipt)
	}
	for _, f := range report.Findings(d, j, s.Policy) {
		page.Findings = append(page.Findings, findingRow{f, findingActions(d, f)})
	}
	if t := j.Described(); t != nil {
		page.Summary = &changeSummary{Before: t.Before, After: t.After, Points: t.Points, By: t.Model}
	}
	for _, r := range d.Resolutions {
		page.Dismissed = append(page.Dismissed, dismissal{r.ID, r.Head, r.Reason})
	}
	for _, check := range p.Checks {
		page.Checks = append(page.Checks, checkRow{check.Name, check.AppSlug, check.Outcome(), report.CheckURL(p.Repo, check)})
	}
	rounds := s.Rounds(key)
	for i, r := range rounds {
		row := roundRow{Commit: r.Head, Number: len(rounds) - i, Current: r.Head == p.Head, Started: r.Started, Cancelled: r.Cancelled, Reviews: []reviewRow{}}
		for _, v := range r.Reviews {
			row.Reviews = append(row.Reviews, reviewRow{v.Reviewer, v.Asked, v.Began, v.Answered, verdicts[v.Result], v.Findings, report.Source(p.Target, v.URL)})
		}
		page.Rounds = append(page.Rounds, row)
	}
	for _, id := range d.MatchedRules {
		if i := slices.IndexFunc(s.Policy.Rules, func(r v3.Rule) bool { return r.ID == id }); i >= 0 {
			page.Rules = append(page.Rules, ruleRow{id, s.Policy.Rules[i].Scope, gives(s.Policy.Rules[i]), s.Policy.Rules[i].Expires})
		}
	}
	page.Log = activityOf(s, func(a v3.Activity) bool { return a.Key == key }, 0, pageLog).Items
	for i := range page.Log {
		page.Log[i].Key, page.Log[i].Title = "", "" // all are this one's
	}
	return page, nil
}

// plainly writes a duration the way people do.
func plainly(d time.Duration) string {
	var parts []string
	for _, unit := range []struct {
		name string
		size time.Duration
	}{{"day", 24 * time.Hour}, {"hour", time.Hour}, {"minute", time.Minute}, {"second", time.Second}} {
		if n := d / unit.size; n > 0 {
			d -= n * unit.size
			parts = append(parts, fmt.Sprintf("%d %s", n, unit.name))
			if n > 1 {
				parts[len(parts)-1] += "s"
			}
		}
	}
	return strings.Join(parts, " ")
}

// gives says in plain words what a rule contributes.
func gives(r v3.Rule) []string {
	out := []string{}
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	for _, name := range slices.Sorted(maps.Keys(r.Reviewers)) {
		sel, text := r.Reviewers[name], v3.ReviewerTitle(name)
		switch sel.Mode {
		case "off":
			text += " is not asked"
		default:
			text += " is " + sel.Mode
		}
		if sel.Stage > 0 {
			text += fmt.Sprintf(", at stage %d", sel.Stage)
		}
		if sel.Once {
			text += ", once per pull request"
		}
		if sel.IfOut == "block" {
			text += ", also while its account is out"
		}
		add("%s", text)
	}
	if r.Only {
		add("nobody else is asked")
	}
	if r.Deadline != nil {
		who, late := "", map[v3.TimeoutAction]string{v3.TimeoutSkip: ", then crq goes on without it", v3.TimeoutHalt: ", then a person has to decide"}[r.OnTimeout]
		if r.DeadlineFor != "" {
			who = " for " + v3.ReviewerTitle(r.DeadlineFor)
		}
		if *r.Deadline == 0 {
			add("no time limit%s", who)
		} else {
			add("%s to answer%s%s", plainly(time.Duration(*r.Deadline)), who, late)
		}
	}
	if r.MaxReviewRounds != nil {
		add("at most %d review rounds", *r.MaxReviewRounds)
	}
	if r.OnePass != nil && *r.OnePass {
		add("no second look after the last finding is settled")
	} else if r.OnePass != nil {
		add("a second look after the last finding is settled")
	}
	if r.BudgetCents != nil {
		add("at most $%.2f in reviews", float64(*r.BudgetCents)/100)
	}
	for _, check := range r.RetryChecks {
		add("suggests running %s again when it fails", check.Name)
	}
	for _, check := range r.SuggestChecks {
		add("suggests the check %s for some files", check.Name)
	}
	return out
}
