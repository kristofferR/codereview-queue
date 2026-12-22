package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

func (g githubGateway) MergeOnce(ctx context.Context, op gh.MergeOperation) (gh.MergeReceipt, error) {
	return g.client.ForwardMergeOnce(gh.WithCaller(ctx, gateway.CallerOf(ctx)), op)
}
