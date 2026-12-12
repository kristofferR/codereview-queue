//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

// Exercise the actual Unix transport and restart against the same journal.
func start(t *testing.T, dir string) (*control, func()) {
	t.Helper()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	local, err := listenLocal(dir)
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	c := newControl(store)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.run(ctx, local, nil) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return c, stop
}

func cli(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var b bytes.Buffer
	if err := run(ctx, append([]string{"--dir", dir}, args...), strings.NewReader(""), &b); err != nil {
		t.Fatalf("crq-v3 %v: %v", args, err)
	}
	return strings.TrimSpace(b.String())
}

func TestCancellationInterruptsStdin(t *testing.T) {
	for _, cmd := range []string{"event", "replay"} {
		t.Run(cmd, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				in, writer := io.Pipe()
				defer in.Close()
				defer writer.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				input, closeInput := interruptibleInput(ctx, in)
				defer closeInput()
				done := make(chan error, 1)
				go func() { done <- run(ctx, []string{cmd, "-"}, input, io.Discard) }()
				synctest.Wait() // input is still open, with no bytes available
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled input: %v", err)
				}
			})
		})
	}
}

func TestWorkerReattachesToJournal(t *testing.T) {
	dir := t.TempDir()
	_, stop := start(t, dir)
	cli(t, dir, "rule", "set", "release", "Example/App", "--branch", "release/*", "--prs", "12,14", "--require", "codex,greptile", "--skip", "coderabbit", "--deadline", "15m")
	cli(t, dir, "event", `{"pull":{"repo":"example/app","pr":12,"head":"abc","branch":"release/test","merge":"ready"}}`)
	if preview := cli(t, dir, "next", "codex"); strings.Contains(preview, "handoff") || !strings.Contains(preview, "abc") {
		t.Fatal(preview)
	}
	var offers []v3.Offer
	for _, name := range []string{"codex", "greptile"} {
		var offer v3.Offer
		if err := json.Unmarshal([]byte(cli(t, dir, "take", name)), &offer); err != nil || offer.Handoff == 0 || offer.Reviewer != name {
			t.Fatalf("handoff %+v, %v", offer, err)
		}
		offers = append(offers, offer)
	}
	stop()
	c, _ := start(t, dir)
	if got := cli(t, dir, "take", "codex"); got != "null" {
		t.Fatal("duplicate after restart", got)
	}
	d, err := c.decision(t.Context(), "example/app", 12, false)
	if err != nil || d.Action != "wait" || d.Disabled["coderabbit"] != "release" || d.DeadlineRule != "release" {
		t.Fatalf("lost policy or claim: %+v, %v", d, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var waited bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--dir", dir, "wait", "example/app", "12"}, nil, &waited)
	}()
	for _, o := range offers {
		b, err := json.Marshal(v3.Event{Review: &v3.Review{Request: o.Request, Handoff: o.Handoff, Result: "clean"}})
		if err != nil {
			t.Fatal(err)
		}
		cli(t, dir, "event", string(b))
	}
	if err := <-done; err != nil || json.Unmarshal(waited.Bytes(), &d) != nil || d.Action != "done" {
		t.Fatalf("waiting client: %s %v", waited.Bytes(), err)
	}
	summary := cli(t, dir, "summary", "example/app", "12")
	var plan struct{ Action, Body string }
	if err := json.Unmarshal([]byte(cli(t, dir, "plan", `{"repo":"example/app","pr":12,"head":"abc","actor":"operator","complete":true,"comments":[]}`)), &plan); err != nil || plan.Action != "create" || plan.Body != summary {
		t.Fatalf("summary proposal differs from preview: %v", err)
	}
	cli(t, dir, "rule", "remove", "release")
	why := cli(t, dir, "why", "example/app", "12")
	if !strings.Contains(why, "no required reviewer") {
		t.Fatal(why)
	}
	if got := cli(t, dir, "replay", filepath.Join(dir, "events.jsonl"), `{"rules":[{"id":"test","reviewers":{"codex":{"mode":"required"}}}]}`); !strings.Contains(got, `"action": "done"`) {
		t.Fatal("policy preview lost previous answers", got)
	}
	if before := cli(t, dir, "why", "example/app", "12"); before != why {
		t.Fatal("offline replay changed the writer")
	}
}

func TestReplayDecisionTimeline(t *testing.T) {
	output := cli(t, t.TempDir(), "replay", "../../examples/v3/receipts.jsonl", "--why", "Example/App", "1")
	rows := strings.Split(output, "\n")
	if len(rows) != 9 {
		t.Fatalf("want 9 decisions since PR discovery, got %d", len(rows))
	}
	for i, line := range rows {
		var d struct {
			Sequence int
			At       time.Time
			v3.Decision
		}
		if json.Unmarshal([]byte(line), &d) != nil || d.Sequence != i+2 || d.At.IsZero() || d.Pull.PR != 1 || d.Action == "" {
			t.Fatalf("record %d: %s", i+2, line)
		}
	}
}

func TestWaitDetachesAndWakesAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := journal.Open(filepath.Join(t.TempDir(), "private"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		c := newControl(store)
		deadline := v3.Duration(8 * time.Minute)
		policy := v3.Policy{Reviewers: map[string]v3.Reviewer{"passive": {Login: "auto[bot]"}}, Rules: []v3.Rule{{ID: "auto", Deadline: &deadline, Reviewers: map[string]v3.Selection{"passive": {Mode: "required"}}}}}
		if err := c.policy(policy); err != nil {
			t.Fatal(err)
		}
		if err := store.Apply(v3.Event{Pull: &v3.Pull{Target: v3.Target{Repo: "o/r", PR: 7, Head: "head"}}}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 1)
		go func() { _, err := c.decision(ctx, "o/r", 7, true); errs <- err }()
		synctest.Wait()
		cancel()
		if !errors.Is(<-errs, context.Canceled) {
			t.Fatal("wait did not detach")
		}
		start := time.Now()
		d, err := c.decision(t.Context(), "o/r", 7, true)
		if err != nil || d.Action != "advance" || time.Since(start) != time.Duration(deadline) {
			t.Fatalf("deadline %+v %v", d, err)
		}
	})
}

func TestDashboardCannotControlWriter(t *testing.T) {
	dir := t.TempDir()
	c, _ := start(t, dir)
	cli(t, dir, "status")
	const host = "127.0.0.1:7788"
	web := c.web(host)
	for _, tc := range []struct {
		method, host, path string
		want               int
	}{
		{"GET", host, "/api/overview", 200}, {"GET", "other.test", "/api/overview", 403},
		{"GET", host, "/api/next?reviewer=codex", 404}, {"GET", host, "/api/wait", 404},
		{"POST", host, "/api/take?reviewer=codex", 405}, {"PUT", host, "/api/policy", 405},
		{"POST", host, "/api/event", 405},
	} {
		rec := httptest.NewRecorder()
		web.ServeHTTP(rec, httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, nil))
		if rec.Code != tc.want {
			t.Fatalf("%s %s: %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestRejectUnsafeClientInputs(t *testing.T) {
	dir := t.TempDir()
	start(t, dir)
	cli(t, dir, "policy", `{"reviewers":{"local":{"model":"fast"}},"rules":[{"id":"base","reviewers":{"codex":{"mode":"required"},"local":{"mode":"optional"}}}]}`)
	before := cli(t, dir, "policy")
	for _, args := range [][]string{
		{"rule", "set", "r", "*", "--prs", "12", "--require", "codex"},
		{"rule", "set", "r", "o/r", "--require", "codex", "--skip", "codex"},
		{"rule", "set", "r", "o/r", "--skip", "codex", "--stage", "1"},
		{"rule", "set", "r", "o/r", "--require", "codex", "--branch", ""},
		{"rule", "set", "r", "o/r", "--require", "codex", "--prs", "1,"},
		{"rule", "set", "r", "o/r", "--require", "codex", "--expires", "2000-01-01T01:00:00Z"},
		{"policy", "{}"}, {"policy", `{"rules":[{"id":"r","scope":{"prs":[]},"deadline":"5m"}]}`},
		{"policy", `{"rules":[],"reviewers":{"local":{"model":"other"}}}`},
		{"event", `{"policy":{"rules":[]}}`}, {"event", `{"tick":true}`}, {"event", `{"request":{}}`},
		{"event", `{"pull":{"repo":"o/r","pr":7,"head":"x"},"at":"2026-12-11T00:00:00Z"}`},
		{"replay", "-", "-"}, {"migrate", "-", "-"}, {"serve", "--listen", "0.0.0.0:1234"},
	} {
		if err := run(t.Context(), append([]string{"--dir", dir}, args...), strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("accepted %s", fmt.Sprint(args))
		}
	}
	if got := cli(t, dir, "policy"); got != before {
		t.Fatal("rejected instruction changed policy")
	}
}
