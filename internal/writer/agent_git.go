package writer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/agent"
)

type agentCheckout struct {
	repo, branch, head, host string
	machine, agent           string // only for people
	dirty, session           bool
}

func agentLocal(ctx context.Context) (agentCheckout, error) {
	var l agentCheckout
	root, ok := agent.Git(ctx, "rev-parse", "--show-toplevel")
	if !ok || root == "" {
		return l, fmt.Errorf("run from the pull request checkout")
	}
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		return l, fmt.Errorf("cannot identify the owner host")
	}
	session := cmp.Or(os.Getenv("CRQ_V3_AGENT_ID"), os.Getenv("T3CODE_THREAD_ID"), os.Getenv("CODEX_THREAD_ID"))
	sum := sha256.Sum256([]byte(hostname + "\x00" + root + "\x00" + session))
	l.machine, _ = localHost()
	switch { // whichever runs this command inside the other's session
	case os.Getenv("CLAUDECODE") != "":
		l.agent = "Claude"
	case os.Getenv("CODEX_THREAD_ID") != "":
		l.agent = "Codex"
	}
	l.host, l.session = fmt.Sprintf("agent-%x", sum[:12]), session != ""
	if l.repo, err = agent.Origin(ctx); err != nil {
		return l, err
	}
	ref, ok := agent.Git(ctx, "symbolic-ref", "-q", "HEAD")
	if l.branch = strings.TrimPrefix(ref, "refs/heads/"); !ok || l.branch == "" || ref == l.branch {
		return l, fmt.Errorf("check out the PR branch before using the agent workflow")
	}
	if l.head, ok = agent.Git(ctx, "rev-parse", "--verify", "HEAD"); !ok || len(l.head) != 40 {
		return l, fmt.Errorf("cannot verify the checkout commit")
	}
	status, ok := agent.Git(ctx, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
	if !ok {
		return l, fmt.Errorf("cannot inspect local edits")
	}
	l.dirty = status != ""
	return l, nil
}

func (l agentCheckout) matches(ctx context.Context, p v3.Pull) bool {
	if p.Repo != l.repo || p.Branch != l.branch || p.HeadRepo != "" && p.HeadRepo != p.Repo || len(p.Head) != 40 {
		return false
	}
	return contains(ctx, l.head, p.Head)
}

// contains reports whether old is commit or part of its history here.
func contains(ctx context.Context, commit, old string) bool {
	if commit == old || commit == "" {
		return commit != ""
	}
	_, ok := agent.Git(ctx, "merge-base", "--is-ancestor", "--", old, commit)
	return ok
}

// lastPush is where origin's branch was when this checkout last pushed or
// fetched it, and since when. Git writes that down.
func lastPush(ctx context.Context, branch string) (string, time.Time) {
	line, _ := agent.Git(ctx, "reflog", "show", "-1", "--date=unix", "--format=%H %gd", "refs/remotes/origin/"+branch, "--")
	commit, at, _ := strings.Cut(line, " ")
	_, at, _ = strings.Cut(at, "@{")
	sec, err := strconv.ParseInt(strings.TrimSuffix(at, "}"), 10, 64)
	if err != nil {
		return "", time.Time{}
	}
	return commit, time.Unix(sec, 0)
}
