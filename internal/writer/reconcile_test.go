package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

func TestReconcileV2Hold(t *testing.T) {
	t.Run("current", func(t *testing.T) { testReconcile(t, false) })
	t.Run("legacy request time", func(t *testing.T) { testReconcile(t, true) })
}

func testReconcile(t *testing.T, legacy bool) {
	ctx := t.Context()
	earlier := time.Now().UTC().Add(-time.Hour)
	p := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 7, Head: strings.Repeat("a", 40)}, HeadRepo: "o/r", ManagedHead: true, Merge: "ready"}
	old := v3.ImportedJob{Hold: true, HoldReason: "private administrative hold", Uncertain: true, Commands: []v3.ImportedCommand{
		{Reviewer: "codex", ID: 41}, {Reviewer: "codex", ID: 52, At: earlier},
	}}
	if legacy {
		// An older planner kept the commit even when it could not date the
		// command.
		old.Commands[0].Head = p.Head[:9]
	}
	dir := filepath.Join(t.TempDir(), "w")
	newNative(t, dir, earlier, map[string]v3.ImportedJob{p.Key(): old}, nil)
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := newControl(store)
	var running atomic.Bool
	running.Store(true)
	observe := func(context.Context, string, int) error {
		result := "clean"
		if running.Load() {
			result = "running"
		}
		return store.Apply(v3.Event{Pull: &p, Snapshot: true, Reviews: []v3.Review{{
			Request: v3.Request{Target: p.Target, Reviewer: "codex"}, Result: result, Observed: earlier.Add(time.Minute),
		}}})
	}
	c.intake, err = intake.New(intake.Config{Repos: []string{"o/r"}, WebhookPerHour: 360000},
		func(context.Context, []string, func(string, int)) error { return nil }, observe)
	if err != nil {
		t.Fatal(err)
	}
	c.actNatively(&authority{client: new(pilotGateway)})
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); c.intake.Run(run) }()
	defer stop()
	if err := c.intake.Refresh(ctx, p.Repo, p.PR); err != nil {
		t.Fatal(err)
	}
	local := c.local()
	call := func(want int, args ...string) string {
		t.Helper()
		method, path, body, err := command(args[0], args[1:], nil)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		local.ServeHTTP(w, httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s: wanted %d, got %d: %s", args[0], want, w.Code, w.Body)
		}
		return w.Body.String()
	}
	var view v2ReceiptView
	raw := call(http.StatusOK, "reconcile-v2", p.Repo, "7")
	if err := json.Unmarshal([]byte(raw), &view); err != nil || !view.Verified || !view.HeldInV2 ||
		!slices.Equal(view.IDs, []int64{41, 52}) || view.Refresh != legacy || !legacy && len(view.Pending) != 1 || strings.Contains(raw, "private administrative") {
		t.Fatalf("bad receipt inspection: %s %v", raw, err)
	}
	call(http.StatusBadRequest, "hold", p.Repo, "7", p.Head, "--reason", "replacement")
	call(http.StatusBadRequest, "unhold", p.Repo, "7", p.Head)
	const reason = "sensitive evidence: checked both original replies"
	reconcile := func(want int, head, ids string) {
		t.Helper()
		call(want, "reconcile-v2", p.Repo, "7", head, "--ids", ids, "--reason", reason)
	}
	reconcile(http.StatusBadRequest, p.Head, "41,52")
	view = v2ReceiptView{}
	raw = call(http.StatusOK, "reconcile-v2", p.Repo, "7")
	if err := json.Unmarshal([]byte(raw), &view); err != nil || !view.Verified || view.Refresh || len(view.Pending) != 1 {
		t.Fatalf("outstanding review was still masked: %s %v", raw, err)
	}
	call(http.StatusBadRequest, "unhold", p.Repo, "7", p.Head)
	running.Store(false)
	reconcile(http.StatusBadRequest, strings.Repeat("b", 40), "41,52")
	reconcile(http.StatusBadRequest, p.Head, "41")
	forged, err := json.Marshal(v3.Event{Hold: &v3.Hold{Target: p.Target, Reason: "already reconciled", ReconciledV2: true}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	local.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/event", bytes.NewReader(forged)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("generic event accepted a forged reconciliation: %s", w.Body)
	}
	reconcile(http.StatusOK, p.Head, "52,41")
	reconcile(http.StatusBadRequest, p.Head, "52,41")
	stop()
	<-done
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c = newControl(store)
	local = c.local()
	store.Read(func(s *v3.State) {
		j := s.Jobs[p.Key()]
		if j.Hold != "private administrative hold" || !s.AlreadyPosted(p.Key(), 52) || s.NextCommand("codex", s.Now) != nil {
			t.Fatalf("reconciliation dropped the hold or exposed private evidence: %s", j.Hold)
		}
	})
	call(http.StatusOK, "unhold", p.Repo, "7", p.Head)
	store.Read(func(s *v3.State) {
		d, err := s.Why(p.Repo, p.PR, s.Now)
		if err != nil || d.Hold != "" || d.Action != "done" || len(s.Commands()) != 0 {
			t.Fatalf("verified review could not converge after explicit release: %+v %v", d, err)
		}
	})
}
