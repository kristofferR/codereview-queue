package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/autofix"
)

// The coordinator owns the socket and the receipt. Restarting it never
// launches a second worker. A proposal worker gets no checkout access.
type coordinator struct {
	socket    string
	checkout  autofix.Checkout
	owner     v3.Work
	automatic bool
	coverage  autofix.Coverage
}

func fixCommand(ctx context.Context, dir string, args []string, in io.Reader, out io.Writer) error {
	if len(args) < 3 {
		return errors.New("usage: crq-v3 autofix REPO PR --head SHA --source PATH --provider NAME --model NAME, or --resume RECEIPT")
	}
	repo, pr, err := parseTarget(args[0], args[1])
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("autofix", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	head := fs.String("head", "", "expected full pull request head")
	runner := fs.String("runner", "", "t3 (default) or codex")
	source := fs.String("source", "", "local repository with the target object")
	prompt := fs.String("prompt", "", "extra instructions from a file or stdin")
	retry := fs.Bool("retry", false, "allow a new attempt on an already reconciled head")
	reason := fs.String("reason", "", "disposition of retained work")
	var m autofix.Model
	fs.StringVar(&m.Provider, "provider", "", "T3 provider instance")
	fs.StringVar(&m.Name, "model", "", "T3 model")
	fs.StringVar(&m.Effort, "effort", "", "effort level or option=value")
	for _, mode := range []string{"resume", "cancel", "ack", "cleanup", "abandon"} {
		fs.Uint64(mode, 0, "receipt")
	}
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	var action string
	var receipt uint64
	fs.Visit(func(f *flag.Flag) {
		if n, ok := f.Value.(flag.Getter).Get().(uint64); ok {
			if action != "" || n == 0 {
				err = errors.New("choose one positive work receipt")
			}
			action, receipt = f.Name, n
		}
	})
	if err != nil {
		return err
	}
	if fs.NArg() != 0 || *reason != "" && action != "ack" && action != "abandon" ||
		action != "" && (*head != "" || *source != "" || *retry || *prompt != "" || *runner != "" || m != (autofix.Model{})) {
		return errors.New("do not combine launch arguments and receipt commands")
	}
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	host = strings.ToLower(host)
	c := coordinator{socket: filepath.Join(dir, "control.sock")}
	var d v3.Decision
	if action == "" {
		f := fixer{dir: dir, repo: repo, model: m, runner: *runner}
		if err := f.validateRunner(); err != nil {
			return err
		}
		if *head == "" || *source == "" {
			return errors.New("launch needs --head and --source")
		}
		if f.Runner() == "codex" {
			if err := autofix.CheckCodex(ctx); err != nil {
				return err
			}
		}
		var instructions []byte
		if *prompt != "" {
			instructions, err = readInput(*prompt, in)
			if err != nil {
				return err
			}
		}
		// The fleet takes its occupancy snapshot under this same lock.
		// Existing receipt operations remain available for recovery.
		lock, lockErr := lockFixer(f.lockPath())
		if lockErr != nil {
			return lockErr
		}
		defer lock.Close()
		target := v3.Target{Repo: repo, PR: pr, Head: *head}
		d, err = c.send(ctx, v3.WorkEvent{Target: target, Host: host, Action: "claim", Runner: f.Runner(), Retry: *retry})
		if err != nil {
			return err
		}
		c.owner = d.Work.Work
		receipt = c.owner.Receipt
		c.checkout, err = autofix.Local(dir, receipt)
		if err == nil {
			d, err = c.launch(ctx, func(ctx context.Context) error {
				return c.checkout.Prepare(ctx, *source, c.owner.Head)
			}, m, string(instructions))
		}
	} else {
		_, path, _, _ := command("why", args[:2], nil)
		var b bytes.Buffer
		if err := request(ctx, c.socket, "GET", path, nil, &b); err != nil {
			return err
		}
		if json.Unmarshal(b.Bytes(), &d) != nil || d.Work == nil || !v3.AutomatedRunner(d.Work.Runner) || d.Work.Receipt != receipt || d.Work.Host != host {
			return errors.New("use the recorded worker receipt on the owning host")
		}
		// Cleanup and already-finished resumes can return this inspection
		// directly, without a subsequent worker reply.
		d.Advice = v3.Advice{}
		c.owner = d.Work.Work
		c.checkout, err = autofix.Local(dir, receipt)
		if err != nil {
			return err
		}
		switch action {
		case "ack", "cancel", "abandon":
			if action != "cancel" {
				if err := c.requireStopped(ctx); err != nil {
					return err
				}
			}
			d, err = c.send(ctx, v3.WorkEvent{Action: action, Reason: *reason})
		case "cleanup":
			err = c.cleanup(ctx)
		case "resume":
			if c.owner.Runner == "codex" {
				return c.inspectLocal(ctx, d, out)
			}
			if c.owner.Phase == "starting" {
				id, findErr := c.checkout.Recover(ctx, c.owner)
				if findErr != nil {
					return findErr
				}
				d, err = c.send(ctx, v3.WorkEvent{Action: "bind", ThreadID: id})
			}
		}
	}
	if err == nil && (action == "" || action == "resume") {
		switch d.Work.Phase {
		case "claimed":
			return fmt.Errorf("receipt %d never reached launch, cancel and acknowledge it before retrying", receipt)
		case "running", "question", "draining", "recovery":
			d, err = c.follow(ctx, d)
		}
	}
	if err != nil {
		return fmt.Errorf("fix receipt %d on %s, check status before retrying: %w", receipt, host, err)
	}
	return printJSON(out, struct {
		v3.Decision
		Checkout string `json:"checkout"`
	}{d, c.checkout.Path})
}

func (c coordinator) send(ctx context.Context, e v3.WorkEvent) (v3.Decision, error) {
	if e.Action != "claim" {
		e.Target, e.Host, e.Receipt = c.owner.Target, c.owner.Host, c.owner.Receipt
	}
	req := workRequest{WorkEvent: e}
	if c.automatic && (e.Action == "claim" || e.Action == "start") {
		req.Action = "auto_" + e.Action
		req.Coverage = c.coverage
	}
	body, err := json.Marshal(req)
	if err != nil {
		return v3.Decision{}, err
	}
	var buf bytes.Buffer
	if err := request(ctx, c.socket, "POST", "/api/work", body, &buf); err != nil {
		return v3.Decision{}, err
	}
	var d v3.Decision
	if err := json.Unmarshal(buf.Bytes(), &d); err != nil || d.Work == nil || d.Work.Host != e.Host || d.Work.Target != e.Target ||
		e.Runner != "" && e.Runner != d.Work.Runner || e.Receipt != 0 && c.owner.Runner != d.Work.Runner ||
		e.Receipt != 0 && d.Work.Receipt != e.Receipt {
		return v3.Decision{}, errors.New("writer did not confirm this work receipt")
	}
	return d, nil
}

func (c coordinator) launch(ctx context.Context, prepare func(context.Context) error, m autofix.Model, prompt string) (v3.Decision, error) {
	if c.owner.Runner == "codex" {
		lock, err := lockFixer(c.localLock())
		if err != nil {
			return v3.Decision{}, err
		}
		defer lock.Close()
	}
	preparing, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(v3.WorkLease / 4)
		defer tick.Stop()
		for {
			select {
			case <-preparing.Done():
				return
			case <-tick.C:
				if _, err := c.send(preparing, v3.WorkEvent{Action: "prepare"}); err != nil {
					stop()
					return
				}
			}
		}
	}()
	err := prepare(preparing)
	var project string
	if err == nil && c.owner.Runner == "t3" {
		project, err = c.checkout.Project(preparing, c.owner)
	}
	if err == nil {
		err = c.checkout.Ready(preparing, c.owner.Head)
	}
	if err != nil {
		stop()
		<-done
		_, recordErr := c.send(ctx, v3.WorkEvent{Action: "failed"})
		return v3.Decision{}, errors.Join(err, recordErr)
	}
	d, err := c.send(preparing, v3.WorkEvent{Action: "start", ProjectID: project})
	stop()
	<-done
	if err != nil {
		return v3.Decision{}, err
	}
	// After this point a missing acknowledgement is ambiguous. Keep the
	// starting record so resume can find a thread, never issue a second start.
	if c.automatic && !sameFix(d, c.owner) {
		return v3.Decision{}, errors.New("automatic launch no longer authorized")
	}
	if c.owner.Runner == "codex" {
		return c.runCodex(ctx, d, m, prompt)
	}
	id, err := c.checkout.Start(ctx, d, m, prompt)
	if err != nil {
		return v3.Decision{}, err
	}
	return c.send(ctx, v3.WorkEvent{Action: "bind", ThreadID: id})
}

func (c coordinator) follow(ctx context.Context, d v3.Decision) (v3.Decision, error) {
	var lastHeartbeat time.Time
	for {
		w := d.Work.Work
		action, err := c.checkout.Progress(ctx, w)
		if err != nil {
			return v3.Decision{}, err
		}
		if action == w.Phase && (action == "question" || action == "recovery") {
			return d, nil
		}
		e := v3.WorkEvent{Action: action}
		if action == "finished" || action == "failed" || action == "canceled" {
			if busy, err := c.checkout.Busy(ctx); err != nil {
				return v3.Decision{}, err
			} else if busy {
				if w.Phase == "draining" {
					return d, nil
				}
				return c.send(ctx, v3.WorkEvent{Action: "draining"})
			}
			result, err := c.checkout.Inspect(ctx, w.Head)
			if err != nil {
				return v3.Decision{}, err
			}
			e.Commit, e.Dirty = result.Commit, &result.Dirty
		}
		if action != "heartbeat" || time.Since(lastHeartbeat) >= v3.WorkLease/4 {
			d, err = c.send(ctx, e)
			if err != nil {
				return v3.Decision{}, err
			}
			lastHeartbeat = time.Now()
		}
		if action != "heartbeat" {
			return d, nil
		}
		select {
		case <-ctx.Done():
			return v3.Decision{}, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func (c coordinator) requireStopped(ctx context.Context) error {
	if c.owner.Runner == "codex" {
		if err := checkFixerLock(c.localLock()); err != nil {
			return errors.Join(errors.New("the local worker may still be running"), err)
		}
		if busy, err := c.checkout.Busy(ctx); err != nil || busy {
			return errors.Join(errors.New("cannot verify the checkout is idle"), err)
		}
		return nil
	}
	if c.owner.ProjectID == "" {
		return nil // preparation ended before launch
	}
	if c.owner.ThreadID == "" {
		if _, err := c.checkout.Recover(ctx, c.owner); !errors.Is(err, autofix.ErrNoThread) {
			return errors.Join(errors.New("unconfirmed T3 launch, resume the receipt first"), err)
		}
	} else {
		phase, err := c.checkout.Progress(ctx, c.owner)
		if err != nil {
			return err
		}
		if phase != "finished" && phase != "failed" && phase != "canceled" {
			return errors.New("T3 is active or may automatically resume, reconcile this receipt in T3 first")
		}
	}
	if busy, err := c.checkout.Busy(ctx); err != nil || busy {
		return errors.Join(errors.New("cannot verify the checkout is idle"), err)
	}
	return nil
}

func (c coordinator) cleanup(ctx context.Context) error {
	if c.owner.Commit != "" {
		d, err := c.send(ctx, v3.WorkEvent{Action: "verify_cleanup"})
		if err != nil {
			return err
		}
		c.owner = d.Work.Work
	}
	if err := c.requireStopped(ctx); err != nil {
		return err
	}
	return c.checkout.Cleanup(ctx, c.owner)
}
