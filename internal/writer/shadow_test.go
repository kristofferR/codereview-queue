package writer

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3/shadow"
)

func TestShadowCommandPrivateSnapshots(t *testing.T) {
	const old = `{"v":7,"rev":5,"account":{},"rounds":{"test/app#1":{"repo":"test/app","pr":1,"head":"012345678","phase":"reviewing","by_host":"PRIVATE","note":"PRIVATE"}},"fleet":{"env":{"EXAMPLE":"PRIVATE"}}}`
	const status = `{"now":"2026-12-11T12:34:56Z","policy":{"reviewers":{},"rules":[]},"jobs":[{"pull":{"repo":"test/app","pr":1,"head":"012345678","title":"PRIVATE","author":"PRIVATE"},"action":"fix","reason":"PRIVATE","findings":[{"id":"PRIVATE","title":"PRIVATE","body":"PRIVATE"}]}]}`
	path := filepath.Join(t.TempDir(), "private status.json.gz")
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	if _, err := z.Write([]byte(status)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := shadowCommand([]string{"-", path, "--repo", "TEST/App"}, strings.NewReader(old), &out); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out.Bytes(), []byte("PRIVATE")) || bytes.Count(out.Bytes(), []byte("\n")) != 1 {
		t.Fatal("comparison leaked private fields or did not emit one record")
	}
	var r shadow.Report
	if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.Repo != "test/app" || len(r.Rows) != 1 || r.Rows[0].Findings != 1 || r.V2Revision != 5 {
		t.Fatal(err, r)
	}
	var summary bytes.Buffer
	if err := shadowCommand([]string{"--summary", "-"}, &out, &summary); err != nil || !strings.Contains(summary.String(), `"samples":1`) {
		t.Fatal(err, summary.String())
	}
	if err := shadowCommand([]string{"-", path}, strings.NewReader(old+old), &out); err == nil {
		t.Fatal("accepted two state exports for one sample")
	}
	if err := os.WriteFile(path, data.Bytes()[:data.Len()-1], 0600); err != nil {
		t.Fatal(err)
	}
	if err := shadowCommand([]string{"-", path}, strings.NewReader(old), &out); err == nil {
		t.Fatal("accepted truncated capture")
	}
}
