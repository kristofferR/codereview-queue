package upgrade

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// How 2.x fixed goes along where 3.0 can say it, and the rest is said out loud.
func TestFixesAreTakenOver(t *testing.T) {
	var st v2State
	if err := json.Unmarshal([]byte(`{"fleet":{"solver":{"models":["sol","luna"],"set_models":true,"effort":"max","set_effort":true,"prompt":"be brief","set_prompt":true}},
		"repo_solver":{
			"o/careful":{"model":"opus","effort":"high","max_attempts":2,"severities":["critical","major","unknown"],"set_severities":true},
			"o/told":{"prompt":"use bun","set_prompt":true},
			"o/same":{"max_attempts":9},
			"o/untold":{"prompt":"","set_prompt":true},
			"o/gaps":{"severities":["critical","minor"],"set_severities":true,"max_attempts":50,"forks":true},
			"o/empty":{"severities":[],"set_severities":true},
			"o/middle":{"severities":["major"],"set_severities":true},
			"o/moved":{"model":"opus","max_attempts":1,"severities":["critical","unknown"],"set_severities":true},
			"o/off":{"model":"opus"},
			"x/other":{"model":"opus"}},
		"enrolled":{"o/moved":{"enabled":false,"reason":"`+fencePrefix+`lab"}},
		"repo_autofix":{"o/off":{"enabled":false}}}`), &st); err != nil {
		t.Fatal(err)
	}
	set, err := readSettings(map[string]string{"CRQ_SCOPE": "o", "CRQ_DISPATCH_MAX_ATTEMPTS": "9"}, &st)
	if err != nil {
		t.Fatal(err)
	}
	if o := set.Fixes["o/moved"]; o.FixModel == nil || *o.FixModel != "opus" || *o.FixAttempts != 1 || *o.FixFrom != "critical" {
		t.Fatalf("a journal of crq-v3 has it, but 2.x says how it is fixed: %+v", o)
	}
	delete(set.Transferred, "o/moved") // which would need its journal here
	set.Repos = slices.DeleteFunc(set.Repos, func(r v3.RepoSettings) bool { return r.Repo == "o/moved" })
	snap, err := Merge(nil, set, none(), at(30))
	if err != nil {
		t.Fatal(err)
	}
	after, err := snap.Restore()
	if err != nil {
		t.Fatal(err)
	}
	for repo, want := range map[string]struct {
		on    bool
		fixes v3.Fixes
	}{
		"o/any":     {true, v3.Fixes{Model: "sol", Attempts: 9, From: "minor"}},
		"o/careful": {true, v3.Fixes{Model: "opus", Effort: "high", Attempts: 2, From: "major"}},
		"o/told":    {true, v3.Fixes{Model: "sol", Attempts: 9, From: "minor"}},
		"o/same":    {true, v3.Fixes{Model: "sol", Attempts: 9, From: "minor"}},
		"o/gaps":    {true, v3.Fixes{Model: "sol", Attempts: 20, From: "critical"}},
		"o/empty":   {true, v3.Fixes{Model: "sol", Attempts: 9, From: "minor"}},
		"o/middle":  {true, v3.Fixes{Model: "sol", Attempts: 9, From: "major"}},
		"o/off":     {false, v3.Fixes{Model: "sol", Attempts: 9, From: "minor"}},
	} {
		got, _ := after.RepoSettings(repo)
		if got.Fixes != want.fixes || got.Autofix != want.on {
			t.Errorf("%s: %t %+v", repo, got.Autofix, got.Fixes)
		}
	}
	for _, want := range []string{
		"fixes in every repository use the model sol. The fixer's file has to allow that name under models, or nothing is fixed there",
		"3.0 never fixes with another model instead, so these are left out for every repository: luna",
		`the effort "max" for fixes in every repository cannot be taken over`,
		"fixes in o/careful use the model opus. The fixer's file has to allow that name under models, or nothing is fixed there",
		"2.x fixed only these severities in o/careful: critical, major, unknown. 3.0 starts a fix for a finding from major on or without a severity, and then fixes everything that is open. Change that with crq repos add --fix-from",
		"extra instructions for fixes in every repository are left out. Put them into the fixer's file, under instructions",
		"fixes in o/untold had no extra instructions. Give it an entry of its own in the fixer's file, without those of every repository",
		"extra instructions for fixes in o/told are left out. Put them into the fixer's file, under instructions",
		"fixes in o/gaps are tried at most 20 times, and not 50",
		"2.x fixed only these severities in o/gaps: critical, minor. 3.0 starts a fix for a finding from critical on or without a severity, and then fixes everything that is open. Change that with crq repos add --fix-from",
		"2.x fixed only these severities in o/middle: major. 3.0 starts a fix for a finding from major on or without a severity, and then fixes everything that is open. Change that with crq repos add --fix-from",
		"2.x also fixed pull requests from forks in o/gaps. 3.0 never does",
	} {
		if !slices.Contains(set.Notes, want) {
			t.Errorf("not said: %s", want)
		}
	}
	for _, text := range set.Notes {
		if strings.Contains(text, "o/same") || strings.Contains(text, "o/off") || strings.Contains(text, "o/empty") || strings.Contains(text, "x/other") || strings.Contains(text, "o/told use") {
			t.Errorf("said for no reason: %s", text)
		}
	}
	// Where nothing was fixed, how it would be is nobody's business.
	st.Fleet.AutofixDefault, st.RepoAutofix = new(false), nil
	if set, err = readSettings(map[string]string{"CRQ_SCOPE": "o"}, &st); err != nil || len(set.Fixes) != 0 || slices.ContainsFunc(set.Notes, func(s string) bool { return strings.Contains(s, "fixes in") }) {
		t.Fatal(set.Fixes, set.Notes, err)
	}
}
