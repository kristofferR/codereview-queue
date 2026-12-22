package crq

import (
	"errors"
	"os"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/gateway"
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

// NewWriterClient reaches the review writer behind the configured server. An
// older server only passes on the agent protocol.
func NewWriterClient(agentOnly bool) (*gateway.Client, error) {
	endpoint, token, err := gatewaySettings()
	if err != nil {
		return nil, err
	}
	return gateway.NewClient(endpoint, token, agentOnly)
}
