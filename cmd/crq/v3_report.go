package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/serve"
)

func (g githubGateway) ApplyReportOnce(ctx context.Context, op gh.ReportOperation) (gh.ReportReceipt, error) {
	return g.client.ForwardReportOnce(gh.WithCaller(ctx, serve.CallerOf(ctx)), op)
}
