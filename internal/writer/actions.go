package writer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/report"
)

// action is one thing that can be done with a pull request now. A page offers
// these and nothing else. One with Unavailable only says why it cannot be done
// from there.
type action struct {
	ID           string        `json:"id"`
	Reviewer     string        `json:"reviewer,omitempty"`
	Again        bool          `json:"again,omitempty"`
	Receipt      uint64        `json:"receipt,omitempty"`
	Method       string        `json:"method,omitempty"`
	StillRunning []string      `json:"still_running,omitempty"`
	WentWithout  []wentWithout `json:"went_without,omitempty"`
	Unavailable  string        `json:"unavailable,omitempty"`
	Command      string        `json:"command,omitempty"`
	Prompt       string        `json:"prompt,omitempty"`
}

type wentWithout struct {
	Reviewer string `json:"reviewer"`
	Why      string `json:"why"`
}

// actions asks the same checks that the routes below do.
func (b *board) actions(d v3.Decision, row pullRow) []action {
	out, p := []action{}, d.Pull
	if p.Closed || row.Turn == nil {
		return out
	}
	accepts := func(e v3.Event) bool {
		e.At, e.Version = b.now, v3.JournalVersion
		if e.At.Before(b.s.Now) {
			e.At = b.s.Now
		}
		err := b.s.Check(e)
		return err == nil || errors.Is(err, v3.ErrSending) // over in a moment
	}
	goesOn := func(name string, undo bool) bool {
		events, err := without(b.s, b.now, reviewerSteering{Target: p.Target, Reviewer: name, Undo: undo})
		return err == nil && accepts(events[0])
	}
	if merge, ok := b.mergeAction(d, row); ok {
		out = append(out, merge)
	}
	if row.Turn.Turn == v3.TurnNobody && row.Code != "agent_lost" || row.Code == "fix_gave_up" {
		out = append(out, b.fixAction(d))
	}
	if claim := row.Agent; claim != nil && row.Code == "agent_lost" && claim.Runner != "stack" {
		out = append(out, b.releaseAction(p, claim))
	}
	if row.Hold != nil {
		if accepts(v3.Event{Hold: &v3.Hold{Target: p.Target, Release: true}}) {
			out = append(out, action{ID: "resume"})
		}
	} else if accepts(v3.Event{Hold: &v3.Hold{Target: p.Target, Reason: "paused"}}) {
		out = append(out, action{ID: "pause"})
	}
	if slices.ContainsFunc(row.Reviewers, func(r reviewerState) bool { return r.State == "queued" || r.State == "limited" }) {
		out = append(out, action{ID: "prioritize"})
	}
	if accepts(v3.Event{Cancel: &v3.Cancel{Target: p.Target}}) {
		out = append(out, action{ID: "cancel"})
	} else if accepts(v3.Event{Cancel: &v3.Cancel{Target: p.Target, Undo: true}}) {
		out = append(out, action{ID: "restart"})
	}
	left, _ := withoutRule(b.s, p.Target)
	for _, r := range row.Reviewers {
		if again, err := b.s.CanAsk(v3.Request{Target: p.Target, Reviewer: r.Name}, b.now); err == nil {
			out = append(out, action{ID: "ask", Reviewer: r.Name, Again: again})
		}
		owes := !slices.Contains([]string{"clean", "findings", "answered_before", "skipped"}, r.State)
		if owes && r.Mode == "required" && goesOn(r.Name, false) {
			out = append(out, action{ID: "without", Reviewer: r.Name})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(left.Reviewers)) {
		if goesOn(name, true) {
			out = append(out, action{ID: "with", Reviewer: name})
		}
	}
	return append(out, action{ID: "refresh"})
}

func (b *board) mergeAction(d v3.Decision, row pullRow) (action, bool) {
	if row.Code == "round_cancelled" {
		return action{ID: "merge", Unavailable: "The review round of this commit was cancelled, so nothing says that it is fine. Restart it, or merge on GitHub."}, true
	}
	if d.Action != "done" || row.Reading {
		return action{}, false
	}
	out, p := action{ID: "merge", Method: b.s.MergeMethod(d.Pull.Repo)}, d.Pull
	m := v3.Merge{Target: p.Target, Base: p.BaseBranch, Method: "merge", Person: true}
	if _, err := b.s.CheckMerge(m, b.now); err != nil {
		if row.Code != "ready_to_merge" {
			return action{}, false
		}
		out.Method, out.Unavailable = "", report.Sentence(err.Error())
		if p.Stack != "" { // the command merges all of it
			if i := slices.IndexFunc(b.all, func(o v3.Decision) bool {
				return o.Pull.Repo == p.Repo && o.Pull.Stack == p.Stack && o.Action != "done"
			}); i >= 0 {
				out.Unavailable += " It has to wait for " + b.all[i].Pull.Key() + ", which is not ready."
			} else {
				out.Command = "gh stack merge " + p.Stack + " --squash"
			}
		}
		return out, true
	}
	for i, r := range d.Reviewers {
		switch {
		case r.Mode != "required" && (r.Status == "running" || r.Status == "requested"):
			out.StillRunning = append(out.StillRunning, r.Name)
		case row.Reviewers[i].Mode != "required": // nobody waited for it
		case r.Status == "waived" && r.Account != nil:
			out.WentWithout = append(out.WentWithout, wentWithout{r.Name, r.Account.Means})
		case r.Status == "skipped":
			out.WentWithout = append(out.WentWithout, wentWithout{r.Name, "did not answer within its limit"})
		}
	}
	return out, true
}

// releaseAction gives a claim up for an agent that is gone. Only the machine an
// unattended fix ran on can tell whether it really stopped.
func (b *board) releaseAction(p v3.Pull, w *agentClaim) action {
	out := action{ID: "release", Receipt: w.Receipt}
	if v3.AutomatedRunner(w.Runner) {
		how := "abandon"
		if job := b.s.Jobs[p.Key()]; job.Work != nil && job.Work.Terminal() {
			how = "ack"
		}
		out.Unavailable = "Only the machine that fix ran on can tell whether it has stopped."
		out.Command = fmt.Sprintf(`crq autofix %s %d --%s %d --reason "what became of it"`, p.Repo, p.PR, how, w.Receipt)
	}
	return out
}

// fixAction never pretends. Only a running fixer or somebody's agent fixes.
func (b *board) fixAction(d v3.Decision) action {
	p, out := d.Pull, action{ID: "fix"}
	why, runs := d.AutofixBlocked, d.AutofixHost != "" && b.fixerRuns(p.Repo)
	if entry := b.allowed.entry(p.Repo); why == "" && b.fleetRuns && entry != nil && entry.Checks && !p.Tested() {
		why = "it " + noChecks
	}
	if why == "" && b.fleetRuns {
		why = cmp.Or(b.allowed.Left[p.Key()], b.allowed.Left[p.Repo])
	}
	if d.FixPlan != nil && d.FixPlan.GaveUp() != "" { // which it says also while none runs
		why, runs = d.FixPlan.GaveUp(), true
	}
	switch {
	case runs && why == "":
		out.Unavailable = "The fixer on " + b.host + " takes it by itself."
		return out
	case runs:
		out.Unavailable = report.Sentence(why) + " An agent has to do it."
	default:
		out.Unavailable = "No fixer runs on " + b.host + ", so an agent has to do it."
	}
	out.Command = fmt.Sprintf("crq next %s %d", p.Repo, p.PR)
	out.Prompt = fmt.Sprintf("Take over https://github.com/%s/pull/%d. Check out its branch %s, run `%s` there and do what it says, until it reports that the pull request is done.",
		p.Repo, p.PR, p.Branch, out.Command)
	return out
}

func findingActions(d v3.Decision, f report.Finding) []action {
	switch {
	case d.Pull.Closed:
		return []action{}
	case !f.Thread:
		return []action{{ID: "dismiss"}}
	case d.Pull.ObservationOnly:
		return []action{{ID: "resolve"}}
	}
	return []action{{ID: "resolve"}, {ID: "decline"}}
}

// A person going on without a reviewer is a rule for that one pull request.
func withoutRule(s *v3.State, t v3.Target) (v3.Rule, error) {
	rule := v3.Rule{ID: v3.WithoutRuleID(t.Repo, t.PR), Scope: v3.Scope{Repo: t.Repo, PRs: []int{t.PR}}}
	i := slices.IndexFunc(s.Policy.Rules, func(r v3.Rule) bool { return r.ID == rule.ID })
	switch {
	case i < 0:
		return rule, nil
	case !sameJSON(s.Policy.Rules[i].Scope, rule.Scope):
		return rule, fmt.Errorf("rule %s covers something else, remove it first", rule.ID)
	}
	return s.Policy.Rules[i], nil
}

func canGoWithout(s *v3.State, p v3.Pull, name string, now time.Time) error {
	selected, others := false, false
	for _, choice := range s.Policy.Choices(p, now) {
		selected = selected || choice.Name == name
		others = others || choice.Name != name && choice.Mode == "required"
	}
	switch {
	case !selected:
		return fmt.Errorf("%s does not review this pull request", v3.ReviewerTitle(name))
	case !others:
		return fmt.Errorf("%s is the last required reviewer, so nobody would have reviewed it", v3.ReviewerTitle(name))
	}
	return nil
}

func without(s *v3.State, now time.Time, in reviewerSteering) ([]v3.Event, error) {
	j := s.Jobs[in.Key()]
	if j == nil {
		return nil, errUnknown
	}
	rule, err := withoutRule(s, j.Pull.Target)
	if err != nil {
		return nil, notNow(err)
	}
	known := len(rule.Reviewers) > 0
	rule.Reviewers = maps.Clone(rule.Reviewers)
	if in.Undo {
		if _, left := rule.Reviewers[in.Reviewer]; !left {
			return nil, notNow(fmt.Errorf("%s was not left out here", v3.ReviewerTitle(in.Reviewer)))
		}
		delete(rule.Reviewers, in.Reviewer)
	} else {
		if err := canGoWithout(s, j.Pull, in.Reviewer, now); err != nil {
			return nil, notNow(err)
		}
		if rule.Reviewers == nil {
			rule.Reviewers = map[string]v3.Selection{}
		}
		rule.Reviewers[in.Reviewer] = v3.Selection{Mode: "off"}
		after := s.Policy.Edited(v3.RuleEdit{ID: rule.ID, Set: &rule}).Choices(j.Pull, now)
		if i := slices.IndexFunc(after, func(c v3.Choice) bool { return c.Name == in.Reviewer }); i >= 0 {
			return nil, notNow(fmt.Errorf("rule %s asks for %s on exactly this pull request, change that one", after[i].Rule, v3.ReviewerTitle(in.Reviewer)))
		}
	}
	var out []v3.Event
	switch {
	case len(rule.Reviewers) > 0:
		out = append(out, v3.Event{RuleEdit: &v3.RuleEdit{ID: rule.ID, Set: &rule}})
	case known:
		out = append(out, v3.Event{RuleEdit: &v3.RuleEdit{ID: rule.ID}})
	}
	// Those of merged pull requests are of no use any more.
	for _, old := range s.Policy.Rules {
		if len(old.Scope.PRs) != 1 || old.Scope.Repo != in.Repo || old.ID == rule.ID || old.ID != v3.WithoutRuleID(old.Scope.Repo, old.Scope.PRs[0]) {
			continue
		}
		if j := s.Jobs[v3.Key(old.Scope.Repo, old.Scope.PRs[0])]; j == nil || j.Pull.Merged {
			out = append(out, v3.Event{RuleEdit: &v3.RuleEdit{ID: old.ID}})
		}
	}
	return out, nil
}

// reviewerSteering is a person's word about one reviewer of a pull request.
type reviewerSteering struct {
	v3.Target
	Reviewer string `json:"reviewer"`
	Undo     bool   `json:"undo,omitempty"`
}

type dismissing struct {
	v3.Target
	Findings []string `json:"findings"`
	Reason   string   `json:"reason"`
}

type threading struct {
	v3.Target
	Threads  []string `json:"threads"` // as the IDs of their findings
	Do       string   `json:"do"`      // resolve or decline
	Reason   string   `json:"reason,omitempty"`
	KeepOpen bool     `json:"keep_open,omitempty"`
}

type releasing struct {
	v3.Target
	Receipt uint64 `json:"receipt"`
	Reason  string `json:"reason"`
}

// acting is the handler for one kind of action.
func acting[T any](do func(context.Context, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if !decodeRequest(w, r, &in) {
			return
		}
		reply, err := do(r.Context(), in)
		if reply == nil {
			reply = map[string]bool{"accepted": err == nil}
		}
		respond(w, reply, err)
	}
}

func (c *control) actionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/ask", acting(func(ctx context.Context, in reviewerSteering) (any, error) {
		return nil, c.steerTo(ctx, &in.Target, func(s *v3.State) (v3.Event, error) {
			return v3.Event{Ask: &v3.Ask{Request: v3.Request{Target: in.Target, Reviewer: in.Reviewer}}}, nil
		})
	}))
	mux.HandleFunc("POST /api/without", acting(func(ctx context.Context, in reviewerSteering) (any, error) {
		if err := c.readFor(ctx, &in.Target); err != nil {
			return nil, err
		}
		err := c.setting(func(s *v3.State, now time.Time) (v3.Event, error) {
			if _, err := seen(s, &in.Target); err != nil {
				return v3.Event{}, err
			}
			events, err := without(s, now, in)
			if err != nil {
				return v3.Event{}, err
			}
			return together(events)
		})
		return map[string]any{"accepted": true, "rule": v3.WithoutRuleID(in.Repo, in.PR)}, err
	}))
	mux.HandleFunc("POST /api/dismiss", acting(func(ctx context.Context, in dismissing) (any, error) {
		if strings.TrimSpace(in.Reason) == "" || len(in.Findings) == 0 {
			return nil, errors.New("dismissing needs the findings and a reason")
		}
		for _, id := range in.Findings {
			err := c.steerTo(ctx, &in.Target, func(*v3.State) (v3.Event, error) {
				return v3.Event{Resolve: &v3.Resolution{Target: in.Target, ID: id, Reason: strings.TrimSpace(in.Reason)}}, nil
			})
			if err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	mux.HandleFunc("POST /api/threads", acting(c.threads))
	mux.HandleFunc("POST /api/release", acting(func(_ context.Context, in releasing) (any, error) { return nil, c.release(in) }))
	mux.HandleFunc("POST /api/merge", acting(c.mergePulls))
	mux.HandleFunc("POST /api/fix", func(w http.ResponseWriter, r *http.Request) {
		var in v3.Target
		if !decodeRequest(w, r, &in) {
			return
		}
		var found action
		err := error(errUnknown)
		c.store.Read(func(s *v3.State) {
			key, now := v3.Key(s.CurrentRepo(in.Repo), in.PR), time.Now().UTC()
			if j := s.Jobs[key]; j != nil {
				var page *pullPage
				if page, err = c.pullPage(s, key, now); err != nil {
					return
				}
				if i := slices.IndexFunc(page.Pull.Actions, func(a action) bool { return a.ID == "fix" }); i >= 0 {
					found = page.Pull.Actions[i]
				} else {
					err = notNow(errors.New("there is nothing to fix, or somebody is on it"))
				}
			}
		})
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]string{"error": found.Unavailable, "code": "no_runner", "command": found.Command, "prompt": found.Prompt})
	})
}

func (c *control) threads(ctx context.Context, in threading) (any, error) {
	client, ok := threadClient(nil), false
	if c.active != nil {
		client, ok = c.active.client.(threadClient)
	}
	if !ok {
		return nil, notNow(errors.New("this server cannot write on GitHub"))
	}
	if len(in.Threads) == 0 || in.Do != "resolve" && in.Do != "decline" || in.Do == "decline" && strings.TrimSpace(in.Reason) == "" {
		return nil, errors.New("name the threads and resolve them, or decline them with a reason")
	}
	err := c.readFor(ctx, &in.Target)
	if err != nil {
		return nil, err
	}
	var ids []string
	c.store.Read(func(s *v3.State) {
		var j *v3.Job
		if j, err = seen(s, &in.Target); err != nil {
			return
		}
		for _, id := range in.Threads { // only what is open on this pull request
			if resolved, known := j.Pull.Threads[id]; !known || resolved {
				err = notNow(errors.New("that thread is not open on this pull request any more"))
			}
			if id = strings.TrimPrefix(id, "thread:"); !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	})
	switch {
	case err != nil:
		return nil, err
	case in.Do == "resolve":
		_, err = gh.ResolveThreads(ctx, client, ids)
	default:
		var done []gh.DeclinedThread
		if done, err = gh.DeclineThreads(ctx, client, ids, in.Reason, !in.KeepOpen); err != nil && len(done) > 0 {
			err = &refusedAction{http.StatusServiceUnavailable, "partly", errors.New(whatIsLeft(done, len(ids), in.KeepOpen, err))}
		}
	}
	c.intake.Hint(in.Repo, in.PR)
	if err != nil {
		var partly *refusedAction
		if errors.As(err, &partly) {
			return nil, partly
		}
		return nil, unread(err)
	}
	return nil, nil
}

// whatIsLeft says what became of threads that were only declined in part, so that
// nobody posts the same reply twice.
func whatIsLeft(done []gh.DeclinedThread, all int, keepOpen bool, err error) string {
	var say []string
	if last := done[len(done)-1]; !keepOpen && !last.Resolved {
		say = append(say, "The reply is at "+last.URL+", but GitHub did not close that thread. Resolve it, and do not decline it again.")
	}
	left := all - len(done)
	if errors.Is(err, gh.ErrUnconfirmed) {
		left--
		say = append(say, "GitHub's answer about the thread after "+done[len(done)-1].URL+" was lost. Decline it again with the same reason, and crq looks for that reply first.")
	}
	if left > 0 {
		say = append(say, fmt.Sprintf("%d of %d threads have no reply yet.", left, all))
	}
	return strings.Join(say, " ")
}

type threadClient interface {
	GraphQL(ctx context.Context, query string, vars map[string]any, out any) error
}

// release gives up a claim whose agent is gone. What it left in its checkout
// stays there.
func (c *control) release(in releasing) error {
	if strings.TrimSpace(in.Reason) == "" {
		return errors.New("giving up a claim needs a reason")
	}
	for {
		var settled bool
		err := c.write(func(s *v3.State, now time.Time) (v3.Event, error) {
			in.Repo = s.CurrentRepo(in.Repo)
			j := s.Jobs[in.Key()]
			if j == nil {
				return v3.Event{}, errUnknown
			}
			w := j.Work
			if w == nil || w.Receipt != in.Receipt || w.Acknowledged || w.Runner == "stack" {
				return v3.Event{}, notNow(errors.New("that claim is settled already"))
			}
			if v3.AutomatedRunner(w.Runner) {
				return v3.Event{}, notNow(errors.New("only the machine that fix ran on can tell whether it has stopped"))
			}
			d, err := s.Why(in.Repo, in.PR, now)
			if err != nil {
				return v3.Event{}, err
			}
			if turn := s.Turn(d, now); turn.Code != "agent_lost" && !(turn.Code == "on_hold" && d.Work.Expired) {
				return v3.Event{}, notNow(errors.New(w.Who() + " may still be working on it"))
			}
			e := v3.WorkEvent{Target: w.Target, Host: w.Host, Receipt: w.Receipt, Reason: strings.TrimSpace(in.Reason), Action: "ack"}
			if !w.Terminal() {
				e.Action = "abandon"
			}
			settled = e.Action == "ack"
			return v3.Event{Work: &e}, nil
		})
		if err != nil || settled {
			return err
		}
	}
}

// browserRoutes are what a page may do. Everything else stays with the
// command line.
var browserRoutes = []string{
	"POST /api/hold", "POST /api/prioritize", "POST /api/cancel", "POST /api/refresh", "POST /api/ask", "POST /api/without", "POST /api/dismiss",
	"POST /api/threads", "POST /api/merge", "POST /api/fix", "POST /api/release", "POST /api/settings", "POST /api/settings/preview",
}

// browser passes a page's request on to the handler of the command, as
// /api/dashboard/hold for /api/hold. There is no token. The caller of pages
// has checked that the request was sent to a name of this server, and this
// checks that one of its own pages sent it.
func (c *control) browser() http.Handler {
	mux, local := http.NewServeMux(), c.local()
	pass := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := fromOwnPage(r); err != nil {
			fail(w, &refusedAction{http.StatusForbidden, "not_allowed", err})
			return
		}
		u := *r.URL
		u.Path = "/api/" + strings.TrimPrefix(u.Path, "/api/dashboard/")
		r = r.Clone(r.Context())
		r.URL = &u
		local.ServeHTTP(w, r)
	})
	for _, route := range browserRoutes {
		mux.Handle(strings.Replace(route, "/api/", "/api/dashboard/", 1), pass)
	}
	return mux
}

func fromOwnPage(r *http.Request) error {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	origin, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || origin.Scheme != scheme || origin.Host == "" || !strings.EqualFold(origin.Host, r.Host) {
		return errors.New("only a page of this dashboard may do that")
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" || r.Header.Get("X-CRQ-Dashboard") != "1" {
		return errors.New("a page has to say that it is one, see docs/v3-dashboard-api.md")
	}
	return nil
}
