package main

import (
	"context"
	"errors"
	"flag"

	"github.com/kristofferR/codereview-queue/internal/crq"
)

func recoverV2Write(ctx context.Context, service *crq.Service, args []string) int {
	opts := flag.NewFlagSet("recover-v2-write", flag.ContinueOnError)
	confirmed := opts.Bool("confirm-stopped-and-reconciled", false, "the sender stopped and the GitHub outcome has been reconciled")
	reason := opts.String("reason", "", "how this specific write was verified")
	if len(args) == 0 || opts.Parse(args[1:]) != nil || opts.NArg() != 0 {
		fatal(errors.New("usage: crq debug recover-v2-write <id> [--confirm-stopped-and-reconciled --reason <evidence>]"))
		return 1
	}
	result, err := service.RecoverV2Write(ctx, args[0], *confirmed, *reason)
	if err != nil {
		fatal(err)
		return 1
	}
	printJSON(result)
	return 0
}
