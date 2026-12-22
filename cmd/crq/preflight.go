package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/config"
	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/preflight"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

func preflightCommand(ctx context.Context, args []string, out io.Writer) error {
	var o preflight.Options
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.ReviewType, "type", "all", "all, committed or uncommitted")
	fs.StringVar(&o.Base, "base", "", "base branch")
	fs.StringVar(&o.BaseCommit, "base-commit", "", "base commit")
	fs.StringVar(&o.Dir, "dir", "", "directory to review")
	fs.BoolVar(&o.Light, "light", false, "a lighter review")
	fs.DurationVar(&o.Timeout, "timeout", 0, "give up after this long")
	fs.StringVar(&o.Binary, "bin", "", "CodeRabbit CLI to run")
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.ExtraArgs = fs.Args()
	if o.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.Timeout)
		defer cancel()
	}
	if until, blocked := accountBlocked(ctx, o); blocked {
		return printJSON(out, preflight.Skipped(o, "the CodeRabbit account cannot take another review yet", until))
	}
	report, code, err := preflight.Run(ctx, o)
	if printErr := printJSON(out, report); printErr != nil {
		return printErr
	}
	if err != nil {
		stderrLogger{}.Printf("%v", err)
	}
	if code != 0 {
		return exitCode(code)
	}
	return nil
}

// accountBlocked asks the queue whether the account this CLI is signed in to
// is cooling down. It is a courtesy: a local review works without a queue, so
// anything unknown means go ahead.
func accountBlocked(ctx context.Context, o preflight.Options) (time.Time, bool) {
	if preflight.HasExplicitCredentials(o.ExtraArgs) {
		return time.Time{}, false // maybe another account
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	link, _, done := connect()
	defer done()
	var view struct {
		Known  map[string]v3.Reviewer `json:"known"`
		Until  map[string]time.Time   `json:"until"`
		Owners []string               `json:"owners"`
	}
	if ask(ctx, link, "/api/reviewers", &view) != nil {
		return time.Time{}, false
	}
	for name, r := range view.Known {
		until := view.Until[name]
		if !strings.EqualFold(r.Login, dialect.CodeRabbitLogin) || !until.After(time.Now()) {
			continue
		}
		binary, err := preflight.CodeRabbitBinary(o.Binary)
		if err != nil {
			return time.Time{}, false
		}
		org := codeRabbitLogin(ctx, binary).Org
		for _, owner := range view.Owners {
			if strings.EqualFold(owner, org) {
				return until, true
			}
		}
	}
	return time.Time{}, false
}

// ask reads one of the writer's answers.
func ask(ctx context.Context, link http.RoundTripper, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://crq"+path, nil)
	if err != nil {
		return err
	}
	resp, err := link.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &gh.APIError{Method: http.MethodGet, URL: path, Status: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type codeRabbitAuth struct {
	Authenticated bool   `json:"authenticated"`
	Org           string `json:"current_org,omitempty"`
	Error         string `json:"error,omitempty"`
}

func codeRabbitLogin(ctx context.Context, binary string) codeRabbitAuth {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, binary, "auth", "status", "--agent").Output()
	if err != nil {
		return codeRabbitAuth{Error: err.Error()}
	}
	var status struct {
		Authenticated bool `json:"authenticated"`
		CurrentOrg    struct {
			Name string `json:"name"`
		} `json:"currentOrg"`
	}
	if err := json.Unmarshal(data, &status); err != nil {
		return codeRabbitAuth{Error: "cannot read the CodeRabbit CLI's status"}
	}
	return codeRabbitAuth{Authenticated: status.Authenticated, Org: status.CurrentOrg.Name}
}

func requestsCommand(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("requests", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	window := fs.Duration("window", time.Hour, "how far back to count, up to an hour")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	report, err := gh.ServerRequests(ctx, cfg.ServerURL, cfg.ServerToken, *window)
	if err != nil {
		return err
	}
	return printJSON(out, report)
}
