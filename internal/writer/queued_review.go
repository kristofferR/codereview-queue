package writer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

type subscriptionReview struct {
	check func(context.Context) error
	run   func(autofix.ReviewInput, context.Context, autofix.Model, string, time.Time) (autofix.ReviewResult, error)
}

func reviewTicket(ctx context.Context, dir string, in reviewerIntent) (reviewerTicket, error) {
	payload, err := json.Marshal(in)
	if err != nil {
		return reviewerTicket{}, err
	}
	var b bytes.Buffer
	if err := request(ctx, filepath.Join(dir, "control.sock"), http.MethodPost, "/api/reviewer", payload, &b); err != nil {
		return reviewerTicket{}, err
	}
	var g reviewerTicket
	if err := v3.Decode(b.Bytes(), &g); err != nil || g.Request != in.Request ||
		g.Replayed && g.Handoff == 0 || !g.Replayed && (in.Take != (g.Handoff != 0) || g.Revision == 0 || g.Base == "") {
		return reviewerTicket{}, errors.New("invalid model review receipt, reconcile with the original request ID")
	}
	return g, nil
}

func queuedReview(ctx context.Context, dir string, args []string, out io.Writer, worker subscriptionReview) error {
	usage := errors.New("usage: crq review NAME REPO PR --source PATH --head SHA --id KEY [--check | --digest SHA256]")
	if len(args) < 3 {
		return usage
	}
	repo, pr, err := parseTarget(args[1], args[2])
	if err != nil {
		return err
	}
	in := reviewerIntent{Request: v3.Request{Target: v3.Target{Repo: repo, PR: pr}, Reviewer: args[0]}}
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&in.ID, "id", "", "idempotency key")
	fs.StringVar(&in.Head, "head", "", "expected commit")
	source := fs.String("source", "", "local Git repository")
	check := fs.Bool("check", false, "preview only")
	var digest *string
	fs.Func("digest", "require this preview's model input", func(value string) error {
		digest = &value
		return nil
	})
	if err := fs.Parse(args[3:]); err != nil || fs.NArg() != 0 || in.ID == "" || *source == "" || in.Head == "" || *check && digest != nil {
		return usage
	}
	preview, err := reviewTicket(ctx, dir, in)
	if err != nil {
		return err
	}
	if preview.Replayed {
		return printJSON(out, preview)
	}
	model := autofix.Model{Provider: "codex", Name: preview.ReviewerConfig.Model, Effort: preview.ReviewerConfig.Effort}
	if err := model.ValidateCodex(); err != nil {
		return err
	}
	input, err := autofix.PrepareReview(ctx, *source, repo, preview.Base, in.Head, preview.Dismissed...)
	if err != nil {
		return err
	}
	scope := input.Scope()
	// The preview authorizes one specific queued comparison, including
	// the pricing and policy the operator saw, even across CLI invocations.
	approval, err := json.Marshal(struct {
		Preview reviewerTicket
		ID      string
		Input   string
	}{preview, in.ID, scope.Digest})
	if err != nil {
		return err
	}
	scope.Digest = fmt.Sprintf("%x", sha256.Sum256(approval))
	type response struct {
		reviewerTicket
		Scope autofix.ReviewScope `json:"scope"`
		*autofix.ReviewResult
	}
	if *check {
		return printJSON(out, response{preview, scope, nil})
	}
	if digest != nil && *digest != scope.Digest {
		return errors.New("review or policy differs from the approved digest, inspect --check again")
	}
	if err := worker.check(ctx); err != nil {
		return err
	}
	in.Take, in.Revision, in.Base, in.Dismissed = true, preview.Revision, scope.Base, preview.Dismissed
	g, err := reviewTicket(ctx, dir, in)
	if err != nil {
		return err
	}
	if g.Replayed {
		return printJSON(out, g)
	}
	// Never use a historical grant as permission to start. Even when
	// capacity expires during transport, report the unused handoff.
	until := time.Now().Add(reviewTimeout)
	if !g.Until.IsZero() && g.Until.Before(until) {
		until = g.Until
	}
	var result autofix.ReviewResult
	if !g.Pending || g.Revision != in.Revision || g.Base != in.Base || model.Name != g.ReviewerConfig.Model ||
		model.Effort != g.ReviewerConfig.Effort || !time.Now().Before(until) || ctx.Err() != nil {
		err = errors.New("model assignment changed or expired before launch")
	} else {
		result, err = worker.run(input, ctx, model, in.Reviewer, until)
	}
	if err != nil {
		result = autofix.ReviewResult{Result: "unavailable"}
	}
	report := v3.Event{Review: &v3.Review{Request: g.Request, Handoff: g.Handoff, Observed: time.Now().UTC(),
		Result: result.Result, Findings: result.Findings, Body: result.Body}}
	if sendErr := deliverReview(ctx, dir, report, out); sendErr != nil {
		return errors.Join(err, sendErr)
	}
	g.Pending = false
	return errors.Join(err, printJSON(out, response{g, scope, &result}))
}

func deliverReview(ctx context.Context, dir string, report v3.Event, out io.Writer) error {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer stop()
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	var reply bytes.Buffer
	err = request(ctx, filepath.Join(dir, "control.sock"), http.MethodPost, "/api/event", data, &reply)
	if err == nil {
		var ack struct {
			Accepted bool `json:"accepted"`
		}
		if v3.Decode(reply.Bytes(), &ack) == nil && ack.Accepted {
			return nil
		}
		err = errors.New("invalid review acknowledgement")
	}
	// Preserve the worker's observation time. Redelivery is idempotent even
	// if the writer committed the event before losing its response.
	file := filepath.Join(dir, fmt.Sprintf("review-%d.json", report.Review.Handoff))
	if saveErr := reserveFix(file, report); saveErr != nil {
		return errors.Join(err, saveErr, errors.New("save the review event from stdout and submit it with crq event"), printJSON(out, report))
	}
	return fmt.Errorf("review acknowledgement missing, submit the saved event %q to the same writer: %w", file, err)
}
