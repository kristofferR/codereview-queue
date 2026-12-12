package crq

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestGatewayConfigOverrides(t *testing.T) {
	for _, mode := range []string{"file", "explicit", "empty"} {
		t.Run(mode, func(t *testing.T) {
			wantToken := ""
			if mode == "file" {
				wantToken = "file-token"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantAuth := ""
				if wantToken != "" {
					wantAuth = "Bearer " + wantToken
				}
				if r.Header.Get("Authorization") != wantAuth {
					t.Errorf("unexpected gateway authorization %q", r.Header.Get("Authorization"))
				}
				fmt.Fprint(w, `{"number":7,"state":"open","head":{"sha":"abc"}}`)
			}))
			defer srv.Close()
			fileURL := srv.URL
			if mode == "empty" {
				// Falling back to this file instead of loopback must fail.
				fileURL = "invalid-url"
			}
			path := filepath.Join(t.TempDir(), "config")
			if err := os.WriteFile(path, []byte("CRQ_SERVER_URL="+fileURL+"\nCRQ_SERVER_TOKEN=file-token\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CRQ_CONFIG", path)
			t.Setenv("CRQ_SERVER_TOKEN", "")
			if err := os.Unsetenv("CRQ_SERVER_TOKEN"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CRQ_SERVER_URL", "")
			switch mode {
			case "file":
				if err := os.Unsetenv("CRQ_SERVER_URL"); err != nil {
					t.Fatal(err)
				}
			case "explicit":
				t.Setenv("CRQ_SERVER_URL", srv.URL)
			}
			client, err := NewGatewayClient()
			if err != nil {
				t.Fatal(err)
			}
			if mode != "empty" {
				if _, err := client.GetPull(t.Context(), "o/r", 7); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
