package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestV3RelayRequiresExplicitShare(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	t.Setenv("CRQ_V3_ROUTES", path)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(route string) {
		t.Helper()
		data, err := json.Marshal(map[string]string{"o/r": route})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("shared:" + dir)
	if got, err := sharedV3AgentDir("o/r"); err != nil || got != dir {
		t.Fatalf("explicit share: %q (%v)", got, err)
	}
	if _, err := sharedV3AgentDir("o/other"); err == nil {
		t.Fatal("unmapped repository reached writer")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := sharedV3AgentDir("o/r"); err == nil {
		t.Fatal("accepted a non-private directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{dir, "gateway", "shared:relative"} {
		write(route)
		if _, err := sharedV3AgentDir("o/r"); err == nil {
			t.Fatalf("relay still enabled for %q", route)
		}
	}
}
