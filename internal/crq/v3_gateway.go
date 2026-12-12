package crq

import (
	"errors"
	"os"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/gh"
)

// NewGatewayClient uses the configured crq server without initializing a v2
// service or exporting GitHub credentials. An explicit URL never inherits
// the token for a different server from the config file.
func NewGatewayClient() (*gh.GitHub, error) {
	url := strings.TrimSpace(os.Getenv("CRQ_SERVER_URL"))
	token, explicit := os.LookupEnv("CRQ_SERVER_TOKEN")
	if url == "" {
		config, err := readEnvFile(ConfigPath())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		url = stringEnv(config, "CRQ_SERVER_URL", "http://127.0.0.1:7777")
		if !explicit {
			token = config["CRQ_SERVER_TOKEN"]
		}
	}
	return gh.NewGitHubViaServer(url, token)
}
