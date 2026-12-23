// crq is the Code Review Queue: one program that asks review bots for
// reviews, tells agents what to do next and serves the dashboard.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/kristofferR/codereview-queue/internal/config"
	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

const version = "3.0.0"

func main() {
	gh.UserAgent = "crq/" + version
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	in, closeInput := writer.Input(ctx, os.Stdin)
	code := run(ctx, os.Args[1:], in, os.Stdout, os.Stderr)
	closeInput()
	stop()
	os.Exit(code)
}

// exitCode ends the program with a code that says more than failure.
type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit %d", int(c)) }

func run(ctx context.Context, args []string, in io.Reader, out, errs io.Writer) int {
	asJSON := slices.Contains(args, "--json")
	err := command(ctx, args, in, out)
	var code exitCode
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &code):
		return int(code)
	case asJSON:
		json.NewEncoder(errs).Encode(map[string]string{"error": err.Error()})
	default:
		fmt.Fprintln(errs, "crq:", err)
	}
	return 1
}

func command(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) > 1 && args[0] == "--json" { // also accepted in front
		args = append(slices.Clone(args[1:]), "--json")
	}
	if len(args) == 0 {
		args = []string{"help"}
	}
	cmd, args := args[0], args[1:]
	// Every answer is JSON already, except the table that status shows.
	if n := len(args) - 1; n >= 0 && args[n] == "--json" && (cmd != "status" || n > 0) {
		args = args[:n]
	}
	switch cmd {
	case "help", "-h", "--help":
		return help(out, args)
	case "version", "-v", "--version":
		_, err := fmt.Fprintln(out, "crq "+version)
		return err
	}
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		return help(out, []string{cmd})
	}
	if where, gone := retired[cmd]; gone {
		return fmt.Errorf("crq %s is gone in 3.0. %s", cmd, where)
	}
	if cmd == "autofix" && len(args) > 0 && slices.Contains([]string{"install", "on", "off", "list", "status"}, args[0]) {
		return fmt.Errorf("crq autofix %s is gone in 3.0. %s", args[0], retired["watch"])
	}
	if !known(cmd) {
		return fmt.Errorf("unknown command %q, see crq help", cmd)
	}
	switch cmd {
	case "serve":
		return serveCommand(ctx, args, out)
	case "migrate":
		return migrate(ctx, args, out)
	case "doctor":
		return doctor(ctx, out)
	case "preflight":
		return preflightCommand(ctx, args, out)
	case "requests":
		return requestsCommand(ctx, args, out)
	}
	if cmd == "fixer" && len(args) > 0 && args[0] == "install" {
		return installFixer(ctx, args[1:], out)
	}
	if cmd == "fixer" || cmd == "autofix" || cmd == "review" { // these start models
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		cfg.Export(modelSettings...)
		if cmd != "review" { // and fetch and push with git
			cfg.ExportToken()
		}
	}
	link, dir, done := connect()
	defer done()
	return writer.Command(ctx, link, dir, cmd, writer.ForAgents(cmd, args), in, out)
}

// connect finds the running crq: on this machine through its private socket,
// else at CRQ_SERVER_URL. Commands that need neither also work without it.
func connect() (link http.RoundTripper, dir string, done func()) {
	dir = journalDir()
	socket := filepath.Join(dir, "control.sock")
	if _, err := os.Stat(socket); err == nil {
		tr := writer.Socket(dir)
		return tr, dir, tr.CloseIdleConnections
	}
	cfg, err := config.Load()
	if err == nil && strings.HasPrefix(cfg.ServerURL, "https://") {
		var c *gateway.Client
		if c, err = gateway.NewClient(cfg.ServerURL, cfg.ServerToken); err == nil {
			return c, "", c.CloseIdleConnections
		}
	}
	if err == nil {
		err = errors.New("crq serve does not run on this machine. Start it with crq serve install, or set CRQ_SERVER_URL to the HTTPS address of the machine it runs on")
	}
	return unreachable{err}, dir, func() {}
}

type unreachable struct{ err error }

func (u unreachable) RoundTrip(*http.Request) (*http.Response, error) { return nil, u.err }

// journalDir is where crq serve keeps everything it knows. CRQ_DIR changes it
// for the service and for the commands that look for it.
func journalDir() string {
	if cfg, err := config.Load(); err == nil && cfg.Env()["CRQ_DIR"] != "" {
		return cfg.Env()["CRQ_DIR"]
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "crq", "journal")
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

type stderrLogger struct{}

func (stderrLogger) Printf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "crq: "+format+"\n", args...)
}
