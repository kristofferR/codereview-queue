// Package agent shares checkout and target validation between the v2
// compatibility entry point and the v3 interactive client.
package agent

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type Options struct {
	Repo    string
	PR      int
	Wait    bool
	Receipt uint64
	Renew   bool
	Reason  string
	Dismiss []string
}

func Parse(cmd string, args []string) (Options, error) {
	var o Options
	o.Wait = cmd == "wait"
	var positional []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch {
		case arg == "--agent" && cmd == "wait":
		case arg == "--wait" && cmd == "next":
			o.Wait = true
		case arg == "--renew" && cmd == "next" && !o.Renew:
			o.Renew = true
		case arg == "--receipt" && len(args) > 0 && o.Receipt == 0 && cmd != "feedback":
			n, err := strconv.ParseUint(args[0], 10, 64)
			if err != nil || n == 0 {
				return o, errors.New("expected a positive manual receipt")
			}
			o.Receipt, args = n, args[1:]
		case arg == "--reason" && (cmd == "unclaim" || cmd == "dismiss") && len(args) > 0 && o.Reason == "":
			o.Reason, args = strings.TrimSpace(args[0]), args[1:]
		case cmd == "dismiss" && strings.HasPrefix(arg, "--reason=") && o.Reason == "":
			o.Reason = strings.TrimSpace(strings.TrimPrefix(arg, "--reason="))
		case strings.HasPrefix(arg, "-"):
			return o, errors.New("unknown or incomplete agent option: " + arg)
		default:
			positional = append(positional, arg)
		}
	}
	if o.Renew && (o.Receipt == 0 || o.Wait) {
		return o, errors.New("--renew needs an explicit --receipt on next without --wait")
	}
	if cmd == "dismiss" {
		if len(positional) < 3 || o.Reason == "" {
			return o, errors.New("dismiss needs owner/repo, PR number, finding IDs and --reason")
		}
		o.Dismiss, positional = positional[2:], positional[:2]
		positional[0] = strings.TrimSuffix(strings.TrimSpace(positional[0]), ".git")
	}
	if len(positional) == 0 {
		return o, nil
	}
	if len(positional) != 2 {
		return o, errors.New("specify owner/repo and PR number, or omit both in the PR checkout")
	}
	var err error
	o.Repo = strings.ToLower(positional[0])
	o.PR, err = strconv.Atoi(positional[1])
	if err != nil || o.PR <= 0 || !v3.ValidRepo(o.Repo) {
		return o, errors.New("expected owner/repo and a positive PR number")
	}
	return o, nil
}

// Git reads the current worktree even when invoked from an agent that exports
// selectors for a different repository. Do not fetch missing objects.
func Git(ctx context.Context, args ...string) (string, bool) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1"}
	for _, k := range []string{"HOME", "PATH", "XDG_CONFIG_HOME"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	b, err := cmd.Output()
	return strings.TrimSuffix(string(b), "\n"), err == nil
}

func Repo(remote string) string {
	if strings.ContainsAny(remote, "\r\n") {
		return ""
	}
	if path, ok := strings.CutPrefix(remote, "git@github.com:"); ok {
		remote = "ssh://git@github.com/" + path
	}
	u, err := url.Parse(remote)
	if err != nil || !strings.EqualFold(u.Host, "github.com") || u.RawQuery != "" || u.Fragment != "" ||
		u.EscapedPath() != u.Path || !(u.Scheme == "https" && u.User == nil || u.Scheme == "ssh" && u.User.String() == "git") {
		return ""
	}
	repo := strings.ToLower(strings.TrimPrefix(strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git"), "/"))
	if !v3.ValidRepo(repo) {
		return ""
	}
	return repo
}

func Origin(ctx context.Context) (string, error) {
	fetch, ok := Git(ctx, "remote", "get-url", "--all", "origin")
	push, pushOK := Git(ctx, "remote", "get-url", "--push", "--all", "origin")
	if repo := Repo(fetch); ok && pushOK && repo != "" && repo == Repo(push) {
		return repo, nil
	}
	return "", errors.New("origin needs a single matching GitHub fetch and push repository")
}
