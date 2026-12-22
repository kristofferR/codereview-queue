package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type describer struct {
	check func(context.Context) error
	run   func(autofix.DescribeInput, context.Context, autofix.Model, time.Time) (v3.ChangeText, error)
}

// describeCommand has a model describe the current commit of one PR for its
// report. The writer drops the text as soon as the PR moves on.
func describeCommand(ctx context.Context, dir string, args []string, out io.Writer, worker describer) error {
	usage := errors.New("usage: crq-v3 describe REPO PR --source PATH --head SHA (--check | --model NAME [--effort LEVEL])")
	if len(args) < 2 {
		return usage
	}
	repo, pr, err := parseTarget(args[0], args[1])
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("describe", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	source := fs.String("source", "", "local Git repository")
	head := fs.String("head", "", "expected commit")
	check := fs.Bool("check", false, "show the exact source scope without a model call")
	m := autofix.Model{Provider: "codex"}
	fs.StringVar(&m.Name, "model", "", "Codex subscription model")
	fs.StringVar(&m.Effort, "effort", "", "reasoning effort")
	if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 || *source == "" || *head == "" || *check == (m.Name != "") || *check && m.Effort != "" {
		return usage
	}
	socket := filepath.Join(dir, "control.sock")
	var reply bytes.Buffer
	if err := request(ctx, socket, http.MethodGet, fmt.Sprintf("/api/why?repo=%s&pr=%d", url.QueryEscape(repo), pr), nil, &reply); err != nil {
		return err
	}
	var d v3.Decision
	if err := json.Unmarshal(reply.Bytes(), &d); err != nil {
		return err
	}
	if d.Unverified || d.Pull.Closed || d.Pull.Head != *head {
		return errors.New("--head is not the verified commit of an open pull request")
	}
	input, err := autofix.PrepareDescription(ctx, *source, repo, d.Pull.BaseHead, *head)
	if err != nil {
		return err
	}
	if *check {
		return printJSON(out, input.Scope())
	}
	if err := errors.Join(m.ValidateCodex(), worker.check(ctx)); err != nil {
		return err
	}
	text, err := worker.run(input, ctx, m, time.Now().Add(reviewTimeout))
	if err != nil {
		return err
	}
	text.Target, text.BaseBranch, text.Model = d.Pull.Target, d.Pull.BaseBranch, m.DisplayName()
	body, err := json.Marshal(text)
	if err != nil {
		return err
	}
	if err := request(ctx, socket, http.MethodPut, "/api/describe", body, io.Discard); err != nil {
		return err
	}
	return printJSON(out, text)
}
