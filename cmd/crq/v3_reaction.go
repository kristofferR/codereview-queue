package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

func (g githubGateway) ReactOnce(ctx context.Context, repo string, commentID int64, content string) error {
	return g.client.ForwardReactionOnce(gh.WithCaller(ctx, gateway.CallerOf(ctx)), repo, commentID, content)
}
