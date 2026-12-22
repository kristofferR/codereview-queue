package writer

import (
	"context"
	"errors"
	"flag"
	"io"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

// threadCommand closes review threads on GitHub, or answers them with the
// reason a finding is not addressed. The writer sees the result by itself.
func threadCommand(ctx context.Context, cmd string, args []string, out io.Writer, connect gatewayFunc) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	usage := "usage: resolve THREAD-ID..."
	var reason string
	var open bool
	if cmd == "decline" {
		usage = "usage: decline THREAD-ID... --reason TEXT [--keep-open]"
		fs.StringVar(&reason, "reason", "", "why")
		fs.BoolVar(&open, "keep-open", false, "answer without closing the thread")
	}
	var ids []string
	for len(args) > 0 { // options may come after the threads
		if !strings.HasPrefix(args[0], "-") {
			ids, args = append(ids, args[0]), args[1:]
			continue
		}
		if fs.Parse(args) != nil {
			return errors.New(usage)
		}
		args = fs.Args()
	}
	if len(ids) == 0 || cmd == "decline" && strings.TrimSpace(reason) == "" {
		return errors.New(usage)
	}
	client, _, err := connect("crq-" + cmd)
	if err != nil {
		return err
	}
	if cmd == "resolve" {
		done, err := gh.ResolveThreads(ctx, client, ids)
		return errors.Join(err, printDone(out, done))
	}
	done, err := gh.DeclineThreads(ctx, client, ids, reason, !open)
	return errors.Join(err, printDone(out, done))
}

// printDone also reports what had already happened when an error stopped it.
func printDone[T any](out io.Writer, done []T) error {
	if len(done) == 0 {
		return nil
	}
	return printJSON(out, done)
}
