//go:build linux || darwin

package writer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
)

// listOwner answers like GitHub's listing, or not at all.
type listOwner struct {
	calls atomic.Int32
	err   error
	hold  chan struct{} // answers wait for it, if there is one
}

func (l *listOwner) ListOwnerRepos(_ context.Context, owner string, _ int) ([]gh.Repo, error) {
	l.calls.Add(1)
	if l.hold != nil {
		<-l.hold
	}
	var out []gh.Repo
	for _, name := range []string{"App", "old", "new"} {
		out = append(out, gh.Repo{FullName: owner + "/" + name, OpenIssues: 2, Language: "Go", PushedAt: time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)})
	}
	return out, l.err
}

func TestDiscoverSaysWhatIsReviewed(t *testing.T) {
	store, err := journal.Open(filepath.Join(t.TempDir(), "w"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c, list := newControl(store), new(listOwner)
	c.owners = list
	if err := c.prepare(); err != nil {
		t.Fatal(err)
	}
	get := func(query string, status int) string {
		t.Helper()
		w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://"+pageHost+"/api/discover"+query, nil)
		r.Header.Set("X-CRQ-Dashboard", "1")
		if status == http.StatusForbidden { // as an image on another site
			r.Header.Del("X-CRQ-Dashboard")
		}
		c.web(pageHost).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
		return w.Body.String()
	}
	get("", 400) // nothing is reviewed yet, so there is no owner to guess
	get("?owner=../secret", 400)
	for _, e := range []v3.RepoRecord{{Repo: "example/app"}, {Repo: "example/old"}, {Repo: "example/old", Removed: true, Reason: "archived"}} {
		if err := c.store.Apply(v3.Event{Repo: &e}); err != nil {
			t.Fatal(err)
		}
	}
	example(t, "discover.json", json.RawMessage(get("", 200)))
	get("?owner=Example", 200)
	get("?owner=example&fresh=1", 200) // it is
	get("?owner=other", 403)
	if n := list.calls.Load(); n != 1 {
		t.Fatal("asked GitHub for the same list, or for another site", n)
	}
	list.err = errors.New("GET https://api.github.com/user/repos: secret")
	if got := get("?owner=other", 503); strings.Contains(got, "secret") || !strings.Contains(got, "GitHub did not list the repositories of other") {
		t.Fatal(got)
	}
	list.err = nil
	if get("?owner=other", 503); list.calls.Load() != 2 { // GitHub gets a moment
		t.Fatal("asked again at once", list.calls.Load())
	}
	half := func(owner string) { // a minute later
		c.process.found[owner].tried = time.Now().Add(-time.Minute)
	}
	half("other")
	get("?owner=other", 200)
	// A page that did not ask for a fresh one can do with the one before.
	list.err = errors.New("no")
	half("other")
	get("?owner=other&fresh=1", 503)
	get("?owner=other", 200)
}

// Whoever waits for one owner does not hold up the others, and leaves the
// listing for the next page.
func TestOneSlowListing(t *testing.T) {
	var p process
	slow, quick := &listOwner{hold: make(chan struct{})}, new(listOwner)
	ctx, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if _, err := p.reposOf(ctx, slow, "slow", false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if repos, err := p.reposOf(t.Context(), quick, "quick", false); err != nil || len(repos) != 3 {
		t.Fatal(repos, err)
	}
	close(slow.hold)
	if repos, err := p.reposOf(t.Context(), slow, "slow", true); err != nil || len(repos) != 3 || slow.calls.Load() != 1 {
		t.Fatal(repos, err, slow.calls.Load())
	}
}

// login answers once it is there.
type login struct {
	evenGitHub
	name string
	err  error
}

func (l *login) Login(context.Context) (string, error) { return l.name, l.err }

func TestWhoIsSignedIn(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho 'gh version 2.94.0 (2026-12-01)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitHub := &login{err: errors.New("GET https://api.github.com/user: no such host")}
	p := process{account: gitHub}
	check := func(state, detail string) {
		t.Helper()
		if got := p.signedIn(); got.State != state || got.Detail != detail {
			t.Fatalf("%+v", got)
		}
	}
	check("warn", "not checked yet") // nobody waits for GitHub to say it
	if p.look(t.Context()) {
		t.Fatal("knows what it was not told")
	}
	check("warn", "GitHub does not answer who crq is signed in as")
	gitHub.err, gitHub.name = nil, "alex"
	if !p.look(t.Context()) || p.tools[0].Version != "2.94.0" {
		t.Fatal(p.tools)
	}
	check("ok", "signed in as alex")
	p.login = new("")
	check("warn", "GitHub does not say as whom, so the token may not be valid")
	p.account = nil
	check("bad", "crq has no credential of its own")
}

func TestAPageHearsOfEveryChange(t *testing.T) {
	c, end := startNative(t, filepath.Join(t.TempDir(), "w"), new(nativeGateway))
	stop := sync.OnceFunc(end)
	defer stop()
	server := httptest.NewUnstartedServer(c.pages())
	server.Config.ReadTimeout = 400 * time.Millisecond // of requests that end
	server.Start()
	defer server.Close()
	reply, err := http.Get(server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	if kind := reply.Header.Get("Content-Type"); kind != "text/event-stream" {
		t.Fatal(kind)
	}
	lines := make(chan string)
	go func() {
		defer close(lines)
		for scan := bufio.NewScanner(reply.Body); scan.Scan(); {
			if data, ok := strings.CutPrefix(scan.Text(), "data: "); ok {
				lines <- data
			}
		}
	}()
	next := func() string {
		t.Helper()
		select {
		case line, open := <-lines:
			if !open {
				t.Fatal("the stream ended")
			}
			return line
		case <-time.After(5 * time.Second):
			t.Fatal("heard nothing")
		}
		return ""
	}
	head, err := http.Head(server.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	head.Body.Close()
	first := next()
	time.Sleep(600 * time.Millisecond) // longer than any other request may take
	for range 3 {
		if _, err := c.save(nil, settingsChange{Repo: &repoPatch{Repo: v3.Everywhere, Options: v3.Options{Commands: new(first != "")}}}); err != nil {
			t.Fatal(err)
		}
		first = ""
	}
	second := next()
	if second == "" || !strings.HasPrefix(second, `{"revision":`) || !strings.Contains(second, `"settings_revision":`) {
		t.Fatal(second)
	}
	stop() // which does not wait for whoever still listens
	for {
		if _, open := <-lines; !open {
			return
		}
	}
}

// After a start everything is read again. Until then nothing is known to be fine.
func TestReadingIsNotFineBeforeItWasDone(t *testing.T) {
	q := newEvening(t)
	q.clock(22, 0)
	first, second := q.pull("example/app", 400, "One"), q.pull("example/site", 401, "Two")
	q.see(first)
	q.see(second)
	q.clock(22, 30)
	c := &control{host: "omarchy", process: process{started: q.at}}
	var err error
	if c.intake, err = intake.New(intake.Config{Repos: []string{"example/app", "example/site"}, WebhookPerHour: 1, PollPerHour: 1},
		func(context.Context, []string, func(string, int)) error { return nil }, func(context.Context, string, int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	check := func(state, detail string, waiting int) {
		t.Helper()
		var view githubView
		if got := c.reading(q.s, &view); got.State != state || got.Detail != detail || view.Reads.Waiting != waiting {
			t.Fatalf("%+v, %d waiting", got, view.Reads.Waiting)
		}
	}
	check("warn", "not checked yet", 0)
	q.do(v3.Event{Invalidate: []v3.Target{first.Target, second.Target}}) // as a start does
	check("warn", "reading 2 pull requests", 2)
	q.clock(22, 31)
	q.see(first)
	check("warn", "reading 1 pull request", 1)
	q.see(second)
	c.intake.RecordScan("example/app", github.Listing{})
	check("warn", "not checked yet", 0)
	c.intake.RecordScan("example/site", github.Listing{})
	check("ok", "up to date", 0)
	q.do(v3.Event{Invalidate: []v3.Target{first.Target}}) // it is read again all the time
	check("ok", "up to date", 0)
	c.intake.Hint("example/app", 402) // the listing found one that nobody has read
	check("warn", "reading 1 pull request", 1)
}

func TestMachinesAreWhereCRQWasUsed(t *testing.T) {
	q := newEvening(t)
	q.clock(23, 0)
	p := q.pull("example/app", 400, "Conflicts")
	p.Merge, p.Conflict, p.Reason = "fix", true, "merge conflict"
	q.see(p, q.review(p, "codex", "clean"))
	q.do(v3.Event{Work: &v3.WorkEvent{Target: p.Target, Action: "claim", Host: "agent-1", Machine: "laptop", Agent: "Codex", Runner: "manual", Lease: v3.Duration(v3.ManualLease), FixBase: p.Head}})
	c := &control{host: "omarchy"}
	report := gh.RequestReport{Rows: []gh.RequestRow{{Caller: "crq@omarchy", Seen: q.at}, {Caller: "crq-next@desk", Seen: q.at.Add(-time.Hour)}, {Caller: "serve", Seen: q.at}}}
	var got []string
	for _, m := range c.machines(q.s, q.at, report, fixerView{}) {
		got = append(got, m.Name+" "+strings.Join(m.Roles, "+"))
	}
	if !slices.Equal(got, []string{"omarchy serve", "desk commands", "laptop agents"}) {
		t.Fatal(got)
	}
	if later := c.machines(q.s, q.at.Add(8*24*time.Hour), gh.RequestReport{}, fixerView{}); len(later) != 1 {
		t.Fatal("lists a machine nobody used for a week", later)
	}
}

func TestLookingForAFixerDoesNotDisturbOne(t *testing.T) {
	dir := t.TempDir()
	c := &control{dir: dir}
	if c.fixerRuns("o/r") {
		t.Fatal("there is none")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
		t.Fatal("left a file behind", left)
	}
	path := fixer{dir: dir, repo: "o/r"}.lockPath()
	lock, err := lockFixer(path)
	if err != nil {
		t.Fatal(err)
	}
	if !c.fixerRuns("o/r") {
		t.Fatal("does not see it")
	}
	if _, err := lockFixer(path); err == nil {
		t.Fatal("a second fixer")
	}
	lock.Close()
	if c.fixerRuns("o/r") {
		t.Fatal("it has ended")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if c.fixerRuns("o/r") {
		t.Fatal("takes a file no fixer can use for one that runs")
	}
}
