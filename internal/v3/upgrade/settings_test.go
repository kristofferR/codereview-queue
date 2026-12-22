package upgrade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// recorded is one 2.x installation and what 2.2.0 itself made of it.
type recorded struct {
	Host    map[string]string `json:"host"`
	State   json.RawMessage   `json:"state"`
	Scope   []string          `json:"scope"`
	Answers []struct {
		Repo     string        `json:"repo"` // empty for the defaults
		Reviewed bool          `json:"reviewed"`
		ByOwner  bool          `json:"by_owner"`
		Autofix  bool          `json:"autofix"`
		Rounds   int           `json:"rounds"`
		Interval time.Duration `json:"interval"`
		Lease    time.Duration `json:"lease"`
		Bots     []struct {
			Login        string        `json:"login"`
			Trigger      string        `json:"trigger"`
			Command      string        `json:"command"`
			Required     bool          `json:"required"`
			Metered      bool          `json:"metered"`
			Once         bool          `json:"once"`
			BlockWhenOut bool          `json:"block_when_out"`
			Grace        time.Duration `json:"grace"`
		} `json:"bots"`
	} `json:"answers"`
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

// 2.x resolves who reviews from four layers. The migration has its own
// smaller copy of that, held against answers 2.x gave while it existed.
func TestSettingsMatchV2(t *testing.T) {
	data, err := os.ReadFile("testdata/v2-settings.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		t.Run(fmt.Sprint(i+1), func(t *testing.T) {
			var r recorded
			if err := json.Unmarshal(line, &r); err != nil {
				t.Fatal(err)
			}
			st, err := readV2(r.State)
			if err != nil {
				t.Fatal(err)
			}
			s, err := readSettings(r.Host, st)
			if err != nil {
				t.Fatal(err)
			}
			r.check(t, s)
		})
	}
}

func (r recorded) check(t *testing.T, s *Settings) {
	// 2.x never looks at a repository that is off, nor at one whose owner it
	// only covers in theory.
	active := func(i int) bool {
		a := r.Answers[i]
		owner, _, _ := strings.Cut(a.Repo, "/")
		return a.Repo == "" || a.Reviewed && (!a.ByOwner || contains(s.Owners, owner))
	}
	asks := map[string]bool{}
	for i, a := range r.Answers {
		for _, b := range a.Bots {
			asks[bot(b.Login)] = asks[bot(b.Login)] || active(i) && b.Trigger != "never"
		}
	}
	byBot := map[string]string{}
	for name, known := range s.Reviewers {
		byBot[bot(known.Login)] = name
	}
	for i, a := range r.Answers {
		owner, _, _ := strings.Cut(a.Repo, "/")
		at := slices.IndexFunc(s.Repos, func(now v3.RepoSettings) bool { return now.Repo == a.Repo })
		covered := contains(s.Owners, owner)
		switch {
		case a.Repo == "":
		case a.Reviewed != (at >= 0 || a.ByOwner) || a.ByOwner && slices.Contains(r.Scope, owner) != covered:
			t.Fatalf("%s: 2.x reviews it: %t, migrated %v and owners %v", a.Repo, a.Reviewed, s.Repos, s.Owners)
		case at >= 0 && s.Repos[at].Autofix != a.Autofix || at < 0 && covered && a.Reviewed && s.AutofixDefault != a.Autofix:
			t.Fatalf("%s: autofix changed", a.Repo)
		case !a.Reviewed && covered && s.Excluded[a.Repo] == "":
			t.Fatalf("%s is reviewed through its owner now", a.Repo)
		}
		if !active(i) {
			continue
		}
		want, now := map[string]v3.Selection{}, got(s, a.Repo)
		for _, b := range a.Bots {
			known := s.Reviewers[byBot[bot(b.Login)]]
			if b.Metered {
				if known.Command != b.Command || known.Slots != 1 || known.Interval != v3.Duration(a.Interval) || known.Lease != v3.Duration(a.Lease) {
					t.Fatalf("metered reviewer changed: %+v, 2.x %+v", known, b)
				}
			} else if !b.Required && b.Trigger == "never" && asks[bot(b.Login)] {
				continue // only 3.0 would ask it here, so it has to be off
			} else {
				command := b.Command
				if !asks[bot(b.Login)] {
					command = ""
				}
				// One answer serves every repository, so a bot may get more time
				// to start by itself than 2.x gave it here.
				if known.Command != command || command != "" && b.Trigger == "selfheal" && known.SelfStart != v3.Duration(max(b.Grace, time.Second)) {
					t.Fatalf("%q: 2.x asks %+v, migrated %+v", a.Repo, b, known)
				}
			}
			sel := v3.Selection{Mode: "optional", Once: b.Once}
			if b.Required {
				sel.Mode, sel.MustAnswer = "required", true
			}
			if !b.Metered && b.BlockWhenOut {
				sel.IfOut = "block"
			}
			want[byBot[bot(b.Login)]] = sel
		}
		if !maps.Equal(want, now) {
			t.Fatalf("%q: 2.x runs %+v, migrated %+v", a.Repo, want, now)
		}
		limit := s.Default.MaxReviewRounds
		for _, rule := range s.Rules {
			if rule.Scope.Repo == a.Repo && rule.MaxReviewRounds != nil {
				limit = rule.MaxReviewRounds
			}
		}
		if *limit != a.Rounds {
			t.Fatalf("%q: %d reviewed heads, migrated %d", a.Repo, a.Rounds, *limit)
		}
	}
	if err := (v3.Policy{Reviewers: s.Reviewers, Rules: append([]v3.Rule{s.Default}, s.Rules...)}).Validate(); err != nil {
		t.Fatal(err)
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
