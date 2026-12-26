package writer

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

// The agent endpoints are private. They include untrusted review bodies and
// can reserve a stack on behalf of a specific interactive checkout.
type agentView struct {
	v3.Decision
	Enabled bool              `json:"enabled"`
	Receipt uint64            `json:"receipt,omitempty"`
	Now     time.Time         `json:"now"`
	Logins  map[string]string `json:"reviewer_logins,omitempty"`

	// Formerly are older names of this repository. A checkout may still use one.
	Formerly []string `json:"formerly,omitempty"`

	Dismissed []string `json:"dismissed,omitempty"`
	Already   []string `json:"already_dismissed,omitempty"`
}

type agentIntent struct {
	v3.Target
	Branch         string    `json:"branch"`
	BaseBranch     string    `json:"base_branch"`
	BaseHead       string    `json:"base_head"`
	Stack          string    `json:"stack"`
	PolicyRevision uint64    `json:"policy_revision"`
	Host           string    `json:"host"`
	Receipt        uint64    `json:"receipt,omitempty"`
	LocalHead      string    `json:"local_head"`
	Dirty          bool      `json:"dirty,omitempty"`
	Release        bool      `json:"release,omitempty"`
	Renew          bool      `json:"renew,omitempty"`
	Verified       uint64    `json:"verified,omitempty"`
	ValidUntil     time.Time `json:"valid_until,omitzero"`
	Proof          string    `json:"proof,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	Dismiss        []string  `json:"dismiss,omitempty"`

	// These come with the address. A writer that does not know them would
	// refuse a field.
	machine, agent string
	landed         bool // the claimed work is on the branch, see settlePush

	dismissed, already []string
}

// A journal sequence is public. Bind it to this writer's fresh verification
// of this particular checkout and receipt without retaining pending clients.
func (a agentIntent) proof(key []byte) string {
	a.Proof = ""
	mac := hmac.New(sha256.New, key)
	_ = json.NewEncoder(mac).Encode(a)
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *control) agentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/agent", c.agentRead)
	mux.HandleFunc("GET /api/agent/inspect", c.agentRead)
	mux.HandleFunc("GET /api/agent/wait", c.agentRead)
	key := []byte(rand.Text())
	mux.HandleFunc("POST /api/agent/verify", func(w http.ResponseWriter, r *http.Request) {
		var a agentIntent
		if !decodeRequest(w, r, &a) {
			return
		}
		if a.Release || !c.agentEnabled(a.Repo) {
			http.Error(w, "agent verification unavailable", http.StatusBadRequest)
			return
		}
		seq, err := c.verifyStack(r.Context(), a.Target, false)
		if err != nil {
			err = fmt.Errorf("verify PR and stack: %w", err)
			if errors.Is(err, errOvertaken) || errors.Is(err, intake.ErrSuperseded) {
				err = overtaken(err)
			}
			fail(w, err)
			return
		}
		a.Verified, a.ValidUntil = seq, time.Now().UTC().Add(v3.WorkLease/2)
		a.Proof = a.proof(key)
		respond(w, a, nil)
	})
	mux.HandleFunc("POST /api/agent", func(w http.ResponseWriter, r *http.Request) {
		var a agentIntent
		if !decodeRequest(w, r, &a) {
			return
		}
		q := r.URL.Query()
		a.machine, a.agent, a.landed = q.Get("machine"), q.Get("agent"), a.Release && q.Get("landed") == "true"
		if !a.Release && !hmac.Equal([]byte(a.Proof), []byte(a.proof(key))) {
			http.Error(w, "agent checkout needs fresh verification", http.StatusBadRequest)
			return
		}
		update := c.agentUpdate
		if a.landed {
			update = c.settlePush
		}
		if err := update(r.Context(), &a); err != nil {
			fail(w, err)
			return
		}
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			d, err := c.agentView(s, now, a.Repo, a.PR, a.Host, a.Receipt, false)
			if err == nil && a.Verified != 0 && (s.Seq != a.Verified || !a.matches(d.Decision)) {
				return nil, errPullChanged
			}
			d.Dismissed, d.Already = a.dismissed, a.already
			return d, err
		})
	})
}

func (c *control) agentRead(w http.ResponseWriter, r *http.Request) {
	repo, pr := target(r)
	q := r.URL.Query()
	receipt, err := strconv.ParseUint(q.Get("receipt"), 10, 64)
	if err != nil && q.Has("receipt") {
		http.Error(w, "invalid receipt", http.StatusBadRequest)
		return
	}
	if r.URL.Path == "/api/agent/wait" {
		// Register before reading the sequence so a change cannot go
		// unnoticed between next and wait. A timer also wakes lease owners.
		c.mu.Lock()
		change := c.changed
		c.mu.Unlock()
		after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
		until, _ := time.Parse(time.RFC3339Nano, q.Get("until"))
		var same bool
		c.store.Read(func(s *v3.State) { same = s.Seq == after })
		if same {
			select {
			case <-r.Context().Done():
				http.Error(w, "writer shutting down", http.StatusServiceUnavailable)
				return
			case <-change:
			case <-time.After(min(time.Until(until), v3.WorkLease/2)):
			}
		}
	}
	pr, err = c.meet(r.Context(), repo, pr, q.Get("branch"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
		if pr == 0 && q.Get("branch") != "" {
			for _, j := range s.Jobs {
				p := j.Pull
				if !onBranch(p, repo, q.Get("branch")) {
					continue
				}
				if pr != 0 {
					return nil, errors.New("multiple open PRs on the branch, specify REPO PR")
				}
				pr = p.PR
			}
			if pr == 0 {
				return nil, errors.New("no observed open pull request for this branch")
			}
		}
		if r.URL.Path == "/api/agent/inspect" {
			return c.inspectAgentView(s, now, repo, pr)
		}
		return c.agentView(s, now, repo, pr, q.Get("host"), receipt, q.Get("resume") == "true")
	})
}

// meet finds the pull request an agent means and reads it if the writer never
// has. An agent asks for its next action right after opening one, long before
// discovery gets there. Zero leaves the choice to what was already observed.
func (c *control) meet(ctx context.Context, repo string, pr int, branch string) (int, error) {
	if !c.agentEnabled(repo) || pr == 0 && branch == "" {
		return pr, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	known := func() (known bool) {
		c.store.Read(func(s *v3.State) {
			j := s.Jobs[v3.Key(repo, pr)]
			// GitHub just called it open, so a closed one was reopened.
			known = j != nil && (branch == "" || !j.Pull.Closed)
			for _, j := range s.Jobs {
				known = known || pr == 0 && onBranch(j.Pull, repo, branch)
			}
		})
		return known
	}
	if pr == 0 {
		// The journal can still show the branch's last pull request as open
		// when it was merged a minute ago and the next one is already there.
		found, err := c.branchPull(ctx, repo, branch)
		if err != nil {
			if !errors.Is(err, github.ErrManyPulls) && known() {
				return 0, nil
			}
			return 0, fmt.Errorf("find the pull request for this branch: %w", err)
		}
		if found == 0 {
			return 0, errors.New("no open pull request for this branch")
		}
		pr = found
	}
	if known() {
		return pr, nil
	}
	if err := c.intake.RefreshOnce(ctx, repo, pr); err != nil {
		return 0, fmt.Errorf("this pull request has not been read yet, and reading it now failed: %w", err)
	}
	return pr, nil
}

// branchPatience is how long GitHub's answer about a branch is used again.
// The scheduler does not ration this lookup, and agents ask in loops.
const branchPatience = 10 * time.Second

type branchLookup struct {
	answered time.Time // zero while GitHub is being asked
	pull     func() (int, error)
}

// branchPull asks GitHub which pull request a branch has. Everyone who asks
// at once shares one request.
func (c *control) branchPull(ctx context.Context, repo, branch string) (int, error) {
	if until := c.intake.Status().BlockedUntil; time.Now().Before(until) {
		return 0, errors.New("GitHub allows no more reads until " + until.UTC().Format(time.RFC3339))
	}
	key := repo + " " + branch
	c.mu.Lock()
	maps.DeleteFunc(c.branches, func(_ string, l *branchLookup) bool {
		return !l.answered.IsZero() && time.Since(l.answered) >= branchPatience
	})
	l := c.branches[key]
	if l == nil {
		l = new(branchLookup)
		shared := context.WithoutCancel(ctx) // the others still want it
		l.pull = sync.OnceValues(func() (int, error) {
			ctx, cancel := context.WithTimeout(shared, 30*time.Second)
			defer cancel()
			pr, err := github.OpenPull(ctx, c.active.client, repo, branch)
			c.mu.Lock()
			l.answered = time.Now()
			c.mu.Unlock()
			return pr, err
		})
		c.branches[key] = l
	}
	c.mu.Unlock()
	return l.pull()
}

// onBranch reports an open pull request from one of repo's own branches. A
// fork can use the same branch name.
func onBranch(p v3.Pull, repo, branch string) bool {
	return !p.Closed && p.Repo == repo && p.Branch == branch && (p.HeadRepo == "" || p.HeadRepo == repo)
}

func (c *control) agentView(s *v3.State, now time.Time, repo string, pr int, host string, receipt uint64, resume bool) (agentView, error) {
	j := s.Jobs[v3.Key(repo, pr)]
	if j == nil {
		return agentView{}, fmt.Errorf("unknown pull request %s", v3.Key(repo, pr))
	}
	w := j.Work
	if w != nil && w.Runner == "manual" && w.Host == host && !w.Acknowledged {
		if resume && receipt == 0 {
			receipt = w.Receipt
		}
	} else if w != nil && w.Runner == "manual" && w.Host == host && w.Receipt == receipt && w.Pushed {
		receipt = 0 // its push ended it, and a waiter or a lost answer does not know that yet
	} else if receipt != 0 {
		return agentView{}, errors.New("receipt belongs to a different checkout or is no longer active")
	}
	if receipt != 0 && receipt != w.Receipt {
		return agentView{}, errors.New("stale manual receipt")
	}
	d, err := s.ManualDecision(repo, pr, now, host, receipt)
	showRefusals(&d, c.refusals())
	v := agentView{Decision: d, Enabled: c.agentEnabled(repo), Receipt: receipt, Now: now, Logins: make(map[string]string), Formerly: s.FormerRepos(repo)}
	for _, reviewer := range d.Reviewers {
		if login := s.Policy.Reviewers[reviewer.Name].Login; login != "" {
			v.Logins[reviewer.Name] = login
		}
	}
	return v, err
}

func (a agentIntent) matches(d v3.Decision) bool {
	p := d.Pull
	return a.Target == p.Target && a.Branch == p.Branch && a.PolicyRevision == d.PolicyRevision &&
		a.BaseBranch == p.BaseBranch && a.BaseHead == p.BaseHead && a.Stack == p.Stack
}

// overtaken is for a request that was right when it was made. The client reads
// the pull request again and starts over.
func overtaken(err error) error { return &refusedAction{http.StatusConflict, "changed", err} }

var errPullChanged = overtaken(errors.New("PR or policy changed during verification, rerun next"))

// settlePush ends a claim whose work is on the branch. The client has shown in
// its own checkout that the new head grew out of the claimed commit and is part
// of what it has there. GitHub only has to confirm that it is the head. What
// happened to the base, the stack or the policy in the meantime no longer
// matters, since the claim was about the old head.
func (c *control) settlePush(ctx context.Context, a *agentIntent) error {
	if !c.agentEnabled(a.Repo) {
		return errors.New("agent work needs an active, verified repository")
	}
	var verified bool
	c.store.Read(func(s *v3.State) {
		j := s.Jobs[a.Key()]
		verified = j != nil && j.VerifiedHead()
	})
	if !verified {
		if err := c.intake.Refresh(ctx, a.Repo, a.PR); err != nil {
			if errors.Is(err, intake.ErrSuperseded) {
				return overtaken(err)
			}
			return fmt.Errorf("recheck pull request: %w", err)
		}
	}
	return c.agentUpdate(ctx, a)
}

func (a agentIntent) resolution(id string, now time.Time) v3.Event {
	return v3.Event{At: now, Resolve: &v3.Resolution{Target: a.Target, ID: id, Reason: a.Reason}}
}

// Validate the entire selection before writing. Retrying a lost response
// cannot resolve a newly reopened finding using an old assignment.
func (a *agentIntent) selectDismissals(s *v3.State, d v3.Decision, now time.Time) error {
	already := map[string]bool{}
	for _, r := range d.Resolutions {
		if r.Target == a.Target && r.Reason == a.Reason {
			already[r.ID] = true
		}
	}
	open := map[string]int{}
	for _, f := range d.Findings {
		delete(already, f.ID)
		open[f.ID]++
	}
	seen := map[string]bool{}
	for _, id := range a.Dismiss {
		if seen[id] {
			return errors.New("duplicate finding ID")
		}
		seen[id] = true
		if open[id] > 1 {
			return errors.New("ambiguous finding ID, inspect feedback before dismissing")
		}
		if strings.HasPrefix(id, "thread-reply:") {
			return errors.New("a thread reply needs an operator ruling")
		}
		if already[id] {
			a.already = append(a.already, id)
			continue
		}
		if err := s.Check(a.resolution(id, now)); err != nil {
			return err
		}
		a.dismissed = append(a.dismissed, id)
	}
	if len(a.dismissed) == 0 {
		return errUnchanged
	}
	return nil
}

func (c *control) agentUpdate(ctx context.Context, a *agentIntent) error {
	if a.Host == "" || a.Branch == "" || len(a.LocalHead) != 40 {
		return errors.New("agent work needs a verified checkout")
	}
	if !a.Release && (!c.agentEnabled(a.Repo) || a.Verified == 0) {
		return errors.New("agent work needs an active, verified repository")
	}
	if a.Dismiss != nil && (a.Release || len(a.Dismiss) == 0 || a.Receipt == 0) {
		return errors.New("dismiss needs an active manual receipt and finding IDs")
	}
	if a.Renew && (a.Release || a.Dismiss != nil || a.Receipt == 0) {
		return errors.New("renewal requires the original manual receipt and a fresh verification")
	}

	// Finishing and acknowledging are separate durable transitions. Repeat
	// the ownership checks before the second write, including after restart.
	for dismissed := 0; ; {
		var action string
		seq, err := c.commit(func(s *v3.State, now time.Time) (v3.Event, error) {
			if err := ctx.Err(); err != nil {
				return v3.Event{}, err
			}
			d, err := s.ManualDecision(a.Repo, a.PR, now, a.Host, a.Receipt)
			if err != nil {
				return v3.Event{}, err
			}
			if a.Verified != 0 && (a.Verified != s.Seq || !a.Release && !now.Before(a.ValidUntil)) {
				return v3.Event{}, overtaken(errors.New("verification expired or journal changed, rerun next"))
			}
			if a.Verified != 0 && !a.matches(d) || a.landed && (a.Head != d.Pull.Head || !s.Jobs[a.Key()].VerifiedHead()) {
				return v3.Event{}, errPullChanged
			}
			if a.Dismiss != nil {
				if dismissed == 0 {
					if err := a.selectDismissals(s, d, now); err != nil {
						return v3.Event{}, err
					}
				}
				if d.Action != "fix" || d.Work == nil || !d.Work.Assigned {
					return v3.Event{}, errors.New("dismiss needs the current fix assignment, rerun next and review the findings")
				}
				// One ordinary resolution per record. Only our own sequence
				// increment is allowed between consecutive writes.
				return a.resolution(a.dismissed[dismissed], now), nil
			}
			e, err := a.work(d, now)
			action = e.Action
			return v3.Event{Work: &e}, err
		})
		if errors.Is(err, errUnchanged) {
			return nil
		}
		if err != nil {
			if dismissed != 0 {
				return fmt.Errorf("recorded %d dismissals, recheck feedback before continuing: %w", dismissed, err)
			}
			return err
		}
		if a.Verified != 0 {
			a.Verified = seq
		}
		if a.Dismiss != nil {
			dismissed++
			if dismissed < len(a.dismissed) {
				continue
			}
			return nil
		}
		switch action {
		case "heartbeat":
			if a.Renew {
				// Expiry hid the underlying decision. Evaluate normal next
				// at this revision so a new fix starts at the saved commit.
				a.Renew = false
				continue
			}
		case "claim":
			a.Receipt = seq
			if a.LocalHead != a.Head {
				continue // checkpoint an existing local fix before offering push
			}
		case "finished":
			continue
		case "ack":
			a.Receipt = 0
		}
		return nil
	}
}

func agentHeartbeat(w *v3.WorkStatus) time.Time {
	return w.Updated.Add(w.LeaseUntil.Sub(w.Updated) / 2)
}

func (a agentIntent) work(d v3.Decision, now time.Time) (v3.WorkEvent, error) {
	e := v3.WorkEvent{Target: a.Target, Host: a.Host, Receipt: a.Receipt}
	w := d.Work
	if a.Receipt == 0 {
		if a.Release {
			return e, errors.New("unclaim needs the active manual receipt")
		}
		if d.Action != "fix" {
			return e, errUnchanged
		}
		e.Action, e.Runner, e.FixBase = "claim", "manual", a.LocalHead
		e.Lease = v3.Duration(v3.ManualLease)
		if v3.ValidName(a.machine) { // an odd hostname is no reason to refuse
			e.Machine = a.machine
		}
		if v3.ValidName(a.agent) {
			e.Agent = a.agent
		}
		return e, nil
	}
	if a.landed && w != nil && w.Receipt == a.Receipt && w.Host == a.Host && w.Acknowledged {
		return e, errUnchanged // another command of the same session was faster
	}
	if w == nil || w.Receipt != a.Receipt || w.Runner != "manual" || w.Host != a.Host || w.Acknowledged || w.Branch != a.Branch {
		return e, errors.New("receipt no longer belongs to this checkout")
	}
	e.Target = w.Target
	if a.Renew {
		if !w.Expired || w.Pushed || w.CancelRequested || w.Phase != "claimed" && w.Phase != "running" ||
			d.Unverified || d.Pull.Closed || d.Pull.Draft || d.Pull.SkipReason != "" || d.Hold != "" ||
			d.Pull.ObservationOnly || !d.Pull.ManagedHead || d.Pull.HeadRepo != d.Pull.Repo ||
			w.Target != d.Pull.Target || w.BaseHead != a.BaseHead || w.BaseBranch != a.BaseBranch ||
			w.Stack != a.Stack || w.PolicyRevision != a.PolicyRevision {
			return e, errors.New("renewal needs the expired manual receipt on the original verified PR and base")
		}
		if a.Dirty || w.Dirty || a.LocalHead != cmp.Or(w.Commit, w.Head) {
			return e, errors.New("renewal needs the original clean checkout at its last saved commit")
		}
		// Refresh only the lease. Existing evidence must still cover the
		// current findings before next can authorize a push.
		e.Action = "heartbeat"
		return e, nil
	}
	if a.landed {
		if w.CancelRequested || a.Head == w.Head {
			return e, errPullChanged
		}
		if w.Terminal() { // this began before, and the answer was lost
			e.Action, e.Reason = "ack", a.Reason
			return e, nil
		}
		e.Action, e.Dirty = "finished", new(bool) // edits after the push are the next fix
		if !w.Pushed {
			e.Commit = a.Head
		}
		return e, nil
	}
	if a.Release {
		published := w.Pushed && w.Commit == d.Pull.Head && !d.Unverified
		retained := a.Dirty || w.Dirty || !published && (w.Target != d.Pull.Target || w.Branch != d.Pull.Branch || w.Commit != "" || a.LocalHead != w.Head) ||
			published && a.LocalHead != w.Commit
		if retained && strings.TrimSpace(a.Reason) == "" {
			return e, errors.New("unclaim needs --reason describing how local or superseded work was preserved")
		}
		if w.Phase == "finished" || w.Phase == "failed" || w.Phase == "canceled" {
			e.Action, e.Reason = "ack", a.Reason
		} else {
			e.Action, e.Dirty = "finished", &a.Dirty
			if a.LocalHead != w.Head && w.Commit == "" && w.Target == d.Pull.Target {
				e.Commit = a.LocalHead
			}
		}
		return e, nil
	}
	if w.Expired || w.CancelRequested || d.Unverified || w.Target != d.Pull.Target || w.Pushed || w.Phase != "claimed" && w.Phase != "running" ||
		w.BaseHead != a.BaseHead || w.BaseBranch != a.BaseBranch || w.Stack != a.Stack || w.PolicyRevision != a.PolicyRevision {
		return e, errUnchanged
	}
	if d.Action == "fix" && !w.Assigned {
		e.FixBase = a.LocalHead
	}
	if a.LocalHead != w.Head && (a.LocalHead != w.Commit || a.Dirty != w.Dirty) {
		e.Action, e.Commit, e.Dirty = "checkpoint", a.LocalHead, &a.Dirty
	} else if e.FixBase != "" || !now.Before(agentHeartbeat(w)) {
		e.Action = "heartbeat"
	} else {
		return e, errUnchanged
	}
	return e, nil
}
