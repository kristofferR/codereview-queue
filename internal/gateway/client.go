package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client reaches the review writer behind a gateway on another machine. It
// takes the writer's own /api paths.
type Client struct {
	endpoint  *url.URL
	token     string
	transport *http.Transport
	// agentOnly uses the older route, which only carries the agent protocol.
	agentOnly bool
}

func NewClient(endpoint, token string, agentOnly bool) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || token == "" {
		return nil, errors.New("another machine's crq needs an HTTPS CRQ_SERVER_URL and its CRQ_SERVER_TOKEN")
	}
	return &Client{endpoint: u, token: token, agentOnly: agentOnly, transport: &http.Transport{
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 3 * time.Minute,
	}}, nil
}

func (c *Client) CloseIdleConnections() { c.transport.CloseIdleConnections() }

func (c *Client) RoundTrip(req *http.Request) (*http.Response, error) {
	path, marker := strings.TrimPrefix(req.URL.Path, "/api"), "X-CRQ-Writer"
	if c.agentOnly {
		marker = "X-CRQ-Agent"
		if !agentRoute(req.Method, path) {
			return nil, errors.New("agent gateway does not support this operation")
		}
	} else {
		path = "/writer" + path
	}
	dst := *c.endpoint
	dst.Path = strings.TrimRight(dst.Path, "/") + "/api/gateway" + path
	dst.RawQuery = req.URL.RawQuery
	out := req.Clone(req.Context())
	out.Host, out.URL = dst.Host, &dst
	out.Header = http.Header{"Authorization": {"Bearer " + c.token}, "X-CRQ-Client": {"1"}, "Content-Type": {"application/json"}}
	// A RoundTripper never follows a redirect with the gateway credential.
	resp, err := c.transport.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if c.agentOnly && req.Method == http.MethodGet && path == "/agent/wait" &&
		resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(marker) == "restarting" {
		return resp, nil
	}
	if resp.Header.Get(marker) != "1" || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		if req.Method == http.MethodGet && resp.StatusCode >= 502 && resp.StatusCode <= 504 {
			// A proxy in front of a server that is restarting. A wait attaches
			// again, as it does after a lost connection.
			return nil, fmt.Errorf("the crq at %s is not answering (HTTP %d): %w", c.endpoint.Host, resp.StatusCode, io.ErrUnexpectedEOF)
		}
		return nil, fmt.Errorf("no authenticated reply from the crq at %s (HTTP %d)", c.endpoint.Host, resp.StatusCode)
	}
	return resp, nil
}
