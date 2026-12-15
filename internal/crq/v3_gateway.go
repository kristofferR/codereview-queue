package crq

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

// LoadGatewayConfig reads the operator's settings without installing the
// gateway's GitHub credentials in the writer or its child processes.
func LoadGatewayConfig() (Config, error) { return loadConfig(false) }

func (c Config) ReviewExclusion(author, body string, labels []string) string {
	return c.autoReviewSkip(author, body, labels, false)
}

// NewGatewayClient uses the configured crq server without initializing a v2
// service or exporting GitHub credentials. An explicit URL never inherits
// the token for a different server from the config file.
func NewGatewayClient() (*gh.GitHub, error) {
	endpoint, token, err := gatewaySettings()
	if err != nil {
		return nil, err
	}
	return gh.NewGitHubViaServer(endpoint, token)
}

func gatewaySettings() (string, string, error) {
	url, explicitURL := os.LookupEnv("CRQ_SERVER_URL")
	url = strings.TrimSpace(url)
	token, explicit := os.LookupEnv("CRQ_SERVER_TOKEN")
	if !explicitURL {
		config, err := readEnvFile(ConfigPath())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
		url = stringEnv(config, "CRQ_SERVER_URL", "http://127.0.0.1:7777")
		if !explicit {
			token = config["CRQ_SERVER_TOKEN"]
		}
	}
	if url == "" {
		url = "http://127.0.0.1:7777"
	}
	return url, strings.TrimSpace(token), nil
}

// AgentGateway carries only the interactive agent protocol. The CLI checks
// its checkout locally. Only the remote Unix writer can commit an intent.
type AgentGateway struct {
	endpoint  *url.URL
	token     string
	transport *http.Transport
}

func NewAgentGateway() (*AgentGateway, error) {
	endpoint, token, err := gatewaySettings()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || token == "" {
		return nil, errors.New("remote agent access needs an HTTPS CRQ_SERVER_URL and its CRQ_SERVER_TOKEN")
	}
	return &AgentGateway{endpoint: u, token: token, transport: &http.Transport{
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 3 * time.Minute,
	}}, nil
}

func (g *AgentGateway) CloseIdleConnections() { g.transport.CloseIdleConnections() }

func (g *AgentGateway) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.Method + " " + req.URL.Path {
	case "GET /api/agent", "GET /api/agent/inspect", "GET /api/agent/wait", "POST /api/agent", "POST /api/agent/verify":
	default:
		return nil, errors.New("agent gateway does not support this operation")
	}
	dst := *g.endpoint
	dst.Path = strings.TrimRight(dst.Path, "/") + "/api/gateway" + strings.TrimPrefix(req.URL.Path, "/api")
	dst.RawQuery = req.URL.RawQuery
	out := req.Clone(req.Context())
	out.Host, out.URL = dst.Host, &dst
	out.Header = make(http.Header)
	out.Header.Set("Authorization", "Bearer "+g.token)
	out.Header.Set("X-CRQ-Client", "1")
	out.Header.Set("Content-Type", "application/json")
	// A RoundTripper never follows a redirect with the gateway credential.
	resp, err := g.transport.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	if req.Method == http.MethodGet && req.URL.Path == "/api/agent/wait" &&
		resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("X-CRQ-Agent") == "restarting" {
		return resp, nil
	}
	if resp.Header.Get("X-CRQ-Agent") != "1" || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, fmt.Errorf("no authenticated v3 agent reply from the configured gateway (HTTP %d)", resp.StatusCode)
	}
	return resp, nil
}
