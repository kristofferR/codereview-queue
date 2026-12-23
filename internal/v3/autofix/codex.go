package autofix

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

func (m Model) ValidateCodex() error {
	if m.Provider != "codex" || !optionName.MatchString(m.Name) || len(m.Name) > 120 {
		return errors.New("choose --provider codex and an explicit model name for the codex runner")
	}
	switch m.Effort {
	case "", "minimal", "low", "medium", "high", "xhigh":
		return nil
	}
	return errors.New("invalid codex reasoning effort")
}

var publicEmail = regexp.MustCompile(`^[a-zA-Z0-9_.+-]+@users\.noreply\.github\.com$`)

// CommitAuthor requires an operator-selected public identity for proposals
// and stack updates. Never borrow an identity from PR content or Git defaults.
func CommitAuthor() (string, string, error) {
	name, email := os.Getenv("CRQ_V3_GIT_NAME"), os.Getenv("CRQ_V3_GIT_EMAIL")
	if !optionName.MatchString(name) || !publicEmail.MatchString(email) {
		return "", "", errors.New("configure CRQ_V3_GIT_NAME and a GitHub noreply CRQ_V3_GIT_EMAIL before enabling automatic commits")
	}
	return name, email, nil
}

const codexPolicy = `permissions.crq={filesystem={":minimal"="read"},network={enabled=false}}`
const editSchema = `{
  "type":"object", "required":["edits"], "additionalProperties":false,
  "properties":{
    "edits":{"type":"array", "items":{
      "type":"object", "required":["file","before","after"], "additionalProperties":false,
      "properties":{"file":{"type":"string"},"before":{"type":"string"},"after":{"type":"string"}}
    }}
  }
}`

func codexHome() (string, error) {
	if runtime.GOOS != "linux" {
		return "", errors.New("the proposal worker requires Linux")
	}
	home := os.Getenv("CRQ_V3_CODEX_HOME")
	real, err := filepath.EvalSymlinks(home)
	if home == "" || !filepath.IsAbs(home) || real != home || err != nil || real == "/" || real == os.Getenv("HOME") ||
		real == os.Getenv("CODEX_HOME") || real == filepath.Join(os.Getenv("HOME"), ".codex") {
		return "", errors.New("set CRQ_V3_CODEX_HOME to a dedicated, private Codex login directory")
	}
	st, err := os.Stat(real)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return "", errors.New("the proposal worker needs an owner-only login directory")
	}
	for _, name := range []string{"config.toml", "AGENTS.md", "AGENTS.override.md", "hooks.json", "rules", "mcp.json"} {
		if _, err := os.Lstat(filepath.Join(real, name)); !errors.Is(err, os.ErrNotExist) {
			return "", errors.New("use a dedicated login without personal instructions, hooks or configuration")
		}
	}
	return real, nil
}

// Keep the authenticated CLI outside all checkouts and the writer directory.
// Only that CLI needs the network. Its own command profile has minimal reads,
// no writes or network, and no approvals. Probes run entirely offline.
func codexCommand(ctx context.Context, home, schema string, online bool, args ...string) *exec.Cmd {
	box := []string{"--die-with-parent", "--new-session", "--unshare-all", "--clearenv", "--cap-drop", "ALL",
		"--ro-bind", "/usr/bin", "/usr/bin", "--ro-bind", "/usr/lib", "/usr/lib", "--ro-bind-try", "/usr/lib64", "/usr/lib64",
		"--ro-bind", "/bin", "/bin", "--ro-bind", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--dir", "/home", "--dir", "/work", "--chdir", "/work",
		"--setenv", "HOME", "/home", "--setenv", "PATH", "/usr/bin:/bin", "--setenv", "LANG", "C.UTF-8",
		"--setenv", "CODEX_HOME", "/private", "--setenv", "USER", "crq"}
	if home == "" {
		box = append(box, "--dir", "/private")
	} else {
		box = append(box, "--bind", home, "/private")
	}
	if schema != "" {
		box = append(box, "--ro-bind", schema, "/schema.json")
	}
	if online {
		box = append(box, "--share-net", "--ro-bind", "/etc/resolv.conf", "/etc/resolv.conf", "--ro-bind", "/etc/hosts", "/etc/hosts",
			"--ro-bind", "/etc/ssl/certs/ca-certificates.crt", "/etc/ssl/certs/ca-certificates.crt",
			"--setenv", "SSL_CERT_FILE", "/etc/ssl/certs/ca-certificates.crt")
	}
	box = append(box, "--", "/usr/bin/codex")
	cmd := exec.CommandContext(ctx, "/usr/bin/bwrap", append(box, args...)...)
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// reviewedCodex lists the builds that passed TestCodexOfflineAdapter, which
// drives the installed CLI against a loopback model without a login. Run it
// with CRQ_V3_TEST_CODEX_SANDBOX=1 before adding another one.
var reviewedCodex = []string{"0.177.4", "0.179.0"}

func reviewedBuild(version string) bool {
	number, ok := strings.CutPrefix(strings.TrimSpace(version), "codex-cli ")
	return ok && slices.Contains(reviewedCodex, number)
}

func checkCodexSandbox(ctx context.Context) error {
	out, err := codexCommand(ctx, "", "", false, "--version").Output()
	if err != nil || !reviewedBuild(string(out)) {
		return fmt.Errorf("expected a reviewed Linux /usr/bin/codex (%s) in Bubblewrap", strings.Join(reviewedCodex, " or "))
	}
	home, err := os.MkdirTemp("", "crq-profile-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	if err := os.WriteFile(filepath.Join(home, "canary"), []byte("probe"), 0600); err != nil {
		return err
	}
	const probe = `set -eu
test ! -r /private/canary
test ! -r /work
test ! -w /usr
test ! -r /proc/1/root/private/canary
test -x /usr/bin/ip
if /usr/bin/ip route; then exit 1; fi
`
	cmd := codexCommand(ctx, home, "", false, "sandbox", "-P", "crq", "-c", codexPolicy, "--", "/bin/sh", "-c", probe)
	if err := cmd.Run(); err != nil {
		return errors.New("Codex failed the offline minimal-permissions probe")
	}
	return nil
}

// CheckCodex neither starts a model nor consumes a GitHub request.
func CheckCodex(ctx context.Context) error {
	if _, _, err := CommitAuthor(); err != nil {
		return err
	}
	return CheckCodexReview(ctx)
}

// CheckCodexReview verifies the tool-free subscription setup without
// requiring a commit identity or starting a model.
func CheckCodexReview(ctx context.Context) error {
	home, err := codexHome()
	if err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	if err = checkCodexSandbox(ctx); err != nil {
		return err
	}
	status, err := codexCommand(ctx, home, "", false, "login", "status").CombinedOutput()
	if err != nil || !bytes.Contains(status, []byte("Logged in using ChatGPT")) {
		return errors.New("no verified ChatGPT subscription login in the dedicated Codex home")
	}
	return nil
}

func codexArgs(m Model) []string {
	args := []string{"exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--strict-config", "--skip-git-repo-check",
		"--json", "--model", m.Name, "--output-schema", "/schema.json"}
	for _, feature := range []string{"shell_tool", "unified_exec", "shell_snapshot", "view_image", "apps", "plugins", "multi_agent", "multi_agent_v2",
		"hooks", "browser_use", "computer_use", "code_mode", "code_mode_host", "memories", "daemon_auto_start"} {
		args = append(args, "--disable", feature)
	}
	for _, option := range []string{codexPolicy, `default_permissions="crq"`, `approval_policy="never"`,
		`forced_login_method="chatgpt"`, `web_search="disabled"`, `shell_environment_policy.inherit="none"`,
		"agents.max_threads=1", "agents.max_depth=0", "project_doc_max_bytes=0"} {
		args = append(args, "-c", option)
	}
	if m.Effort != "" {
		args = append(args, "-c", `model_reasoning_effort="`+m.Effort+`"`)
	}
	return append(args, "-")
}

func codexResponse(ctx context.Context, m Model, prompt []byte, schema string, leaseUntil time.Time) ([]byte, error) {
	if err := CheckCodexReview(ctx); err != nil {
		return nil, err
	}
	home, err := codexHome()
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp("", "crq-schema-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	_, err = io.WriteString(file, schema)
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	cmd := codexCommand(ctx, home, file.Name(), true, codexArgs(m)...)
	cmd.Stdin = bytes.NewReader(prompt)
	return runProposal(ctx, cmd, leaseUntil)
}

func runProposal(ctx context.Context, cmd *exec.Cmd, leaseUntil time.Time) ([]byte, error) {
	if !time.Now().Before(leaseUntil) {
		return nil, errors.New("Codex launch lease elapsed, reconcile this receipt")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("could not launch the proposal worker")
	}
	data, err := proposalResponse(stdout)
	if err != nil {
		_ = cmd.Process.Kill()
	}
	if waitErr := cmd.Wait(); waitErr != nil || err != nil {
		return nil, errors.Join(ctx.Err(), err, errors.New("proposal worker did not confirm a clean exit"))
	}
	return data, nil
}

// CLI diagnostics and tool replies are never logged, and the model's text only
// in the log of its fix. What ends a turn, such as a model that the account does not
// have, is all that Codex says itself. Reject tool activity even if a later message looks like
// a well-formed edit.
func proposalResponse(r io.Reader) ([]byte, error) {
	const limit = 2 << 20
	input := &io.LimitedReader{R: r, N: limit}
	scan := bufio.NewScanner(input)
	scan.Buffer(make([]byte, 4096), limit)
	var text, warned string
	var started, done bool
	invalid := errors.New("expected one complete, tool-free proposal turn")
	for scan.Scan() {
		var e struct {
			Type string `json:"type"`
			Item struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Message string `json:"message"`
			} `json:"item"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(scan.Bytes(), &e) != nil || done {
			return nil, invalid
		}
		switch e.Type {
		case "thread.started":
			if started {
				return nil, invalid
			}
		case "turn.started":
			if started {
				return nil, invalid
			}
			started = true
		case "turn.completed":
			if !started || text == "" {
				return nil, invalid
			}
			done = true
		case "item.started", "item.completed":
			if !started && e.Item.Type == "error" {
				if !strings.HasPrefix(e.Item.Message, "Code Mode is unavailable because code-mode host is disabled.") {
					warned = e.Item.Message // the turn may still say more
				}
				continue
			}
			if !started || e.Item.Type != "reasoning" && e.Item.Type != "agent_message" {
				return nil, invalid
			}
			if e.Item.Type == "agent_message" && e.Type == "item.completed" {
				if text != "" {
					return nil, invalid
				}
				text = e.Item.Text
			}
		case "error", "turn.failed":
			return nil, codexSays(cmp.Or(e.Message, e.Error.Message, warned), invalid)
		default:
			return nil, invalid
		}
	}
	if !done || warned != "" || input.N == 0 || scan.Err() != nil {
		return nil, codexSays(warned, invalid)
	}
	return []byte(text), nil
}

func codexSays(text string, invalid error) error {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return invalid
	}
	if len(text) > 300 {
		text = strings.ToValidUTF8(text[:300], "") + "…"
	}
	return errors.New("Codex says: " + text)
}
