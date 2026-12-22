package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

func (g githubGateway) ApplyReportOnce(ctx context.Context, op gh.ReportOperation) (gh.ReportReceipt, error) {
	return g.client.ForwardReportOnce(gh.WithCaller(ctx, gateway.CallerOf(ctx)), op)
}
