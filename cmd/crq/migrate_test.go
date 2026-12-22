package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/crq"
	ghapi "github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

// The journal crq migrate writes is the one crq serve can run right away.
func TestMigratedJournalServes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home) // no routes, so nothing but 2.x itself
	t.Setenv("CRQ_V3_ROUTES", "")
	os.Unsetenv("CRQ_V3_ROUTES")
	state, into := filepath.Join(home, "state.json"), filepath.Join(home, "new")
	saved := `{"v":7,"rev":3,"rounds":{"o/r#1":{"repo":"o/r","pr":1,"head":"abcdef123","phase":"completed"}}}`
	if err := os.WriteFile(state, []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	refs := 0 // how often the ref moved while it was being read
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/o/state/git/"), "/")
		answer := map[string]string{
			"ref":     fmt.Sprintf(`{"object":{"sha":"c%d"}}`, refs),
			"commits": `{"tree":{"sha":"t"}}`,
			"trees":   `{"tree":[{"path":"state.json","sha":"b"}]}`,
			"blobs":   fmt.Sprintf(`{"encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(saved))),
		}[kind]
		if answer == "" || r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		if kind == "blobs" && refs > 0 {
			refs++
		}
		fmt.Fprint(w, answer)
	}))
	defer github.Close()
	cfg, err := crq.BuildConfig(map[string]string{"CRQ_REPO": "o/state", "CRQ_REPOS": "o/r", "CRQ_HOST": "box"})
	if err != nil {
		t.Fatal(err)
	}
	offline := func() (*ghapi.GitHub, error) { return nil, errors.New("no token here") }
	if err := migrate(t.Context(), cfg, offline, []string{"--state", state, "--into", into}); err != nil {
		t.Fatal(err)
	}
	if err := migrate(t.Context(), cfg, offline, []string{"--state", state, "--into", into, "--apply"}); err == nil {
		t.Fatal("migrated from a saved file")
	}
	online := func() (*ghapi.GitHub, error) { return ghapi.NewTestClient(github.URL, nil), nil }
	refs = 1
	if err := migrate(t.Context(), cfg, online, []string{"--into", into, "--apply"}); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("migrated while 2.x was writing: %v", err)
	}
	refs = 0
	if _, err := os.Stat(into); !os.IsNotExist(err) {
		t.Fatal("a preview or a refused migration wrote something")
	}
	if err := migrate(t.Context(), cfg, online, []string{"--into", into, "--apply"}); err != nil {
		t.Fatal(err)
	}
	client := ghapi.NewTestClient("http://127.0.0.1:1", nil)
	client.EnableRequestLog("serve")
	var opts writer.Options
	opts.Register(flag.NewFlagSet("", flag.ContinueOnError))
	open := func(dir string) error {
		w, err := writer.Open(context.Background(), dir, opts, func(string) (*ghapi.GitHub, crq.Config, error) { return client, cfg, nil })
		if err == nil {
			err = w.Close()
		}
		return err
	}
	if err := open(into); err != nil {
		t.Fatalf("the migrated journal does not start: %v", err)
	}
	// A copy of it must not.
	copied := filepath.Join(home, "copy")
	if err := os.CopyFS(copied, os.DirFS(into)); err == nil {
		os.Chmod(copied, 0700)
		if open(copied) == nil {
			t.Fatal("a copy of the journal starts as well")
		}
	}
}
