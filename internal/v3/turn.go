package v3

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// An open pull request waits for exactly one party.
const (
	TurnYou      = "you"      // a person has to decide something
	TurnNobody   = "nobody"   // something to fix, and nobody is fixing it
	TurnAgent    = "agent"    // an agent has claimed it
	TurnReviewer = "reviewer" // a review it needs has not come in
	TurnGitHub   = "github"   // GitHub or crq is about to do the next step
	TurnParked   = "parked"   // nothing happens until it changes
)

// Turns is every party, in the order a person wants to see them.
var Turns = []string{TurnYou, TurnNobody, TurnAgent, TurnReviewer, TurnGitHub, TurnParked}

// Turn says whose move it is. Reason is one plain sentence without a clock
// time, because the reader may be in another time zone.
type Turn struct {
	Turn   string `json:"turn"`
	Code   string `json:"reason_code"`
	Reason string `json:"reason"`
	// Since is left out when the journal does not know.
	Since time.Time `json:"since,omitzero"`
	// WaitsFor is another pull request, as Key.
	WaitsFor string `json:"waits_for,omitempty"`
	// Reviewer is the one it waits for, if it is one.
	Reviewer string `json:"-"`
}

// ReviewerTitle is a reviewer's name for a person. Names in a policy are
// lowercase identifiers.
func ReviewerTitle(name string) string {
	switch name {
	case "":
		return "Reviewer"
	case "coderabbit":
		return "CodeRabbit"
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// Turn explains d, the current decision of one open pull request. The caller
// may have added what only a live writer knows.
func (s *State) Turn(d Decision, now time.Time) Turn {
	j, p := s.Jobs[d.Pull.Key()], d.Pull
	lost, sending := s.unconfirmed(func(c Command) bool { return c.Target == p.Target }, now)
	if j.Unverified && j.HasSnapshot() || sending {
		// It is only being read again, or asked about this very moment. What was
		// last seen stays true until then, or a restart would empty every group.
		seen := *j
		seen.Unverified = false
		plan := cmp.Or(d.FixPlan, s.fixPlan(j)) // d has what this machine allows
		j, d = &seen, refusedAgain(d, s.evaluate(&seen, now, s.occupied(now)))
		d.FixPlan = plan
	}
	github := func(code, reason string, since time.Time) Turn {
		return Turn{Turn: TurnGitHub, Code: code, Reason: reason, Since: since}
	}
	if j.mergedHead() { // nothing stops that any more
		return github("merging", map[string]string{
			"":            "crq asked GitHub to merge it and has no answer yet.",
			MergeAccepted: "GitHub is merging it.",
			MergeMerged:   "It is merged, and crq waits for GitHub to show that.",
		}[j.merge.Status], j.merge.ReservedAt)
	}
	if j.Hold != "" {
		return Turn{Turn: TurnYou, Code: "on_hold", Reason: "On hold: " + sentence(j.Hold), Since: j.heldAt}
	}
	if w := s.workOwner(p); w != nil && (w.Key() == p.Key() || d.Blame.Code != "round_cancelled") {
		t := s.workTurn(w, len(d.Findings), now)
		switch {
		case w.Key() == p.Key():
		case t.Turn == TurnAgent:
			t.Code, t.Reason, t.WaitsFor = "stack_fix", w.Who()+" works on "+w.Key()+", in the same stack.", w.Key()
		default: // that row is the one that needs somebody
			t.Turn, t.Code, t.Reason, t.WaitsFor = TurnParked, "stack_claim", "Waits for the claim on "+w.Key()+" to be settled, in the same stack.", w.Key()
		}
		return t
	}
	parked := func(code, reason string) Turn {
		return Turn{Turn: TurnParked, Code: code, Reason: reason, Since: j.gateSince}
	}
	switch {
	case p.Draft:
		return parked("draft", "It is a draft.")
	case p.SkipReason != "":
		return parked("excluded", "Not reviewed: "+sentence(p.SkipReason))
	case j.Unverified:
		return github("reading", "crq has not read it from GitHub yet.", time.Time{})
	}
	if d.Blame.Code == "round_cancelled" { // whatever the stack or a lost request does
		return s.personTurn(j, d)
	}
	if parent, stale := s.waitsBelow(p); parent != "" {
		t := parked("stack_parent", "Waits for "+parent+", which is below it in the stack.")
		t.WaitsFor, t.Since = parent, s.Jobs[parent].heldAt // nobody keeps when one fell behind
		if s.Jobs[parent].Hold == "" {
			t.Since = time.Time{}
		}
		return t
	} else if stale {
		return github("reading", "crq has to read its stack from GitHub again.", time.Time{})
	}
	settling := github("settling", "crq checks whether its last comment reached GitHub.", time.Time{})
	if lost && d.CancelledAt.IsZero() {
		return settling
	}
	switch d.Action {
	case "fix":
		return s.fixTurn(j, d)
	case "done":
		return s.readyTurn(j, d, now)
	case "advance", "blocked":
		return s.personTurn(j, d)
	}
	if r := d.ToStart(); r != nil { // the others may still be at it
		return s.culpritTurn(j, d, *r)
	}
	if t := s.reviewerTurn(j, d); t.Code != "" {
		// Until it knows, crq does not ask the same reviewer again, or anybody
		// when it cannot even say that the request was refused.
		blocks := func(c Command) bool { return c.Outcome == nil || c.Reviewer == t.Reviewer }
		if lost, _ := s.unconfirmed(blocks, now); lost && t.Code == "reviewer_queued" {
			return settling
		}
		return t
	}
	if since := s.untestedSince(p); !since.IsZero() {
		return github("checks_running", "Waits for the checks on GitHub. Nothing else tests this fix.", since)
	}
	if running := p.checks("pending"); len(running) > 0 {
		return github("checks_running", "Waits for "+names(running, 3)+" on GitHub.", j.gateSince)
	}
	if name, red := strings.CutPrefix(p.Reason, ReviewerRed); p.Merge == "wait" && red {
		return github("checks_running", "Waits for "+name+" to pass on GitHub, which is a reviewer's own check.", j.gateSince)
	}
	return github("merge_check", "GitHub works out whether it can be merged.", j.gateSince)
}

// unconfirmed reports a review request without a known result. Sending one
// takes a moment. After that its answer is lost, and crq has to look for the
// comment.
func (s *State) unconfirmed(about func(Command) bool, now time.Time) (lost, sending bool) {
	for id := range s.pending {
		if c, ok := s.commands[id]; ok && about(c) && c.Unconfirmed() {
			fresh := c.Outcome == nil && now.Before(c.ReservedAt.Add(time.Minute))
			lost, sending = lost || !fresh, sending || fresh
		}
	}
	return lost, sending && !lost
}

// refusedAgain repeats on next what a live writer said on d: which reviewers it
// could not ask.
func refusedAgain(d, next Decision) Decision {
	for _, r := range d.Reviewers {
		i := slices.IndexFunc(next.Reviewers, func(n ReviewerStatus) bool { return n.Name == r.Name })
		if i < 0 || r.Status != "not_asked" {
			continue
		}
		next.Reviewers[i] = r
		if d.Blame.Reviewer == r.Name && (next.Action == "review" || next.Action == "wait") {
			next.Action, next.Reason, next.Blame = d.Action, d.Reason, d.Blame
		}
	}
	return next
}

// waitsBelow names the layer that keeps this one waiting, or says that what
// crq knows of the stack does not fit together.
func (s *State) waitsBelow(p Pull) (parent string, stale bool) {
	parents, stale, held := s.stackParents(p)
	if !stale || held != "" {
		return held, stale
	}
	for _, t := range parents {
		j := s.Jobs[t.Key()]
		if j.Unverified || t.Head != p.BaseHead {
			return "", true
		}
		if p = j.Pull; p.Behind {
			parent = t.Key()
		}
	}
	return parent, true
}

func (p Pull) checks(state string) []string {
	var out []string
	for _, c := range p.Checks {
		if c.State == state {
			out = append(out, c.Name)
		}
	}
	return out
}

func (s *State) workTurn(w *Work, findings int, now time.Time) Turn {
	who := w.Who()
	// A finished worker still has to publish its commit and settle its claim.
	// It has no lease any more, so give it as long as it had.
	limit := cmp.Or(w.lease, PublishLease)
	switch {
	case w.Phase == "draining" && !w.CancelRequested:
		return Turn{Turn: TurnYou, Code: "agent_stuck", Reason: who + " is done, but a process still uses its checkout.", Since: w.Updated}
	case w.Phase == "recovery" && !w.CancelRequested:
		return Turn{Turn: TurnYou, Code: "agent_stuck", Reason: who + " failed. T3 may resume it, or you settle it there.", Since: w.Updated}
	case w.Phase == "question" && !w.expired(now) && !w.CancelRequested && !w.Pushed:
		return Turn{Turn: TurnYou, Code: "agent_question", Reason: who + " asked a question.", Since: w.Updated}
	case w.expired(now) && !w.publishing(now):
		return Turn{Turn: TurnNobody, Code: "agent_lost", Reason: who + " stopped reporting before it was done.", Since: w.LeaseEnd()}
	case w.CancelRequested && !w.terminal():
		return Turn{Turn: TurnYou, Code: "agent_stuck", Reason: "Somebody asked for " + who + " to stop. Check that it has.", Since: w.Updated}
	case w.Phase == "failed", w.Phase == "canceled", w.terminal() && !now.Before(w.Updated.Add(limit)) && !w.publishing(now):
		return Turn{Turn: TurnNobody, Code: "agent_lost", Reason: who + " stopped, and nobody has checked what it left behind.", Since: w.Updated}
	case w.Pushed:
		return Turn{Turn: TurnAgent, Code: "agent_finishing", Reason: who + " pushed its fix and has to finish.", Since: w.Claimed}
	case findings > 0:
		return Turn{Turn: TurnAgent, Code: "agent_fixing", Reason: fmt.Sprintf("%s is fixing %s.", who, count(findings, "finding")), Since: w.Claimed}
	}
	return Turn{Turn: TurnAgent, Code: "agent_fixing", Reason: who + " is working on it.", Since: w.Claimed}
}

// Who is the agent and its machine for a person, as the start of a sentence.
func (w Work) Who() string {
	who, machine := cmp.Or(w.Agent, "An agent"), w.Machine
	if w.Runner != "manual" { // its host is an ID of the checkout
		who, machine = "crq's fixer", w.Host
	}
	if machine != "" {
		who += " on " + machine
	}
	return who
}

func (s *State) fixTurn(j *Job, d Decision) Turn {
	p := d.Pull
	if d.FixPlan != nil {
		if why := d.FixPlan.GaveUp(); why != "" {
			return Turn{Turn: TurnYou, Code: "fix_gave_up", Reason: why, Since: d.FixPlan.last.Ended}
		}
	}
	t, failed := Turn{Turn: TurnNobody, Since: j.gateSince}, p.checks("fail")
	switch {
	case len(d.Findings) > 0:
		t.Code, t.Reason, t.Since = "findings", count(len(d.Findings), "open finding"), j.findingsSince(d.Findings)
		var from []string
		for _, r := range d.Reviewers {
			if r.Status == "findings" {
				from = append(from, ReviewerTitle(r.Name))
			}
		}
		if len(from) > 0 {
			t.Reason += " from " + names(from, 3)
		}
		t.Reason += "."
	case p.Conflict:
		t.Code, t.Reason = "conflict", "It conflicts with "+p.BaseBranch+"."
	case d.RestackOnto != nil:
		t.Code, t.Reason, t.WaitsFor = "behind", "It has to be rebuilt on "+d.RestackOnto.Key()+".", d.RestackOnto.Key()
	case p.Behind:
		t.Code, t.Reason = "behind", "It is behind "+p.BaseBranch+"."
	case len(failed) > 0:
		t.Code, t.Reason = "check_failed", names(failed, 3)+" failed."
	default: // an old record did not list its checks
		t.Code, t.Reason = "check_failed", sentence(p.Reason)
	}
	if w := j.Work; w != nil && w.Acknowledged {
		t.Since = latest(t.Since, w.Updated) // somebody was on it until then
	}
	return t
}

func (s *State) readyTurn(j *Job, d Decision, now time.Time) Turn {
	p := d.Pull
	var clean, settled, without []string
	since, policy := j.readySince, s.Policy.resolve(p, now)
	for _, r := range d.Reviewers {
		switch {
		case r.Status == "clean":
			clean = append(clean, ReviewerTitle(r.Name))
		case r.Status == "findings":
			settled = append(settled, ReviewerTitle(r.Name))
		case (r.Status == "skipped" || r.Status == "waived") && policy.reviewers[r.Name].Mode == "required":
			without = append(without, ReviewerTitle(r.Name))
		}
		if r.Mode == "required" && !since.IsZero() {
			since = latest(since, r.ObservedAt)
		}
		if due := r.Due(d.Deadline); r.Status == "skipped" && due != nil && !since.IsZero() {
			since = latest(since, *due)
		}
	}
	t := Turn{Turn: TurnYou, Code: "ready_to_merge", Reason: "Ready to merge.", Since: since}
	if len(clean) > 0 {
		t.Reason += " " + names(clean, 3) + " found nothing."
	}
	if len(settled) > 0 {
		t.Reason += " What " + names(settled, 3) + " found is settled."
	}
	if len(without) > 0 {
		t.Reason += " crq went on without " + names(without, 3) + "."
	}
	method := s.MergeMethod(p.Repo)
	if method == "" {
		return t
	}
	until, err := s.mayMerge(j, Merge{Target: p.Target, Base: p.BaseBranch, Method: method}, now)
	switch {
	case err == nil:
		t.Turn, t.Code, t.Reason = TurnGitHub, "auto_merge", "crq merges it in a moment."
	case until.IsZero():
		t.Reason += " crq leaves it to you: " + sentence(err.Error())
	case j.merge != nil && j.merge.Head == p.Head && until.Equal(j.merge.RetryAt):
		t.Turn, t.Code, t.Reason = TurnGitHub, "auto_merge", "GitHub refused the merge, and crq tries again."
	default:
		t.Turn, t.Code, t.Reason = TurnReviewer, "reviewer_optional", "Ready. crq merges it when the reviews that are under way are in, or after half an hour."
	}
	return t
}

func (s *State) personTurn(j *Job, d Decision) Turn {
	if i := slices.IndexFunc(d.Reviewers, func(r ReviewerStatus) bool { return r.Name == d.Blame.Reviewer }); i >= 0 {
		return s.culpritTurn(j, d, d.Reviewers[i])
	}
	if since := s.untestedSince(d.Pull); d.Pull.Merge != "blocked" && d.Blame.Code == "" && !since.IsZero() {
		return Turn{Turn: TurnYou, Code: "merge_blocked", Reason: "No check on GitHub ran for this fix, and nothing else tested it.", Since: since}
	}
	code, since := d.Blame.Code, time.Time{}
	if code == "" || code == "no_reviewer" {
		since = j.gateSince
	}
	if code == "round_cancelled" {
		since = d.CancelledAt
	}
	if code == "" {
		code = BlockedBy(d.Pull.Reason)
	}
	return Turn{Turn: TurnYou, Code: code, Since: since, Reason: map[string]string{
		"disputed_findings":    "The same findings were dismissed twice.",
		"no_reviewer":          "No required reviewer is set for it.",
		"round_cancelled":      "The review round of this commit was cancelled.",
		"reviewer_unavailable": "No required reviewer could review it.",
		"changes_requested":    "Somebody requested changes on GitHub.",
		"open_threads":         "Somebody's review thread on GitHub is still open.",
		"check_needs_approval": sentence(d.Pull.Reason),
		"merge_blocked":        "GitHub does not allow the merge yet. Look at its approvals and branch rules.",
	}[code]}
}

// BlockedBy sorts the reasons internal/v3/github gives for a blocked merge.
func BlockedBy(reason string) string {
	switch {
	case strings.HasSuffix(reason, " waits for someone to approve it"):
		return "check_needs_approval" // whatever the check is called
	case strings.HasPrefix(reason, "changes requested by "):
		return "changes_requested"
	case strings.Contains(reason, "unresolved review thread(s) from people"):
		return "open_threads"
	}
	return "merge_blocked"
}

func (s *State) culpritTurn(j *Job, d Decision, r ReviewerStatus) Turn {
	you := func(code, reason string, since time.Time) Turn {
		return Turn{Turn: TurnYou, Code: code, Reason: reason, Since: since}
	}
	name := ReviewerTitle(r.Name)
	switch r.Status {
	case "ready":
		t := you("reviewer_to_start", name+" is a model reviewer, "+r.byHand()+".", j.awaitedSince(r.Name))
		t.WaitsFor = r.After
		return t
	case "stalled":
		return you("reviewer_silent", name+" has not reacted to two requests.", r.RequestedAt)
	case "not_asked":
		return you("reviewer_refused", "crq cannot ask "+name+". Run crq why to see what stops it.", time.Time{}) // the error may hold a local path
	case "timed_out":
		var since time.Time
		if due := r.Due(d.Deadline); due != nil {
			since = *due
		}
		return you("reviewer_late", name+" did not answer within its limit.", since)
	case "budget":
		if d.roundLimit() && !j.Rounds[d.Pull.Head].reviewed {
			return you("review_limit", "It has used its "+count(d.MaxReviewRounds, "review round")+".", j.Rounds[d.Pull.Head].Started)
		}
		return you("review_limit", "Its budget does not allow "+name+".", j.Rounds[d.Pull.Head].Started)
	}
	if a := r.Account; a != nil {
		return you("reviewer_unavailable", name+" is required, and its account is out: "+sentence(a.Means), a.Since)
	}
	return you("reviewer_unavailable", name+" cannot review this commit.", r.ObservedAt)
}

// reviewerTurn names the required reviewer that is furthest from an answer.
// The others may well answer first, but the pull request waits for this one.
func (s *State) reviewerTurn(j *Job, d Decision) Turn {
	order := []string{"", "waiting", "running", "requested", "ready", "capacity", "cooldown", "observing", "not_asked"}
	var last ReviewerStatus
	for _, r := range d.Reviewers {
		if r.Mode != "required" || !slices.Contains(order, r.Status) || last.Name != "" && r.Stage > last.Stage {
			continue
		}
		if slices.Index(order, r.Status) > slices.Index(order, last.Status) {
			last = r
		}
	}
	if last.Name == "" {
		return Turn{}
	}
	t := Turn{Turn: TurnReviewer, Reviewer: last.Name, Since: j.awaitedSince(last.Name)}
	name := ReviewerTitle(last.Name)
	switch last.Status {
	case "running":
		t.Code, t.Reason, t.Since = "reviewer_running", name+" is reviewing it.", cmp.Or(last.ObservedAt, last.RequestedAt)
	case "requested":
		t.Code, t.Reason, t.Since = "reviewer_asked", name+" was asked and has not answered yet.", last.RequestedAt
	case "observing":
		t.Code, t.Reason = "reviewer_awaited", name+" has not reviewed it, and crq does not ask it."
	case "cooldown":
		if last.Limited() {
			t.Code, t.Reason = "reviewer_limited", name+" has no allowance left for now."
			break
		}
		fallthrough
	default:
		t.Code, t.Reason = "reviewer_queued", name+" is asked when its turn comes."
	}
	return t
}

// awaitedSince is since when a reviewer owes an answer to this commit.
func (j *Job) awaitedSince(reviewer string) time.Time {
	round := j.Rounds[j.Pull.Head]
	return latest(round.Started, round.opened[reviewer], round.returned[reviewer])
}

// Limited reports a reviewer that said it has no allowance left, rather than
// one crq is only pacing.
func (r ReviewerStatus) Limited() bool {
	return r.Status == "cooldown" && r.Window == "reported cooldown"
}

// gate is what GitHub says about merging it, reduced to what a person would
// call a change.
func (p Pull) gate() string {
	switch {
	case p.Closed:
		return "closed"
	case p.Draft:
		return "draft"
	case p.SkipReason != "":
		return "excluded"
	case p.Merge == "blocked" || p.Merge == "fix":
		return p.Merge + " " + p.Reason
	case p.Merge == "wait" && len(p.checks("pending")) > 0:
		return "checks"
	}
	return p.Merge
}

// noteGate remembers since when the gate has been what it is, and since when
// it was ready. GitHub works out again whether it can be merged whenever its
// base moves, and that does not make a ready one ready anew. Both stay empty
// for what was already so before anybody kept these times.
func (j *Job) noteGate(p Pull, now time.Time) {
	gate, moved := p.gate(), p.Head != j.Pull.Head
	if gate == j.Pull.gate() && (!moved || gate == "draft" || gate == "excluded") {
		return
	}
	j.gateSince = now
	if gate == "ready" && (moved || j.readySince.IsZero()) {
		j.readySince = now
	} else if moved || gate != "ready" && gate != "wait" {
		j.readySince = time.Time{}
	}
}

// findingsSince is when the first of these was reported, or when this commit
// arrived without settling it.
func (j *Job) findingsSince(open []Finding) time.Time {
	var first time.Time
	for _, r := range j.History {
		for _, f := range r.Findings {
			if (first.IsZero() || r.Observed.Before(first)) && slices.ContainsFunc(open, func(o Finding) bool { return o.ID == f.ID }) {
				first = r.Observed
			}
		}
	}
	if first.IsZero() {
		return first
	}
	return latest(first, j.Rounds[j.Pull.Head].Started)
}

// sentence turns one of crq's short reasons into one.
func sentence(s string) string {
	if s = strings.TrimSpace(s); s == "" || strings.HasSuffix(s, ".") || strings.HasSuffix(s, "?") || strings.HasSuffix(s, "!") {
		return s
	}
	return s + "."
}

func count(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// names joins a list for a sentence and says how many it leaves out.
func names(list []string, most int) string {
	list = slices.Compact(slices.Clone(list))
	if n := len(list) - most; n > 0 {
		list = append(list[:most:most], fmt.Sprintf("%d more", n))
	}
	if n := len(list) - 1; n > 0 {
		return strings.Join(list[:n], ", ") + " and " + list[n]
	}
	return strings.Join(list, "")
}
