package upgrade

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/engine"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// asked are the bots 2.x sends a command to anywhere it still reviews.
func asked(service *crq.Service, st crq.State, owners []string) map[string]bool {
	out := map[string]bool{}
	for _, repo := range append(slices.Collect(maps.Keys(st.Repos)), "") {
		view := service.EnrollmentIn(st, repo)
		if owner, _, _ := strings.Cut(repo, "/"); repo != "" && (!view.Enabled || view.Source == "scope" && !contains(owners, owner)) {
			continue
		}
		for _, r := range service.ConfigIn(st, repo).Reviewers {
			if r.Trigger != engine.TriggerNever {
				out[bot(r.Login)] = true
			}
		}
	}
	return out
}

// want is what 2.x itself resolves for a repository, in native terms. An
// optional bot is left out where only the native journal would ask it.
func want(cfg crq.Config, s *Settings, asked map[string]bool) map[string]v3.Selection {
	out := map[string]v3.Selection{}
	has := func(list []string, login string) bool {
		return slices.ContainsFunc(list, func(v string) bool { return bot(v) == bot(login) })
	}
	for _, r := range cfg.Reviewers {
		if !r.Required && !r.Metered() && r.Trigger == engine.TriggerNever && asked[bot(r.Login)] {
			continue
		}
		sel := v3.Selection{Mode: "optional", Once: has(cfg.OnceBots, r.Login)}
		if r.Required {
			sel.Mode, sel.MustAnswer = "required", true
		}
		if !r.Metered() && has(cfg.BlockWhenOut, r.Login) {
			sel.IfOut = "block"
		}
		for name, known := range s.Reviewers {
			if bot(known.Login) == bot(r.Login) {
				out[name] = sel
			}
		}
	}
	return out
}

// got is what the migrated rules select for repo.
func got(s *Settings, repo string) map[string]v3.Selection {
	out := maps.Clone(s.Default.Reviewers)
	for _, rule := range s.Rules {
		if rule.Scope.Repo == repo {
			maps.Copy(out, rule.Reviewers)
		}
	}
	maps.DeleteFunc(out, func(_ string, sel v3.Selection) bool { return sel.Mode == "off" })
	return out
}

func compare(t *testing.T, host map[string]string, state []byte, repos []string) *Settings {
	t.Helper()
	st, err := readV2(state)
	if err != nil {
		t.Fatal(err)
	}
	s, err := readSettings(host, st)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := crq.BuildConfig(host)
	if err != nil {
		t.Fatal(err)
	}
	var old crq.State
	if err := json.Unmarshal(state, &old); err != nil {
		t.Fatal(err)
	}
	service := crq.NewService(cfg, nil, nil, nil)
	asks := asked(service, old, s.Owners)
	for _, repo := range append([]string{""}, repos...) {
		resolved := service.ConfigIn(old, repo)
		if repo != "" {
			// Whether it is reviewed at all comes first.
			view := service.EnrollmentIn(old, repo)
			owner, _, _ := strings.Cut(repo, "/")
			var now *v3.RepoSettings
			for _, r := range s.Repos {
				if r.Repo == repo {
					now = &r
				}
			}
			if byOwner := view.Enabled && view.Source == "scope"; view.Enabled != (now != nil || byOwner) || byOwner && slices.Contains(cfg.Scope, owner) != contains(s.Owners, owner) {
				t.Fatalf("%s: 2.x reviews it: %t (%s), migrated: %+v and owners %v", repo, view.Enabled, view.Source, now, s.Owners)
			}
			if autofix := old.AutofixEnabled(repo); now != nil && now.Autofix != autofix || now == nil && contains(s.Owners, owner) && view.Enabled && s.AutofixDefault != autofix {
				t.Fatalf("%s: autofix changed", repo)
			}
			if !view.Enabled && contains(s.Owners, owner) && s.Excluded[repo] == "" {
				t.Fatalf("%s is reviewed through its owner now", repo)
			}
			if !view.Enabled || view.Source == "scope" && !contains(s.Owners, owner) {
				continue // 2.x never looks there
			}
		}
		if w, g := want(resolved, s, asks), got(s, repo); !maps.Equal(w, g) {
			t.Fatalf("%q: 2.x runs %+v, migrated %+v\nhost %v\nstate %s", repo, w, g, host, state)
		}
		limit := s.Default.MaxReviewRounds
		for _, rule := range s.Rules {
			if rule.Scope.Repo == repo && rule.MaxReviewRounds != nil {
				limit = rule.MaxReviewRounds
			}
		}
		if *limit != resolved.MaxReviewRounds {
			t.Fatalf("%q: %d reviewed heads, migrated %d", repo, resolved.MaxReviewRounds, *limit)
		}
		if primary, on := resolved.Primary(); on {
			for _, r := range s.Reviewers {
				if bot(r.Login) == bot(primary.Login) && (r.Command != primary.Command || r.Slots != 1 ||
					r.Interval != v3.Duration(resolved.MinInterval) || r.Lease != v3.Duration(resolved.InflightTimeout)) {
					t.Fatalf("metered reviewer changed: %+v, 2.x %+v", r, primary)
				}
			}
		}
		for _, r := range resolved.Reviewers {
			for name, now := range s.Reviewers {
				if r.Metered() || bot(now.Login) != bot(r.Login) {
					continue
				}
				if _, here := got(s, repo)[name]; !here {
					continue
				}
				// One answer has to serve every repository, so a bot may get
				// more time to start by itself than 2.x gave it here.
				command := r.Command
				if !asks[bot(r.Login)] {
					command = ""
				}
				if now.Command != command || command != "" && r.Trigger == engine.TriggerSelfHeal && now.SelfStart != max(v3.Duration(r.SelfHealGrace), v3.Duration(time.Second)) {
					t.Fatalf("%q: 2.x asks %s with %q (%s), migrated %+v", repo, name, r.Command, r.Trigger, now)
				}
			}
		}
	}
	policy := v3.Policy{Reviewers: s.Reviewers, Rules: append([]v3.Rule{s.Default}, s.Rules...)}
	if err := policy.Validate(); err != nil {
		t.Fatal(err)
	}
	return s
}

// 2.x resolves who reviews from four layers. The migration has its own
// smaller copy of that, so hold it against the original.
func TestSettingsMatchV2(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 0))
	pick := func(from ...string) []string {
		out := []string{}
		for _, v := range from {
			if rng.IntN(2) == 0 {
				out = append(out, v)
			}
		}
		return out
	}
	maybe := func(host map[string]string, key string, values ...string) {
		if rng.IntN(3) == 0 {
			host[key] = values[rng.IntN(len(values))]
		}
	}
	co := []string{"chatgpt-codex-connector[bot]", "cursor[bot]", "macroscopeapp[bot]", "greptile-apps[bot]"}
	repos := []string{"o/a", "o/b", "o/c", "p/d"}
	override := func() map[string]any {
		ov := map[string]any{"cobots": pick(co...), "set_cobots": rng.IntN(2) == 0,
			"required": pick(append([]string{"coderabbitai[bot]", "acme-review[bot]"}, co...)...), "set_required": rng.IntN(2) == 0,
			"once": pick(co...), "set_once": rng.IntN(3) == 0, "block_when_out": pick(co...), "primary_off": rng.IntN(3) == 0}
		return ov
	}
	for i := range 3000 {
		host := map[string]string{"CRQ_REPO": "o/state"}
		maybe(host, "CRQ_BOT", "coderabbitai[bot]", "greptile-apps[bot]")
		maybe(host, "CRQ_COBOT_GREPTILE_TRIGGER", "selfheal", "always")
		maybe(host, "CRQ_COBOT_MACROSCOPE_GRACE", "0s", "3m")
		maybe(host, "CRQ_COBOTS", "", "codex", "codex,bugbot", "greptile")
		maybe(host, "CRQ_REQUIRED_BOTS", "coderabbitai[bot]", "coderabbitai[bot],chatgpt-codex-connector[bot]", "acme-review[bot]")
		maybe(host, "CRQ_COBOT_CODEX_REQUIRED", "true", "false")
		maybe(host, "CRQ_COBOT_BUGBOT_TRIGGER", "never", "always", "selfheal")
		maybe(host, "CRQ_COBOT_CODEX_CMD", "@codex please review", "")
		maybe(host, "CRQ_CODEX_CMD", "@codex legacy")
		maybe(host, "CRQ_REVIEW_ONCE", "", "greptile,codex", "cursor[bot]")
		maybe(host, "CRQ_MIN_INTERVAL", "2m", "0s")
		maybe(host, "CRQ_MAX_REVIEW_ROUNDS", "4", "0")
		maybe(host, "CRQ_REPOS", "o/a,o/b", "O/A,p/d")
		maybe(host, "CRQ_EXCLUDE", "o/a", "o/c,p/d")
		fleet := override()
		delete(fleet, "primary_off")
		delete(fleet, "once")
		delete(fleet, "set_once")
		delete(fleet, "block_when_out")
		if rng.IntN(2) == 0 {
			fleet["env"] = map[string]string{"CRQ_REVIEW_ONCE": "codex", "CRQ_MIN_INTERVAL": "45s"}
		}
		if rng.IntN(3) == 0 {
			fleet["min_interval"] = "3m0s"
		}
		if rng.IntN(3) == 0 {
			fleet["autofix_default"] = rng.IntN(2) == 0
		}
		state := map[string]any{"v": 7, "rev": i, "rounds": map[string]any{}, "account": map[string]any{}, "fleet": fleet}
		own, enrolled, solver, autofix, missing := map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}, map[string]any{}
		for _, repo := range repos {
			if rng.IntN(2) == 0 {
				own[repo] = override()
			}
			if rng.IntN(3) == 0 {
				enrolled[repo] = map[string]any{"enabled": rng.IntN(2) == 0}
			}
			if rng.IntN(4) == 0 {
				solver[repo] = map[string]any{"max_review_rounds": rng.IntN(12)}
			}
			if rng.IntN(4) == 0 {
				autofix[repo] = map[string]any{"enabled": rng.IntN(2) == 0}
			}
			if rng.IntN(8) == 0 {
				missing[repo] = map[string]any{}
			}
		}
		state["missing_repos"] = missing
		state["repos"], state["enrolled"], state["repo_solver"], state["repo_autofix"] = own, enrolled, solver, autofix
		data, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprint(i), func(t *testing.T) { compare(t, host, data, repos) })
		if t.Failed() {
			return
		}
	}
}

// selecting plans a journal whose own rule selects one reviewer.
func selecting(t *testing.T, s *Settings, name, mode string) *Plan {
	t.Helper()
	plan := new(Plan)
	plan.reviewers(&v3.Snapshot{Policy: v3.Policy{Reviewers: s.Reviewers, Rules: []v3.Rule{{ID: "journal", Reviewers: map[string]v3.Selection{name: {Mode: mode}}}}}}, s)
	return plan
}

func TestSettingsStopWhatCannotBeAsked(t *testing.T) {
	read := func(host map[string]string, fleet object) *Settings {
		data, err := json.Marshal(object{"v": 7, "rev": 1, "rounds": object{}, "fleet": fleet})
		if err != nil {
			t.Fatal(err)
		}
		st, err := readV2(data)
		if err != nil {
			t.Fatal(err)
		}
		s, err := readSettings(host, st)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := read(map[string]string{"CRQ_REPO": "o/state", "CRQ_REVIEW_CMD": "@coderabbitai look at this"}, nil)
	if plan := selecting(t, s, "coderabbit", "required"); len(plan.Blockers) != 1 || !strings.Contains(plan.Blockers[0], "look at this") {
		t.Errorf("a command 3.0 cannot send: %v", plan.Blockers)
	}
	if plan := selecting(t, s, "coderabbit", "off"); len(plan.Blockers) != 0 {
		t.Errorf("nobody sends it: %v", plan.Blockers)
	}
	// 2.x left its requests on the pull request unless it was told otherwise,
	// here or for every machine.
	for tidy, s := range map[string]*Settings{"": s, "0": read(map[string]string{"CRQ_TIDY": "0"}, nil), "1": read(map[string]string{"CRQ_TIDY": "1"}, nil),
		"1 for all": read(map[string]string{"CRQ_TIDY": "0"}, object{"env": object{"CRQ_TIDY": "1"}})} {
		if s.KeepRequests == strings.HasPrefix(tidy, "1") {
			t.Errorf("CRQ_TIDY=%s: keep requests %t", tidy, s.KeepRequests)
		}
	}
	if s = read(map[string]string{"CRQ_REPO": "o/state"}, nil); len(selecting(t, s, "coderabbit", "required").Blockers) != 0 || s.Primary != "coderabbit" {
		t.Errorf("2.x defaults: primary %s, %v", s.Primary, s.Blockers)
	}
	// Codex is asked in one repository. Elsewhere it is optional, and 2.x
	// leaves it alone there. A repository that is off has no say.
	st, err := readV2([]byte(`{"v":7,"rounds":{},"repos":{"o/a":{"set_required":true,"required":["chatgpt-codex-connector[bot]"]},"o/off":{"set_required":true,"required":["cursor[bot]","codex[bot]"]}},
		"enrolled":{"o/a":{"enabled":true},"o/off":{"enabled":false},"o/moved":{"enabled":false,"reason":"crq-v3:v3-m"}}}`))
	if err == nil {
		s, err = readSettings(map[string]string{"CRQ_REPO": "o/state", "CRQ_COBOTS": "codex,bugbot"}, st)
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Notes) != 1 || !strings.Contains(s.Notes[0], "codex is now off in repositories without") || s.Reviewers["bugbot"].SelfStart != v3.Duration(10*time.Minute) {
		t.Errorf("notes %v, bugbot %+v", s.Notes, s.Reviewers["bugbot"])
	}
	if plan := selecting(t, s, "codex", "optional"); len(plan.Blockers) != 1 || !strings.Contains(plan.Blockers[0], "rule journal has codex as optional") {
		t.Errorf("a journal's own rule: %v", plan.Blockers)
	}
	// What the fleet agreed on wins over this machine.
	if s = read(map[string]string{"CRQ_REPO": "o/state"}, object{"env": object{"CRQ_BOT": "cursor[bot]"}}); s.Primary != "bugbot" {
		t.Errorf("metered reviewer %s", s.Primary)
	}
}
