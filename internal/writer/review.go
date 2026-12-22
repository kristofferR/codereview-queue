package writer

import (
	"context"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

const reviewTimeout = 15 * time.Minute

// A branch review is independent of the writer. In particular it cannot
// satisfy a queue requirement or spend from a review budget.
func localReview(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	source := fs.String("source", "", "local Git repository")
	base := fs.String("base", "", "base commit")
	head := fs.String("head", "", "head commit")
	check := fs.Bool("check", false, "show the exact source scope without a model call")
	m := autofix.Model{Provider: "codex"}
	fs.StringVar(&m.Name, "model", "", "Codex subscription model")
	fs.StringVar(&m.Effort, "effort", "", "reasoning effort")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *check && (m.Name != "" || m.Effort != "") || !*check && m.Name == "" {
		return errors.New("usage: crq-v3 review --source PATH --base SHA --head SHA (--check | --model NAME [--effort LEVEL])")
	}
	input, err := autofix.PrepareReview(ctx, *source, "", *base, *head)
	if err != nil {
		return err
	}
	if *check {
		return printJSON(out, input.Scope())
	}
	result, err := input.Review(ctx, m, m.Name, time.Now().Add(reviewTimeout))
	if err != nil {
		return err
	}
	return printJSON(out, struct {
		Scope  autofix.ReviewScope `json:"scope"`
		Model  string              `json:"model"`
		Effort string              `json:"effort,omitempty"`
		autofix.ReviewResult
	}{input.Scope(), m.Name, m.Effort, result})
}
