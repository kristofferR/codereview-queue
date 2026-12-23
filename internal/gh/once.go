package gh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// ErrUnconfirmed says that a request may have been carried out, although nobody
// got the answer.
var ErrUnconfirmed = errors.New("the answer was lost")

type onceKey struct{}

// Once marks requests that must not happen twice. One whose fate is unknown ends
// with ErrUnconfirmed instead of being repeated, by a gateway as well.
func Once(ctx context.Context) context.Context { return context.WithValue(ctx, onceKey{}, true) }

func sentOnce(ctx context.Context) bool { return ctx.Value(onceKey{}) != nil }

// doOnce sends req a single time. Only a plain answer from GitHub, or from the
// gateway for it, says what became of it.
func (g *GitHub) doOnce(ctx context.Context, req *http.Request, fullURL string) (*http.Response, error) {
	method := req.Method
	lost := func(why error) (*http.Response, error) {
		return nil, fmt.Errorf("%w: %w", ErrUnconfirmed, why)
	}
	req.GetBody = nil // nothing below may send it again
	client := *g.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		g.countRequest(ctx, method, fullURL, outcomeError)
		if ctx.Err() != nil {
			return lost(ctx.Err())
		}
		return lost(fmt.Errorf("%s did not answer", g.networkTarget()))
	}
	g.noteQuota(resp.Header)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 400 || resp.StatusCode >= 500 || isHTMLResponse(resp) {
		g.countRequest(ctx, method, fullURL, strconv.Itoa(resp.StatusCode))
		return lost(fmt.Errorf("%s answered HTTP %d", g.networkTarget(), resp.StatusCode))
	}
	if rl := rateLimitFrom(resp, string(body)); rl != nil {
		g.countRequest(ctx, method, fullURL, outcomeLimited)
		rl.Method, rl.URL = method, fullURL
		g.noteThrottle(quotaBucket(fullURL), rl)
		return nil, rl
	}
	g.countRequest(ctx, method, fullURL, strconv.Itoa(resp.StatusCode))
	return nil, &APIError{Method: method, URL: fullURL, Status: resp.StatusCode, Body: string(body)}
}
