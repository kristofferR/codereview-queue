package writer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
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
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
	"github.com/kristofferR/codereview-queue/internal/v3/intake"
)

// startNative runs a writer that owns its settings. Its GitHub has one open
// pull request, #1, in every repository it watches.
func startNative(t *testing.T, dir string, gw *nativeGateway) (*control, func()) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return startWith(t, dir, func(c *control) {
		var err error
		c.intake, err = intake.New(intake.Config{WebhookPerHour: 360000, PollPerHour: 360000},
			func(_ context.Context, repos []string, visit func(string, int)) error {
				for _, repo := range repos {
					visit(repo, 1)
				}
				return nil
			}, func(ctx context.Context, repo string, pr int) error { return c.observe(ctx, gw, repo, pr) })
		if err != nil {
			t.Fatal(err)
		}
		c.actNatively(&authority{client: gw})
		if err := c.applySettings(); err != nil {
			t.Fatal(err)
		}
	})
}

// nativeGateway accepts any reviewer's command and remembers it.
type nativeGateway struct{ pilotGateway }

func (g *nativeGateway) PostIssueCommentOnce(_ context.Context, _ string, _ int, body string) (gh.IssueComment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := gh.IssueComment{Body: body, CreatedAt: time.Now().UTC(), ID: int64(600 + len(g.replies))}
	c.User.Login = "operator"
	g.replies = append(g.replies, map[string]any{"body": body, "fullDatabaseId": fmt.Sprint(c.ID),
		"createdAt": c.CreatedAt, "updatedAt": c.CreatedAt, "viewerDidAuthor": true,
		"author": map[string]string{"__typename": "User", "login": c.User.Login}})
	if g.lose {
		return gh.IssueComment{}, errors.New("connection lost") // the comment is there
	}
	return c, nil
}

func (g *nativeGateway) posted() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, r := range g.replies {
		first, _, _ := strings.Cut(r["body"].(string), "\n")
		out = append(out, first)
	}
	return out
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened:", what)
		}
	}
}

func TestNativeWriterNeedsNothingFromV2(t *testing.T) {
	dir, gw := filepath.Join(t.TempDir(), "w"), new(nativeGateway)
	_, stop := startNative(t, dir, gw)
	defer func() { stop() }()

	// The first repository arrives while the writer is running.
	cli(t, dir, "reviewers", "set", "*", "--must-answer", "codex")
	if len(gw.posted()) != 0 {
		t.Fatal("asked for a review before any repository was added")
	}
	cli(t, dir, "repos", "add", "o/r")
	eventually(t, "codex is asked", func() bool { return len(gw.posted()) == 1 })

	// So does a bot v2 never knew, for this pull request alone.
	cli(t, dir, "rule", "set", "this-one", "o/r", "--prs", "1", "--must-answer", "cubic")
	eventually(t, "cubic is asked", func() bool { return len(gw.posted()) == 2 })
	if got := strings.Join(gw.posted(), "|"); !strings.Contains(got, "@codex review") || !strings.Contains(got, "@cubic-dev-ai review") {
		t.Fatal("asked the wrong reviewers:", got)
	}

	// A restart remembers the settings and what was already asked.
	stop()
	_, stop = startNative(t, dir, gw)
	var d v3.Decision
	eventually(t, "the restarted writer reads GitHub", func() bool {
		d = v3.Decision{}
		return json.Unmarshal([]byte(cli(t, dir, "why", "o/r", "1")), &d) == nil && !d.Unverified
	})
	if len(gw.posted()) != 2 || len(d.Reviewers) != 2 {
		t.Fatalf("restart asked again or lost a reviewer: %v %+v", gw.posted(), d.Reviewers)
	}
	cli(t, dir, "repos", "remove", "o/r", "--reason", "done with it")
	if out := cli(t, dir, "repos"); !strings.Contains(out, "done with it") {
		t.Fatal("the removed repository is not listed:", out)
	}
}

func TestNativeSettings(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	cli(t, dir, "repos", "add", "o/r")
	cli(t, dir, "reviewers", "set", "*", "--require", "codex,coderabbit")
	cli(t, dir, "reviewers", "set", "o/r", "--require", "codex", "--optional", "sourcery")
	show := func(repo string) string {
		var v reviewerView
		if err := json.Unmarshal([]byte(cli(t, dir, "reviewers", repo)), &v); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range v.Selected {
			out = append(out, r.Name+":"+r.Mode)
		}
		return strings.Join(out, " ")
	}
	if got := show("o/r"); got != "codex:required sourcery:optional" {
		t.Fatal("a repository's list is not complete:", got)
	}
	cli(t, dir, "reviewers", "clear", "o/r")
	if got := show("o/r"); got != "coderabbit:required codex:required" {
		t.Fatal("clearing did not bring back the default:", got)
	}
	if _, _, _, err := settingsCommand("reviewers", []string{"set", "o/r", "--require", "codex", "--label", "docs"}); err == nil {
		t.Fatal("a label rule was stored as the repository's reviewers")
	}

	// * is a value for everywhere. What a repository or its owner says wins.
	cli(t, dir, "repos", "add", "me/*", "--autofix")
	cli(t, dir, "repos", "add", "o/r", "--merge", "rebase", "--keep-requests")
	cli(t, dir, "repos", "add", "*", "--keep-requests", "--merge", "squash")
	list := func() string {
		var v repoList
		if err := json.Unmarshal([]byte(cli(t, dir, "repos")), &v); err != nil {
			t.Fatal(err)
		}
		r := v.Repos[0]
		return fmt.Sprintf("%d %s merge=%s keep=%t own=%v everywhere=%s owners=%d", len(v.Repos), r.Repo, r.Merge, r.KeepRequests, r.Own, *v.Everywhere.Merge, len(v.Owners))
	}
	if got := list(); got != "1 o/r merge=rebase keep=true own=[merge keep_requests] everywhere=squash owners=1" {
		t.Fatal(got)
	}
	// Letting go of a value that repeats changes nothing, and is not a guess.
	cli(t, dir, "repos", "inherit", "*")
	if got := list(); got != "1 o/r merge=rebase keep=true own=[merge] everywhere=squash owners=1" {
		t.Fatal(got)
	}
	cli(t, dir, "repos", "inherit", "o/r", "merge")
	if got := list(); got != "1 o/r merge=squash keep=true own=[] everywhere=squash owners=1" {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"repos", "add", "*"}, {"repos", "remove", "*", "--reason", "all"}, {"repos", "inherit", "o/r", "speed"}, {"repos", "inherit", "o/new", ","}, {"repos", "inherit", "o/unknown"}} {
		if err := run(t.Context(), append([]string{"--dir", dir}, args...), nil, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}

	cli(t, dir, "reviewers", "edit", "cubic", "--cents", "40", "--slots", "2", "--self-start", "10m")
	cli(t, dir, "reviewers", "edit", "sol", "--model", "gpt", "--effort", "high")
	cli(t, dir, "reviewers", "lift", "greptile", "--reason", "no credits")
	c.store.Read(func(s *v3.State) {
		cubic := s.Policy.Reviewers["cubic"]
		if *cubic.EstimateCents != 40 || cubic.Slots != 2 || cubic.Login == "" || s.Policy.Reviewers["sol"].Model != "gpt" || !s.AccountOut("greptile", "o/r") {
			t.Errorf("settings were not stored: %+v", cubic)
		}
	})
	cli(t, dir, "reviewers", "restore", "greptile")
	cli(t, dir, "filters", "set", "--skip-authors", "Dependabot[bot]", "--skip-labels", "WIP")
	c.store.Read(func(s *v3.State) {
		if s.AccountOut("greptile", "o/r") {
			t.Error("the account is still out")
		}
	})
	if c.active.skip("dependabot", "", nil) == "" || c.active.skip("alex", "", []string{"wip"}) == "" || c.active.skip("alex", "", nil) != "" {
		t.Fatal("the filters are not in force")
	}
}

// A newer version brings new bots to a journal that already exists.
func TestNativeWriterLearnsNewReviewers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	cli(t, dir, "repos", "add", "o/r")
	cli(t, dir, "reviewers", "edit", "cubic", "--cents", "40")
	var before uint64
	c.store.Read(func(s *v3.State) { before = s.PolicyFor("o/r") })
	known := catalog.Reviewers()
	known["newbot"] = v3.Reviewer{Login: "newbot[bot]", Command: "@newbot review"}
	known["alias"] = v3.Reviewer{Login: known["codex"].Login}
	for range 2 {
		if err := c.learnReviewers(known); err != nil {
			t.Fatal(err)
		}
	}
	c.store.Read(func(s *v3.State) {
		r := s.Policy.Reviewers
		if r["newbot"].Command == "" || r["alias"].Login != "" || *r["cubic"].EstimateCents != 40 || s.PolicyFor("o/r") != before {
			t.Errorf("wrong catalog after the update: %+v, policy %d to %d", r, before, s.PolicyFor("o/r"))
		}
	})
	cli(t, dir, "rule", "set", "try", "o/r", "--optional", "newbot")
}

func TestACopiedJournalCannotAct(t *testing.T) {
	original, copied := t.TempDir(), t.TempDir()
	if err := claimDirectory(original, false, false); err != nil {
		t.Fatal(err)
	}
	if err := claimDirectory(original, true, false); err != nil {
		t.Fatal("a restart lost its own directory:", err)
	}
	refused := func(why string) {
		t.Helper()
		if err := claimDirectory(copied, true, false); err == nil || !strings.Contains(err.Error(), why) {
			t.Fatal("a copied journal may act:", err)
		}
	}
	refused("not from here")
	data, err := os.ReadFile(filepath.Join(original, ownerFile))
	if err == nil {
		err = os.WriteFile(filepath.Join(copied, ownerFile), data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	refused("another machine or directory")
	for _, takeOver := range []bool{true, false} {
		if err := claimDirectory(copied, true, takeOver); err != nil {
			t.Fatal("a journal that moved cannot act:", err)
		}
	}
}

// Without v2's fence it could repeat requests that v2 made.
func TestTransferredJournalCannotOwnItself(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := v3.Import{SHA256: strings.Repeat("a", 64), Repos: []string{"o/r"}, Primary: "audit", FenceID: "pilot", WriterHost: "host",
		Policy: v3.Policy{Reviewers: map[string]v3.Reviewer{"audit": {Login: "audit[bot]"}},
			Rules: []v3.Rule{{ID: "base", Scope: v3.Scope{Repo: "o/r"}, Reviewers: map[string]v3.Selection{"audit": {Mode: "required"}}}}}}
	record, err := json.Marshal(v3.Event{Version: 8, At: time.Now().UTC().Add(-time.Minute), Import: &m})
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "events.jsonl"), append(record, '\n'), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	var o Options
	o.Register(flag.NewFlagSet("", flag.ContinueOnError))
	_, err = Open(t.Context(), dir, o, nil) // it must not come as far as GitHub
	if err == nil || !strings.Contains(err.Error(), "run crq migrate") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ownerFile)); !os.IsNotExist(err) {
		t.Fatal("claimed a journal it may not use:", err)
	}
}

type ownedRepos []gh.Repo

func (l ownedRepos) ListOwnerRepos(context.Context, string, int) ([]gh.Repo, error) { return l, nil }

func TestOwnerRepositoriesAreAdded(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	repo := func(id int64, name string, admin, archived bool) gh.Repo {
		r := gh.Repo{ID: id, FullName: name, Archived: archived}
		r.Permissions.Admin = admin
		return r
	}
	adopts := func(want string, repos ...gh.Repo) {
		t.Helper()
		c.owners = ownedRepos(repos)
		if err := c.adoptRepos(t.Context()); err != nil {
			t.Fatal(err)
		}
		var got []string
		c.store.Read(func(s *v3.State) {
			for _, r := range s.Repos() {
				got = append(got, fmt.Sprintf("%s %t/%t", r.Repo, r.Autofix, c.intake.Watches(r.Repo)))
			}
			for _, r := range s.RemovedRepos() {
				got = append(got, r.Repo+" removed")
			}
		})
		if fmt.Sprint(got) != want {
			t.Fatalf("got %v, want %s", got, want)
		}
	}
	cli(t, dir, "repos", "add", "me/two")
	cli(t, dir, "repos", "remove", "me/two", "--reason", "noisy")
	cli(t, dir, "repos", "add", "me/kept")
	cli(t, dir, "repos", "add", "me/*", "--autofix")
	// The owner's options also hold for one that was there before.
	adopts("[me/kept true/true me/one true/true me/two removed]",
		repo(1, "Me/One", true, false), repo(2, "me/two", true, false), repo(3, "me/old", true, true),
		repo(4, "me/theirs", false, false), repo(5, "you/other", true, false), repo(6, "me/kept", true, false))
	// Removed stays removed and settings stay put under a new name. The old
	// name is free for another repository.
	adopts("[me/first true/true me/keeper true/true me/one true/true me/zwei removed]",
		repo(1, "me/first", true, false), repo(2, "me/zwei", true, false), repo(6, "me/keeper", true, true), repo(7, "me/one", true, false))
	// No longer following the owner changes nothing for the ones it added.
	cli(t, dir, "repos", "remove", "me/*", "--reason", "enough")
	adopts("[me/first true/true me/keeper true/true me/one true/true me/* removed me/zwei removed]", repo(8, "me/three", true, false))
}

func TestRenamedRepositoryKeepsItsRules(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	cli(t, dir, "repos", "add", "me/old", "--autofix")
	cli(t, dir, "reviewers", "set", "me/old", "--must-answer", "codex")
	soon := time.Now().Add(1500 * time.Millisecond)
	cli(t, dir, "rule", "set", "docs", "me/old", "--label", "docs", "--optional", "greptile", "--expires", soon.UTC().Format(time.RFC3339Nano))
	time.Sleep(time.Until(soon)) // an expired rule must not stop the move
	for _, name := range [][2]string{{"me/old", "me/new"}, {"me/old", "me/new"}, {"me/new", "me/old"}, {"me/old", "me/new"}} {
		if err := c.renameRepo(name[0], name[1]); err != nil {
			t.Fatal(err)
		}
	}
	rules := func() (out string) {
		c.store.Read(func(s *v3.State) {
			for _, r := range s.Policy.Rules {
				if r.Scope.Repo != "" {
					out += r.ID + " " + r.Scope.Repo + "; "
				}
			}
			for _, r := range s.Repos() {
				out += fmt.Sprint(r.Repo, " ", r.Autofix, "; ")
			}
		})
		return out
	}
	if got, want := rules(), v3.ReviewersRuleID("me/new")+" me/new; docs me/new; me/new true; "; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	// Whatever a person said about the new name wins.
	cli(t, dir, "repos", "add", "me/gone")
	cli(t, dir, "repos", "remove", "me/gone", "--reason", "no")
	if err := c.renameRepo("me/new", "me/gone"); err != nil {
		t.Fatal(err)
	}
	c.store.Read(func(s *v3.State) {
		if len(s.Repos()) != 0 {
			t.Fatal("a rename brought back a repository that was removed", s.Repos())
		}
	})
	cli(t, dir, "reviewers", "set", "*", "--must-answer", "codex")
	cli(t, dir, "reviewers", "clear", "*")
	// A scan gives a repository its ID, so its removal can follow it later.
	cli(t, dir, "repos", "add", "me/plain")
	c.intake.RecordScan("me/plain", github.Listing{ID: 42})
	cli(t, dir, "repos", "remove", "me/plain", "--reason", "no")
	c.intake.RecordScan("me/plain", github.Listing{ID: 42, RenamedTo: "me/late"})
	c.store.Read(func(s *v3.State) {
		if s.RepoWithID(42) != "me/plain" || c.intake.Watches("me/plain") || len(c.intake.Status().Repositories) != 0 {
			t.Fatal("lost the ID, or kept a scan of a removed repository", s.RemovedRepos())
		}
	})
}

func TestAnotherRepositoryTakesTheName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	owned := func() (yes bool) {
		c.store.Read(func(s *v3.State) { yes = s.Owns("me/app") })
		return yes
	}
	scan := func(id int64) {
		t.Helper()
		c.intake.RecordScan("me/app", github.Listing{ID: id})
		if err := errors.Join(c.followRenames(), c.dropReplaced(true)); err != nil {
			t.Fatal(err)
		}
	}
	cli(t, dir, "repos", "add", "*", "--merge", "squash")
	cli(t, dir, "repos", "add", "me/app", "--merge", "off")
	if scan(7); !owned() {
		t.Fatal("dropped a repository that is still there")
	}
	if scan(8); owned() {
		t.Fatal("still reviews a name that another repository took")
	}
	cli(t, dir, "repos", "add", "me/app") // a person means the one there now
	if scan(8); !owned() {
		t.Fatal("dropped a repository that was added on purpose")
	}
	c.store.Read(func(s *v3.State) {
		if r, _ := s.RepoSettings("me/app"); r.Merge != "" {
			t.Fatal("merges where somebody had switched it off", r)
		}
	})
}

func TestOneSettingLeavesTheOthersAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	for _, step := range []struct{ args, want string }{
		{"add o/r --autofix", "autofix"},
		{"add o/r --merge squash", "autofix squash"},
		{"add o/r --keep-requests", "autofix squash keep"},
		{"add o/r --commands", "autofix squash keep commands"},
		{"add o/r --auto-report", "autofix squash keep commands report"},
		{"add o/r --auto-cleanup", "autofix squash keep commands report fold"},
		{"add o/r", "autofix squash keep commands report fold"},
		{"add o/r --autofix=false", "squash keep commands report fold"},
		{"add o/r --merge off", "keep commands report fold"},
		{"add o/r --merge rebase --auto-report=false --auto-cleanup=false", "rebase keep commands"},
		{"add o/r --keep-requests=false --commands=false", "rebase"},
		{"add o/r --keep-requests --commands --auto-report --auto-cleanup", "rebase keep commands report fold"},
		{"remove o/r --reason later", ""},
		{"add o/r", "keep"}, // what makes crq act has to be asked for again
	} {
		cli(t, dir, append([]string{"repos"}, strings.Fields(step.args)...)...)
		c.store.Read(func(s *v3.State) {
			r, _ := s.RepoSettings("o/r")
			got := []string{r.Merge}
			for name, on := range map[string]bool{"autofix": r.Autofix, "keep": r.KeepRequests, "commands": r.Commands, "report": r.AutoReport, "fold": r.AutoCleanup} {
				if on {
					got = append(got, name)
				}
			}
			want := strings.Fields(step.want)
			slices.Sort(want)
			if got = slices.DeleteFunc(got, func(s string) bool { return s == "" }); !slices.Equal(slices.Sorted(slices.Values(got)), want) {
				t.Fatalf("repos %s: got %+v", step.args, r)
			}
		})
	}
	if err := run(t.Context(), []string{"--dir", dir, "repos", "add", "o/r", "--merge", "later"}, strings.NewReader(""), io.Discard); err == nil {
		t.Fatal("accepted an unknown merge method")
	}
}

func TestReviewerListKeepsItsDeadline(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	cli(t, dir, "repos", "add", "o/r")
	cli(t, dir, "rule", "set", v3.ReviewersRuleID("o/r"), "o/r", "--require", "codex", "--only", "--deadline", "1h")
	cli(t, dir, "reviewers", "set", "o/r", "--must-answer", "greptile")
	c.store.Read(func(s *v3.State) {
		r := s.Policy.Rules[len(s.Policy.Rules)-1]
		if r.Deadline == nil || len(r.Reviewers) != 1 || !r.Reviewers["greptile"].MustAnswer || !r.Only {
			t.Fatal("setting the reviewers changed more than that", r)
		}
	})
}

// Settings have commands that check them. They cannot come in as events.
func TestEventsCannotChangeSettings(t *testing.T) {
	dir := t.TempDir()
	start(t, dir)
	in := strings.NewReader(`{"rename":{"from":"o/r","to":"o/new"}}`)
	if err := run(t.Context(), []string{"--dir", dir, "event", "-"}, in, io.Discard); err == nil || !strings.Contains(err.Error(), "event accepts") {
		t.Fatal(err)
	}
}

// changingGateway sets a filter while a pull request is being read.
type changingGateway struct {
	*nativeGateway
	change func()
}

func (g changingGateway) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	g.change()
	return g.nativeGateway.GraphQL(ctx, query, vars, out)
}

func TestFilterChangeDuringARead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	gw := new(nativeGateway)
	// No intake, so nothing else reads the pull request first.
	c, stop := startWith(t, privateDir(t, dir), func(c *control) { c.actNatively(&authority{client: gw}) })
	defer stop()
	cli(t, dir, "repos", "add", "o/r")
	once := sync.OnceFunc(func() { cli(t, dir, "filters", "set", "--skip-labels", "wip") })
	err := c.observe(t.Context(), changingGateway{gw, once}, "o/r", 1)
	if err == nil || !strings.Contains(err.Error(), "overtaken") {
		t.Fatal("saved a pull request that was read under the old filters:", err)
	}
	if err := c.observe(t.Context(), gw, "o/r", 1); err != nil {
		t.Fatal(err)
	}
}

// numberedGateway serves the repository with this ID.
type numberedGateway struct {
	*nativeGateway
	id int64
}

func (g numberedGateway) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	var data map[string]any
	if err := g.nativeGateway.GraphQL(ctx, query, vars, &data); err != nil {
		return err
	}
	data["repository"].(map[string]any)["databaseId"] = g.id
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func TestReadsOnlyTheRepositoryThatWasAdded(t *testing.T) {
	gw := new(nativeGateway)
	dir := privateDir(t, filepath.Join(t.TempDir(), "w"))
	c, stop := startWith(t, dir, func(c *control) { c.actNatively(&authority{client: gw}) })
	defer stop()
	cli(t, dir, "reviewers", "set", "*", "--must-answer", "codex")
	cli(t, dir, "reviewers", "clear", "*") // also before the first repository
	cli(t, dir, "repos", "add", "o/r")
	for _, id := range []int64{7, 8, 7} { // the first one read is the one that was added
		err := c.observe(t.Context(), numberedGateway{gw, id}, "o/r", 1)
		if id == 7 && err != nil || id != 7 && (err == nil || !strings.Contains(err.Error(), "another repository")) {
			t.Fatalf("repository %d: %v", id, err)
		}
	}
}

func privateDir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReviewerRequestMustBeKnown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	_, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	cli(t, dir, "repos", "add", "o/r")
	cli(t, dir, "rule", "set", v3.ReviewersRuleID("o/two"), "o/two", "--require", "codex", "--only", "--deadline", "1h")
	cli(t, dir, "rule", "set", v3.ReviewersRuleID("o/three"), "o/three", "--label", "docs", "--require", "codex")
	for want, args := range map[string][]string{
		"never send it":        {"reviewers", "edit", "codex", "--command", "@codex please"},
		"no reviewers are set": {"reviewers", "clear", "o/r"},
		"use rule remove":      {"reviewers", "clear", "o/two"},
		"covers something":     {"reviewers", "set", "o/three", "--require", "codex"},
	} {
		err := run(t.Context(), append([]string{"--dir", dir}, args...), strings.NewReader(""), io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%v: expected %q, got %v", args, want, err)
		}
	}
}

// branchGateway also knows which pull request a branch has.
type branchGateway struct {
	nativeGateway
	reads, lookups atomic.Int32
	two            atomic.Bool // the branch has a second one
}

func (g *branchGateway) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	if !strings.Contains(query, "query OpenPull") {
		g.reads.Add(1)
		return g.nativeGateway.GraphQL(ctx, query, vars, out)
	}
	g.lookups.Add(1)
	nodes := `{"number":9,"headRepository":{"nameWithOwner":"fork/r"}}`
	if vars["branch"] == "feature" {
		nodes += `,{"number":1,"headRepository":{"nameWithOwner":"O/r"}}`
	}
	if g.two.Load() {
		nodes += `,{"number":2,"headRepository":{"nameWithOwner":"o/r"}}`
	}
	return json.Unmarshal([]byte(`{"repository":{"pullRequests":{"nodes":[`+nodes+`]}}}`), out)
}

// An agent that just opened a pull request gets an answer at once, although
// discovery has not listed it.
func TestFirstRead(t *testing.T) {
	for name, tc := range map[string]struct {
		query string
		reads int32
	}{"number": {"pr=1", 1}, "branch": {"branch=feature", 1}, "reused": {"branch=feature", 1}, "reopened": {"branch=feature", 1}, "none": {"branch=nothing-open", 0}} {
		t.Run(name, func(t *testing.T) { // short, a socket path has a limit
			query, reads := tc.query, tc.reads
			dir, gw := filepath.Join(t.TempDir(), "w"), new(branchGateway)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			c, stop := startWith(t, dir, func(c *control) {
				var err error
				c.intake, err = intake.New(intake.Config{WebhookPerHour: 360000, PollPerHour: 360000},
					func(context.Context, []string, func(string, int)) error { return nil },
					func(ctx context.Context, repo string, pr int) error { return c.observe(ctx, gw, repo, pr) })
				if err != nil {
					t.Fatal(err)
				}
				c.actNatively(&authority{client: gw})
				if err := c.applySettings(); err != nil {
					t.Fatal(err)
				}
			})
			defer stop()
			cli(t, dir, "repos", "add", "o/r")
			if name == "reused" || name == "reopened" {
				// Nobody has noticed yet that the first of these was merged, and
				// that the other one is open again.
				old := v3.Pull{Target: v3.Target{Repo: "o/r", PR: 5, Head: strings.Repeat("b", 40)}, Branch: "feature", HeadRepo: "o/r"}
				if name == "reopened" {
					old.PR, old.Closed = 1, true
				}
				if err := c.store.Apply(v3.Event{Snapshot: true, Pull: &old}); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			err := request(t.Context(), filepath.Join(dir, "control.sock"), "GET", "/api/agent/inspect?repo=o/r&"+query, nil, &out)
			if (err == nil) != (reads > 0) || gw.reads.Load() != reads {
				t.Fatalf("%d reads, %v: %.200s", gw.reads.Load(), err, out.String())
			}
			if reads > 0 && !strings.Contains(out.String(), `"pr":1`) {
				t.Fatalf("answered for another pull request: %.300s", out.String())
			}
			if name == "none" { // an agent may ask in a loop
				request(t.Context(), filepath.Join(dir, "control.sock"), "GET", "/api/agent/inspect?repo=o/r&"+query, nil, &out)
				if n := gw.lookups.Load(); n != 1 {
					t.Fatalf("looked the branch up %d times", n)
				}
			}
			// Now it is known, and asking again costs nothing.
			if again := request(t.Context(), filepath.Join(dir, "control.sock"), "GET", "/api/agent/inspect?repo=o/r&pr=1", nil, &out); reads > 0 && (again != nil || gw.reads.Load() != reads) {
				t.Fatalf("read again: %d, %v", gw.reads.Load(), again)
			}
		})
	}
}

func TestAForkIsNotOnTheBranch(t *testing.T) {
	own := v3.Pull{Target: v3.Target{Repo: "o/r"}, Branch: "feature", HeadRepo: "o/r"}
	fork, closed := own, own
	fork.HeadRepo, closed.Closed = "fork/r", true
	if !onBranch(own, "o/r", "feature") || onBranch(fork, "o/r", "feature") || onBranch(closed, "o/r", "feature") {
		t.Fatal("a fork or closed pull request hides the one for this branch")
	}
}
