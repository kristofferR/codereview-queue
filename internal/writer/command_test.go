//go:build linux || darwin

package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	return startWith(t, dir, nil)
}

func startWith(t *testing.T, dir string, configure func(*control)) (*control, func()) {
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
	if configure != nil {
		configure(c)
	}
	if err := c.prepare(); err != nil {
		t.Fatal(err)
	}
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

// run is a command line for a writer in --dir, as the crq binary gives it one.
func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	dir := ""
	if args[0] == "--dir" {
		dir, args = args[1], args[2:]
	}
	link := Socket(dir)
	defer link.CloseIdleConnections()
	if n := len(args) - 1; n > 0 && args[n] == "--json" && (args[0] != "status" || n > 1) { // as crq itself does
		args = args[:n]
	}
	if len(args) == 1 && args[0] == "status" {
		args = append(args, "--json")
	}
	return Command(ctx, link, dir, args[0], args[1:], in, out)
}

func cli(t *testing.T, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var b bytes.Buffer
	if err := run(ctx, append([]string{"--dir", dir}, args...), strings.NewReader(""), &b); err != nil {
		t.Fatalf("crq %v: %v", args, err)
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
				input, closeInput := Input(ctx, in)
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

func TestDeadlineRuleOptions(t *testing.T) {
	base := []string{"timer", "o/r"}
	for _, args := range [][]string{
		{"--deadline", "none", "--on-timeout", "skip"},
		{"--deadline", "-5m"}, {"--deadline", "soon"},
		{"--deadline", "3h", "--on-timeout", "ignore"},
		{"--on-timeout", "halt"}, {"--deadline-for", "codex"},
		{"--deadline", "3h", "--deadline-for", ""},
	} {
		if _, err := parseRule(append(base, args...)); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	r, err := parseRule(append(base, "--deadline", "3h", "--on-timeout", "halt", "--deadline-for", "codex"))
	if err != nil || r.DeadlineFor != "codex" || r.OnTimeout != v3.TimeoutHalt || r.Deadline == nil || *r.Deadline != v3.Duration(3*time.Hour) {
		t.Fatalf("bad deadline rule %+v, %v", r, err)
	}
}

func TestReviewerOptionsOnARule(t *testing.T) {
	base := []string{"who", "o/r", "--must-answer", "codex,greptile", "--skip", "cubic"}
	r, err := parseRule(append(base, "--once", "codex", "--block-when-out", "codex,greptile"))
	if c, g := r.Reviewers["codex"], r.Reviewers["greptile"]; err != nil || !c.Once || c.IfOut != "block" || g.Once || g.IfOut != "block" || !c.MustAnswer {
		t.Fatalf("%+v, %v", r.Reviewers, err)
	}
	if r, err := parseRule(append(base, "--optional", "bugbot", "--once", "bugbot")); err != nil || !r.Reviewers["bugbot"].Once {
		t.Fatalf("%+v, %v", r.Reviewers, err)
	}
	// Nobody waits for an optional reviewer, whatever its account.
	for _, args := range [][]string{{"--once", "cubic"}, {"--block-when-out", "bugbot"}, {"--optional", "bugbot", "--block-when-out", "bugbot"}} {
		if _, err := parseRule(append(base, args...)); err == nil {
			t.Errorf("accepted %q", args)
		}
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
	var offers []v3.Receipt
	for _, name := range []string{"codex", "greptile"} {
		var offer v3.Receipt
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

func TestSuggestedChecksCLI(t *testing.T) {
	dir := t.TempDir()
	start(t, dir)
	cli(t, dir, "rule", "set", "web", "o/r", "--suggest-check", "github-actions:UI tests", "--paths", "web/,bun.lock")
	cli(t, dir, "event", `{"pull":{"repo":"o/r","pr":1,"head":"a","changed_paths":["web/private.ts"]}}`)
	got := cli(t, dir, "why", "o/r", "1")
	if !strings.Contains(got, `"suggested_checks"`) || !strings.Contains(got, `"path_match"`) || strings.Contains(got, "private.ts") {
		t.Fatal(got)
	}
	cli(t, dir, "event", `{"pull":{"repo":"o/r","pr":1,"head":"b","changed_paths":["api/server.go"]}}`)
	if out := cli(t, dir, "replay", filepath.Join(dir, "events.jsonl")); strings.Contains(out, "suggested_checks") || !strings.Contains(out, `"head": "b"`) {
		t.Fatal(out)
	}
}

func TestRulePreviewBacklog(t *testing.T) {
	dir := t.TempDir()
	start(t, dir)
	cli(t, dir, "rule", "set", "gate", "o/r", "--require", "codex")
	for n := 1; n <= 3; n++ {
		cli(t, dir, "event", fmt.Sprintf(`{"pull":{"repo":"o/r","pr":%d,"head":"a","closed":%t}}`, n, n == 2))
		if n <= 2 {
			cli(t, dir, "hold", "o/r", fmt.Sprint(n), "a", "--reason", "held")
		}
	}
	before := cli(t, dir, "why", "o/r", "3")
	var preview rulePreview
	raw := cli(t, dir, "rule", "preview", "gate", "o/r", "--prs", "1,2,4", "--skip", "codex")
	if json.Unmarshal([]byte(raw), &preview) != nil || preview.PolicyRevision == 0 ||
		len(preview.Open) != 1 || preview.Open[0].PR != 1 || len(preview.Removed) != 1 || preview.Removed[0].PR != 3 ||
		strings.Join(preview.ActiveHolds, ",") != "o/r#1" || strings.Join(preview.DormantHolds, ",") != "o/r#2" ||
		len(preview.Unknown) != 1 || preview.Unknown[0] != 4 {
		t.Fatal(raw)
	}
	if cli(t, dir, "status", "o/r", "3") != before {
		t.Fatal("preview changed policy or journal")
	}
}

func TestTransferredRuleCLI(t *testing.T) {
	dir := t.TempDir()
	m := v3.Import{SHA256: strings.Repeat("a", 64), Repos: []string{"o/r"}, Primary: "audit", FenceID: "pilot", WriterHost: "host",
		Policy: v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]"}},
			Rules: []v3.Rule{{ID: "baseline", Scope: v3.Scope{Repo: "o/r"}, Reviewers: map[string]v3.Selection{"audit": {Mode: "required", MustAnswer: true}}}}}}
	record, err := json.Marshal(v3.Event{Version: 8, At: time.Now().UTC().Add(-time.Minute), Import: &m})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), append(record, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	_, stop := start(t, dir)
	baseline := cli(t, dir, "policy")
	var preview rulePreview
	raw := cli(t, dir, "rule", "preview", "slower", "o/r", "--prs", "2,3", "--deadline", "1h")
	if json.Unmarshal([]byte(raw), &preview) != nil || len(preview.Unknown) != 2 || cli(t, dir, "policy") != baseline {
		t.Fatal(raw)
	}
	cli(t, dir, "rule", "set", "slower", "o/r", "--prs", "2,3", "--deadline", "1h")
	stop()
	start(t, dir)
	var p v3.Policy
	if json.Unmarshal([]byte(cli(t, dir, "policy")), &p) != nil || len(p.Rules) != 2 || p.Rules[1].ID != "slower" {
		t.Fatal("lost scoped edit on upgrade and restart", p)
	}
	trace := filepath.Join(dir, "events.jsonl")
	var simulated snapshot
	raw = cli(t, dir, "replay", trace, "--remove", "slower")
	if json.Unmarshal([]byte(raw), &simulated) != nil || len(simulated.Policy.Rules) != 1 || simulated.Policy.Rules[0].ID != "baseline" {
		t.Fatal(raw)
	}
	for _, args := range [][]string{
		{"replay", trace, "--remove", "baseline"},
		{"replay", trace, "--rule", "skip", "o/r", "--skip", "audit"},
		{"rule", "remove", "baseline"},
		{"rule", "preview", "skip", "o/r", "--skip", "audit"},
		{"rule", "set", "skip", "o/r", "--skip", "audit"},
		{"event", `{"rule_edit":{"id":"slower"}}`},
	} {
		if run(t.Context(), append([]string{"--dir", dir}, args...), nil, io.Discard) == nil {
			t.Fatal("accepted", args)
		}
	}
	cli(t, dir, "rule", "remove", "slower")
	if got := cli(t, dir, "policy"); got != baseline {
		t.Fatal("changed the imported policy", got)
	}
}

func TestManualFixClaimAndHold(t *testing.T) {
	dir := t.TempDir()
	_, stop := start(t, dir)
	cli(t, dir, "rule", "set", "gate", "o/r", "--require", "codex")
	cli(t, dir, "event", `{"pull":{"repo":"o/r","pr":1,"head":"a","merge":"ready"}}`)
	cli(t, dir, "event", `{"review":{"repo":"o/r","pr":1,"head":"a","reviewer":"codex","result":"findings","findings":[{"id":"x","title":"fix","head":"a"}]}}`)
	claim := `{"repo":"o/r","pr":1,"head":"a","host":"dev","action":"claim","runner":"manual"}`
	var d v3.Decision
	if json.Unmarshal([]byte(cli(t, dir, "work", claim)), &d) != nil || d.Work == nil || d.Work.Receipt == 0 {
		t.Fatal("missing claim")
	}
	stop()
	start(t, dir)
	if err := run(t.Context(), []string{"--dir", dir, "work", claim}, nil, io.Discard); err == nil {
		t.Fatal("claim lost at restart")
	}
	for _, action := range []string{"finished", "ack"} {
		cli(t, dir, "work", fmt.Sprintf(`{"repo":"o/r","pr":1,"head":"a","host":"dev","action":%q,"receipt":%d}`, action, d.Work.Receipt))
	}
	cli(t, dir, "hold", "o/r", "1", "a", "--reason", "manual campaign")
	cli(t, dir, "event", `{"pull":{"repo":"o/r","pr":1,"head":"b","merge":"ready"}}`)
	if cli(t, dir, "next", "codex") != "null" {
		t.Fatal("hold lost on push")
	}
	if err := run(t.Context(), []string{"--dir", dir, "unhold", "o/r", "1", "a"}, nil, io.Discard); err == nil {
		t.Fatal("lifted hold against stale head")
	}
	cli(t, dir, "unhold", "o/r", "1", "b")
	if cli(t, dir, "next", "codex") == "null" {
		t.Fatal("failed to restore review queue")
	}
}

func TestLostTakeResponse(t *testing.T) {
	dir := t.TempDir()
	_, stop := start(t, dir)
	cli(t, dir, "rule", "set", "review", "o/r", "--require", "codex")
	for _, n := range []int{1, 2} {
		cli(t, dir, "event", fmt.Sprintf(`{"pull":{"repo":"o/r","pr":%d,"head":"a"}}`, n))
	}
	var a, b v3.Receipt
	take := []string{"take", "codex", "--id", "worker-1", "--json"}
	if err := json.Unmarshal([]byte(cli(t, dir, take...)), &a); err != nil || a.PR != 1 || a.Replayed {
		t.Fatalf("first handoff %+v, %v", a, err)
	}
	stop()
	c, _ := start(t, dir)
	if err := json.Unmarshal([]byte(cli(t, dir, take...)), &b); err != nil || !b.Replayed || a.Handoff != b.Handoff || a.Request != b.Request {
		t.Fatalf("recovered handoff %+v, %v", b, err)
	}
	if _, err := c.offer("greptile", true, "worker-1"); err == nil {
		t.Fatal("request id crossed reviewers")
	}
	if next := cli(t, dir, "next", "codex"); !strings.Contains(next, `"pr":2`) {
		t.Fatal("retry consumed another PR", next)
	}
	if got := cli(t, dir, "status", "O/R", "1", "--json"); got != cli(t, dir, "why", "o/r", "1") {
		t.Fatal("status and why disagree", got)
	}
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInterruptedWriteHasNoPartialReceipt(t *testing.T) {
	var out bytes.Buffer
	calls := 0
	tr := testTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"handoff":`))}, nil
	})
	err := exchange(t.Context(), tr, http.MethodPost, "/api/take?reviewer=bot&id=one", nil, &out)
	if err == nil || !strings.Contains(err.Error(), "may have recorded") || out.Len() != 0 || calls != 1 {
		t.Fatalf("ambiguous write: %v, body %q, calls %d", err, out.String(), calls)
	}
}

func TestWaitRecoversAfterWriterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		tr := testTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			status, body := http.StatusOK, `{"action":"done"}`
			switch calls {
			case 1:
				pr, pw := io.Pipe()
				go func() {
					fmt.Fprint(pw, `{"action":`)
					pw.CloseWithError(io.ErrUnexpectedEOF)
				}()
				return &http.Response{StatusCode: status, Body: pr}, nil
			case 2:
				status, body = http.StatusServiceUnavailable, "restarting"
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		var out bytes.Buffer
		if err := waitResponse(t.Context(), tr, "/api/wait?repo=o%2Fr&pr=1", &out); err != nil || calls != 3 || out.String() != `{"action":"done"}` {
			t.Fatalf("after restart: %q, %d calls, %v", out.String(), calls, err)
		}
	})
}

func TestReplayScopedDeadline(t *testing.T) {
	const trace = `{"at":"2026-01-01T00:00:00Z","policy":{"reviewers":{"bot":{"model":"test"}},"rules":[{"id":"gate","deadline":"30m","reviewers":{"bot":{"mode":"required"}}}]}}
{"at":"2026-01-01T00:01:00Z","pull":{"repo":"o/r","pr":1,"head":"a","merge":"ready"}}
{"at":"2026-01-01T00:02:00Z","pull":{"repo":"o/r","pr":2,"head":"b","merge":"ready"}}
`
	check := func(at, want string, opts ...string) {
		t.Helper()
		args := append([]string{"-", "--at", at}, opts...)
		var out bytes.Buffer
		var got snapshot
		if err := replay(args, strings.NewReader(trace), &out); err != nil || json.Unmarshal(out.Bytes(), &got) != nil ||
			got.Now.Format(time.RFC3339) != at || len(got.Jobs) != 2 || got.Jobs[0].Action != want || got.Jobs[1].Action != "review" {
			t.Fatalf("%q: %v %s", args, err, out.String())
		}
	}
	edit := []string{"--rule", "quick", "o/r", "--prs", "1", "--deadline", "5m", "--expires", "2026-01-01T00:10:00Z"}
	check("2026-01-01T00:06:00Z", "review")
	check("2026-01-01T00:06:00Z", "advance", edit...)
	check("2026-01-01T00:10:00Z", "review", edit...)
	for _, opts := range [][]string{
		{"--at", "2026-01-01T00:01:59Z"}, {"--at", "bad"}, {"--rule"}, {"--remove"}, {"--at", "2026-01-01T00:06:00Z", "--why", "o/r", "1"},
	} {
		if replay(append([]string{"-"}, opts...), strings.NewReader(trace), io.Discard) == nil {
			t.Fatal("accepted", opts)
		}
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
			At time.Time
			v3.Decision
		}
		if json.Unmarshal([]byte(line), &d) != nil || d.Sequence != uint64(i+2) || d.At.IsZero() || d.Pull.PR != 1 || d.Action == "" {
			t.Fatalf("record %d: %s", i+2, line)
		}
	}
}

// The writer forgets a merged pull request. Its older segments still show it.
func TestReplayShowsATrimmedPullRequest(t *testing.T) {
	trace := `{"at":"2026-01-01T00:00:00Z","version":21,"policy":{"reviewers":{"bot":{"model":"test"}},"rules":[]}}
{"at":"2026-01-01T00:01:00Z","version":21,"pull":{"repo":"o/r","pr":1,"head":"a","closed":true,"merged":true}}
{"at":"2026-02-01T00:00:00Z","version":21,"tick":true}
`
	s, err := v3.Replay(strings.NewReader(trace))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Trim()
	record, err := json.Marshal(v3.Event{At: snap.Now, Restore: snap, Version: v3.JournalVersion})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := replay([]string{"-", "--why", "o/r", "1"}, strings.NewReader(trace+string(record)), &out); err != nil || strings.Count(out.String(), "\n") != 2 {
		t.Fatal(err, out.String())
	}
	if err := replay([]string{"-", "--why", "o/r", "1"}, strings.NewReader(string(record)), io.Discard); err == nil {
		t.Fatal("found a pull request the trace never had")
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
