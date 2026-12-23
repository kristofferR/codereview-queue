package writer

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

// asBefore is how pull requests are fixed where nobody said anything about it.
var asBefore = v3.Fixes{Attempts: 5, From: "minor"}

func TestSettingsLandTogetherOrNotAtAll(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "w")
	c, stop := startNative(t, dir, new(nativeGateway))
	defer stop()
	send := func(method, path, body string, status int, code string) string {
		t.Helper()
		w := httptest.NewRecorder()
		c.local().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != status || w.Header().Get(codeHeader) != code {
			t.Fatalf("%s %s: %d %q %s", method, path, w.Code, w.Header().Get(codeHeader), w.Body)
		}
		return w.Body.String()
	}
	settings := func() (v settingsView) {
		t.Helper()
		if err := json.Unmarshal([]byte(send(http.MethodGet, "/api/settings", "", 200, "")), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	seq := func() (n uint64) {
		c.store.Read(func(s *v3.State) { n = s.Seq })
		return n
	}
	const both = `{"changes":[
		{"reviewer":{"name":"sol","model":"gpt"}},
		{"reviewers":{"repo":"*","reviewers":{"codex":{"mode":"required"},"sol":{"mode":"optional"}},"deadline":"3h","on_timeout":"skip"}},
		{"repo":{"repo":"*","merge":"squash"}},
		{"repo":{"repo":"o/r","commands":true}},
		{"reviewers":{"repo":"o/r","only":false,"reviewers":{"sol":{"mode":"off"}}}}%s]}`

	// Something wrong at the end leaves nothing of the rest behind.
	before := seq()
	send(http.MethodPost, "/api/settings", strings.Replace(both, "%s", `,{"remove_rule":"nothing"}`, 1), 400, "")
	if seq() != before {
		t.Fatal("recorded a part of it")
	}
	all := strings.Replace(both, "%s", "", 1)
	send(http.MethodPost, "/api/settings/preview", all, 200, "")
	if seq() != before {
		t.Fatal("a preview was recorded")
	}
	saved := send(http.MethodPost, "/api/settings", all, 200, "")
	v := settings()
	if !strings.Contains(saved, fmt.Sprintf(`"revision":%d}`, v.Revision)) {
		t.Fatal("answered with another revision", saved, v.Revision)
	}
	if seq() < before+1 || len(v.Repositories) != 1 {
		t.Fatalf("not saved: %+v", v.Repositories)
	}
	r := v.Repositories[0]
	if len(r.Result.Reviewers) != 1 || r.Result.Reviewers[0].Name != "codex" || r.Result.Options.Merge != "squash" || !r.Result.Options.Commands ||
		r.Own.Options.Merge != nil || r.Own.Only || len(r.Own.Reviewers) != 1 || r.Own.Deadline != nil || r.Result.OnTimeout != v3.TimeoutSkip ||
		*v.Everywhere.Deadline != r.Result.Deadline {
		t.Fatalf("%+v", r)
	}

	// Two people had the same page open. The second one looks again.
	at := func(path string, revision uint64) string {
		return fmt.Sprintf("%s?revision=%d", path, revision)
	}
	send(http.MethodPut, at("/api/repos", v.Revision), `{"repo":"o/r","merge":""}`, 200, "")
	for _, write := range [][3]string{
		{http.MethodPut, "/api/repos", `{"repo":"o/r","autofix":true}`},
		{http.MethodPut, "/api/filters", `{"skip_labels":["wip"]}`},
		{http.MethodPut, "/api/rule", `{"id":"x","scope":{},"one_pass":true}`},
		{http.MethodPost, "/api/settings", `{"changes":[{"repo":{"repo":"*","auto_report":true}}]}`},
		{http.MethodPost, "/api/settings/preview", `{"changes":[{"repo":{"repo":"*","auto_report":true}}]}`},
	} {
		send(write[0], at(write[1], v.Revision), write[2], 409, "changed")
	}
	send(http.MethodPut, at("/api/filters", 0), `{"skip_labels":["wip"]}`, 409, "changed")
	send(http.MethodPost, "/api/settings", `{"changes":[{"repo":{"repo":"*","merge":"squash"},"remove_rule":"nothing"}]}`, 400, "")
	send(http.MethodPost, "/api/settings", `{"changes":[{"repo":{"repo":"o/first","merge":"squash"},"repo":{"repo":"o/second"}}]}`, 400, "")
	if now := settings(); now.Repositories[0].Result.Options != (v3.Switches{Commands: true, Fixes: asBefore}) || len(now.Filters.SkipLabels) != 0 {
		t.Fatal("an old page changed something", now.Repositories[0])
	}
	send(http.MethodPost, at("/api/settings", settings().Revision), `{"changes":[{"reviewers":{"repo":"*","reviewers":{"codex":{"mode":"required"},"sol":{"mode":"optional"}}}}]}`, 200, "")
	if now := settings(); now.Everywhere.Deadline != nil || len(now.Everywhere.Reviewers) != 2 {
		t.Fatal("the deadline stayed, or the list went with it", now.Everywhere)
	}
}

func TestPreviewCountsWhatFollows(t *testing.T) {
	q := newEvening(t)
	q.clock(23, 0)
	for pr, label := range map[int]string{201: "large", 202: "large", 203: "wip"} {
		p := q.pull("example/app", pr, "Something")
		p.Labels = []string{label}
		q.see(p, q.review(p, "codex", "clean"))
	}
	c := &control{host: "studio"}
	// The optional CodeRabbit comes along whenever something required is asked.
	for name, tc := range map[string]struct {
		changes []settingsChange
		want    string
	}{
		"a new requirement": {[]settingsChange{{Reviewers: &reviewerList{Repo: "example/app", Only: new(false), Reviewers: map[string]v3.Selection{"cubic": {Mode: "required"}}}}},
			"1 repository changes. CodeRabbit will be asked about 1 open pull request. Cubic will be asked about 3 open pull requests. 1 pull request starts waiting for a reviewer."},
		"one less": {[]settingsChange{{RemoveRule: "large"}}, "1 repository changes. 2 pull requests stop waiting for a reviewer."},
		"a filter": {[]settingsChange{{Filters: &v3.Filters{SkipLabels: []string{"large"}}}}, "1 repository changes. 2 pull requests stop waiting for a reviewer."},
		"an option": {[]settingsChange{{Repo: &repoPatch{Repo: "example/site", Options: v3.Options{KeepRequests: new(true)}}}},
			"1 repository changes. Nothing changes for the open pull requests."},
		"more time": {[]settingsChange{{Rule: &v3.Rule{ID: "large", Scope: v3.Scope{Repo: "example/app", Label: "large"}, Reviewers: map[string]v3.Selection{"coderabbit": {Mode: "required"}},
			Deadline: new(v3.Duration(2 * time.Hour)), DeadlineFor: "coderabbit", OnTimeout: v3.TimeoutSkip}}},
			"1 repository changes. The deadline changes for 2 open pull requests."},
		"together": {[]settingsChange{{RemoveRule: "large"}, {Reviewers: &reviewerList{Repo: "example/app", Only: new(false), Reviewers: map[string]v3.Selection{"cubic": {Mode: "required"}}}}},
			"1 repository changes. CodeRabbit will be asked about 1 open pull request. Cubic will be asked about 3 open pull requests. 1 pull request starts waiting for a reviewer."},
	} {
		before := q.s.Seq
		view, err := c.preview(q.s, q.at, nil, tc.changes)
		if err != nil || view.Text != tc.want || q.s.Seq != before {
			t.Errorf("%s: %q, want %q (%v)", name, view.Text, tc.want, err)
		}
	}
	if q.s.Policy.Rules[len(q.s.Policy.Rules)-1].ID != "large" || len(q.s.Filters().SkipLabels) != 0 {
		t.Fatal("a preview changed the journal")
	}
}

// crq migrate writes the reviewers and the limits of a place as two rules. A
// deadline that is set later has to end up where it counts.
func TestADeadlineIsSetWhereItCounts(t *testing.T) {
	hour, day, rounds := v3.Duration(time.Hour), v3.Duration(24*time.Hour), 5
	q := &evening{t: t, s: v3.New()}
	q.clock(18, 0)
	q.do(v3.Event{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}}})
	q.do(v3.Event{Repo: &v3.RepoRecord{Repo: "example/app"}})
	required := map[string]v3.Selection{"codex": {Mode: "required"}}
	for _, r := range []v3.Rule{
		{ID: v3.ReviewersRuleID(""), Reviewers: required, Only: true},
		{ID: "limits", Deadline: &day, MaxReviewRounds: &rounds},
		{ID: v3.ReviewersRuleID("example/app"), Scope: v3.Scope{Repo: "example/app"}, Reviewers: required, Only: true},
		{ID: "limits-example.app", Scope: v3.Scope{Repo: "example/app"}, Deadline: &day, OnTimeout: v3.TimeoutHalt},
	} {
		q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: r.ID, Set: &r}})
	}
	c := &control{}
	change := func(in reviewerList) {
		t.Helper()
		events, err := c.changeEvents(q.s, q.at, settingsChange{Reviewers: &in})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			q.do(e)
		}
	}
	check := func(everywhere, repo v3.Duration, late v3.TimeoutAction, rules int) {
		t.Helper()
		v := c.settingsView(q.s, q.at)
		r := v.Repositories[0]
		if *v.Everywhere.Deadline != everywhere || r.Result.Deadline != repo || r.Result.OnTimeout != late || len(v.Rules) != rules {
			t.Fatalf("everywhere %v, here %+v, %d rules", time.Duration(*v.Everywhere.Deadline), r.Result, len(v.Rules))
		}
	}
	check(day, day, v3.TimeoutHalt, 4)
	if got := c.settingsView(q.s, q.at).Repositories[0].OtherRules; !slices.Equal(got, []string{"limits"}) {
		t.Fatal("only the one with a round limit says more than own does:", got)
	}
	change(reviewerList{Repo: "example/app", Reviewers: required, Deadline: &hour, OnTimeout: v3.TimeoutSkip})
	check(day, hour, v3.TimeoutSkip, 4)
	change(reviewerList{Reviewers: required, Deadline: &hour})
	check(hour, hour, v3.TimeoutSkip, 4)
	// Without its own list and deadline nothing of the repository's is left.
	change(reviewerList{Repo: "example/app"})
	check(hour, hour, "", 2)
	// Two rules with a deadline, and a list with one reviewer's own.
	scope := v3.Scope{Repo: "example/app"}
	for _, r := range []v3.Rule{{ID: "one", Scope: scope, Deadline: &day}, {ID: "two", Scope: scope, Deadline: &day},
		{ID: v3.ReviewersRuleID("example/app"), Scope: scope, Reviewers: required, Only: true, Deadline: &day, DeadlineFor: "codex", OnTimeout: v3.TimeoutSkip}} {
		q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: r.ID, Set: &r}})
	}
	change(reviewerList{Repo: "example/app", Reviewers: required})
	check(hour, hour, "", 3)
	change(reviewerList{Repo: "example/app", Reviewers: required, Deadline: &day})
	check(hour, day, "", 4)
	if !slices.ContainsFunc(q.s.Policy.Rules, func(r v3.Rule) bool { return r.ID == "limits-example.app" }) {
		t.Fatal(q.s.Policy.Rules)
	}
	if _, err := c.changeEvents(q.s, q.at, settingsChange{Reviewers: &reviewerList{OnTimeout: v3.TimeoutSkip}}); err == nil {
		t.Fatal("says what happens at a deadline that is not there")
	}
}

// An option is only ever on where somebody asked for it.
func TestNobodyTurnsAnOptionOnByAccident(t *testing.T) {
	q := &evening{t: t, s: v3.New()}
	q.clock(18, 0)
	c := &control{}
	change := func(in repoPatch) {
		t.Helper()
		e, err := c.changes(q.s, q.at, nil, []settingsChange{{Repo: &in}})
		if err != nil {
			t.Fatal(err)
		}
		q.do(e)
	}
	check := func(repo string, want v3.Switches) {
		t.Helper()
		want.Fixes = asBefore
		if r, _ := q.s.RepoSettings(repo); r.Switches != want {
			t.Fatalf("%s: got %+v, want %+v", repo, r.Switches, want)
		}
	}
	squash := v3.Switches{Merge: "squash"}
	change(repoPatch{Repo: "*", Options: v3.Options{Merge: new("squash")}})
	change(repoPatch{Repo: "example/*", Options: v3.Options{Merge: new("")}})
	change(repoPatch{Repo: "example/app"})
	change(repoPatch{Repo: "example/tool", Options: v3.Options{Merge: new("rebase")}})
	check("example/app", v3.Switches{})

	// It moves to an owner nobody said anything about.
	q.do(v3.Event{Rename: &v3.Rename{From: "example/app", To: "other/app"}})
	check("other/app", v3.Switches{})
	q.do(v3.Event{Rename: &v3.Rename{From: "example/tool", To: "example/tools"}})
	if r, _ := q.s.RepoRecord("example/tools"); r.Merge == nil || len(r.Set()) != 1 {
		t.Fatal("a move within the owner wrote more into it", r)
	}

	// It is taken out for a while. What was on may be on for whatever has the
	// name by then, so only what was held back is still so.
	change(repoPatch{Repo: "other/app", Options: v3.Options{Autofix: new(true), KeepRequests: new(true)}})
	change(repoPatch{Repo: "other/app", Removed: true, Reason: "too noisy"})
	q.do(v3.Event{Rename: &v3.Rename{From: "other/app", To: "third/app"}})
	change(repoPatch{Repo: "third/app"})
	check("third/app", v3.Switches{KeepRequests: true})

	// It moves to a name that crq has added by itself already.
	change(repoPatch{Repo: "fourth/*"})
	change(repoPatch{Repo: "fourth/app"})
	check("fourth/app", squash)
	q.do(v3.Event{Rename: &v3.Rename{From: "third/app", To: "fourth/app"}})
	check("fourth/app", v3.Switches{KeepRequests: true})
	change(repoPatch{Repo: "other/new"}) // one nobody ever said anything about follows the rest
	check("other/new", squash)

	// Its owner is no longer followed. That also works where it said something
	// that did nothing.
	change(repoPatch{Repo: "example/*", Options: v3.Options{AutoReport: new(true), AutoCleanup: new(true)}})
	change(repoPatch{Repo: "example/tools", Options: v3.Options{AutoReport: new(false)}})
	change(repoPatch{Repo: "example/site"})
	change(repoPatch{Repo: "example/*", Removed: true, Reason: "enough"})
	check("example/site", v3.Switches{AutoReport: true, AutoCleanup: true})
	change(repoPatch{Repo: "example/late"})
	before, _ := q.s.RepoSettings("example/late")
	change(repoPatch{Repo: "example/*", Removed: true, Reason: "more than enough"})
	check("example/late", before.Switches)

	// Nor does it matter if a cleanup without its report is in the way.
	change(repoPatch{Repo: "*", Options: v3.Options{AutoReport: new(true)}})
	change(repoPatch{Repo: "fifth/app", Options: v3.Options{AutoCleanup: new(true)}})
	change(repoPatch{Repo: "fifth/*", Options: v3.Options{Commands: new(true)}})
	change(repoPatch{Repo: "*", Options: v3.Options{AutoReport: new(false)}})
	change(repoPatch{Repo: "fifth/*", Removed: true, Reason: "enough"})
	if r, _ := q.s.RepoSettings("fifth/app"); !r.Commands || r.Merge != "squash" {
		t.Fatalf("%+v", r)
	}
	check("example/tools", v3.Switches{Merge: "rebase", AutoCleanup: true})
	change(repoPatch{Repo: "example/tools", Options: v3.Options{AutoReport: new(true)}})
	check("example/tools", v3.Switches{Merge: "rebase", AutoReport: true, AutoCleanup: true})

	// It says that it is not fixed unattended, on its way to a name that is not
	// either, but only because nobody said so.
	change(repoPatch{Repo: "example/tools", Options: v3.Options{Autofix: new(false)}})
	change(repoPatch{Repo: "sixth/app"})
	q.do(v3.Event{Rename: &v3.Rename{From: "example/tools", To: "sixth/app"}})
	change(repoPatch{Repo: "sixth/*", Options: v3.Options{Autofix: new(true)}})
	if r, _ := q.s.RepoSettings("sixth/app"); r.Autofix {
		t.Fatal("somebody had switched it off")
	}
}

// Null is not a way to leave something out.
func TestAChangeHoldsNoNull(t *testing.T) {
	for _, data := range []string{`{"repo":{"repo":"example/old","inherit":null}}`, `{"repo":{"repo":"example/old","merge":null}}`, `{"repo":null}`} {
		var c settingsChange
		if err := json.Unmarshal([]byte(data), &c); err == nil {
			t.Error("accepted", data)
		}
	}
	var in repoPatch // as the command's own route takes it
	if err := v3.Decode([]byte(`{"repo":"example/new","inherit":null}`), &in); err == nil {
		t.Error("adds a repository that was to inherit something")
	}
}

// A page can send a shorter list than the rules it replaces.
func TestANewListReplacesEverybody(t *testing.T) {
	hour, day := v3.Duration(time.Hour), v3.Duration(24*time.Hour)
	scope := v3.Scope{Repo: "example/app"}
	q := &evening{t: t, s: v3.New()}
	q.clock(18, 0)
	q.do(v3.Event{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}}})
	q.do(v3.Event{Repo: &v3.RepoRecord{Repo: "example/app"}})
	q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: "patient", Set: &v3.Rule{ID: "patient", Scope: scope, Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}, Deadline: &hour, DeadlineFor: "codex"}}})
	events, err := (&control{}).changeEvents(q.s, q.at, settingsChange{Reviewers: &reviewerList{Repo: "example/app",
		Reviewers: map[string]v3.Selection{"greptile": {Mode: "required"}}, Deadline: &day}})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		q.do(e)
	}
	p := q.pull("example/app", 1, "Something")
	if all := q.s.Policy.Choices(p, q.at); len(all) != 1 || all[0].Name != "greptile" {
		t.Fatalf("%+v", all)
	}
	if long, _ := q.s.Policy.WindowFor(p, "greptile", q.at); long != day {
		t.Fatal(time.Duration(long))
	}
}

func TestPreviewCountsADeadlineBeforeItRuns(t *testing.T) {
	q := newEvening(t)
	q.clock(23, 0)
	rule := v3.Rule{ID: "later", Scope: v3.Scope{Repo: "example/app"}, Reviewers: map[string]v3.Selection{"cubic": {Mode: "required", Stage: 1}},
		Deadline: new(v3.Duration(30 * time.Minute)), DeadlineFor: "cubic"}
	q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: rule.ID, Set: &rule}})
	q.see(q.pull("example/app", 300, "Something"))
	longer := rule
	longer.Deadline = new(v3.Duration(2 * time.Hour))
	view, err := (&control{}).preview(q.s, q.at, nil, []settingsChange{{Rule: &longer}})
	if err != nil || view.Deadlines != 1 {
		t.Fatal(view, err)
	}
}

// One reviewer's own time survives a new one for everybody.
func TestADeadlineLeavesSingleReviewersTheirs(t *testing.T) {
	hour, day := v3.Duration(time.Hour), v3.Duration(24*time.Hour)
	scope := v3.Scope{Repo: "example/app"}
	required := map[string]v3.Selection{"codex": {Mode: "required"}, "greptile": {Mode: "required"}}
	for name, rules := range map[string][]v3.Rule{
		"in the list": {{ID: v3.ReviewersRuleID("example/app"), Scope: scope, Reviewers: required, Only: true, Deadline: &hour, DeadlineFor: "codex", OnTimeout: v3.TimeoutHalt}},
		"before it": {{ID: "patient", Scope: scope, Deadline: &hour, DeadlineFor: "codex", OnTimeout: v3.TimeoutHalt},
			{ID: v3.ReviewersRuleID("example/app"), Scope: scope, Reviewers: required, Only: true}},
		"with another's rules": {{ID: "limits-example.app-2", Scope: v3.Scope{Repo: "example/tool"}, MaxReviewRounds: new(3)},
			{ID: "limits-example.app", Scope: v3.Scope{Repo: "example/tool"}, MaxReviewRounds: new(4)},
			{ID: "patient", Scope: scope, Deadline: &hour, DeadlineFor: "codex", OnTimeout: v3.TimeoutHalt},
			{ID: v3.ReviewersRuleID("example/app"), Scope: scope, Reviewers: required, Only: true}},
	} {
		q := &evening{t: t, s: v3.New()}
		q.clock(18, 0)
		q.do(v3.Event{Policy: &v3.Policy{Reviewers: catalog.Reviewers(), Rules: []v3.Rule{}}})
		q.do(v3.Event{Repo: &v3.RepoRecord{Repo: "example/app"}})
		for _, r := range rules {
			q.do(v3.Event{RuleEdit: &v3.RuleEdit{ID: r.ID, Set: &r}})
		}
		events, err := (&control{}).changeEvents(q.s, q.at, settingsChange{Reviewers: &reviewerList{
			Repo: "example/app", Reviewers: required, Deadline: &day, OnTimeout: v3.TimeoutSkip}})
		if err != nil {
			t.Fatal(name, err)
		}
		for _, e := range events {
			q.do(e)
		}
		if n := len(q.s.Policy.Rules); n != len(rules)+1 {
			t.Errorf("%s: %d rules", name, n)
		}
		q.see(q.pull("example/app", 1, "Something"))
		d, err := q.s.Why("example/app", 1, q.at)
		if err != nil {
			t.Fatal(name, err)
		}
		for _, r := range d.Reviewers {
			want := map[string]v3.TimeoutAction{"codex": v3.TimeoutHalt, "greptile": v3.TimeoutSkip}[r.Name]
			if r.OnTimeout != want {
				t.Errorf("%s: %s has %q, want %q", name, r.Name, r.OnTimeout, want)
			}
		}
	}
}

func TestPreviewKeepsWhatIsNoFilter(t *testing.T) {
	q := newEvening(t)
	q.clock(23, 0)
	p := q.pull("example/app", 300, "By nobody we know")
	p.SkipReason = "GitHub could not identify the pull request author"
	q.see(p)
	view, err := (&control{}).preview(q.s, q.at, nil, []settingsChange{{Filters: &v3.Filters{SkipLabels: []string{"wip"}}}})
	if err != nil || view.Pulls != 0 || len(view.Asked) != 0 {
		t.Fatalf("%+v %v", view, err)
	}
	// One that has to be read again is not asked about on what was seen before.
	p.PR, p.SkipReason = 301, ""
	q.see(p)
	q.do(v3.Event{Invalidate: []v3.Target{p.Target}})
	if view, err = (&control{}).preview(q.s, q.at, nil, []settingsChange{{Filters: &v3.Filters{SkipLabels: []string{"wip"}}}}); err != nil || len(view.Asked) != 0 {
		t.Fatalf("%+v %v", view, err)
	}
	// An account that is back is back now, not at the last record.
	q.at = q.at.Add(time.Hour)
	back := settingsChange{Account: &accountChange{Reviewer: "greptile", Owner: "example"}}
	if _, err = (&control{}).preview(q.s, q.at, nil, []settingsChange{back, {RemoveRule: "large"}}); err != nil {
		t.Fatal(err)
	}
}

func TestAFixUsesOnlyWhatItsMachineAllows(t *testing.T) {
	q := &evening{t: t, s: v3.New()}
	q.clock(18, 0)
	q.do(v3.Event{Policy: &v3.Policy{Reviewers: map[string]v3.Reviewer{"codex": {Login: "codex[bot]", Command: "@codex review"}}, Rules: []v3.Rule{{ID: "all", Reviewers: map[string]v3.Selection{"codex": {Mode: "required"}}}}}})
	c := &control{dir: t.TempDir()}
	try := func(in repoPatch) error {
		e, err := c.changes(q.s, q.at, nil, []settingsChange{{Repo: &in}})
		if err == nil {
			q.do(e)
		}
		return err
	}
	refused := func(in repoPatch, why string) {
		t.Helper()
		if err := try(in); err == nil || !strings.Contains(err.Error(), why) {
			t.Fatalf("want %q, got %v", why, err)
		}
	}
	for _, repo := range []string{"example/app", "example/site", "example/tool"} {
		if err := try(repoPatch{Repo: repo, Options: v3.Options{Autofix: new(true)}}); err != nil {
			t.Fatal(err)
		}
	}
	refused(repoPatch{Repo: "example/app", Options: v3.Options{FixModel: new("sol")}}, "no fixer has run on this machine yet")
	for _, bad := range []v3.Options{{FixModel: new("--yolo")}, {FixEffort: new("max")}, {FixAttempts: new(0)}, {FixAttempts: new(21)}, {FixFrom: new("nit")}} {
		if _, err := q.s.Try(v3.Event{Repo: &v3.RepoRecord{Repo: "example/app", Options: bad}}); err == nil {
			t.Fatalf("accepted %v", bad.Set())
		}
	}
	allowed := fixerStatus{Machine: "studio", File: "/etc/fixer.json", MaxAttempts: 9, Models: []fixerModel{
		{Name: "sol", Provider: "codex", Efforts: []string{"low", "high"}}, {Name: "luna", Provider: "codex", Efforts: []string{"low"}}, {Name: "opus", Provider: "claude", Efforts: []string{"high"}},
		{Name: "both", Provider: "codex", Efforts: []string{"low"}}, {Name: "both", Provider: "claude", Efforts: []string{"high"}}},
		Entries: []fixerEntry{{Repo: "example/*", Provider: "codex", Model: "luna", Publish: true, Checks: true}, {Repo: "example/site", Provider: "claude", Model: "opus"}}}
	if err := allowed.write(c.dir); err != nil {
		t.Fatal(err)
	}
	refused(repoPatch{Repo: "example/app", Options: v3.Options{FixModel: new("opus")}}, "does not allow the model opus here. It allows sol, luna, both")
	refused(repoPatch{Repo: "example/app", Options: v3.Options{FixEffort: new("high")}}, "does not allow the effort high") // luna is its default
	refused(repoPatch{Repo: "example/site", Options: v3.Options{FixModel: new("sol")}}, "It allows opus, both")
	refused(repoPatch{Repo: "example/app", Options: v3.Options{FixAttempts: new(10)}}, "allows at most 9 tries")
	for _, in := range []repoPatch{
		{Repo: "example/app", Options: v3.Options{FixModel: new("sol"), FixEffort: new("high"), FixAttempts: new(9), FixFrom: new("major")}},
		{Repo: "example/site", Options: v3.Options{FixEffort: new("high")}},
	} {
		if err := try(in); err != nil {
			t.Fatal(err)
		}
	}
	// A wider choice must not break a place that has fixes on and fits now.
	refused(repoPatch{Repo: "*", Options: v3.Options{FixModel: new("both"), FixEffort: new("high")}}, "example/tool would use the model both with the effort high: the fixer on studio does not allow the effort high with this model. It allows low")
	refused(repoPatch{Repo: "*", Options: v3.Options{FixModel: new("sol")}}, "example/site would use the model sol with the effort high: the fixer on studio does not allow the model sol here. It allows opus, both")
	refused(repoPatch{Repo: "other/app", Options: v3.Options{FixModel: new("sol")}}, "no entry in /etc/fixer.json covers other/app")
	for _, in := range []repoPatch{{Repo: "example/site", Options: v3.Options{FixModel: new("opus")}}, {Repo: "*", Options: v3.Options{FixModel: new("sol")}}} {
		if err := try(in); err != nil {
			t.Fatal(err)
		}
	}
	refused(repoPatch{Repo: "example/app", Options: v3.Options{FixModel: new("luna")}}, "the effort high") // which it still has
	// In one save with giving that up it fits, in any order, and the preview agrees.
	luna, noEffort := settingsChange{Repo: &repoPatch{Repo: "example/app", Options: v3.Options{FixModel: new("luna")}}}, settingsChange{Repo: &repoPatch{Repo: "example/app", Inherit: []string{"fix_effort"}}}
	high, sol := settingsChange{Repo: &repoPatch{Repo: "example/app", Options: v3.Options{FixEffort: new("high")}}}, settingsChange{Repo: &repoPatch{Repo: "example/app", Options: v3.Options{FixModel: new("sol")}}}
	for _, tc := range []struct {
		list []settingsChange
		fits bool
	}{{[]settingsChange{luna, noEffort}, true}, {[]settingsChange{noEffort, luna}, true}, {[]settingsChange{luna, noEffort, high}, false}, {[]settingsChange{luna, noEffort, high, sol}, true}} {
		if e, err := c.changes(q.s, q.at, nil, tc.list); (err == nil) != tc.fits {
			t.Fatalf("%d changes, %v, %v", len(tc.list), e.Batch, err)
		}
		if _, err := c.preview(q.s, q.at, nil, tc.list); (err == nil) != tc.fits {
			t.Fatalf("preview of %d changes: %v", len(tc.list), err)
		}
	}
	// But not where a wider effort comes back that this model does not have.
	wide := settingsChange{Repo: &repoPatch{Repo: "example/*", Options: v3.Options{FixEffort: new("high")}}}
	for _, list := range [][]settingsChange{{wide, luna, noEffort}, {luna, noEffort, wide}} {
		if _, err := c.preview(q.s, q.at, nil, list); err == nil || !strings.HasPrefix(err.Error(), "example/app would use the model luna with the effort high: ") {
			t.Fatal(err)
		}
	}
	// Nor can a removed owner leave behind what it could not have.
	if _, err := c.changes(q.s, q.at, nil, []settingsChange{{Repo: &repoPatch{Repo: "example/*", Options: v3.Options{FixAttempts: new(10)}}}, {Repo: &repoPatch{Repo: "example/*", Removed: true, Reason: "gone"}}}); err == nil ||
		!strings.Contains(err.Error(), " would get 10 tries: the fixer on studio allows at most 9 tries") {
		t.Fatal(err)
	}
	if r, _ := q.s.RepoSettings("example/app"); r.Fixes != (v3.Fixes{Model: "sol", Effort: "high", Attempts: 9, From: "major"}) {
		t.Fatalf("%+v", r.Fixes)
	}
	if err := try(repoPatch{Repo: "other/app", Options: v3.Options{Autofix: new(true)}}); err != nil {
		t.Fatal(err)
	}
	rows := map[string]*fixerChoice{}
	for _, r := range c.settingsView(q.s, q.at).Repositories {
		rows[r.Repo] = r.Fixer
	}
	if app, site := rows["example/app"], rows["example/site"]; !slices.Equal(app.Models, []string{"sol", "luna", "both"}) || app.Model != "luna" || !slices.Equal(site.Models, []string{"opus", "both"}) || rows["other/app"] != nil {
		t.Fatal(app, site, rows["other/app"])
	}
	// Its owner allows less from now on.
	allowed.Models = slices.DeleteFunc(allowed.Models, func(m fixerModel) bool { return m.Name == "opus" })
	if allowed.MaxAttempts = 6; allowed.write(c.dir) != nil {
		t.Fatal("not written")
	}
	var got []string
	for _, p := range c.fixerStatus().problems(q.s) {
		got = append(got, p.Repo+": "+p.Text)
	}
	for owner, want := range map[string]*fixerChoice{"example/*": {[]string{"sol", "luna", "both"}, "luna", ""}, "other/*": nil} {
		if got := allowed.choice(owner); !sameJSON(got, want) {
			t.Fatal(owner, got)
		}
	}
	// The file changed, and what it does not allow any more came before that. None
	// of these makes it worse.
	list := func(in ...repoPatch) (out []settingsChange) {
		for _, p := range in {
			out = append(out, settingsChange{Repo: &p})
		}
		return out
	}
	app9 := repoPatch{Repo: "example/app", Options: v3.Options{FixModel: new("sol"), FixAttempts: new(9)}}
	for _, tc := range []struct {
		name  string
		setup []repoPatch // before the file changed
		list  []settingsChange
		err   string
	}{
		{"an owner goes, and leaves what applied", []repoPatch{{Repo: "example/*", Options: v3.Options{FixAttempts: new(9)}}, {Repo: "example/tool", Inherit: []string{"fix_attempts"}}}, list(repoPatch{Repo: "example/*", Removed: true, Reason: "gone"}), ""},
		{"an effort goes back to the default", []repoPatch{{Repo: "example/site", Options: v3.Options{FixModel: new("opus"), FixEffort: new("high")}}}, list(repoPatch{Repo: "example/site", Options: v3.Options{FixEffort: new("")}}), ""},
		{"tries that fit are given up for ones that do not", []repoPatch{{Repo: "*", Options: v3.Options{FixAttempts: new(9)}}, {Repo: "example/tool", Options: v3.Options{Autofix: new(false), FixAttempts: new(4)}}}, list(repoPatch{Repo: "example/tool", Inherit: []string{"fix_attempts"}}), "example/tool would get 9 tries"},
		{"a repository comes back with what it had", []repoPatch{app9, {Repo: "example/app", Removed: true, Reason: "gone"}}, list(app9), "example/app would get 9 tries"},
	} {
		s, wide := q.s, allowed
		wide.MaxAttempts, wide.Models = 9, append(slices.Clone(wide.Models), fixerModel{Name: "opus", Provider: "claude", Efforts: []string{"high"}})
		for _, in := range tc.setup {
			if wide.write(c.dir) != nil {
				t.Fatal("not written")
			}
			e, err := c.changes(s, q.at, nil, list(in))
			if errors.Is(err, errUnchanged) {
				continue
			}
			if e.At = q.at; err == nil {
				s, err = s.Try(e)
			}
			if err != nil {
				t.Fatal(tc.name, err)
			}
		}
		if allowed.write(c.dir) != nil {
			t.Fatal("not written")
		}
		if _, err := c.changes(s, q.at, nil, tc.list); (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// What was chosen before is in the way of nothing else.
	if err := try(repoPatch{Repo: "example/site", Options: v3.Options{FixAttempts: new(4)}}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"example/app: It is set to 9 tries, and /etc/fixer.json allows 6.",
		"example/site: A fix stays on this machine, because its entry in /etc/fixer.json does not publish. Somebody has to push it.",
		"example/site: Nothing is fixed here: the fixer on studio does not allow the model opus here. It allows both.",
		"other/app: Automatic fixes are on, but no entry in /etc/fixer.json covers it. Add one there for other/app, or for *.",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}

	// Its entry leaves it to the checks on GitHub, and there are none.
	bare := q.pull("example/app", 5, "No checks")
	bare.Checks = nil
	q.see(bare, q.review(bare, "codex", "findings", v3.Finding{ID: "bug", Title: "Bug", Head: bare.Head}))
	if got := c.fixerStatus().problems(q.s); !strings.Contains(got[0].Text, "no pull request has a check on GitHub") {
		t.Fatal(got)
	}
	c.host = "studio"
	for _, path := range []string{fleetLock(c.dir), fixer{dir: c.dir, repo: "example/app"}.lockPath()} {
		lock, err := lockFixer(path)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
	}
	if page, err := c.pullPage(q.s, "example/app#5", q.at); err != nil || !slices.ContainsFunc(page.Pull.Actions, func(a action) bool {
		return a.ID == "fix" && a.Unavailable == "It "+noChecks+". An agent has to do it."
	}) {
		t.Fatalf("%+v %v", page.Pull.Actions, err)
	}
	// Or the fixer itself knows why.
	bare.Checks = []v3.Check{{Name: "build", State: "pass"}}
	q.see(bare, q.review(bare, "codex", "findings", v3.Finding{ID: "bug", Title: "Bug", Head: bare.Head}))
	for left, want := range map[string]string{"": "The fixer on studio takes it by itself.", "the finding has no place": "The finding has no place. An agent has to do it."} {
		if allowed.Left = map[string]string{bare.Key(): left}; allowed.write(c.dir) != nil {
			t.Fatal("not written")
		}
		if page, err := c.pullPage(q.s, bare.Key(), q.at); err != nil || !slices.ContainsFunc(page.Pull.Actions, func(a action) bool { return a.ID == "fix" && a.Unavailable == want }) {
			t.Fatalf("%q: %+v %v", want, page.Pull.Actions, err)
		}
	}

	// A fix that runs keeps what it began with, so it is in nobody's way.
	p := q.pull("example/app", 7, "Broken")
	q.see(p, q.review(p, "codex", "findings", v3.Finding{ID: "one", Title: "Bug", Head: p.Head}))
	q.do(v3.Event{Work: &v3.WorkEvent{Target: p.Target, Action: "claim", Host: "studio", Runner: "codex"}})
	revision := q.s.Jobs[p.Key()].Revision
	for _, place := range []string{"example/app", "example/*", "*"} {
		if err := try(repoPatch{Repo: place, Options: v3.Options{FixAttempts: new(3)}}); err != nil {
			t.Fatal(err)
		}
	}
	// Something else changes with it, but not in this repository.
	if err := try(repoPatch{Repo: "example/app", Options: v3.Options{FixFrom: new("minor")}}); err != nil {
		t.Fatal(err)
	}
	if e, err := c.changes(q.s, q.at, nil, []settingsChange{{Repo: &repoPatch{Repo: "*", Options: v3.Options{Autofix: new(true), FixAttempts: new(4)}}}}); err != nil {
		t.Fatal(err)
	} else if _, err := q.s.Try(e); err != nil {
		t.Fatal(err)
	}
	if q.s.Jobs[p.Key()].Revision != revision {
		t.Fatal("how the next one is fixed disturbed this one")
	}
	off, _ := q.s.RepoRecord("example/app")
	off.Autofix = new(false)
	if _, err := q.s.Try(v3.Event{Repo: &off}); err == nil || !strings.Contains(err.Error(), "settle work receipt") {
		t.Fatal("took away the permission of a fix that runs", err)
	}
}
