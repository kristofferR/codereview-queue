package main

import (
	"context"

	"github.com/kristofferR/codereview-queue/internal/gateway"
	"github.com/kristofferR/codereview-queue/internal/gh"
)

// githubGateway counts what others send through this process under their own
// name.
type githubGateway struct{ client *gh.GitHub }

func called(ctx context.Context) context.Context {
	if gateway.OnceOf(ctx) {
		ctx = gh.Once(ctx)
	}
	return gh.WithCaller(ctx, gateway.CallerOf(ctx))
}

func (g githubGateway) Forward(ctx context.Context, method, requestURI string, body []byte) (gateway.Response, error) {
	r, err := g.client.Forward(called(ctx), method, requestURI, body)
	if err != nil {
		return gateway.Response{}, err
	}
	return gateway.Response{Status: r.Status, Header: r.Header, Body: r.Body}, nil
}
