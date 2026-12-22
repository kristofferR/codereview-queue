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
	// A throttle affects all comment writes through the gateway.
	RetryAt time.Time `json:"retry_at,omitzero"`
}

func (e *CommentRefusal) Error() string {
	if !e.RetryAt.IsZero() {
		return "GitHub writes throttled"
	}
	if e.Local {
		return fmt.Sprintf("gateway declined to send the request (HTTP %d)", e.Status)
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
		return e.Local && e.RetryAt.IsZero() // stale gateway precondition
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity:
		return e.RetryAt.IsZero()
	}
	return false
}

// The ordinary gateway can retry a POST after losing its reply. Reviewer
// commands have no GitHub idempotency key, so both hops must send only once.
// Older gateways do not expose this route.
func (g *GitHub) commentGateway(ctx context.Context, method, route string, payload []byte, want int) (ForwardResponse, error) {
	if g.gatewayURL == "" {
		return ForwardResponse{}, errors.New("reviewer comments require the crq gateway")
	}
	timeout := 5 * time.Second
	if method == http.MethodPost {
		// Let the gateway's 30-second GitHub request finish first.
		timeout = 35 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	address := strings.TrimSuffix(g.gatewayURL, "/api/github") + "/api/gateway/" + route
	r, err := g.once(ctx, method, address, payload, "")
	if err != nil {
		return ForwardResponse{}, err
	}
	if method == http.MethodPost && r.Header.Get("X-CRQ-Comment-Once") == "1" && r.Header.Get("X-CRQ-Comment-Outcome") == "refused" {
		var refusal CommentRefusal
		decoder := json.NewDecoder(bytes.NewReader(r.Body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&refusal) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF && r.Status == refusal.Status && refusal.Valid() {
			return ForwardResponse{}, &refusal
		}
		return ForwardResponse{}, errors.New("invalid comment refusal from gateway")
	}
	if r.Header.Get("X-CRQ-Comment-Once") != "1" || r.Status != want {
		return ForwardResponse{}, fmt.Errorf("expected a write-enabled single-attempt comment gateway (HTTP %d)", r.Status)
	}
	return r, nil
}

// errNoCredential stops a write that GitHub would only refuse.
var errNoCredential = errors.New("no GitHub credential for writes")

// CheckCommentGateway verifies, without posting, that this client can send
// a comment once: through the authenticated gateway, or by itself in the
// process that owns the GitHub credential.
func (g *GitHub) CheckCommentGateway(ctx context.Context) error {
	if g.gatewayURL == "" {
		if g.authToken() == "" {
			return errNoCredential
		}
		return nil
	}
	_, err := g.commentGateway(ctx, http.MethodGet, "comment", nil, http.StatusNoContent)
	return err
}

// PostIssueCommentOnce never retries an ambiguous outcome. Callers must
// reconcile the original command before considering another handoff.
func (g *GitHub) PostIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (IssueComment, error) {
	var r ForwardResponse
	var err error
	if g.gatewayURL == "" {
		r, err = g.ForwardIssueCommentOnce(ctx, repo, pr, body)
		if _, refused := err.(*CommentRefusal); !refused && (err != nil || r.Status != http.StatusCreated) {
			// The cause can quote a private GitHub reply.
			err = errors.New("could not confirm comment creation")
		}
	} else {
		var payload []byte
		if payload, err = json.Marshal(map[string]any{"repo": repo, "pr": pr, "body": body}); err == nil {
			r, err = g.commentGateway(ctx, http.MethodPost, "comment", payload, http.StatusCreated)
		}
	}
	if err != nil {
		return IssueComment{}, err
	}
	var comment IssueComment
	if err := json.Unmarshal(r.Body, &comment); err != nil {
		return IssueComment{}, errors.New("invalid comment receipt")
	}
	return comment, nil
}

var commentRepo = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

// ForwardIssueCommentOnce sends the one request PostIssueCommentOnce allows.
// Only the client that owns the GitHub credential can use it.
// No caller-supplied path, query, headers or redirect can change the target.
func (g *GitHub) ForwardIssueCommentOnce(ctx context.Context, repo string, pr int, body string) (ForwardResponse, error) {
	if g.gatewayURL != "" || !commentRepo.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") ||
		pr < 1 || strings.TrimSpace(body) == "" || len(body) > 65536 {
		return ForwardResponse{}, &CommentRefusal{Status: http.StatusBadRequest, Local: true}
	}
	url := fmt.Sprintf("%s/repos/%s/issues/%d/comments", g.apiBase, repoPath(repo), pr)
	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return ForwardResponse{}, err
	}
	return g.writeOnce(ctx, http.MethodPost, url, payload, "")
}

// writeOnce is only used by the direct gateway client. Keep throttle
// accounting shared with ordinary GitHub calls, but never replay a write.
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
