package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

func (g githubGateway) DeleteRequestOnce(ctx context.Context, d gh.CommentDeletion) error {
	return g.client.ForwardDeleteRequestOnce(gh.WithCaller(ctx, gateway.CallerOf(ctx)), d)
}
