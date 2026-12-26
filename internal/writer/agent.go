package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	hint, tries := "", 0
	var sought string // what the last refresh was for
	var looked time.Time
	reread := func() error {
		q.Set("receipt", strconv.FormatUint(v.Receipt, 10))
		again, err := agentRequest[agentView](ctx, link, "/api/agent?"+q.Encode(), nil)
		if err == nil {
			v = again
		}
		return err
	}
	// The pull request can move while a request about it is under way, most of
	// all right after a push. Look at it again instead of giving up.
	again := func(err error) (bool, error) {
		var refused *refusedAction
		if cmd == "dismiss" || tries == 3 || !errors.As(err, &refused) || refused.code != "changed" {
			return false, err
		}
		tries++
		if err := reread(); err != nil {
			return false, err
		}
		o.Renew = o.Renew && v.Work != nil && v.Work.Expired // that may have been recorded
		return true, nil
	}
	// answer prints r, or waits until something changes and reports false.
	answer := func(r agentReport) (bool, error) {
		r.Hint = hint
		if !o.Wait || r.RecheckAfter == nil {
			return true, printJSON(out, r)
		}
		q.Set("after", strconv.FormatUint(v.Sequence, 10))
		q.Set("until", r.RecheckAfter.Format(time.RFC3339Nano))
		q.Set("receipt", strconv.FormatUint(v.Receipt, 10))
		var err error
		if v, err = agentRequest[agentView](ctx, link, "/api/agent/wait?"+q.Encode(), nil); err != nil {
			return true, err
		}
		if slices.Contains(v.Formerly, initial.repo) {
			initial.repo = v.Pull.Repo
		}
		local, localErr = checkout()
		tries = 0
		return false, nil
	}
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
		if !release {
			mine := v.Enabled && v.Receipt != 0 && w != nil && !w.CancelRequested
			// Origin may have more than crq knows. A push shows there first, and
			// nothing else tells whether a claim that ran out was in vain. A
			// waiter wakes often, so it does not look again each time.
			sent, at := lastPush(ctx, local.branch)
			recent := sent != p.Head && time.Since(at) < 2*time.Minute
			ahead := sent != p.Head && contains(ctx, sent, p.Head) && contains(ctx, local.head, sent)
			seek := sent + " " + p.Head
			if v.Enabled && cmd != "dismiss" && (recent || ahead || mine && w.Expired && local.head != p.Head) &&
				(sought != seek || recent && time.Since(looked) >= notShownWait) {
				sought, looked = seek, time.Now()
				if exchange(ctx, link, http.MethodPost, "/api/refresh?"+q.Encode(), nil, io.Discard) == nil {
					if err := reread(); err != nil {
						return err
					}
					continue
				}
			}
			if v.Enabled && cmd != "dismiss" && ahead && recent && (v.Receipt != 0 || w == nil || w.Acknowledged) {
				if stop, err := answer(v.notShown(local, sent)); stop {
					return err
				}
				continue
			}
			here := local.matches(ctx, p)
			// A claim is about one head. A newer one that grew out of it and is
			// part of this checkout is what the claim was for, no matter who
			// pushed when or what was committed here since.
			var from string
			if mine {
				if from = w.Head; w.Pushed { // which has moved it once already
					from = w.Commit
				}
			}
			moved := mine && (p.Head != w.Head || w.Pushed)
			if moved && cmd != "dismiss" && here && contains(ctx, p.Head, from) {
				intent := agentIntent{Target: p.Target, Branch: local.branch, Host: local.host, Receipt: v.Receipt,
					LocalHead: local.head, Release: true, Reason: "pushed, the pull request is at " + p.Head}
				settled, err := agentRequest[agentView](ctx, link, "/api/agent?landed=true", &intent)
				if err != nil {
					if retry, err := again(err); !retry {
						return err
					}
					continue
				}
				if w.Commit != p.Head {
					hint = fmt.Sprintf("the pull request moved to %.10s before next said push, and that ended this claim. If you pushed it: a push can throw away a review that is still running, so commit, run next, and push when it says so", p.Head)
				}
				v, o.Renew = settled, false
				continue
			}
			switch {
			case !here && moved:
				return reportBlocked(fmt.Sprintf("the pull request is at %.10s now, and this checkout does not contain that commit. Somebody else pushed it, or the branch was rewritten. "+
					"Look at it before you go on. To build on it, fetch and merge it here and run next. To give up this claim, run crq unclaim --receipt %d --reason \"how your work is kept\"", p.Head, v.Receipt))
			case p.HeadRepo != "" && p.HeadRepo != p.Repo:
				return reportBlocked("the pull request comes from the fork " + p.HeadRepo + ", and next only works on branches of " + p.Repo)
			case !here:
				return reportBlocked(fmt.Sprintf("this checkout does not contain %.10s, the head of the pull request. Fetch and merge it here, then run next", p.Head))
			case moved:
				return reportBlocked(fmt.Sprintf("the branch was rewritten: %.10s does not contain %.10s, where it was before. "+
					"Check that nothing got lost, run crq unclaim --receipt %d --reason \"what became of the old commits\", then next", p.Head, from, v.Receipt))
			case v.Receipt != 0 && w != nil && w.Commit != "" && !contains(ctx, local.head, w.Commit):
				return reportBlocked(fmt.Sprintf("this checkout lost %.10s, which next recorded for this claim, as after an amend or a rebase. "+
					"Bring it back with git merge, or run crq unclaim --receipt %d --reason \"what replaced it\", then next", w.Commit, v.Receipt))
			}
		}
		update := v.Action == "fix" || v.Action == "done"
		if v.Receipt != 0 && w != nil && !w.Expired && !w.CancelRequested {
			update = update || local.head != w.Head && (local.head != w.Commit || w.Dirty != local.dirty) ||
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
					if retry, err := again(err); !retry {
						return err
					}
					continue
				}
				if now, err := checkout(); err != nil || now != local {
					return reportBlocked("checkout changed during verification, rerun next")
				}
			}
			updated, err := agentRequest[agentView](ctx, link, "/api/agent?"+url.Values{"machine": {local.machine}, "agent": {local.agent}}.Encode(), &intent)
			if err != nil {
				if retry, err := again(err); !retry {
					return err
				}
				continue
			}
			v = updated
			if release || cmd == "dismiss" {
				return printJSON(out, v.feedback())
			}
			if now, err := checkout(); err != nil || now != local {
				return reportBlocked("checkout changed during verification, rerun next")
			}
			// The GitHub refresh may have taken a while. Only release after
			// inspecting the checkout again, against the same journal revision.
			if v.canRelease(local) {
				intent.Target, intent.Receipt, intent.BaseHead = v.Pull.Target, v.Receipt, v.Pull.BaseHead
				intent.Release, intent.Verified, intent.Renew = true, v.Sequence, false
				released, err := agentRequest[agentView](ctx, link, "/api/agent", &intent)
				if err != nil {
					if retry, err := again(err); !retry {
						return err
					}
					continue
				}
				v = released
			}
		}
		if stop, err := answer(v.plan(local)); stop {
			return err
		}
	}
}

// notShownWait is how long to wait before looking for a push again.
const notShownWait = 10 * time.Second

// notShown is the next step while GitHub does not show a push that origin took.
func (v agentView) notShown(local agentCheckout, sent string) agentReport {
	r, soon := v.plan(local), v.Now.Add(notShownWait)
	r.Action, r.Reason, r.Push, r.RecheckAfter, r.Converged = "hold", "the push has arrived, but GitHub does not show it on the pull request yet", nil, &soon, false
	if local.head == sent && !local.dirty {
		r.Action, r.LocalWork, r.LocalWorkReason = "wait", false, ""
	}
	return r
}

// canRelease reports a claim that needed no commit after all.
func (v agentView) canRelease(local agentCheckout) bool {
	w, p := v.Work, v.Pull
	return v.Action == "done" && v.Receipt != 0 && w != nil && w.Commit == "" && w.Target == p.Target &&
		!w.CancelRequested && !w.Expired && !w.Dirty && !local.dirty && local.head == p.Head && !v.Unverified &&
		w.Branch == p.Branch && w.BaseBranch == p.BaseBranch && w.BaseHead == p.BaseHead && w.Stack == p.Stack && w.PolicyRevision == v.PolicyRevision
}
