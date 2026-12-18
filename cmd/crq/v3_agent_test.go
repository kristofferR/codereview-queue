package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestV3AgentRouteSelection(t *testing.T) {
	t.Setenv("CRQ_V3_ROUTES", "")
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	path := filepath.Join(root, "crq", "v3-routes.json")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if _, routed := routeV3Agent(t.Context(), []string{"next", "o/r", "1"}, false); routed {
		t.Fatal("default v2 behavior changed without route configuration")
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"O/R":"/private/writer dir"}`)
	routes, err := readV3Routes()
	if err != nil || routes["o/r"] != "/private/writer dir" {
		t.Fatalf("routes: %v (%v)", routes, err)
	}
	if _, routed := routeV3Agent(t.Context(), []string{"wait", "o/other", "5"}, false); routed {
		t.Fatal("unmapped repo should remain on v2")
	}
	if _, routed := routeV3Agent(t.Context(), []string{"status", "o/other", "5", "--line"}, false); routed {
		t.Fatal("unmapped status should keep v2's argument handling")
	}
	for _, args := range [][]string{{"why", "O/R", "7"}, {"status", "o/r", "7", "--line"}} {
		if code, routed := routeV3Agent(t.Context(), args, true); !routed || code == 0 {
			t.Fatalf("ignored direct mode for inspection: %v", args)
		}
		if code, routed := routeResolvedV3Inspection(t.Context(), args, true); !routed || code == 0 {
			t.Fatalf("resolved alias escaped inspection route: %v", args)
		}
	}
	if _, routed := routeV3Agent(t.Context(), []string{"dismiss", "o/other", "5", "one", "two", "--reason=expected"}, false); routed {
		t.Fatal("unmapped dismissals should remain on v2")
	}
	if code, routed := routeV3Agent(t.Context(), []string{"dismiss", "o/R", "5", "one", "--reason=expected"}, true); !routed || code == 0 {
		t.Fatal("--direct bypassed dismissal routing")
	}
	if code, routed := routeV3Agent(t.Context(), []string{"next", "o/R", "5"}, true); !routed || code == 0 {
		t.Fatal("--direct bypassed the v3 route")
	}
	if _, _, err := legacyAgentTarget(t.Context(), nil, []string{"O/r", "5"}, ""); err == nil {
		t.Fatal("an alias resolved to a migrated repository could still start v2 work")
	}
	for _, broken := range []string{`null`, `{"o/r":"relative"}`, `{"o/r":"shared:relative"}`, `{"o/r":"/a","O/R":"/b"}`, `{} {}`, `{"o/r":`} {
		write(broken)
		if _, err := readV3Routes(); err == nil {
			t.Errorf("accepted %q", broken)
		}
	}
	t.Setenv("CRQ_V3_ROUTES", path+".missing")
	if code, routed := routeV3Agent(t.Context(), []string{"feedback", "o/r", "1"}, false); !routed || code == 0 {
		t.Fatal("missing explicit map fell back to v2")
	}
	if _, routed := routeV3Agent(t.Context(), []string{"status"}, false); routed {
		t.Fatal("unrelated command inspected route file")
	}
	if _, routed := routeV3Agent(t.Context(), []string{"status", "--line"}, false); routed {
		t.Fatal("fleet status read an unrelated route file")
	}
}

func TestV3AgentRouteOriginAndFork(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1"}
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, b)
		}
	}
	git("init", "-q")
	routes := map[string]string{"o/r": "/writer"}
	git("remote", "add", "upstream", "git@github.com:other/r.git")
	if got, err := v3AgentTarget(t.Context(), routes, []string{"next"}); err != nil || got != "" {
		t.Fatalf("upstream-only v2 checkout failed to fall through: %q (%v)", got, err)
	}
	git("remote", "set-url", "upstream", "https://github.com/O/R/")
	if _, err := v3AgentTarget(t.Context(), routes, []string{"feedback"}); err == nil {
		t.Fatal("v2 could infer the pilot with no origin")
	}
	git("remote", "rename", "upstream", "origin")
	git("remote", "set-url", "origin", "git@github.com:O/R.git")
	for _, args := range [][]string{{"why"}, {"status", "O/R", "10", "--line"}, {"next", "--wait"}, {"wait"}, {"feedback", "o/R", "10"}, {"unclaim", "--receipt", "7", "--reason", "work saved"},
		{"dismiss", "O/R.git", "10", "comment:1", "--receipt", "7", "--reason", "intended"}} {
		if got, err := v3AgentTarget(t.Context(), routes, args); err != nil || got != "o/r" {
			t.Errorf("%q: %q (%v)", args, got, err)
		}
	}
	git("remote", "set-url", "origin", "https://github.com/other/r.git")
	git("remote", "add", "upstream", "git@github.com:O/R.git")
	if _, err := v3AgentTarget(t.Context(), routes, []string{"next"}); err == nil {
		t.Fatal("v2 could infer a routed upstream PR")
	}
	git("remote", "set-url", "--push", "origin", "https://github.com/o/r.git")
	if _, err := v3AgentTarget(t.Context(), routes, []string{"wait"}); err == nil {
		t.Fatal("different origin fetch/push identities accepted")
	}
}

func TestV3AgentUsesSiblingAndPreservesArguments(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	self := filepath.Join(root, "crq")
	sibling := filepath.Join(root, "crq-v3")
	write := func(path, script string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(self, "exit 1")
	write(filepath.Join(other, "crq-v3"), "exit 2")
	t.Setenv("PATH", other)
	args := []string{"wait", "O/R", "10", "--receipt", "17"}
	if _, err := v3AgentCommand(t.Context(), self, "o/r", "/writer", args); err == nil {
		t.Fatal("fell back to PATH")
	}
	write(sibling, `printf '%s\n' "$CRQ_V3_ROUTE_REPO" "$@"`)
	for _, inspection := range [][]string{{"why"}, {"status", "O/R", "10", "--line"}} {
		cmd, err := v3AgentCommand(t.Context(), self, "o/r", "gateway", inspection)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]string{"--agent-gateway", inspection[0], "--agent"}, inspection[1:]...)
		if strings.Join(cmd.Args[1:], " ") != strings.Join(want, " ") {
			t.Fatalf("inspection route = %q, want %q", cmd.Args, want)
		}
	}
	cmd, err := v3AgentCommand(t.Context(), self, "o/r", "/a writer", args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	want := []string{"o/r", "--dir", "/a writer", "wait", "--agent", "O/R", "10", "--receipt", "17"}
	if err != nil || string(out) != strings.Join(want, "\n")+"\n" {
		t.Fatalf("wrong sibling invocation %q: %v", out, err)
	}
	for route, invocation := range map[string]string{"gateway": "--agent-gateway\n", "shared:/private": "--dir\n/private\n"} {
		cmd, err := v3AgentCommand(t.Context(), self, "o/r", route, args)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.Output()
		if err != nil || string(out) != "o/r\n"+invocation+"wait\n--agent\nO/R\n10\n--receipt\n17\n" {
			t.Fatalf("route %q: %q %v", route, out, err)
		}
	}
}
