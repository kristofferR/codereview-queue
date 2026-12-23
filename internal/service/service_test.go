package service

import (
	"encoding/xml"
	"errors"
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
	p.Config = `/home/me/"x"\env`
	p.setEnv("/usr/bin:/bin", nil)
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
	p.setEnv("/usr/bin", nil)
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
		p, err := Install(t.Context(), Options{Name: "serve", DryRun: true})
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
	p, err := Install(t.Context(), Options{Name: "serve", DryRun: true})
	if err != nil || strings.Contains(p.definition(), "hunter2") || len(p.NotCarried) == 0 || p.NotCarried[len(p.NotCarried)-1] != "CRQ_SERVER_TOKEN" {
		t.Fatalf("%+v, %v", p, err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	gh := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\ntest \"$(pwd -P)\" = \"$(cd \"$HOME\" && pwd -P)\" && test -z \"$GH_TOKEN$GH_CONFIG_DIR\" && echo token\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	asks := func() error {
		p, err := Install(t.Context(), Options{Name: "serve", DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		return p.authenticates(t.Context())
	}
	t.Setenv("GH_CONFIG_DIR", home+"/elsewhere")
	none := os.Getenv("PATH")
	t.Setenv("PATH", filepath.Dir(gh))
	if err := asks(); err != nil {
		t.Fatalf("gh was not asked the way the service does: %v", err)
	}
	if err := os.WriteFile(filepath.Join(none, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { // one that is signed out
		t.Fatal(err)
	}
	t.Setenv("PATH", none)
	if err := asks(); err == nil || !strings.Contains(err.Error(), "no GitHub credential") {
		t.Fatalf("this shell's token counted: %v", err)
	}
	if err := os.WriteFile(path, []byte("GH_TOKEN=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := asks(); err != nil {
		t.Fatal(err)
	}
}

// The fixer is a service of its own. Starting one of the two again never touches
// the other, or a fix would end with every new version of crq serve.
func TestFixerService(t *testing.T) {
	home := t.TempDir()
	units := filepath.Join(home, ".config", "systemd", "user")
	if err := errors.Join(os.MkdirAll(units, 0o755), os.WriteFile(filepath.Join(units, "crq-autofix.service"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, platform := range []string{"linux", "darwin"} {
		p := plan(platform, home, "me", []string{"/opt/crq", "fixer", "--fleet", "/etc/fixer.json"})
		p.setEnv("/usr/bin", map[string]string{"CRQ_DIR": "/var/journal"})
		all := p.Unit + p.definition() + strings.Join(p.Steps, "\n")
		if strings.Contains(all, "serve") || strings.Contains(all, "autofix") {
			t.Errorf("%s touches another service:\n%s", platform, all)
		}
		for _, want := range []string{"/var/journal", "/etc/fixer.json", "crq-fixer", "crq/fixer.log"} {
			if !strings.Contains(all, want) {
				t.Errorf("%s: missing %s in\n%s", platform, want, all)
			}
		}
		// It is asked there, not here, whether it can work.
		t.Setenv("CRQ_SERVER_TOKEN", "hunter2")
		if err := p.works(t.Context(), []string{"/bin/sh", "-c", `test -z "$CRQ_SERVER_TOKEN" && test "$CRQ_DIR" = /var/journal && test "$PATH" = /usr/bin`}); err != nil {
			t.Error(err)
		}
		if err := p.works(t.Context(), []string{"/bin/sh", "-c", "echo git is missing; exit 1"}); err == nil || !strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), "git is missing") {
			t.Error(err)
		}
	}
}

// A script needs its interpreter as well, and that is often in another folder.
func TestServicePathForScripts(t *testing.T) {
	scripts, node := t.TempDir(), t.TempDir()
	for path, text := range map[string]string{filepath.Join(scripts, "t3"): "#!/usr/bin/env -S node --quiet\n", filepath.Join(node, "node"): "#!/bin/sh\n"} {
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", t.TempDir()+":"+scripts+":"+node)
	if got := servicePath("t3", "missing"); !strings.HasPrefix(got, scripts+":"+node+":/usr/local/bin:") {
		t.Fatal(got)
	}
	// The folder of gh also has a git, but this shell finds another one first.
	mine, both := t.TempDir(), t.TempDir()
	for _, path := range []string{filepath.Join(mine, "git"), filepath.Join(both, "git"), filepath.Join(both, "gh")} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", mine+":"+both)
	if got := servicePath("git"); !strings.HasPrefix(got, mine+":"+both+":/usr/local/bin:") {
		t.Fatal(got)
	}
}

// A program can be where the service looks and this shell does not.
func TestFindLooksWhereTheServiceDoes(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := find("gh", t.TempDir()+":"+dir); got != gh {
		t.Fatal(got)
	}
	if got := find("gh", t.TempDir()); got != "gh" {
		t.Fatal(got)
	}
}
