package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

func (g githubGateway) PostIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (gateway.Response, error) {
	reply, err := g.client.ForwardIssueCommentOnce(gh.WithCaller(ctx, gateway.CallerOf(ctx)), repo, pr, body)
	return gateway.Response{Status: reply.Status, Body: reply.Body}, err
}
