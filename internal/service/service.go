// Package service keeps crq serve running across a logout and a reboot, as a
// systemd user service on Linux and a launchd agent on macOS.
package service

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/config"
)

type Options struct {
	// Args follow "crq serve".
	Args   []string
	DryRun bool
	// SkipAuthCheck is a person's word that the service will find a GitHub
	// credential. gh keeps its token in the login keychain on macOS, which a
	// shell over SSH cannot read and the service can.
	SkipAuthCheck bool
}

// Plan is what an installation does.
type Plan struct {
	Platform string   `json:"platform"`
	Unit     string   `json:"unit"`
	Command  []string `json:"command"`
	Config   string   `json:"config"`
	LogDir   string   `json:"log_dir"`
	Steps    []string `json:"steps"`
	// NotCarried are settings of this shell that the service will not see.
	NotCarried []string `json:"not_carried,omitempty"`
	DryRun     bool     `json:"dry_run,omitempty"`
	Started    bool     `json:"started"`

	home, path string
	steps      [][]string
}

const label = "no.kristofferr.crq-"

// retired are the services of 2.x that crq serve replaces. Their commands are
// gone, so they would only fail and start again.
var retired = []string{"autoreview", "autofix", "drain"}

// Install writes the service and starts it, replacing an earlier one.
func Install(ctx context.Context, o Options) (Plan, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Plan{}, err
	}
	self, err := os.Executable()
	if err != nil {
		return Plan{}, err
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	account := ""
	if u, err := user.Current(); err == nil {
		account = u.Username
	}
	p := plan(runtime.GOOS, home, account, append([]string{self, "serve"}, o.Args...))
	p.Config, p.DryRun, p.path = config.Path(), o.DryRun, servicePath()
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "CRQ_") && key != "CRQ_CONFIG" {
			p.NotCarried = append(p.NotCarried, key)
		}
	}
	slices.Sort(p.NotCarried)
	if o.DryRun {
		return p, nil
	}
	if !o.SkipAuthCheck {
		if err := authenticates(ctx); err != nil {
			return p, err
		}
	}
	for _, dir := range []string{p.LogDir, filepath.Dir(p.Unit)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return p, err
		}
	}
	if err := os.WriteFile(p.Unit+".new", []byte(p.definition()), 0o600); err != nil {
		return p, err
	}
	if err := os.Rename(p.Unit+".new", p.Unit); err != nil {
		return p, err
	}
	var failed []string
	for i, step := range p.steps {
		out, err := exec.CommandContext(ctx, step[0], step[1:]...).CombinedOutput()
		if err != nil && !absent(step, string(out)) {
			failed = append(failed, fmt.Sprintf("%s: %v: %s", p.Steps[i], err, strings.TrimSpace(string(out))))
		}
	}
	if len(failed) > 0 {
		return p, fmt.Errorf("%s is written, but starting it failed. Run these by hand: %s", p.Unit, strings.Join(failed, "; "))
	}
	p.Started = true
	return p, nil
}

// servicePath is where the service finds gh, the only program it runs. The PATH
// of this shell can have folders that belong to one session or to an agent.
func servicePath() string {
	dirs := []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	if gh, err := exec.LookPath("gh"); err == nil {
		if dir := filepath.Dir(gh); filepath.IsAbs(dir) { // first, so it is the same gh
			dirs = append([]string{dir}, slices.DeleteFunc(dirs, func(d string) bool { return d == dir })...)
		}
	}
	return strings.Join(dirs, ":")
}

func plan(platform, home, account string, command []string) Plan {
	p := Plan{Platform: platform, Command: command, home: home, LogDir: filepath.Join(home, ".local", "state", "crq")}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	if platform == "darwin" {
		agents, domain := filepath.Join(home, "Library", "LaunchAgents"), "gui/"+strconv.Itoa(os.Getuid())
		p.Unit = filepath.Join(agents, label+"serve.plist")
		for _, old := range retired {
			if exists(filepath.Join(agents, label+old+".plist")) {
				p.steps = append(p.steps, []string{"launchctl", "disable", domain + "/" + label + old}, []string{"launchctl", "bootout", domain + "/" + label + old})
			}
		}
		p.steps = append(p.steps, []string{"launchctl", "bootout", domain + "/" + label + "serve"}, []string{"launchctl", "bootstrap", domain, p.Unit})
	} else {
		units := filepath.Join(home, ".config", "systemd", "user")
		p.Unit = filepath.Join(units, "crq-serve.service")
		for _, old := range retired {
			if exists(filepath.Join(units, "crq-"+old+".service")) {
				p.steps = append(p.steps, []string{"systemctl", "--user", "disable", "--now", "crq-" + old})
			}
		}
		if account != "" { // it also runs while nobody is logged in
			p.steps = append(p.steps, []string{"loginctl", "enable-linger", account})
		}
		// "enable --now" would leave one that already runs as it was.
		p.steps = append(p.steps, []string{"systemctl", "--user", "daemon-reload"}, []string{"systemctl", "--user", "enable", "crq-serve"}, []string{"systemctl", "--user", "restart", "crq-serve"})
	}
	for _, step := range p.steps {
		words := make([]string, len(step))
		for i, word := range step {
			words[i] = word
			if strings.ContainsAny(word, " '\"$`\\") {
				words[i] = "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
			}
		}
		p.Steps = append(p.Steps, strings.Join(words, " "))
	}
	return p
}

// absent reports that there was no earlier launchd job to remove.
func absent(step []string, output string) bool {
	output = strings.ToLower(output)
	return len(step) > 1 && step[1] == "bootout" && (strings.Contains(output, "no such process") || strings.Contains(output, "could not find service"))
}

// definition is the service file. It holds no secret: those stay in the
// settings file, which only its owner can read.
func (p Plan) definition() string {
	env := [][2]string{{"CRQ_CONFIG", p.Config}, {"HOME", p.home}, {"PATH", p.path}}
	log := filepath.Join(p.LogDir, "serve")
	if p.Platform == "darwin" {
		var argv, vars strings.Builder
		for _, a := range p.Command {
			fmt.Fprintf(&argv, "<string>%s</string>", html.EscapeString(a))
		}
		for _, e := range env {
			fmt.Fprintf(&vars, "\t\t<key>%s</key><string>%s</string>\n", e[0], html.EscapeString(e[1]))
		}
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
	<key>Label</key><string>%sserve</string>
	<key>ProgramArguments</key><array>%s</array>
	<key>EnvironmentVariables</key><dict>
%s	</dict>
	<key>WorkingDirectory</key><string>%s</string>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>StandardOutPath</key><string>%s.log</string>
	<key>StandardErrorPath</key><string>%[5]s.err</string>
</dict></plist>
`, label, argv.String(), vars.String(), html.EscapeString(p.home), html.EscapeString(log))
	}
	var vars strings.Builder
	for _, e := range env {
		fmt.Fprintf(&vars, "Environment=%s\n", quoted(strings.ReplaceAll(e[0]+"="+e[1], "%", "%%")))
	}
	words := make([]string, len(p.Command))
	for i, a := range p.Command {
		words[i] = quoted(strings.NewReplacer("$", "$$", "%", "%%").Replace(a))
	}
	return fmt.Sprintf(`[Unit]
Description=crq, the code review queue
After=network-online.target

[Service]
%sExecStart=%s
Restart=always
RestartSec=5
StandardOutput=append:%s.log
StandardError=append:%[3]s.err

[Install]
WantedBy=default.target
`, vars.String(), strings.Join(words, " "), log)
}

// quoted writes one systemd word. Go's own quoting uses escapes that older
// systemd versions refuse.
func quoted(value string) string {
	var b strings.Builder
	b.WriteByte('"')
	for len(value) > 0 {
		r, size := utf8.DecodeRuneInString(value)
		switch {
		case r == utf8.RuneError && size == 1, r < ' ':
			fmt.Fprintf(&b, `\x%02x`, value[0])
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
		value = value[size:]
	}
	b.WriteByte('"')
	return b.String()
}

// authenticates asks whether the service will find a GitHub credential, which
// is another question than whether this shell has one: a token exported here
// is gone when the service starts.
func authenticates(ctx context.Context) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	if c.FileToken() {
		return nil
	}
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	cmd.Env = append(os.Environ(), "GITHUB_TOKEN=", "GH_TOKEN=", "PATH="+servicePath())
	cmd.Dir, _ = os.UserHomeDir() // a checkout can have a gh of its own
	if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		return nil
	}
	return errors.New("the service would have no GitHub credential. Run gh auth login, or put GH_TOKEN in " + config.Path() + ". If gh keeps its token in a keychain this shell cannot read, add --skip-auth-check")
}
