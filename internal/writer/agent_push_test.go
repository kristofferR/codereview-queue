package writer

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// claimed is a fixture whose session holds a claim on the first commit.
func claimed(t *testing.T) (*agentFixture, agentReport) {
	t.Helper()
	f := newAgentFixture(t, true)
	f.seed(f.findings("Boundary case", "one"))
	return f, f.report("fix", "next")
}

// arrives puts head on GitHub. The journal has read it already, or the next
// verification is the first to see it.
func (f *agentFixture) arrives(head string, observed bool) {
	f.t.Helper()
	f.p.Head = head
	e := f.snapshot("")
	f.live.Store(&e)
	if observed {
		f.seed(e)
	}
}

// pushes is what git push leaves in the checkout.
func (f *agentFixture) pushes(commit string, ago time.Duration) {
	f.t.Helper()
	log := fixtureGit(f.t, "rev-parse", "--git-path", "logs/refs/remotes/origin/feature")
	fixtureGit(f.t, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "update-ref", "--create-reflog", "refs/remotes/origin/feature", commit)
	entry := fmt.Sprintf("%040d %s Test <test@example.invalid> %d +0000\tupdate by push\n", 0, commit, time.Now().Add(-ago).Unix())
	if err := os.WriteFile(log, []byte(entry), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *agentFixture) settled(want, commit string) agentReport {
	f.t.Helper()
	r := f.report(want, "next")
	if r.Receipt != 0 || r.Work == nil || !r.Work.Acknowledged || !r.Work.Pushed || r.Work.Commit != commit || r.Head != commit {
		f.t.Fatalf("the claim did not end with its push: %s %q %+v", r.Action, r.Reason, r.Work)
	}
	if !strings.Contains(cli(f.t, f.dir, "why", "o/r", "1"), `"action":"review"`) {
		f.t.Fatal("the pushed head is not up for review")
	}
	return r
}

// The session that has a claim pushed, whatever else happened around it.
func TestAgentSettlesItsOwnPush(t *testing.T) {
	for _, observed := range []bool{true, false} { // before next, or by its own read
		for i, tc := range []struct {
			name string
			push func(*agentFixture) string // returns what is on GitHub now
			want string
			hint bool
		}{
			{name: "the commit next asked for", want: "wait", push: func(f *agentFixture) string {
				commit := agentCommit(f.t)
				f.report("push", "next")
				return commit
			}},
			{name: "it joined a stack with the push", want: "wait", push: func(f *agentFixture) string {
				commit := agentCommit(f.t)
				f.report("push", "next")
				f.p.Stack, f.p.StackBase = "7", "main"
				return commit
			}},
			{name: "it got another base with the push", want: "wait", push: func(f *agentFixture) string {
				commit := agentCommit(f.t)
				f.report("push", "next")
				f.p.BaseBranch, f.p.BaseHead = "release", strings.Repeat("b", 40)
				return commit
			}},
			{name: "the checkout moved on", want: "hold", push: func(f *agentFixture) string {
				commit := agentCommit(f.t)
				f.report("push", "next")
				agentCommit(f.t)
				return commit
			}},
			{name: "the next edit has begun", want: "hold", push: func(f *agentFixture) string {
				commit := agentCommit(f.t)
				f.report("push", "next")
				if err := os.WriteFile("local-edit", []byte("more"), 0600); err != nil {
					f.t.Fatal(err)
				}
				return commit
			}},
			{name: "before next asked", want: "wait", hint: true, push: func(f *agentFixture) string {
				return agentCommit(f.t)
			}},
			{name: "before next asked, and the checkout moved on", want: "hold", hint: true, push: func(f *agentFixture) string {
				commit := agentCommit(f.t)
				agentCommit(f.t)
				return commit
			}},
			{name: "more than next asked for", want: "wait", hint: true, push: func(f *agentFixture) string {
				agentCommit(f.t)
				f.report("push", "next")
				return agentCommit(f.t)
			}},
		} {
			t.Run(strconv.Itoa(i), func(t *testing.T) { // a socket's path has to be short
				t.Log(tc.name, "read before:", observed)
				f, _ := claimed(t)
				commit := tc.push(f)
				f.arrives(commit, observed)
				if r := f.settled(tc.want, commit); (r.Hint != "") != tc.hint {
					t.Fatalf("hint %q", r.Hint)
				}
				if r := f.report(tc.want, "next"); r.Hint != "" || r.Receipt != 0 {
					t.Fatal("the settled push came up again", r.Hint)
				}
			})
		}
	}
}

func TestAgentSettlesItsPushAfterTheLease(t *testing.T) {
	for _, observed := range []bool{true, false} {
		for _, args := range [][]string{{"next"}, {"next", "--receipt", "3", "--renew"}} {
			f, _ := expiredAgentFix(t)
			commit := agentCommit(t) // which next never recorded
			f.arrives(commit, observed)
			if r := f.report("wait", args...); r.Receipt != 0 || !r.Work.Acknowledged || r.Work.Commit != commit {
				t.Fatalf("%v left a claim that ran out in the way: %+v", args, r.Work)
			}
		}
	}
}

// Only the session that has the claim can say that a commit is its own.
func TestAgentKeepsAClaimThatDidNotLand(t *testing.T) {
	kept := func(f *agentFixture, receipt uint64, reason string) {
		t.Helper()
		r := f.report("blocked", "next", "o/r", "1")
		if r.Receipt != receipt || r.Work.Acknowledged || !strings.Contains(r.Reason, reason) ||
			!strings.Contains(r.Reason, "crq unclaim --receipt "+strconv.FormatUint(receipt, 10)) {
			t.Fatalf("wrong end of a claim: %q %+v", r.Reason, r.Work)
		}
	}

	f, claim := claimed(t)
	base := claim.Head
	mine := agentCommit(t)
	fixtureGit(t, "checkout", "-q", "--detach", base)
	theirs := fixtureGit(t, "-c", "user.name=Other", "-c", "user.email=other@example.invalid", "commit-tree", "-m", "test: theirs", "-p", base, base+"^{tree}")
	fixtureGit(t, "checkout", "-q", "feature")
	f.arrives(theirs, true)
	kept(f, claim.Receipt, "Somebody else pushed it")
	// Whoever takes that commit in has decided. Nobody has to release anything.
	fixtureGit(t, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "merge", "-q", "-m", "test: take theirs", theirs)
	if fixtureGit(t, "merge-base", "HEAD", mine) != mine {
		t.Fatal("the fixture lost the local fix")
	}
	f.settled("hold", theirs)

	f, claim = claimed(t)
	rewritten := fixtureGit(t, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit-tree", "-m", "test: rewritten", claim.Head+"^{tree}")
	fixtureGit(t, "reset", "-q", "--hard", rewritten)
	f.arrives(rewritten, true)
	kept(f, claim.Receipt, "the branch was rewritten")

	// The push was there, and then the branch went back to where it was.
	f, claim = claimed(t)
	mine = agentCommit(t)
	f.report("push", "next")
	f.p.Head = mine
	f.seed(f.snapshot(""))
	f.arrives(claim.Head, true)
	kept(f, claim.Receipt, "the branch was rewritten")

	f, claim = claimed(t)
	f.arrives(agentCommit(t), true)
	t.Setenv("CRQ_V3_AGENT_ID", "other")
	if r := f.report("blocked", "next"); r.Receipt != 0 || r.Work.Acknowledged || r.Work.Receipt != claim.Receipt || !strings.Contains(r.Reason, "Run crq next in its checkout") {
		t.Fatalf("another session ended the claim: %q %+v", r.Reason, r.Work)
	}
}

// The end of a claim is two records. A restart can come between them, and the
// answer can get lost after both.
func TestAgentSettlesOnceAcrossALostAnswer(t *testing.T) {
	f, claim := claimed(t)
	commit := agentCommit(t)
	f.arrives(commit, true)
	clean := false
	f.seed(v3.Event{Work: &v3.WorkEvent{Target: claim.Work.Target, Host: claim.Work.Host, Receipt: claim.Receipt, Action: "finished", Commit: commit, Dirty: &clean}})
	id := strconv.FormatUint(claim.Receipt, 10)
	first := f.report("wait", "next", "--receipt", id)
	if first.Receipt != 0 || !first.Work.Acknowledged || !first.Work.Pushed {
		t.Fatalf("a restart in between left the claim: %+v", first.Work)
	}
	if r := f.report("wait", "next", "--receipt", id); r.Receipt != 0 || r.Sequence != first.Sequence {
		t.Fatal("the same receipt changed something again")
	}
}

// GitHub can take a moment to show a push that origin has accepted, whatever the
// session does next.
func TestAgentWaitsForItsPushToShow(t *testing.T) {
	for _, later := range []bool{false, true} {
		f, claim := claimed(t)
		commit := agentCommit(t)
		f.report("push", "next")
		f.pushes(commit, 0)
		want := "wait"
		if later {
			agentCommit(t)
			want = "hold"
		}
		r := f.report(want, "next")
		if r.Receipt != claim.Receipt || r.LocalWork != later || r.RecheckAfter == nil || r.RecheckAfter.After(r.Now.Add(time.Minute)) {
			t.Fatalf("wrong wait for a push: %+v", r)
		}
		f.arrives(commit, false)
		f.settled(want, commit)
	}
	// An old push that does not show is a different problem.
	f, _ := claimed(t)
	f.pushes(agentCommit(t), 3*time.Minute)
	f.report("push", "next")
}

// A waiter wakes on every change of the journal. Each of those must not cost a
// read of GitHub.
func TestAgentDoesNotReadGitHubOnEveryWake(t *testing.T) {
	f, _ := claimed(t)
	commit := agentCommit(t)
	f.report("push", "next")
	f.pushes(commit, 0)
	before := f.reads.Load()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"--dir", f.dir, "next", "--wait"}, strings.NewReader(""), io.Discard) }()
	for range 20 {
		f.seed(v3.Event{Prioritize: &f.p.Target})
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if <-done == nil {
		t.Fatal("wait did not wait for the push to show")
	}
	if n := f.reads.Load() - before; n != 1 {
		t.Fatalf("read GitHub %d times", n)
	}
}
