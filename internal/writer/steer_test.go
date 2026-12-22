package writer

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type handlerLink struct{ http.Handler }

func (h handlerLink) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

// A second machine can steer the queue and its settings. What belongs to the
// journal's own machine stays there.
func TestRemoteCommands(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	gw := new(nativeGateway)
	c, stop := startNative(t, dir, gw)
	defer stop()
	link := handlerLink{(&Writer{c: c}).Remote(t.Context())}
	remote := func(args ...string) (string, error) {
		var b bytes.Buffer
		err := queueCommand(t.Context(), link, args[0], args[1:], strings.NewReader(""), &b)
		return b.String(), err
	}
	hold := func() (reason string) {
		c.store.Read(func(s *v3.State) {
			if j := s.Jobs["o/r#1"]; j != nil {
				reason = j.Hold
			}
		})
		return reason
	}
	// Each of these reads or changes something the next one can see. The
	// pull request is new to the writer when it is held.
	for _, args := range [][]string{
		{"repos", "add", "o/r"}, {"reviewers", "set", "o/r", "--must-answer", "codex"},
		{"hold", "o/r", "1", "--reason", "wait for the API"},
	} {
		if out, err := remote(args...); err != nil {
			t.Fatalf("%v: %s %v", args, out, err)
		}
	}
	if hold() != "wait for the API" {
		t.Fatalf("held for %q", hold())
	}
	if _, err := remote("unhold", "o/r", "1", strings.Repeat("c", 40)); err == nil || !strings.Contains(err.Error(), "is now at") {
		t.Fatalf("lifted a hold on another commit: %v", err)
	}
	// The writer has not read the next commit yet when somebody holds this one.
	var seen string
	c.store.Read(func(s *v3.State) { seen = s.Jobs["o/r#1"].Pull.Head })
	gw.mu.Lock()
	gw.head = strings.Repeat("d", 40)
	gw.mu.Unlock()
	if _, err := remote("prioritize", "o/r", "1", seen); err == nil || !strings.Contains(err.Error(), "is now at ddd") {
		t.Fatalf("GitHub moved on from the named commit: %v", err)
	}
	for _, args := range [][]string{
		{"unhold", "o/r", "1"}, {"prioritize", "o/r", "1"}, {"feedback", "o/r", "1"}, {"why", "--agent", "o/r", "1"},
		{"status"}, {"status", "--line"}, {"status", "o/r", "1"}, {"status", "o/r", "1", "--line"}, {"status", "--agent", "o/r", "1", "--line"}, {"repos"}, {"reviewers", "o/r"}, {"filters"},
		{"rule", "set", "slow", "o/r", "--deadline", "3h"}, {"rule", "remove", "slow"}, {"refresh", "o/r", "1"}, {"summary", "o/r", "1"},
	} {
		if out, err := remote(args...); err != nil || out == "" {
			t.Errorf("%v: %s %v", args, out, err)
		}
	}
	if hold() != "" {
		t.Fatalf("still held for %q", hold())
	}
	if _, err := remote("unhold", "o/r", "1"); err == nil || !strings.Contains(err.Error(), "not on hold") {
		t.Errorf("lifted nothing: %v", err)
	}
	if _, err := remote("hold", "o/else", "1", "--reason", "x"); err == nil || !strings.Contains(err.Error(), "does not review") {
		t.Errorf("held somebody else's pull request: %v", err)
	}
	for _, args := range [][]string{{"event", `{"tick":true}`}, {"work", `{}`}, {"take", "codex"}, {"plan", `{}`}, {"policy", `{"rules":[]}`}, {"reconcile-v2", "o/r", "1"}} {
		if _, err := remote(args...); err == nil || !strings.Contains(err.Error(), "on the machine crq serve runs on") {
			t.Errorf("%v from another machine: %v", args, err)
		}
	}
	if err := c.renameRepo("o/r", "o/new"); err != nil {
		t.Fatal(err)
	}
	if _, err := remote("prioritize", "o/r", "7"); err == nil || strings.Contains(err.Error(), "does not review o/r") {
		t.Errorf("steers the old name: %v", err)
	}
	// A route that no longer exists would be refused as if it were private.
	local := c.localRoutes()
	for _, route := range remoteRoutes {
		method, path, _ := strings.Cut(route, " ")
		if _, pattern := local.Handler(httptest.NewRequest(method, path, nil)); pattern != route {
			t.Errorf("%s is not served", route)
		}
	}
	if slices.Contains(remoteRoutes, "POST /api/event") {
		t.Error("raw events are open to other machines")
	}
}
