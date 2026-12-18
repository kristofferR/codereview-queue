package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/agent"
)

// Check before loading v2 configuration, credentials or fleet state. A
// broken cutover must never send a second writer to the same repository.
func routeV3Agent(ctx context.Context, args []string, direct bool) (int, bool) {
	switch args[0] {
	case "next", "wait", "feedback", "unclaim", "dismiss", "why":
	case "status":
		if len(positional(args[1:])) != 2 {
			return 0, false // Untargeted status always describes the v2 fleet.
		}
	default:
		return 0, false
	}
	routes, err := readV3Routes()
	if err != nil {
		fatal(fmt.Errorf("read v3 agent routes: %w", err))
		return 1, true
	}
	if len(routes) == 0 {
		if args[0] == "why" {
			fatal(errors.New("crq why requires a configured v3 repository route"))
			return 1, true
		}
		return 0, false
	}
	repo, err := v3AgentTarget(ctx, routes, args)
	if err != nil {
		fatal(err)
		return 1, true
	}
	route := routes[repo]
	if route == "" {
		if args[0] == "why" && (len(positional(args[1:])) == 0 || direct) {
			fatal(errors.New("no matching v3 route, specify the current REPO PR without --direct"))
			return 1, true
		}
		return 0, false
	}
	if direct {
		fatal(fmt.Errorf("%s is routed to v3, omit --direct to use its writer", repo))
		return 1, true
	}
	if route != "gateway" {
		if err := privateAgentDir(strings.TrimPrefix(route, "shared:")); err != nil {
			fatal(fmt.Errorf("cannot open the v3 writer directory for %s: %w", repo, err))
			return 1, true
		}
	}
	exe, err := os.Executable()
	if err == nil {
		var cmd *exec.Cmd
		cmd, err = v3AgentCommand(ctx, exe, repo, route, args)
		if err == nil {
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			err = cmd.Run()
		}
	}
	if err == nil {
		return 0, true
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exit.ExitCode(), true
	}
	fatal(fmt.Errorf("%s requires the sibling crq-v3 executable: %w", repo, err))
	return 1, true
}

// An explicit old name may resolve to a routed repo. Only do this second
// check after the existing v2 alias lookup, never after a v3 request.
func routeResolvedV3Inspection(ctx context.Context, args []string, direct bool) (int, bool) {
	if args[0] != "why" && args[0] != "status" {
		return 0, false
	}
	if code, routed := routeV3Agent(ctx, args, direct); routed {
		return code, true
	}
	if args[0] == "why" {
		fatal(errors.New("no matching v3 route, specify the current REPO PR"))
		return 1, true
	}
	return 0, false
}

func privateAgentDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("expected an owner-only writer directory (0700)")
	}
	return nil
}

// Resolve on every gateway request so removing an explicit share revokes
// access without a restart. A plain local route is always private.
func sharedV3AgentDir(repo string) (string, error) {
	routes, err := readV3Routes()
	if err != nil {
		return "", err
	}
	dir, ok := strings.CutPrefix(routes[repo], "shared:")
	if !ok {
		return "", errors.New("repository has no shared v3 agent route")
	}
	if err := privateAgentDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// A previously unmapped name can be an alias for a migrated repository.
// Check the resolved v2 target before allowing an interactive action.
func legacyAgentTarget(ctx context.Context, service *crq.Service, args []string, usage string) (string, int, error) {
	repo, pr, err := target(ctx, service, args, usage)
	if err != nil {
		return "", 0, err
	}
	routes, err := readV3Routes()
	if err != nil {
		return "", 0, err
	}
	if routes[strings.ToLower(repo)] != "" {
		return "", 0, fmt.Errorf("resolved target is routed to v3, rerun with %s %d", repo, pr)
	}
	return repo, pr, nil
}

func v3AgentCommand(ctx context.Context, exe, repo, route string, args []string) (*exec.Cmd, error) {
	if !filepath.IsAbs(exe) {
		return nil, errors.New("cannot locate crq-v3 beside a relative executable path")
	}
	exe, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return nil, err
	}
	sibling := filepath.Join(filepath.Dir(exe), "crq-v3")
	info, err := os.Stat(sibling)
	if err != nil {
		return nil, err
	}
	self, err := os.Stat(exe)
	if err != nil || !info.Mode().IsRegular() || os.SameFile(self, info) {
		return nil, errors.New("crq-v3 must be a separate executable")
	}
	forward := []string{"--dir", strings.TrimPrefix(route, "shared:"), args[0]}
	if route == "gateway" {
		forward = []string{"--agent-gateway", args[0]}
	}
	if args[0] == "wait" || args[0] == "why" || args[0] == "status" {
		forward = append(forward, "--agent")
	}
	cmd := exec.CommandContext(ctx, sibling, append(forward, args[1:]...)...)
	// An implicit target's Git remote can change between the two processes.
	cmd.Env = append(os.Environ(), "CRQ_V3_ROUTE_REPO="+repo)
	return cmd, nil
}

func v3AgentTarget(ctx context.Context, routes map[string]string, args []string) (string, error) {
	if args[len(args)-1] == "--json" {
		args = args[:len(args)-1]
	}
	cmd := args[0]
	if cmd == "status" && args[len(args)-1] == "--line" {
		args = args[:len(args)-1]
	}
	if cmd == "why" || cmd == "status" {
		cmd = "feedback" // Same read-only target grammar, no receipt or write flags.
	}
	opts, err := agent.Parse(cmd, args[1:])
	if err != nil || opts.Repo != "" {
		return opts.Repo, err
	}
	// A v2 checkout may have only an upstream remote. An unavailable or
	// ambiguous origin must still pass the all-remotes check below.
	repo, _ := agent.Origin(ctx)
	if routes[repo] != "" {
		return repo, nil
	}
	// The old InferTarget also considers upstream and fork remotes. Do not
	// fall through if it could select a migrated PR from another remote.
	remotes, ok := agent.Git(ctx, "remote", "-v")
	if !ok {
		return "", errors.New("cannot verify checkout remotes, specify REPO PR")
	}
	for _, line := range strings.Split(remotes, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		remote := strings.TrimRight(strings.ToLower(fields[1]), "/")
		for name := range routes {
			if strings.HasSuffix(strings.TrimSuffix(strings.ReplaceAll(remote, ":", "/"), ".git"), "/"+name) {
				return "", errors.New("checkout also names a v3 repository, specify REPO PR to choose a writer")
			}
		}
	}
	return repo, nil
}

func readV3Routes() (map[string]string, error) {
	path := os.Getenv("CRQ_V3_ROUTES")
	optional := path == ""
	if optional {
		root := os.Getenv("XDG_CONFIG_HOME")
		if root == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			root = filepath.Join(home, ".config")
		}
		path = filepath.Join(root, "crq", "v3-routes.json")
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("expected an absolute route file path")
	}
	f, err := os.Open(path)
	if err != nil {
		if optional && errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				return nil, nil
			}
		}
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return nil, errors.New("agent routes must be a regular file writable only by its owner")
	}

	dec := json.NewDecoder(f)
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("%s must contain a JSON object of repository paths", path)
	}
	routes := make(map[string]string)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		name = strings.ToLower(name)
		var route string
		if err != nil || !ok || !v3.ValidRepo(name) || routes[name] != "" ||
			dec.Decode(&route) != nil || strings.ContainsRune(route, 0) ||
			route != "gateway" && !filepath.IsAbs(strings.TrimPrefix(route, "shared:")) {
			return nil, fmt.Errorf("%s needs unique owner/repo keys and an absolute directory, shared:/path or gateway", path)
		}
		routes[name] = route
	}
	if _, err := dec.Token(); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return nil, fmt.Errorf("expected one complete JSON object in %s", path)
	}
	return routes, nil
}
