package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// CommentRefusal is proof that a write did not occur. A transport error
// or an unexpected reply can never be converted into this result.
type CommentRefusal struct {
	Status int  `json:"status"`
	Local  bool `json:"local,omitempty"`
	// A throttle affects every write.
	RetryAt time.Time `json:"retry_at,omitzero"`
}

func (e *CommentRefusal) Error() string {
	if !e.RetryAt.IsZero() {
		return "GitHub writes throttled"
	}
	if e.Local {
		return fmt.Sprintf("crq did not send the request (HTTP %d)", e.Status)
	}
	return fmt.Sprintf("GitHub rejected the request (HTTP %d)", e.Status)
}

// Valid accepts only definitive rejection statuses. Ambiguous transport
// results (including 408, redirects and 5xx) must keep the reservation.
func (e *CommentRefusal) Valid() bool {
	if e == nil {
		return false
	}
	switch e.Status {
	case http.StatusTooManyRequests:
		return !e.RetryAt.IsZero()
	case http.StatusForbidden:
		return true // permission denial or a documented throttle
	case http.StatusConflict:
		return e.Local && e.RetryAt.IsZero() // it changed before the write
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity:
		return e.RetryAt.IsZero()
	}
	return false
}

// errNoCredential stops a write that GitHub would only refuse.
var errNoCredential = errors.New("no GitHub credential for writes")

// CheckWrites verifies, without writing, that this client can write for itself.
// Only the process that owns the GitHub credential can.
func (g *GitHub) CheckWrites() error {
	if g.gatewayURL != "" || g.authToken() == "" {
		return errNoCredential
	}
	return nil
}

// PostIssueCommentOnce never retries an ambiguous outcome. Callers must
// reconcile the original command before considering another handoff.
// No caller-supplied path, query, headers or redirect can change the target.
func (g *GitHub) PostIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (IssueComment, error) {
	if g.CheckWrites() != nil || !validReportRepo(repo) || pr < 1 || !validCommentBody(body) {
		return IssueComment{}, &CommentRefusal{Status: http.StatusBadRequest, Local: true}
	}
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return IssueComment{}, err
	}
	r, err := g.writeOnce(ctx, http.MethodPost, fmt.Sprintf("%s/repos/%s/issues/%d/comments", g.apiBase, repoPath(repo), pr), payload, "")
	if refusal, ok := err.(*CommentRefusal); ok {
		return IssueComment{}, refusal
	}
	var comment IssueComment
	if err != nil || r.Status != http.StatusCreated || json.Unmarshal(r.Body, &comment) != nil {
		// The cause can quote a private GitHub reply.
		return IssueComment{}, errors.New("could not confirm comment creation")
	}
	return comment, nil
}

var commentRepo = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

// writeOnce shares throttle accounting with ordinary GitHub calls, but never
// replays a write.
func (g *GitHub) writeOnce(ctx context.Context, method, url string, payload []byte, credential string) (ForwardResponse, error) {
	bucket := quotaBucket(url)
	if rl := g.throttled(bucket, method, url); rl != nil {
		g.countRequest(ctx, method, url, outcomeThrottled)
		return ForwardResponse{}, &CommentRefusal{Status: http.StatusTooManyRequests, Local: true, RetryAt: rl.Until.UTC()}
	}
	sent := time.Now()
	r, err := g.once(ctx, method, url, payload, credential)
	if err != nil {
		g.countRequest(ctx, method, url, outcomeError)
		return ForwardResponse{}, err
	}
	g.noteQuota(r.Header)
	if bucket == "graphql" && r.Status == http.StatusOK {
		// GraphQL may return both data and errors. Remember an exhausted
		// allowance, but never infer that a mutation was not delivered.
		var envelope graphQLEnvelope
		if json.Unmarshal(r.Body, &envelope) == nil && len(envelope.Errors) > 0 {
			first := envelope.Errors[0]
			msg := strings.ToLower(first.Message)
			if strings.EqualFold(first.Type, "RATE_LIMITED") || strings.Contains(msg, "rate limit") {
				g.countRequest(ctx, method, url, outcomeLimited)
				if r.Header.Get("X-RateLimit-Remaining") == "0" {
					g.noteThrottle(bucket, graphQLRateLimit(r.Header, msg))
				}
				return r, nil
			}
		}
	}
	rl := rateLimitFrom(&http.Response{StatusCode: r.Status, Header: r.Header}, string(r.Body))
	retry, _ := http.ParseTime(r.Header.Get("Retry-After"))
	if rl == nil && (r.Status == http.StatusTooManyRequests || r.Status == http.StatusForbidden && !retry.IsZero()) {
		rl = &RateLimitError{Kind: "secondary", Remaining: -1, Until: retry}
	}
	if rl != nil {
		g.countRequest(ctx, method, url, outcomeLimited)
		g.noteThrottle(bucket, rl)
		until := rl.Until
		if retry.After(until) {
			until = retry
		}
		if !until.After(time.Now()) {
			until = time.Now().Add(2 * time.Minute)
		}
		return ForwardResponse{}, &CommentRefusal{Status: r.Status, RetryAt: until.UTC()}
	}
	g.countRequest(ctx, method, url, strconv.Itoa(r.Status))
	if r.Status >= 200 && r.Status < 300 {
		g.clearThrottle(bucket, sent)
	} else if refusal := (&CommentRefusal{Status: r.Status}); refusal.Valid() {
		return ForwardResponse{}, refusal
	}
	return r, nil
}

// ErrReplyUnconfirmed says that a write may have happened.
var ErrReplyUnconfirmed = errors.New("GitHub's answer was lost, so look at the pull request before you try again")

// GraphQLOnce sends a mutation that must not happen twice, and never repeats it.
// A client of a gateway has no credential of its own, so there it is an ordinary
// request to that gateway.
func (g *GitHub) GraphQLOnce(ctx context.Context, query string, variables map[string]any, out any) error {
	if g.CheckWrites() != nil {
		return g.GraphQL(ctx, query, variables, out)
	}
	body, err := marshalBody(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	r, err := g.writeOnce(ctx, http.MethodPost, g.graphBase, body, "")
	var refused *CommentRefusal
	if errors.As(err, &refused) {
		return refused
	}
	var envelope graphQLEnvelope
	if err != nil || r.Status != http.StatusOK || json.Unmarshal(r.Body, &envelope) != nil {
		return ErrReplyUnconfirmed
	}
	if len(envelope.Errors) > 0 {
		return errors.New(envelope.Errors[0].Message)
	}
	return json.Unmarshal(envelope.Data, out)
}

func (g *GitHub) once(ctx context.Context, method, address string, payload []byte, credential string) (ForwardResponse, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(payload))
	if err != nil {
		return ForwardResponse{}, err
	}
	req.GetBody = nil
	g.decorate(req)
	if credential != "" && req.Header.Get("Authorization") != "Bearer "+credential {
		return ForwardResponse{}, &CommentRefusal{Status: http.StatusUnauthorized, Local: true}
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *g.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return ForwardResponse{}, err
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return ForwardResponse{}, errors.New("incomplete GitHub response")
	}
	return ForwardResponse{Status: resp.StatusCode, Header: resp.Header, Body: data}, nil
}
