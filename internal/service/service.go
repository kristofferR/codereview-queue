// Package service keeps crq serve, and its fixer, running across a logout and a
// reboot, as systemd user services on Linux and launchd agents on macOS. The two
// know nothing of each other, so a restart of one leaves the other alone.
package service

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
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
	Name string   // serve or fixer
	Args []string // after "crq serve" or "crq fixer"
	// Programs are what it runs, besides gh. Its PATH gets their folders.
	Programs []string
	// Env is what it needs to know from here. It is written down, so it never
	// holds a secret.
	Env map[string]string
	// Check are arguments with which it says whether it can work here. They run
	// the way the service will, before anything is changed.
	Check  []string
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

	name, home string
	env        [][2]string
	steps      [][]string
}

func (p *Plan) setEnv(path string, more map[string]string) {
	p.env = [][2]string{{"CRQ_CONFIG", p.Config}, {"HOME", p.home}, {"PATH", path}}
	for _, key := range slices.Sorted(maps.Keys(more)) {
		p.env = append(p.env, [2]string{key, more[key]})
	}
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
	p := plan(runtime.GOOS, home, account, append([]string{self, o.Name}, o.Args...))
	p.Config, p.DryRun = config.Path(), o.DryRun
	p.setEnv(servicePath(o.Programs...), o.Env)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, carried := o.Env[key]; strings.HasPrefix(key, "CRQ_") && key != "CRQ_CONFIG" && !carried {
			p.NotCarried = append(p.NotCarried, key)
		}
	}
	slices.Sort(p.NotCarried)
	if o.DryRun {
		return p, nil
	}
	if !o.SkipAuthCheck {
		if err := p.authenticates(ctx); err != nil {
			return p, err
		}
	}
	if len(o.Check) > 0 {
		if err := p.works(ctx, append([]string{self}, o.Check...)); err != nil {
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

// works runs a check the way the service will run.
func (p Plan) works(ctx context.Context, check []string) error {
	cmd := exec.CommandContext(ctx, check[0], check[1:]...)
	cmd.Dir, cmd.Env = p.home, []string{} // not nil, which would be this shell's
	for _, e := range p.env {
		cmd.Env = append(cmd.Env, e[0]+"="+e[1])
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("it would not work as a service, so nothing was changed. What it says there: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// servicePath is where the service finds gh and the other programs it runs. The
// PATH of this shell can have folders that belong to one session or to an agent.
func servicePath(programs ...string) string {
	needed := map[string]bool{}
	add := func(name string) string {
		path, err := exec.LookPath(name)
		if dir := filepath.Dir(path); err == nil && filepath.IsAbs(dir) {
			needed[dir] = true
		}
		return path
	}
	for _, name := range append([]string{"gh"}, programs...) {
		if path := add(name); path != "" {
			if runs := interpreter(path); runs != "" {
				add(runs)
			}
		}
	}
	// In the order of this shell, so that each is the same program as here.
	var dirs []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir = filepath.Clean(dir); needed[dir] && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(dirs, ":")
}

// find is the program that a service with this PATH runs, or name itself.
func find(name, path string) string {
	for _, dir := range filepath.SplitList(path) {
		if found, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return found
		}
	}
	return name
}

// interpreter is what a script looks for on the PATH to run it, such as node.
func interpreter(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	line := make([]byte, 256)
	n, _ := io.ReadFull(file, line)
	first, _, _ := strings.Cut(string(line[:n]), "\n")
	words := strings.Fields(first)
	if len(words) < 2 || words[0] != "#!/usr/bin/env" {
		return ""
	}
	if words = words[1:]; words[0] == "-S" && len(words) > 1 {
		words = words[1:]
	}
	return words[0]
}

func plan(platform, home, account string, command []string) Plan {
	name, retired := command[1], retired
	if name != "serve" {
		retired = nil
	}
	p := Plan{Platform: platform, Command: command, name: name, home: home, LogDir: filepath.Join(home, ".local", "state", "crq")}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	if platform == "darwin" {
		agents, domain := filepath.Join(home, "Library", "LaunchAgents"), "gui/"+strconv.Itoa(os.Getuid())
		p.Unit = filepath.Join(agents, label+name+".plist")
		for _, old := range retired {
			if exists(filepath.Join(agents, label+old+".plist")) {
				p.steps = append(p.steps, []string{"launchctl", "disable", domain + "/" + label + old}, []string{"launchctl", "bootout", domain + "/" + label + old})
			}
		}
		p.steps = append(p.steps, []string{"launchctl", "bootout", domain + "/" + label + name}, []string{"launchctl", "bootstrap", domain, p.Unit})
	} else {
		units := filepath.Join(home, ".config", "systemd", "user")
		p.Unit = filepath.Join(units, "crq-"+name+".service")
		for _, old := range retired {
			if exists(filepath.Join(units, "crq-"+old+".service")) {
				p.steps = append(p.steps, []string{"systemctl", "--user", "disable", "--now", "crq-" + old})
			}
		}
		if account != "" { // it also runs while nobody is logged in
			p.steps = append(p.steps, []string{"loginctl", "enable-linger", account})
		}
		// "enable --now" would leave one that already runs as it was.
		p.steps = append(p.steps, []string{"systemctl", "--user", "daemon-reload"}, []string{"systemctl", "--user", "enable", "crq-" + name}, []string{"systemctl", "--user", "restart", "crq-" + name})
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
	log := filepath.Join(p.LogDir, p.name)
	if p.Platform == "darwin" {
		var argv, vars strings.Builder
		for _, a := range p.Command {
			fmt.Fprintf(&argv, "<string>%s</string>", html.EscapeString(a))
		}
		for _, e := range p.env {
			fmt.Fprintf(&vars, "\t\t<key>%s</key><string>%s</string>\n", e[0], html.EscapeString(e[1]))
		}
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key><array>%s</array>
	<key>EnvironmentVariables</key><dict>
%s	</dict>
	<key>WorkingDirectory</key><string>%s</string>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>StandardOutPath</key><string>%s.log</string>
	<key>StandardErrorPath</key><string>%[5]s.err</string>
</dict></plist>
`, label+p.name, argv.String(), vars.String(), html.EscapeString(p.home), html.EscapeString(log))
	}
	var vars strings.Builder
	for _, e := range p.env {
		fmt.Fprintf(&vars, "Environment=%s\n", quoted(strings.ReplaceAll(e[0]+"="+e[1], "%", "%%")))
	}
	words := make([]string, len(p.Command))
	for i, a := range p.Command {
		words[i] = quoted(strings.NewReplacer("$", "$$", "%", "%%").Replace(a))
	}
	return fmt.Sprintf(`[Unit]
Description=crq %s, the code review queue
After=network-online.target

[Service]
%sExecStart=%s
Restart=always
RestartSec=5
StandardOutput=append:%s.log
StandardError=append:%[4]s.err

[Install]
WantedBy=default.target
`, p.name, vars.String(), strings.Join(words, " "), log)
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
func (p Plan) authenticates(ctx context.Context) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	if c.FileToken() {
		return nil
	}
	path := ""
	for _, e := range p.env {
		if e[0] == "PATH" {
			path = e[1]
		}
	}
	cmd := exec.CommandContext(ctx, find("gh", path), "auth", "token")
	// What the session has, such as its keyring, the service will have too, but
	// not where this shell says that gh keeps its settings.
	for _, entry := range os.Environ() {
		if key, _, _ := strings.Cut(entry, "="); !strings.HasPrefix(key, "GH_") && !strings.HasPrefix(key, "GITHUB_") && key != "XDG_CONFIG_HOME" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	for _, e := range p.env {
		cmd.Env = append(cmd.Env, e[0]+"="+e[1])
	}
	cmd.Dir = p.home // a checkout can have a gh of its own
	if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		return nil
	}
	return errors.New("the service would have no GitHub credential. Run gh auth login, or put GH_TOKEN in " + config.Path() + ". If gh keeps its token in a keychain this shell cannot read, add --skip-auth-check")
}
