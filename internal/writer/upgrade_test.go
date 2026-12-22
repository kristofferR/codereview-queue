package writer

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/upgrade"
)

// A request 2.x may have sent has to be looked at before anything more is
// asked, also once its state has been migrated.
func TestMigratedHold(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	const head = "1234567890123456789012345678901234567890" // in pullResponse
	plan, err := upgrade.Run(upgrade.Options{
		Env: map[string]string{"CRQ_REPO": "o/state", "CRQ_REPOS": "o/r"}, Into: dir, Apply: true, Claim: Claim, Unchanged: func() error { return nil },
		State: []byte(`{"v":7,"holds":{"o/r#1":{"reason":"waiting on the API"}},"rounds":{"o/r#1":{"repo":"o/r","pr":1,"head":"` + head[:9] + `","phase":"reserved","token":"t"}}}`),
	}, time.Now())
	if err != nil || len(plan.Kept.ToVerify) != 1 || plan.Kept.Holds["o/r#1"] != "waiting on the API" {
		t.Fatalf("%+v, %v", plan, err)
	}
	gw := new(nativeGateway)
	c, stop := startNative(t, dir, gw)
	defer stop()
	held := func() (reason string) {
		c.store.Read(func(s *v3.State) {
			if j := s.Jobs["o/r#1"]; j != nil {
				reason = j.Hold
			}
		})
		return reason
	}
	for end := time.Now().Add(5 * time.Second); held() == "" && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if held() != v3.ImportedCommandHold {
		t.Fatalf("held for %q", held())
	}
	refused := func(args ...string) {
		t.Helper()
		var b bytes.Buffer
		if err := run(t.Context(), append([]string{"--dir", dir}, args...), strings.NewReader(""), &b); err == nil {
			t.Fatalf("%v was accepted: %s", args, &b)
		}
	}
	refused("unhold", "o/r", "1", head)
	var view v2ReceiptView
	if err := json.Unmarshal([]byte(cli(t, dir, "reconcile-v2", "o/r", "1")), &view); err != nil || view.Head != head || len(view.IDs) != 0 || !view.HeldInV2 {
		t.Fatalf("%+v, %v", view, err)
	}
	refused("reconcile-v2", "o/r", "1", head, "--ids", "7", "--reason", "looked")
	cli(t, dir, "reconcile-v2", "o/r", "1", head, "--reason", "no comment was posted")
	if held() != "waiting on the API" {
		t.Fatalf("then held for %q", held())
	}
	cli(t, dir, "unhold", "o/r", "1", head)
	if held() != "" {
		t.Fatalf("still held for %q", held())
	}
}
