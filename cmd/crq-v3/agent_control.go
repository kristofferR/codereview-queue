package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// The agent endpoints are private. They include untrusted review bodies and
// can reserve a stack on behalf of a specific interactive checkout.
type agentView struct {
	v3.Decision
	Enabled bool              `json:"enabled"`
	Receipt uint64            `json:"receipt,omitempty"`
	Now     time.Time         `json:"now"`
	Logins  map[string]string `json:"reviewer_logins,omitempty"`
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
	Verified       uint64    `json:"verified,omitempty"`
	ValidUntil     time.Time `json:"valid_until,omitzero"`
	Proof          string    `json:"proof,omitempty"`
	Reason         string    `json:"reason,omitempty"`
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
		seq, err := c.refreshStackRevision(r.Context(), a.Target)
		if err != nil {
			http.Error(w, "verify PR and stack: "+err.Error(), http.StatusBadRequest)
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
		if !a.Release && !hmac.Equal([]byte(a.Proof), []byte(a.proof(key))) {
			http.Error(w, "agent checkout needs fresh verification", http.StatusBadRequest)
			return
		}
		if err := c.agentUpdate(r.Context(), &a); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			d, err := c.agentView(s, now, a.Repo, a.PR, a.Host, a.Receipt, false)
			if err == nil && a.Verified != 0 && (s.Seq != a.Verified || !a.matches(d.Decision)) {
				return nil, errors.New("PR or policy changed during verification, rerun next")
			}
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
	c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
		if q.Get("pr") == "" && q.Get("branch") != "" {
			for _, j := range s.Jobs {
				p := j.Pull
				if p.Closed || p.Repo != repo || p.Branch != q.Get("branch") || p.HeadRepo != "" && p.HeadRepo != repo {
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
		return c.agentView(s, now, repo, pr, q.Get("host"), receipt, q.Get("resume") == "true")
	})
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
	} else if receipt != 0 {
		return agentView{}, errors.New("receipt belongs to a different checkout or is no longer active")
	}
	if receipt != 0 && receipt != w.Receipt {
		return agentView{}, errors.New("stale manual receipt")
	}
	d, err := s.ManualDecision(repo, pr, now, host, receipt)
	v := agentView{Decision: d, Enabled: c.agentEnabled(repo), Receipt: receipt, Now: now, Logins: make(map[string]string)}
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

func (c *control) agentUpdate(ctx context.Context, a *agentIntent) error {
	if a.Host == "" || a.Branch == "" || len(a.LocalHead) != 40 {
		return errors.New("agent work needs a verified checkout")
	}
	if !a.Release && (!c.agentEnabled(a.Repo) || a.Verified == 0) {
		return errors.New("agent work needs an active, verified repository")
	}

	// Finishing and acknowledging are separate durable transitions. Repeat
	// the ownership checks before the second write, including after restart.
	for {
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
				return v3.Event{}, errors.New("verification expired or journal changed, rerun next")
			}
			if a.Verified != 0 && !a.matches(d) {
				// A post-push refresh may be the first to see the commit
				// checkpointed by this very receipt.
				w := d.Work
				if w != nil && w.Receipt == a.Receipt && w.Pushed && w.Commit == a.LocalHead && w.Commit == d.Pull.Head {
					a.Head = d.Pull.Head
				}
				if !a.matches(d) {
					return v3.Event{}, errors.New("PR or policy changed during verification, rerun next")
				}
			}
			e, err := a.work(d, now)
			action = e.Action
			return v3.Event{Work: &e}, err
		})
		if errors.Is(err, errUnchanged) {
			return nil
		}
		if err != nil {
			return err
		}
		if a.Verified != 0 {
			a.Verified = seq
		}
		switch action {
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
		return e, nil
	}
	if w == nil || w.Receipt != a.Receipt || w.Runner != "manual" || w.Host != a.Host || w.Acknowledged || w.Branch != a.Branch {
		return e, errors.New("receipt no longer belongs to this checkout")
	}
	e.Target = w.Target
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
	} else if e.FixBase != "" || now.Sub(w.Updated) >= v3.WorkLease/2 {
		e.Action = "heartbeat"
	} else {
		return e, errUnchanged
	}
	return e, nil
}
