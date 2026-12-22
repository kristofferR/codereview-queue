package config

import (
	"os"
	"path/filepath"
	"testing"
)

func load(t *testing.T, file string, env map[string]string) Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte(file), 0600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"CRQ_SERVER_URL", "CRQ_SERVER_TOKEN", "CRQ_HOST", "CRQ_DRY_RUN", "GITHUB_TOKEN", "GH_TOKEN"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	t.Setenv("CRQ_CONFIG", path)
	for k, v := range env {
		t.Setenv(k, v)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const settings = `# where crq runs
export CRQ_SERVER_URL="https://crq.example"
CRQ_SERVER_TOKEN='from file'
CRQ_HOST = box
GH_TOKEN=file-token
`

func TestLoad(t *testing.T) {
	c := load(t, settings, nil)
	if c.ServerURL != "https://crq.example" || c.ServerToken != "from file" || c.Host != "box" || c.DryRun {
		t.Fatalf("%+v", c)
	}
	// Another server must never get this one's token.
	if c = load(t, settings, map[string]string{"CRQ_SERVER_URL": "https://other.example"}); c.ServerURL != "https://other.example" || c.ServerToken != "" {
		t.Fatalf("%+v", c)
	}
	if c = load(t, "", map[string]string{"CRQ_DRY_RUN": "1"}); c.ServerURL != DefaultServer || c.Host == "" || !c.DryRun {
		t.Fatalf("defaults: %+v", c)
	}
}

func TestExportTokenKeepsTheCallersOwn(t *testing.T) {
	load(t, settings, nil).ExportToken()
	if got := os.Getenv("GH_TOKEN"); got != "file-token" {
		t.Fatalf("token %q", got)
	}
	load(t, settings, map[string]string{"GITHUB_TOKEN": "mine"}).ExportToken()
	if os.Getenv("GITHUB_TOKEN") != "mine" || os.Getenv("GH_TOKEN") != "" {
		t.Fatal("replaced the token in the environment")
	}
}
