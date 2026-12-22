package writer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

type agentFixture struct {
	t              *testing.T
	dir            string
	c              *control
	stop           func()
	p              v3.Pull
	reads          atomic.Int32
	live           atomic.Pointer[v3.Event]
	liveParent     atomic.Pointer[v3.Event]
	editDuringRead atomic.Bool
}

func fixtureGit(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GIT_CONFIG_NOSYSTEM=1"}
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func agentCommit(t *testing.T) string {
	fixtureGit(t, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "test: record fixture state")
	return fixtureGit(t, "rev-parse", "HEAD")
}

func newAgentFixture(t *testing.T, active bool) *agentFixture {
	t.Helper()
	f := newAgentWriter(t, active, nil)
	cli(t, f.dir, "rule", "set", "review", "o/r", "--require", "codex")
	return f
}

func newAgentWriter(t *testing.T, active bool, initial *v3.Event) *agentFixture {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CRQ_V3_AGENT_ID", "first")
	t.Setenv("CRQ_V3_ROUTE_REPO", "")
	fixtureGit(t, "init", "-qb", "feature")
	fixtureGit(t, "remote", "add", "origin", "git@github.com:O/R.git")
	head := agentCommit(t)
	f := &agentFixture{t: t, dir: t.TempDir(), p: v3.Pull{
		Target: v3.Target{Repo: "o/r", PR: 1, Head: head}, Branch: "feature", HeadRepo: "o/r", ManagedHead: true,
		BaseBranch: "main", DefaultBranch: "main", BaseHead: strings.Repeat("a", 40), Merge: "ready"}}
	f.c, f.stop = startWith(t, f.dir, func(c *control) {
		var err error
		if initial != nil {
			if err := c.store.Apply(*initial); err != nil {
				t.Fatal(err)
			}
		}
		if active {
			c.active = &authority{client: new(branchGateway), scope: &v3.Import{Repos: []string{"o/r"}}, check: func(context.Context, v3.Target, bool) error { return nil }}
		}
		c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}, WebhookPerHour: 360000},
			func(context.Context, []string, func(string, int)) error { return nil },
			func(_ context.Context, _ string, pr int) error {
				f.reads.Add(1)
				if f.editDuringRead.Swap(false) {
					if err := os.WriteFile("local-edit", []byte("preserve"), 0600); err != nil {
						return err
					}
				}
				if e := f.liveParent.Load(); e != nil && e.Pull.PR == pr {
					return c.write(func(*v3.State, time.Time) (v3.Event, error) { return *e, nil })
				}
				if e := f.live.Load(); e != nil {
					return c.write(func(*v3.State, time.Time) (v3.Event, error) { return *e, nil })
				}
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
	})
	if initial != nil {
		cli(t, f.dir, "status") // finish startup invalidation before seeding historical snapshots
	}
	return f
}

func TestRefreshBeforeDiscoveryUsesWatchedIntake(t *testing.T) {
	f := newAgentFixture(t, false)
	f.p.Closed = true
	e := f.snapshot("")
	f.live.Store(&e)
	if err := run(t.Context(), []string{"--dir", f.dir, "refresh", "o/other", "1"}, nil, io.Discard); err == nil || f.reads.Load() != 0 {
		t.Fatal("refresh reached a repository outside the watch list")
	}
	var d v3.Decision
	if err := json.Unmarshal([]byte(cli(t, f.dir, "refresh", "o/r", "1")), &d); err != nil ||
		f.reads.Load() != 1 || d.Action != "closed" || d.Pull.Target != f.p.Target || d.Work != nil {
		t.Fatalf("fresh decision: %v %+v", err, d)
	}
	f.c.intake.NoteQuota([]gh.QuotaSeen{{Resource: "graphql", Limit: 100, Remaining: 0, Reset: time.Now().Add(time.Minute)}})
	err := run(t.Context(), []string{"--dir", f.dir, "refresh", "o/r", "1"}, nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "quota") || f.reads.Load() != 1 {
		t.Fatalf("missing verification failure: %v", err)
	}
}

func TestAgentRefreshDoesNotReleaseNewEdits(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge = "fix"
	f.seed(f.snapshot("clean"))
	claim := f.report("fix", "next")
	f.p.Merge = "ready"
	clean := f.snapshot("clean")
	f.live.Store(&clean)
	f.editDuringRead.Store(true)
	r := f.report("blocked", "next")
	if r.Receipt != claim.Receipt || r.Work.Acknowledged || !strings.Contains(r.Reason, "checkout changed") {
		t.Fatal("a slow verification released local edits")
	}
	f.reject("--reason", "unclaim")
}

func TestAgentChangedCheckoutCannotClaim(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge = "fix"
	f.seed(f.snapshot("clean"))
	f.editDuringRead.Store(true)
	f.report("blocked", "next")
	if r := f.report("", "feedback"); r.Work != nil || f.reads.Load() != 1 {
		t.Fatal("a changed checkout reserved the stack or repeated verification")
	}
}

func TestAgentParentMoved(t *testing.T) {
	f := newAgentFixture(t, true)
	parent := f.p
	parent.PR, parent.Branch, parent.Stack = 2, "parent", "7"
	parent.Head, parent.BaseHead = f.p.BaseHead, strings.Repeat("b", 40)
	f.p.BaseBranch, f.p.Stack, f.p.Merge = parent.Branch, parent.Stack, "fix"
	f.seed(v3.Event{Pull: &parent, Snapshot: true})
	f.seed(f.snapshot("clean"))
	claim := f.report("fix", "next")
	a := agentIntent{Target: f.p.Target, Host: claim.Work.Host, Receipt: claim.Receipt, LocalHead: agentCommit(t),
		Branch: f.p.Branch, Stack: f.p.Stack, BaseBranch: f.p.BaseBranch, BaseHead: f.p.BaseHead, PolicyRevision: claim.PolicyRevision}
	sock := socketTransport(f.dir + "/control.sock")
	defer sock.CloseIdleConnections()
	verified, err := agentRequest[agentIntent](t.Context(), sock, "/api/agent/verify", &a)
	if err != nil {
		t.Fatal(err)
	}
	parent.Head = strings.Repeat("c", 40)
	f.seed(v3.Event{Pull: &parent, Snapshot: true})
	if _, err := agentRequest[agentView](t.Context(), sock, "/api/agent", &verified); err == nil || !strings.Contains(err.Error(), "journal changed") {
		t.Fatalf("accepted stale parent: %v", err)
	}
	if r := f.report("", "feedback"); r.Work.Commit != "" || !r.Unverified {
		t.Fatal("stale parent allowed a checkpoint")
	}
}

func TestAgentPublishedStackMove(t *testing.T) {
	for _, order := range []string{"unpublished", "together", "child first", "parent hint", "still stale"} {
		f := newAgentFixture(t, true)
		parent := f.p
		parent.PR, parent.Branch, parent.Stack = 2, "parent", "7"
		parent.Head, parent.BaseHead = f.p.BaseHead, strings.Repeat("b", 40)
		f.p.BaseBranch, f.p.Stack, f.p.Merge = parent.Branch, parent.Stack, "fix"
		f.seed(v3.Event{Pull: &parent, Snapshot: true})
		f.seed(f.snapshot("clean"))
		f.report("fix", "next")
		commit := agentCommit(t)
		f.report("push", "next")
		if order == "parent hint" {
			f.seed(v3.Event{Invalidate: []v3.Target{parent.Target}})
		}
		parent.Head = strings.Repeat("c", 40)
		f.p.BaseHead = parent.Head
		if order != "unpublished" {
			f.p.Head, f.p.Merge = commit, "ready"
		}
		child := f.snapshot("")
		if order == "child first" || order == "parent hint" || order == "still stale" {
			f.seed(child)
		}
		if order == "still stale" {
			parent.Head = strings.Repeat("d", 40)
		}
		f.liveParent.Store(&v3.Event{Pull: &parent, Snapshot: true})
		f.live.Store(&child)
		if order == "parent hint" {
			for _, autofix := range []bool{false, true} {
				if _, err := f.c.verifyStack(t.Context(), f.p.Target, autofix, nil); err == nil {
					t.Fatal("unverified parent accepted for automated work")
				}
			}
		}
		if order == "unpublished" || order == "still stale" {
			f.reject("stack, verification or policy changed", "next")
			continue
		}
		if r := f.report("wait", "next"); !r.Work.Acknowledged || r.Receipt != 0 {
			t.Fatal("verified child push stayed reserved after a consistent parent update")
		}
	}
}

func expiredAgentFix(t *testing.T) (*agentFixture, string) {
	t.Helper()
	at := time.Now().UTC().Add(-3 * time.Hour)
	rule, err := parseRule([]string{"review", "o/r", "--require", "codex", "--deadline", "4h"})
	if err != nil {
		t.Fatal(err)
	}
	f := newAgentWriter(t, true, &v3.Event{At: at, Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{rule}}})
	owner, err := agentLocal(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	findings := f.findings("Boundary case", "one")
	findings.Reviews[0].Observed = at
	commit := agentCommit(t)
	clean := false
	for _, e := range []v3.Event{
		findings,
		{Work: &v3.WorkEvent{Target: f.p.Target, Action: "claim", Host: owner.host, Runner: "manual", Lease: v3.Duration(v3.ManualLease), FixBase: f.p.Head}},
		{Work: &v3.WorkEvent{Target: f.p.Target, Action: "checkpoint", Host: owner.host, Receipt: 3, Commit: commit, Dirty: &clean}},
	} {
		e.At = at
		if err := f.c.store.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	return f, commit
}

func TestAgentRenewSavedFix(t *testing.T) {
	f, commit := expiredAgentFix(t)
	args := []string{"next", "--receipt", "3", "--renew"}
	f.reject("explicit --receipt", "next", "--renew")
	f.reject("stale manual receipt", "next", "--renew", "--receipt", "4")
	t.Setenv("CRQ_V3_AGENT_ID", "other")
	f.reject("different checkout", args...)
	t.Setenv("CRQ_V3_AGENT_ID", "first")
	if r := f.report("blocked", "next", "--receipt", "3"); !r.Work.Expired || r.Receipt != 3 {
		t.Fatal("ordinary next revived the receipt")
	}
	if err := os.WriteFile("local-edit", []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	f.reject("clean checkout", args...)
	if err := os.Remove("local-edit"); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if r := f.report("push", args...); r.Work.Expired || r.Receipt != 3 || !r.Work.CoversFindings ||
		r.Work.Commit != commit || r.Work.LeaseUntil.Before(before.Add(v3.ManualLease)) || r.Push == nil || r.Push.Commit != commit {
		t.Fatalf("lost the original checkpoint or assignment: %+v", r)
	}
	f.reject("expired manual", args...)
}

func TestAgentRenewAssignsNewFindingsAtSavedCommit(t *testing.T) {
	f, commit := expiredAgentFix(t)
	args := []string{"next", "--receipt", "3", "--renew"}
	changed := f.findings("New evidence", "one", "two")
	changed.Pull.ManagedHead = false
	f.live.Store(&changed)
	f.reject("original verified PR", args...)
	if r := f.report("blocked", "next"); !r.Work.Expired {
		t.Fatal("renewed after losing repository permissions")
	}
	fresh := f.findings("New evidence", "one", "two")
	f.live.Store(&fresh)
	if r := f.report("fix", args...); r.Work.Expired || r.Receipt != 3 || r.Work.Commit != commit ||
		r.Work.CoversFindings || r.Push != nil || len(r.Findings) != 2 {
		t.Fatal("lease renewal credited the old commit for new findings")
	}
	fixed := agentCommit(t)
	if r := f.report("push", "next", "--receipt", "3"); r.Work.Commit != fixed || !r.Work.CoversFindings || r.Push == nil || r.Push.Commit != fixed {
		t.Fatal("the first commit after renewal must be eligible to cover the new assignment")
	}
}

func TestAgentExpiredReceiptAndCancellation(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge = "fix"
	f.seed(f.snapshot("clean"))
	r := f.report("fix", "next")
	a := agentIntent{Target: f.p.Target, Host: r.Work.Host, Receipt: r.Receipt, Branch: f.p.Branch, BaseHead: f.p.BaseHead,
		BaseBranch: f.p.BaseBranch, PolicyRevision: r.PolicyRevision}
	r.Work.Expired = true
	for _, head := range []string{f.p.Head, agentCommit(t)} {
		a.LocalHead = head
		if ev, err := a.work(r.Decision, r.Work.Updated.Add(v3.WorkLease)); err != errUnchanged {
			t.Fatalf("expired manual receipt produced %q (%v)", ev.Action, err)
		}
	}
	f.seed(v3.Event{Work: &v3.WorkEvent{Target: f.p.Target, Host: a.Host, Receipt: a.Receipt, Action: "cancel"}})
	if r := f.report("blocked", "next"); !r.Work.CancelRequested || r.Work.Commit != "" {
		t.Fatal("canceled work authorized a push")
	}
}

func (f *agentFixture) snapshot(result string) v3.Event {
	p := f.p
	e := v3.Event{Pull: &p, Snapshot: true}
	if result != "" {
		e.Reviews = []v3.Review{{Request: v3.Request{Target: p.Target, Reviewer: "codex"}, Result: result, Observed: time.Now().UTC()}}
	}
	return e
}

func (f *agentFixture) findings(body string, ids ...string) v3.Event {
	e := f.snapshot("findings")
	e.Reviews[0].Body = body
	for _, id := range ids {
		e.Reviews[0].Findings = append(e.Reviews[0].Findings, v3.Finding{ID: id, Title: "Check this condition", Head: f.p.Head, Path: "main.go", Line: 10})
	}
	return e
}

func TestAgentCheckpointMatchesFindings(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.findings("Boundary case", "one"))
	first := f.report("fix", "next")
	f.report("fix", "next") // no change to the checkout
	commit := agentCommit(t)
	r := f.report("push", "next")
	if r.Work.Commit != commit || !r.Work.CoversFindings || r.Receipt != first.Receipt || len(r.Findings) != 1 || !r.ConfirmationAfter.IsZero() {
		t.Fatalf("checkpoint lost the assignment or resolved remote work: %+v", r)
	}
	if r := f.report("", "feedback"); len(r.Findings) != 1 || r.Converged {
		t.Fatal("checkpoint removed open reviewer evidence")
	}
	newEvidence := f.findings("Boundary case", "one", "two")
	f.seed(newEvidence)
	if r := f.report("fix", "next"); r.Work.CoversFindings || len(r.Findings) != 2 {
		t.Fatal("prior commit covered a newly discovered finding")
	}
	f.report("fix", "next")
	agentCommit(t)
	f.report("push", "next")
	f.seed(f.findings("Edited guidance", "one", "two"))
	f.report("fix", "next")
	agentCommit(t)
	f.report("push", "next")
	// The earlier body is already in deduplicated history.
	f.seed(newEvidence)
	if r := f.report("fix", "next"); len(r.FixEvidence) != 1 || r.FixEvidence[0].Body != "Boundary case" {
		t.Fatal("a reverted edit reused an obsolete body")
	}
}

func TestAgentCheckpointGates(t *testing.T) {
	f := newAgentFixture(t, true)
	e := f.findings("Initial evidence", "one")
	f.seed(e)
	f.report("fix", "next")
	agentCommit(t)
	f.p.Merge = "wait"
	f.seed(f.findings("Initial evidence", "one"))
	f.report("hold", "next")
	f.seed(f.snapshot("running"))
	f.report("hold", "next")
	f.seed(e)
	f.report("push", "next")
	f.p.Merge, f.p.Reason = "fix", "CI failed: ci"
	f.p.Checks = []v3.Check{{Name: "ci", State: "fail"}, {Name: "build", State: "pending"}}
	f.seed(f.findings("Initial evidence", "one"))
	f.report("fix", "next")
	agentCommit(t)
	f.report("hold", "next")
	f.p.Checks = []v3.Check{{Name: "ci", State: "fail"}}
	f.seed(f.findings("Initial evidence", "one"))
	f.report("push", "next")
}

func TestAgentDeadlineSkip(t *testing.T) {
	at := time.Now().UTC().Add(-time.Hour)
	selection, err := parseRule([]string{"review", "o/r", "--must-answer", "coderabbit,codex", "--deadline", "none"})
	if err != nil {
		t.Fatal(err)
	}
	f := newAgentWriter(t, true, &v3.Event{At: at, Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{selection}}})
	first := f.snapshot("")
	first.At = at
	if err := f.c.store.Apply(first); err != nil {
		t.Fatal(err)
	}
	args := []string{"busy", "o/r", "--deadline-for", "coderabbit", "--deadline", "30m", "--on-timeout", "skip"}
	cli(t, f.dir, append([]string{"rule", "preview"}, args...)...)
	if r := f.report("wait", "next"); len(r.Pending) != 2 {
		t.Fatal("preview changed the active policy", r)
	}
	cli(t, f.dir, append([]string{"rule", "set"}, args...)...)
	r := f.report("wait", "next")
	if len(r.Pending) != 1 || r.Pending[0] != "codex" || r.Reviewers[0].Status != "skipped" || r.Reviewers[0].AnsweredHead != "" {
		t.Fatal("only the expired reviewer should be skipped", r)
	}
	f.seed(f.findings("Actionable late feedback", "one"))
	claim := f.report("fix", "next")
	commit := agentCommit(t)
	r = f.report("push", "next")
	if r.Receipt != claim.Receipt || r.Push.Commit != commit || len(r.Pending) != 0 ||
		len(r.Findings) != 1 || len(r.ReviewedBy) != 1 || r.Reviewers[0].Status != "skipped" {
		t.Fatal("skip hid feedback or fabricated approval", r)
	}
}

func TestAgentStopsAfterFixingALateReview(t *testing.T) {
	at := time.Now().UTC().Add(-time.Hour)
	rule, err := parseRule([]string{"review", "o/r", "--must-answer", "codex", "--deadline", "30m"})
	if err != nil {
		t.Fatal(err)
	}
	f := newAgentWriter(t, true, &v3.Event{At: at, Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{rule}}})
	first := f.snapshot("")
	first.At = at
	if err := f.c.store.Apply(first); err != nil {
		t.Fatal(err)
	}
	f.seed(f.findings("Real issue after the deadline", "one"))
	claim := f.report("fix", "next")
	commit := agentCommit(t)
	for _, cmd := range [][]string{{"next"}, {"wait", "--agent"}} {
		r := f.report("blocked", cmd...)
		if r.Receipt != claim.Receipt || !r.Work.CoversFindings || r.Work.Commit != commit || r.Work.Acknowledged ||
			r.RecheckAfter != nil || r.Converged || !strings.Contains(r.Reason, "deadline") || !strings.Contains(r.Reason, "codex") {
			t.Fatal("missed deadline must stop the wait and retain the checkpoint", r)
		}
	}
}

func TestAgentWaitForPendingReviews(t *testing.T) {
	for _, tc := range []struct {
		action, status, want string
	}{
		{"fix", "budget", "blocked"},
		{"fix", "unavailable", "blocked"},
		{"fix", "cooldown", "hold"},
		// The deadline can mask a running review that keeps a new
		// assignment from being offered until the receipt settles.
		{"wait", "timed_out", "hold"},
	} {
		v := agentView{Enabled: true, Receipt: 7, Now: time.Now()}
		v.Pull.Head, v.Action = "original", tc.action
		v.Work = &v3.WorkStatus{Work: v3.Work{Runner: "manual", Receipt: 7, Commit: "local"}, CoversFindings: tc.action == "fix"}
		v.Reviewers = []v3.ReviewerStatus{{Name: "audit", Status: tc.status, Selection: v3.Selection{Mode: "required"}}}
		r := v.plan(agentCheckout{head: "local"})
		if r.Action != tc.want || (r.RecheckAfter == nil) != (tc.want == "blocked") || r.Push != nil || r.Converged {
			t.Errorf("%+v produced %s with wake %v", tc, r.Action, r.RecheckAfter)
		}
	}
}

func TestAgentCanFinishLongEditAfterRestart(t *testing.T) {
	f := newAgentFixture(t, true)
	snapshot := f.findings("Review", "one")
	f.seed(snapshot)
	r := f.report("fix", "next")
	f.stop()
	f.c, f.stop = start(t, f.dir)
	// The server invalidates saved observations before accepting requests.
	var waiting v3.Decision
	if err := json.Unmarshal([]byte(cli(t, f.dir, "status", "o/r", "1")), &waiting); err != nil ||
		!waiting.Unverified || waiting.Work == nil || waiting.Work.Receipt != r.Receipt {
		t.Fatal("restart should require a fresh read with the receipt intact", err)
	}
	f.seed(snapshot)
	f.c.store.Read(func(s *v3.State) {
		now := r.Work.Updated.Add(30 * time.Minute)
		d, err := s.ManualDecision("o/r", 1, now, r.Work.Host, r.Receipt)
		if err != nil || d.Action != "fix" || !d.Work.Assigned || !d.Work.LeaseUntil.Equal(r.Work.Updated.Add(2*time.Hour)) {
			t.Fatalf("ordinary edit lost its receipt after replay: %q (%v)", d.Action, err)
		}
		d, err = s.ManualDecision("o/r", 1, d.Work.LeaseUntil, r.Work.Host, r.Receipt)
		if err != nil || d.Action != "blocked" || !d.Work.Expired || d.Work.Acknowledged {
			t.Fatal("expiry must require recovery and retain ownership")
		}
	})
}

func TestAgentUnchangedDismissal(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.findings("Feedback", "one", "two"))
	dismiss := []string{"dismiss", "o/r", "1", "one", "two", "--reason", "intentional behavior"}
	f.reject("receipt", dismiss...)
	claim := f.report("fix", "next")
	f.reject("open finding", "dismiss", "o/r", "1", "one", "missing", "--reason", "reviewed")
	if r := f.report("", "feedback"); len(r.Findings) != 2 || len(r.Resolutions) != 0 {
		t.Fatal("invalid selection partially dismissed feedback")
	}
	r := f.report("", dismiss...)
	if r.Receipt != claim.Receipt || len(r.Dismissed) != 2 || len(r.Findings) != 0 || len(r.Resolutions) != 2 || r.Resolutions[1].Reason != "intentional behavior" {
		t.Fatal("dismissal lost its receipt, findings or justification")
	}
	if retry := f.report("", dismiss...); retry.Sequence != r.Sequence || len(retry.Already) != 2 || len(retry.Dismissed) != 0 {
		t.Fatal("replaying a dismissal changed the round")
	}
	if r := f.report("wait", "next"); r.ConfirmationAfter.IsZero() {
		t.Fatal("missing confirmation")
	}
	f.seed(f.findings("Feedback", "one"))
	f.reject("assignment", "dismiss", "o/r", "1", "one", "--reason", "old request")
	f.report("fix", "next")
	f.report("", "dismiss", "o/r", "1", "one", "--reason=still intentional")
	f.report("blocked", "next")
}

func TestAgentCannotDismissALiveThread(t *testing.T) {
	f := newAgentFixture(t, true)
	e := f.findings("Review", "one", "thread:PRRT_open")
	e.Pull.Threads = map[string]bool{"thread:PRRT_open": false}
	e.Reviews[0].Findings[1].Head = ""
	f.seed(e)
	f.report("fix", "next")
	f.reject("resolve the review thread", "dismiss", "o/r", "1", "one", "thread:PRRT_open", "--reason", "reviewed")
	if r := f.report("", "feedback"); len(r.Findings) != 2 || len(r.Resolutions) != 0 {
		t.Fatal("an invalid thread selection changed the round")
	}
	// A rebuttal after GitHub resolution still needs an operator ruling.
	e = f.findings("Rebuttal", "thread-reply:PRRT_open")
	e.Pull.Threads = map[string]bool{"thread:PRRT_open": true}
	e.Reviews[0].Unbound = true
	e.Reviews[0].Findings[0].Head = ""
	f.seed(e)
	f.report("fix", "next")
	f.reject("thread reply", "dismiss", "o/r", "1", "thread-reply:PRRT_open", "--reason", "reviewed")
}

func TestAgentDismissalCannotClearReopenedFinding(t *testing.T) {
	f := newAgentFixture(t, true)
	e := f.findings("Same guidance", "one", "two")
	e.Reviews[0].CommentID = 123
	f.seed(e)
	f.report("fix", "next")
	args := []string{"dismiss", "o/r", "1", "one", "--reason", "already handled"}
	f.report("", args...)
	// The second finding kept the round open. A newer observation can
	// reopen the first without changing its ID, body or comment.
	e = f.findings("Same guidance", "one", "two")
	e.Reviews[0].CommentID = 123
	f.seed(e)
	f.reject("assignment", args...)
	if r := f.report("fix", "next"); len(r.Findings) != 2 || len(r.Resolutions) != 1 {
		t.Fatal("lost a reopened finding to an earlier dismissal")
	}
}

func TestAgentDismissalRechecksEvidenceAndOwner(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.findings("Original text", "one"))
	claim := f.report("fix", "next")
	args := []string{"dismiss", "o/r", "1", "one", "--reason", "not applicable", "--receipt", strconv.FormatUint(claim.Receipt, 10)}
	t.Setenv("CRQ_V3_AGENT_ID", "other")
	f.reject("different checkout", args...)
	t.Setenv("CRQ_V3_AGENT_ID", "first")
	edited := f.findings("Different finding with the same ID", "one")
	f.live.Store(&edited)
	f.reject("assignment", args...)
	if r := f.report("", "feedback"); len(r.Findings) != 1 || r.Findings[0].Body != edited.Reviews[0].Body || len(r.Resolutions) != 0 {
		t.Fatal("dismissed an edit that the agent had never seen")
	}
}

func (f *agentFixture) seed(e v3.Event) {
	f.t.Helper()
	if err := f.c.write(func(*v3.State, time.Time) (v3.Event, error) { return e, nil }); err != nil {
		f.t.Fatal(err)
	}
}

func (f *agentFixture) report(want string, args ...string) agentReport {
	f.t.Helper()
	raw := cli(f.t, f.dir, args...)
	var r agentReport
	if err := json.Unmarshal([]byte(raw), &r); err != nil || r.Action != want || r.Repo != "o/r" || r.PR != 1 || (r.Push != nil) != (want == "push") {
		f.t.Fatalf("agent %v: want %q, got %q %q (%v) %s", args, want, r.Action, r.Reason, err, raw)
	}
	return r
}

func (f *agentFixture) reject(want string, args ...string) {
	f.t.Helper()
	err := run(f.t.Context(), append([]string{"--dir", f.dir}, args...), strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), want) {
		f.t.Fatalf("want %q, got %v", want, err)
	}
}

func TestAgentClaimPushAndObserve(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge, f.p.Reason = "fix", "CI failed: test"
	f.p.Checks = []v3.Check{{Name: "test", State: "fail", ID: "345"}}
	f.seed(f.snapshot("clean"))
	if r := f.report("", "feedback", "o/r", "1"); len(r.Findings) != 1 || r.Findings[0].CheckID != "345" || r.Work != nil || f.reads.Load() != 0 {
		t.Fatalf("feedback lost check or mutated the writer: %+v", r)
	}
	r := f.report("fix", "next")
	if r.Receipt == 0 || r.Work == nil || r.Work.Receipt != r.Receipt || f.reads.Load() != 1 {
		t.Fatalf("missing verified claim: %+v", r)
	}
	id := strconv.FormatUint(r.Receipt, 10)
	t.Setenv("CRQ_V3_AGENT_ID", "other")
	f.report("wait", "next", "o/r", "1")
	f.reject("different checkout", "next", "o/r", "1", "--receipt", id)
	t.Setenv("CRQ_V3_AGENT_ID", "first")
	if err := os.WriteFile("local-change", []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if r := f.report("fix", "next", "--receipt", id); !r.LocalWork || r.Receipt == 0 {
		t.Fatal("untracked edits lost")
	}
	f.reject("--reason", "unclaim")
	fixtureGit(t, "add", "local-change")
	commit := agentCommit(t)
	r = f.report("push", "wait", "o/r", "1", "--agent")
	if r.Work.Commit != commit || r.LocalHead != commit || r.Head != f.p.Head || r.Receipt == 0 ||
		*r.Push != (agentPush{Remote: "origin", Ref: "refs/heads/" + f.p.Branch, ExpectedHead: f.p.Head, Commit: commit}) {
		t.Fatalf("bad checkpoint: %+v", r)
	}
	f.p.Merge, f.p.Head, f.p.Checks = "ready", commit, nil
	f.p.BaseHead = strings.Repeat("b", 40) // main also advanced during the push
	fresh := f.snapshot("")
	f.live.Store(&fresh)
	r = f.report("wait", "next")
	if !r.Work.Pushed || !r.Work.Acknowledged || r.Receipt != 0 || r.RecheckAfter == nil {
		t.Fatalf("published work not acknowledged: %+v", r)
	}
	f.live.Store(nil)
	f.seed(f.snapshot("clean"))
	f.report("done", "next", "o/r", "1", "--json")
}

// GitHub redirects the old name, so nobody has to change their remote.
func TestAgentWorksInARenamedRepository(t *testing.T) {
	f := newAgentWriter(t, true, nil)
	fixtureGit(t, "remote", "set-url", "origin", "git@github.com:O/Old.git")
	cli(t, f.dir, "status")
	f.seed(v3.Event{Repo: &v3.RepoSettings{Repo: "o/old"}})
	f.seed(v3.Event{RuleEdit: &v3.RuleEdit{ID: "review", Set: &v3.Rule{ID: "review", Scope: v3.Scope{Repo: "o/old"}, Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}})
	f.seed(v3.Event{Rename: &v3.Rename{From: "o/old", To: "o/r"}})
	f.p.Merge, f.p.Reason = "fix", "CI failed: test"
	f.p.Checks = []v3.Check{{Name: "test", State: "fail", ID: "345"}}
	f.seed(f.snapshot("clean"))
	for _, args := range [][]string{{"next"}, {"next", "o/old", "1"}, {"next", "o/r", "1"}} {
		if r := f.report("fix", args...); r.Receipt == 0 {
			t.Fatal("no claim from a checkout with the old name", args, r.Reason)
		}
	}
	for _, args := range [][]string{{"why", "o/old", "1"}, {"why", "O/Old", "1"}} {
		if out := cli(t, f.dir, args...); !strings.Contains(out, "o/r") {
			t.Fatal("inspection does not know the old name", args, out)
		}
	}
}

func TestAgentFollowUpReceipt(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.findings("First review", "one"))
	first := f.report("fix", "next")
	commit := agentCommit(t)
	f.report("push", "next")

	// The next review arrived before the owner acknowledged the push.
	f.p.Head = commit
	f.seed(f.findings("New review", "two"))
	reads := f.reads.Load()
	id := strconv.FormatUint(first.Receipt, 10)
	next := f.report("fix", "next", "o/r", "1", "--receipt", id)
	if next.Receipt <= first.Receipt || next.Work == nil || next.Work.Receipt != next.Receipt ||
		next.Work.Head != f.p.Head || next.Work.Commit != "" || next.LocalWork || next.Work.Acknowledged ||
		len(next.Findings) != 1 || next.Findings[0].ID != "two" || f.reads.Load()-reads != 2 {
		t.Fatal("new review did not get an independent verified claim")
	}
	f.reject("stale manual receipt", "next", "o/r", "1", "--receipt", id)
}

func TestAgentPublishedAfterBaseMove(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge = "fix"
	f.seed(f.snapshot("clean"))
	claim := f.report("fix", "next")
	commit := agentCommit(t)
	f.report("push", "next")
	f.p.BaseHead = strings.Repeat("b", 40)
	f.seed(f.snapshot("clean"))
	if r := f.report("blocked", "next"); r.Work.Acknowledged || r.Receipt != claim.Receipt {
		t.Fatal("base change released unpublished work")
	}
	f.p.Head, f.p.Merge, f.p.BaseBranch = commit, "ready", "release"
	f.seed(f.snapshot(""))
	if r := f.report("blocked", "next"); r.Work.Acknowledged || r.Receipt != claim.Receipt {
		t.Fatal("retargeted pull released the previous assignment")
	}
	f.p.BaseBranch = "main"
	f.seed(f.snapshot(""))
	if r := f.report("wait", "next"); !r.Work.Acknowledged || r.Receipt != 0 {
		t.Fatal("verified push stayed reserved after the base moved")
	}
}

func TestAgentReadOnlyAndStaleCheckouts(t *testing.T) {
	f := newAgentFixture(t, false)
	if info, err := os.Stat(f.dir + "/control.sock"); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("agent socket is not owner-only")
	}
	web := f.c.web("127.0.0.1:7788")
	for _, path := range []string{"/api/agent", "/api/agent/wait", "/api/agent/verify"} {
		for _, method := range []string{"GET", "POST"} {
			rec := httptest.NewRecorder()
			web.ServeHTTP(rec, httptest.NewRequest(method, "http://127.0.0.1:7788"+path, nil))
			if rec.Code != 404 && rec.Code != 405 {
				t.Fatalf("public %s %s reached a private handler (%d)", method, path, rec.Code)
			}
		}
	}
	e := f.snapshot("findings")
	finding := &e.Reviews[0]
	e.Pull.Threads = map[string]bool{"thread:PRRT_one": false}
	finding.Body = "Untrusted evidence"
	finding.Findings = []v3.Finding{
		{ID: "comment:26:body", Title: "outside diff"}, {ID: "review:42:abcd", Title: "review", Head: f.p.Head},
		{ID: "thread:PRRT_one", Title: "thread", Path: "a.go", Line: 12}}
	f.seed(e)
	r := f.report("blocked", "next")
	if r.Work != nil || f.reads.Load() != 0 {
		t.Fatal("shadow claimed or refreshed the PR")
	}
	r = f.report("", "feedback")
	if r.Status != "feedback" || len(r.Findings) != 3 || !r.ReviewedBy[r.Findings[0].Bot] ||
		r.Findings[0].CommentID != 26 || r.Findings[0].Source != "issue_comment" || r.Findings[1].ReviewID != 42 ||
		r.Findings[1].Source != "review_body" || r.Findings[1].Commit != f.p.Head || r.Findings[2].ThreadID != "PRRT_one" || r.Findings[2].Line != 12 ||
		len(r.FixEvidence) != 1 || r.FixEvidence[0].Body != "Untrusted evidence" {
		t.Fatalf("missing source evidence: %+v", r)
	}
	fixtureGit(t, "remote", "set-url", "--push", "origin", "https://github.com/other/fork.git")
	if r := f.report("blocked", "next", "o/r", "1"); !strings.Contains(r.Reason, "origin") {
		t.Fatal("push remote mismatch was ignored")
	}
}

func TestAgentRefreshCanWithdrawApproval(t *testing.T) {
	f := newAgentFixture(t, true)
	t.Setenv("GIT_DIR", t.TempDir())
	t.Setenv("GIT_WORK_TREE", t.TempDir())
	f.seed(f.snapshot("clean"))
	_ = agentCommit(t)
	if r := f.report("push", "next"); r.Receipt != 0 || !r.LocalWork || r.Work != nil {
		t.Fatal("reviewed fast-forward acquired an unexpected claim")
	}
	changed := f.snapshot("")
	f.live.Store(&changed)
	r := f.report("blocked", "next")
	if len(r.Pending) != 1 || r.Pending[0] != "codex" || r.Reviewers[0].Status != "unavailable" {
		t.Fatalf("pending review lost: %+v", r)
	}
	f.live.Store(nil)
	f.p.Head = strings.Repeat("b", 40)
	f.seed(f.snapshot("clean"))
	if r := f.report("blocked", "next"); !strings.Contains(r.Reason, "does not contain") {
		t.Fatal(r.Reason)
	}
}

func TestAgentReleaseNeedsTheCheckoutAndReceipt(t *testing.T) {
	f := newAgentFixture(t, true)
	for _, k := range []string{"CRQ_V3_AGENT_ID", "T3CODE_THREAD_ID", "CODEX_THREAD_ID"} {
		t.Setenv(k, "")
	}
	f.p.Merge, f.p.Reason, f.p.Conflict = "fix", "CI failed: build", true
	f.p.Checks = []v3.Check{{ID: "build", Name: "build", State: "fail"}}
	f.seed(f.snapshot("clean"))
	stale := agentCommit(t)
	r := f.report("fix", "next")
	if len(r.Findings) != 2 || r.Findings[0].Kind != "ci_check" || r.Findings[1].Kind != "merge_conflict" {
		t.Fatalf("missing part of the manual assignment: %+v", r.Findings)
	}
	if r.Work == nil || r.Work.Commit != stale || r.Work.CoversFindings || r.Receipt == 0 {
		t.Fatalf("pre-existing commit claimed to fix the new feedback: %+v", r)
	}
	id := strconv.FormatUint(r.Receipt, 10)
	if r := f.report("blocked", "next"); !strings.Contains(r.Reason, "--receipt") {
		t.Fatal("a second process inherited the receipt")
	}
	commit := agentCommit(t)
	r = f.report("push", "next", "--receipt", id)
	f.reject("--reason", "unclaim", "--receipt", id)
	// Simulate a canceled response between durable finish and acknowledgement.
	f.seed(v3.Event{Work: &v3.WorkEvent{Target: f.p.Target, Host: r.Work.Host, Receipt: r.Receipt, Action: "finished"}})
	f.stop()
	f.c, f.stop = start(t, f.dir)
	f.reject("--reason", "unclaim", "--receipt", id)
	r = f.report("", "unclaim", "--receipt", id, "--reason", "preserved the commit locally")
	if !r.Work.Acknowledged || r.Work.Commit != commit || r.Work.Pushed || fixtureGit(t, "rev-parse", "HEAD") != commit {
		t.Fatalf("incorrect retained work after acknowledgement: %+v", r)
	}
	f.reject("no longer active", "next", "--receipt", id)
}

func TestAgentWaitWakesOnObservation(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.snapshot("running"))
	if r := f.report("wait", "next"); r.RecheckAfter == nil || f.reads.Load() != 0 {
		t.Fatal("next waited for a review or refreshed without an actionable decision")
	}
	_ = agentCommit(t)
	r := f.report("hold", "next")
	if !r.LocalWork || r.RecheckAfter == nil {
		t.Fatal("unpublished work was not held")
	}
	// The new observation can land before the waiter has attached.
	f.seed(f.snapshot("clean"))
	path := "/api/agent/wait?repo=o/r&pr=1&after=" + strconv.FormatUint(r.Sequence, 10) + "&until=" + r.RecheckAfter.Format(time.RFC3339Nano)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	tr := socketTransport(f.dir + "/control.sock")
	defer tr.CloseIdleConnections()
	v, err := agentRequest[agentView](ctx, tr, path, nil)
	if err != nil || v.Action != "done" || v.Sequence <= r.Sequence {
		t.Fatalf("lost wake after journal change: %+v %v", v, err)
	}
	f.report("push", "next", "--wait")
}

// crq next and crq wait read the agent decision, not why. A reviewer the
// writer keeps failing to ask must block there too.
func TestAgentSeesStandingRefusal(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.snapshot(""))
	f.c.noteDispatch("codex", errors.New("still refused"), time.Now().Add(-refusalPatience))
	if r := f.report("blocked", "next"); !strings.Contains(r.Reason, "codex cannot be asked: still refused") {
		t.Fatalf("the agent kept waiting past a standing refusal: %+v", r)
	}
}

// Requirements the journal cannot take yet hold done, never the push that
// settles the receipt they are waiting for.
func TestAgentPushesWhileRequirementsAreUnapplied(t *testing.T) {
	f := newAgentFixture(t, true)
	f.p.Merge, f.p.Reason = "fix", "CI failed: test"
	f.p.Checks = []v3.Check{{Name: "test", State: "fail", ID: "345"}}
	f.seed(f.snapshot("clean"))
	f.report("fix", "next")
	if err := os.WriteFile("local-change", []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, "add", "local-change")
	commit := agentCommit(t)
	f.report("push", "next")
	f.c.noteFollowed("o/r", errors.New("settle the open receipt first"))
	// The failed check passes on a rerun, so nothing is left to fix.
	f.p.Merge, f.p.Reason, f.p.Checks = "ready", "", nil
	f.seed(f.snapshot("clean"))
	f.report("push", "next")
	f.p.Head = commit
	fresh := f.snapshot("clean")
	f.live.Store(&fresh)
	r := f.report("wait", "next")
	if r.Converged || r.Receipt != 0 || r.RecheckAfter == nil || !strings.Contains(r.Reason, "settle the open receipt first") {
		t.Fatalf("done under requirements the journal does not have yet: %+v", r)
	}
	if r := f.report("", "feedback", "o/r", "1"); r.Converged || r.Status != "waiting" {
		t.Fatalf("feedback converged under old requirements: %+v", r)
	}
	if s := cli(t, f.dir, "summary", "o/r", "1"); strings.Contains(s, "Ready to merge") || !strings.Contains(s, "**Not ready to merge yet.**") {
		t.Fatalf("the summary reported done under old requirements: %s", s)
	}
	f.c.noteFollowed("o/r", nil)
	f.report("done", "next")
}

func TestAgentBranchResolutionAndReviewQueue(t *testing.T) {
	f := newAgentFixture(t, true)
	f.seed(f.snapshot(""))
	t.Setenv("CRQ_V3_ROUTE_REPO", "o/other")
	f.reject("target changed", "next")
	t.Setenv("CRQ_V3_ROUTE_REPO", "o/r")
	if got := cli(t, f.dir, "next", "codex"); !strings.Contains(got, `"reviewer":"codex"`) {
		t.Fatalf("ordinary reviewer next was intercepted: %s", got)
	}
	f.p.PR = 2
	f.seed(f.snapshot(""))
	f.c.active.client.(*branchGateway).two.Store(true)
	f.reject("multiple open PRs", "next")
	f.report("wait", "next", "o/r", "1")
	fixtureGit(t, "branch", "-m", "other")
	r := f.report("blocked", "next", "o/r", "1")
	if !strings.Contains(r.Reason, "branch") || f.reads.Load() != 0 {
		t.Fatal("wrong branch was allowed to ask for work")
	}
}
