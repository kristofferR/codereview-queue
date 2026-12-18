package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/serve"
)

func (g githubGateway) PostIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (serve.GitHubResponse, error) {
	reply, err := g.client.ForwardIssueCommentOnce(gh.WithCaller(ctx, serve.CallerOf(ctx)), repo, pr, body)
	return serve.GitHubResponse{Status: reply.Status, Body: reply.Body}, err
}
