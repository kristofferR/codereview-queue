package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3/agent"
)

// ForAgents picks the stable JSON meant for agents where the writer also has an
// answer of its own.
func ForAgents(cmd string, args []string) []string {
	targets := 0
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			targets++
		}
	}
	if !slices.Contains(args, "--agent") && (cmd == "wait" || cmd == "why" || cmd == "status" && targets == 2) {
		return append([]string{"--agent"}, args...)
	}
	return args
}

func agentInvocation(cmd string, args []string) bool {
	switch cmd {
	case "next":
		return len(args) != 1 || strings.HasPrefix(args[0], "--")
	case "wait", "why", "status":
		return slices.Contains(args, "--agent")
	case "feedback", "unclaim", "dismiss":
		return true
	}
	return false
}

func agentRequest[T any](ctx context.Context, tr http.RoundTripper, path string, op *agentIntent) (T, error) {
	var v T
	var b bytes.Buffer
	method := http.MethodGet
	var body []byte
	if op != nil {
		method = http.MethodPost
		var err error
		if body, err = json.Marshal(op); err != nil {
			return v, err
		}
	}
	var err error
	if method == http.MethodGet && strings.HasPrefix(path, "/api/agent/wait?") {
		err = waitResponse(ctx, tr, path, &b)
	} else {
		err = exchange(ctx, tr, method, path, body, &b)
	}
	if err != nil {
		return v, err
	}
	err = json.Unmarshal(b.Bytes(), &v)
	return v, err
}

func agentCommand(ctx context.Context, link http.RoundTripper, cmd string, args []string, out io.Writer) error {
	if cmd == "why" || cmd == "status" {
		return inspectAgentCommand(ctx, link, cmd, args, out)
	}
	o, err := agent.Parse(cmd, args)
	if err != nil {
		return err
	}
	var local agentCheckout
	var localErr error
	if cmd != "feedback" || o.PR == 0 {
		local, localErr = agentLocal(ctx)
	}
	if o.PR == 0 && localErr != nil {
		return localErr
	}
	q := url.Values{"host": {local.host}, "resume": {strconv.FormatBool(local.session)}}
	if o.PR == 0 {
		q.Set("repo", local.repo)
		q.Set("branch", local.branch)
	} else {
		q.Set("repo", o.Repo)
		q.Set("pr", strconv.Itoa(o.PR))
	}
	q.Set("receipt", strconv.FormatUint(o.Receipt, 10))
	v, err := agentRequest[agentView](ctx, link, "/api/agent?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	// After a rename the checkout still has the old name in its remote.
	checkout := func() (agentCheckout, error) {
		l, err := agentLocal(ctx)
		if slices.Contains(v.Formerly, l.repo) {
			l.repo = v.Pull.Repo
		}
		return l, err
	}
	if slices.Contains(v.Formerly, q.Get("repo")) {
		q.Set("repo", v.Pull.Repo)
	}
	if slices.Contains(v.Formerly, local.repo) {
		local.repo = v.Pull.Repo
	}
	if v.Pull.Repo != q.Get("repo") || v.Pull.PR < 1 || o.PR != 0 && v.Pull.PR != o.PR || o.PR == 0 && v.Pull.Branch != local.branch {
		return errors.New("writer reply did not match the requested pull request")
	}
	if cmd == "feedback" {
		return printJSON(out, v.feedback())
	}
	// Pin the job and checkout on the first read. A different PR opened
	// on a reused branch must not silently inherit a sleeping waiter.
	q.Set("pr", strconv.Itoa(v.Pull.PR))
	q.Del("branch")
	initial := local
	for {
		p, w := v.Pull, v.Work
		reportBlocked := func(reason string) error {
			if cmd == "dismiss" {
				return errors.New(reason)
			}
			r := v.feedback()
			r.Action, r.Status, r.Reason, r.Converged = "blocked", "blocked", reason, false
			return printJSON(out, r)
		}
		if localErr != nil {
			return reportBlocked(localErr.Error())
		}
		release := cmd == "unclaim"
		branch := p.Branch
		if release && w != nil {
			branch = w.Branch
		}
		if local.host != initial.host || local.branch != initial.branch || local.repo != initial.repo ||
			local.repo != p.Repo || local.branch != branch {
			return reportBlocked("checkout or branch does not match the pull request")
		}
		if !release && !local.matches(ctx, p) {
			return reportBlocked("checkout does not contain the observed PR head, refresh or reconcile the branch")
		}
		if !release && v.Receipt != 0 && w != nil && w.Commit != "" && w.Commit != local.head {
			if _, ok := agent.Git(ctx, "merge-base", "--is-ancestor", "--", w.Commit, local.head); !ok {
				return reportBlocked("checkout no longer contains the recorded commit, reconcile the receipt")
			}
		}
		update := v.Action == "fix" || v.Action == "done"
		if v.Receipt != 0 && w != nil && !w.Expired && !w.CancelRequested {
			update = update || w.Pushed || local.head != w.Head && (local.head != w.Commit || w.Dirty != local.dirty) ||
				!w.LeaseUntil.IsZero() && !v.Now.Before(agentHeartbeat(w))
		}
		if cmd == "dismiss" && (!v.Enabled || v.Receipt == 0) {
			return errors.New("dismiss needs an active manual receipt from next")
		}
		if o.Renew && (!v.Enabled || v.Receipt != o.Receipt || w == nil || !w.Expired) {
			return errors.New("renewal needs an expired manual receipt on the active writer, inspect next")
		}
		if release || cmd == "dismiss" || o.Renew || update && v.Enabled {
			intent := agentIntent{Target: p.Target, Branch: local.branch, BaseHead: p.BaseHead, BaseBranch: p.BaseBranch,
				Stack: p.Stack, PolicyRevision: v.PolicyRevision, Host: local.host, Receipt: v.Receipt,
				LocalHead: local.head, Dirty: local.dirty, Release: release, Renew: o.Renew, Reason: o.Reason, Dismiss: o.Dismiss}
			if !release {
				intent, err = agentRequest[agentIntent](ctx, link, "/api/agent/verify", &intent)
				if err != nil {
					return err
				}
				if again, err := checkout(); err != nil || again != local {
					return reportBlocked("checkout changed during verification, rerun next")
				}
			}
			v, err = agentRequest[agentView](ctx, link, "/api/agent?"+url.Values{"machine": {local.machine}, "agent": {local.agent}}.Encode(), &intent)
			if err != nil {
				return err
			}
			if release || cmd == "dismiss" {
				return printJSON(out, v.feedback())
			}
			if again, err := checkout(); err != nil || again != local {
				return reportBlocked("checkout changed during verification, rerun next")
			}
			// The GitHub refresh may have taken a while. Only release after
			// inspecting the checkout again, against the same journal revision.
			if v.canRelease(local) {
				intent.Target, intent.Receipt, intent.BaseHead = v.Pull.Target, v.Receipt, v.Pull.BaseHead
				intent.Release, intent.Verified, intent.Renew = true, v.Sequence, false
				v, err = agentRequest[agentView](ctx, link, "/api/agent", &intent)
				if err != nil {
					return err
				}
				// A new review may have beaten the acknowledgement. Claim
				// it through the normal verification path on the new head.
				if v.Action == "fix" && v.Receipt == 0 && v.Work != nil && v.Work.Pushed && v.Work.Acknowledged {
					if again, err := checkout(); err != nil || again != local {
						return reportBlocked("checkout changed after acknowledgement, rerun next without the old receipt")
					}
					continue
				}
			}
		}
		r := v.plan(local)
		if !o.Wait || r.RecheckAfter == nil {
			return printJSON(out, r)
		}
		q.Set("after", strconv.FormatUint(v.Sequence, 10))
		q.Set("until", r.RecheckAfter.Format(time.RFC3339Nano))
		q.Set("receipt", strconv.FormatUint(v.Receipt, 10))
		v, err = agentRequest[agentView](ctx, link, "/api/agent/wait?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		if slices.Contains(v.Formerly, initial.repo) {
			initial.repo = v.Pull.Repo
		}
		local, localErr = checkout()
	}
}

func (v agentView) canRelease(local agentCheckout) bool {
	w, p := v.Work, v.Pull
	if v.Receipt == 0 || w == nil || w.CancelRequested || w.Expired || w.Dirty || local.dirty ||
		local.head != p.Head || v.Unverified || w.Branch != p.Branch ||
		w.BaseBranch != p.BaseBranch || w.Stack != p.Stack || w.PolicyRevision != v.PolicyRevision {
		return false
	}
	return observedManualPush(&w.Work, p, local.host, v.Receipt, local.head) ||
		w.BaseHead == p.BaseHead && w.Target == p.Target && w.Commit == "" && v.Action == "done"
}
