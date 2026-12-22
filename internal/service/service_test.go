package service

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinuxService(t *testing.T) {
	home := t.TempDir()
	units := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(units, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(units, "crq-autoreview.service"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p := plan("linux", home, "me", []string{"/opt/my crq", "serve", "--allow-host", "a$b,50%"})
	p.Config, p.path = `/home/me/"x"\env`, "/usr/bin:/bin"
	unit := p.definition()
	for _, want := range []string{
		`ExecStart="/opt/my crq" "serve" "--allow-host" "a$$b,50%%"` + "\n",
		`Environment="CRQ_CONFIG=/home/me/\"x\"\\env"` + "\n", "Restart=always\n",
		"StandardOutput=append:" + home + "/.local/state/crq/serve.log\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("missing %s in\n%s", want, unit)
		}
	}
	// The service of 2.x goes first. One that was never there is left alone.
	if got := strings.Join(p.Steps, "\n"); !strings.HasPrefix(got, "systemctl --user disable --now crq-autoreview\n") || strings.Contains(got, "autofix") || !strings.HasSuffix(got, "restart crq-serve") {
		t.Errorf("steps:\n%s", got)
	}
}

func TestMacService(t *testing.T) {
	p := plan("darwin", "/Users/me & co", "me", []string{"/opt/crq", "serve", "--addr", "<all>"})
	p.Config = "/Users/me & co/env"
	var doc struct {
		Dict struct {
			Array struct {
				Strings []string `xml:"string"`
			} `xml:"array"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal([]byte(p.definition()), &doc); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(doc.Dict.Array.Strings, " "); got != "/opt/crq serve --addr <all>" {
		t.Fatalf("runs %q", got)
	}
	for _, want := range []string{"<key>WorkingDirectory</key><string>/Users/me &amp; co</string>", "/Users/me &amp; co/.local/state/crq/serve.log</string>", "/Users/me &amp; co/.local/state/crq/serve.err</string>"} {
		if !strings.Contains(p.definition(), want) {
			t.Errorf("missing %s in\n%s", want, p.definition())
		}
	}
	if !strings.Contains(p.Steps[len(p.Steps)-1], "'/Users/me & co/Library/LaunchAgents/no.kristofferr.crq-serve.plist'") {
		t.Fatalf("steps %v", p.Steps)
	}
	if !absent([]string{"launchctl", "bootout", "x"}, "Boot-out failed: 3: No such process") || absent([]string{"launchctl", "bootstrap", "x"}, "no such process") {
		t.Fatal("confused a missing job with a failed start")
	}
}

// Folders of the shell that installs it, or of the agent in it, stay out.
func TestServicePath(t *testing.T) {
	const system = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	agent, tools := t.TempDir(), t.TempDir()
	for _, file := range []string{filepath.Join(agent, "rm"), filepath.Join(tools, "gh")} {
		if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CRQ_CONFIG", filepath.Join(t.TempDir(), "env"))
	want := map[string]string{agent: system, agent + ":" + tools: tools + ":" + system, "": system}
	if _, err := os.Stat("/usr/bin/gh"); err == nil { // the one this shell uses goes before another in /usr/local/bin
		want["/usr/bin"] = "/usr/bin:/usr/local/bin:/bin:/usr/sbin:/sbin"
	}
	for path, want := range want {
		t.Setenv("PATH", path)
		p, err := Install(t.Context(), Options{DryRun: true})
		if err != nil || !strings.Contains(p.definition(), "PATH="+want+`"`) && !strings.Contains(p.definition(), "<string>"+want+"</string>") {
			t.Errorf("from %q: %v\n%s", path, err, p.definition())
		}
	}
}

// A token that only this shell has must neither land in the service file nor
// pass for one the service will find.
func TestInstallKeepsSecretsOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte("CRQ_HOST=box\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CRQ_CONFIG", path)
	t.Setenv("CRQ_SERVER_TOKEN", "hunter2")
	t.Setenv("GH_TOKEN", "hunter2")
	t.Setenv("PATH", t.TempDir()) // no gh
	p, err := Install(t.Context(), Options{DryRun: true})
	if err != nil || strings.Contains(p.definition(), "hunter2") || len(p.NotCarried) == 0 || p.NotCarried[len(p.NotCarried)-1] != "CRQ_SERVER_TOKEN" {
		t.Fatalf("%+v, %v", p, err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	gh := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\ntest \"$(pwd -P)\" = \"$(cd \"$HOME\" && pwd -P)\" && test -z \"$GH_TOKEN\" && echo token\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	none := os.Getenv("PATH")
	t.Setenv("PATH", filepath.Dir(gh))
	if err := authenticates(t.Context()); err != nil {
		t.Fatalf("gh was not asked the way the service does: %v", err)
	}
	t.Setenv("PATH", none)
	if err := authenticates(t.Context()); err == nil || !strings.Contains(err.Error(), "no GitHub credential") {
		t.Fatalf("this shell's token counted: %v", err)
	}
	if err := os.WriteFile(path, []byte("GH_TOKEN=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := authenticates(t.Context()); err != nil {
		t.Fatal(err)
	}
}
