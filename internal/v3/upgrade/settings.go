package upgrade

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

// Settings are a 2.x installation's choices in a native journal's terms.
type Settings struct {
	Repos     []v3.RepoSettings
	Reviewers map[string]v3.Reviewer
	// Default applies to every repository without a rule of its own,
	// including ones added later.
	Default v3.Rule
	Rules   []v3.Rule
	Filters v3.Filters
	// Transferred maps a repository to the journal that took it over from 2.x.
	Transferred map[string]string
	// Owners are accounts whose repositories were all reviewed without being
	// listed. The caller has to look them up.
	Owners []string
	Notes  []string
}

// bot is a login without case or the "[bot]" suffix, as 2.x compared them.
func bot(login string) string {
	return dialect.NormalizeBotName(strings.ToLower(strings.TrimSpace(login)))
}

type env map[string]string

func (e env) or(key, fallback string) string {
	return cmp.Or(strings.TrimSpace(e[key]), fallback)
}

func (e env) list(key, fallback string) []string {
	return split(e.or(key, fallback))
}

func (e env) set(key, fallback string) string {
	if v, ok := e[key]; ok {
		return strings.TrimSpace(v)
	}
	return fallback
}

func split(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// choice is who reviews at one scope. Keys are bot names.
type choice struct {
	primary    string
	primaryOff bool
	enabled    []string // co-reviewers only
	required   []string
	once       []string
	block      []string
}

func contains(list []string, name string) bool { return slices.Contains(list, name) }

func names(logins []string) []string {
	out := []string{}
	for _, login := range logins {
		if name := bot(login); name != "" && !contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// coReviewer resolves the short names 2.x accepted, such as "codex".
func coReviewer(name string) (string, bool) {
	co, ok := dialect.CoReviewerByName(strings.TrimSpace(name))
	return bot(co.Login), ok
}

func hostChoice(e env) (choice, error) {
	c := choice{primary: bot(e.or("CRQ_BOT", dialect.CodeRabbitLogin))}
	c.required = names(e.list("CRQ_REQUIRED_BOTS", e.or("CRQ_BOT", dialect.CodeRabbitLogin)))
	if raw, ok := e["CRQ_COBOTS"]; ok {
		for _, item := range split(raw) {
			name, known := coReviewer(item)
			if !known {
				return c, fmt.Errorf("CRQ_COBOTS names an unknown reviewer %q", item)
			}
			c.enabled = append(c.enabled, name)
		}
	}
	raw, onceSet := e["CRQ_REVIEW_ONCE"]
	for _, item := range split(raw) {
		name, known := coReviewer(item)
		if !known {
			name = bot(item)
		}
		c.once = append(c.once, name)
	}
	_, listed := e["CRQ_COBOTS"]
	for _, co := range dialect.KnownCoReviewers() {
		name := bot(co.Login)
		if on, _ := strconv.ParseBool(e.or("CRQ_COBOT_"+strings.ToUpper(co.Name)+"_REQUIRED", "false")); on && !contains(c.required, name) {
			c.required = append(c.required, name)
		}
		if (!listed || contains(c.required, name)) && !contains(c.enabled, name) {
			c.enabled = append(c.enabled, name)
		}
		if !onceSet && co.DefaultOnce {
			c.once = append(c.once, name)
		}
	}
	return c, nil
}

// with applies one recorded override. 2.x read the fleet's defaults and a
// repository's own record by the same rules.
func (c choice) with(ov v2Reviewers) choice {
	if ov.SetOnce {
		c.once = names(ov.Once)
	}
	c.block = names(ov.BlockWhenOut)
	if !ov.SetCoBots && !ov.SetRequired && !ov.PrimaryOff {
		return c
	}
	c.primaryOff = ov.PrimaryOff
	if ov.SetRequired {
		c.required = names(ov.Required)
	}
	if ov.PrimaryOff {
		c.required = slices.DeleteFunc(slices.Clone(c.required), func(name string) bool { return name == c.primary })
	}
	c.enabled = slices.Clone(c.enabled)
	if ov.SetCoBots {
		c.enabled = names(ov.CoBots)
	}
	for _, name := range c.required {
		if _, known := coReviewer(name); known && !contains(c.enabled, name) {
			c.enabled = append(c.enabled, name) // a gate always runs
		}
	}
	return c
}

// selections translates c. Every reviewer in the catalog that c leaves out
// is absent, except where off says it has to be named.
func (c choice) selections(byBot map[string]string) map[string]v3.Selection {
	out := map[string]v3.Selection{}
	add := func(name string) {
		sel := v3.Selection{Mode: "optional", Once: contains(c.once, name)}
		if contains(c.required, name) {
			sel.Mode, sel.MustAnswer = "required", true
		}
		if name != c.primary && contains(c.block, name) {
			sel.IfOut = "block"
		}
		out[byBot[name]] = sel
	}
	if !c.primaryOff {
		add(c.primary)
	}
	for _, name := range append(slices.Clone(c.enabled), c.required...) {
		if name != c.primary {
			add(name)
		}
	}
	return out
}

// customName makes a reviewer name from a login 2.x gated on without
// knowing anything else about it.
func customName(name string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, name), "-._")
}

// readSettings resolves what the 2.x installation actually did. host is its
// environment file with the process environment applied. A shared setting in
// the state wins over it, as it did in 2.x.
func readSettings(host map[string]string, st *v2State) (*Settings, error) {
	e := env(maps.Clone(host))
	if e == nil {
		e = env{}
	}
	for key, value := range st.Fleet.Env {
		if key != "CRQ_REPO" { // each host names its own state repository
			e[key] = value
		}
	}
	out := &Settings{Reviewers: catalog.Reviewers()}
	note := func(format string, args ...any) { out.Notes = append(out.Notes, fmt.Sprintf(format, args...)) }

	base, err := hostChoice(e)
	if err != nil {
		return nil, err
	}
	fleet := base.with(st.Fleet.v2Reviewers)
	choices := map[string]choice{}
	for _, repo := range slices.Sorted(maps.Keys(st.Repos)) {
		choices[repo] = fleet.with(st.Repos[repo])
	}

	byBot := map[string]string{}
	for name, r := range out.Reviewers {
		byBot[bot(r.Login)] = name
	}
	used := []choice{fleet}
	for _, repo := range slices.Sorted(maps.Keys(choices)) {
		used = append(used, choices[repo])
	}
	for _, c := range used {
		for _, name := range append([]string{c.primary}, c.required...) {
			if byBot[name] != "" {
				continue
			}
			id := customName(name)
			if _, taken := out.Reviewers[id]; taken || id == "" {
				return nil, fmt.Errorf("cannot name the custom reviewer %q", name)
			}
			byBot[name], out.Reviewers[id] = id, v3.Reviewer{Login: name + "[bot]", Cleanup: "keep"}
		}
	}
	if err := out.commands(e, st, byBot, used, note); err != nil {
		return nil, err
	}

	// 2.x waited for a required reviewer without a time limit.
	forever := v3.Duration(0)
	rounds := func(repo string) *int {
		limit := 10
		if n, err := strconv.Atoi(e.or("CRQ_MAX_REVIEW_ROUNDS", "10")); err == nil && n >= 0 && n <= 20 {
			limit = n
		}
		if n := st.Fleet.Solver.MaxReviewRounds; n != nil {
			limit = *n
		}
		if n := st.RepoSolver[repo].MaxReviewRounds; n != nil {
			limit = *n
		}
		return &limit
	}
	out.Default = v3.Rule{ID: "default", Reviewers: fleet.selections(byBot), Deadline: &forever, MaxReviewRounds: rounds("")}
	if err := out.repositories(e, st, note); err != nil {
		return nil, err
	}
	// A repository reviewed through its owner has rules before it is listed.
	ruled := map[string]bool{}
	for _, r := range out.Repos {
		ruled[r.Repo] = true
	}
	for _, repo := range slices.Concat(slices.Collect(maps.Keys(st.Repos)), slices.Collect(maps.Keys(st.RepoSolver))) {
		owner, _, _ := strings.Cut(repo, "/")
		if _, decided := st.Enrolled[repo]; !decided && contains(out.Owners, owner) {
			ruled[repo] = true
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(ruled)) {
		rule := v3.Rule{ID: repoRuleID(repo), Scope: v3.Scope{Repo: repo}}
		if c, own := choices[repo]; own {
			rule.Reviewers = c.selections(byBot)
			for name := range out.Default.Reviewers {
				if _, on := rule.Reviewers[name]; !on {
					rule.Reviewers[name] = v3.Selection{Mode: "off"}
				}
			}
			if maps.Equal(rule.Reviewers, out.Default.Reviewers) {
				rule.Reviewers = nil
			}
		}
		if n := rounds(repo); *n != *out.Default.MaxReviewRounds {
			rule.MaxReviewRounds = n
		}
		if rule.Reviewers != nil || rule.MaxReviewRounds != nil {
			out.Rules = append(out.Rules, rule)
		}
	}

	authors := split(e.set("CRQ_AUTOREVIEW_SKIP_AUTHORS", "dependabot[bot]"))
	if sv := st.Fleet.Solver; sv.SetSkipAuthors {
		note("authors skipped only by automatic fixing are not carried over: %s", strings.Join(sv.SkipAuthors, ", "))
	}
	out.Filters = v3.Filters{SkipAuthors: lower(authors), SkipLabels: lower(split(e["CRQ_AUTOREVIEW_SKIP_LABELS"])),
		SkipMarker: e.set("CRQ_AUTOREVIEW_SKIP_MARKER", "<!-- crq:skip-autoreview -->")}
	if on, _ := strconv.ParseBool(e.or("CRQ_AUTOREVIEW_DRAFTS", "false")); on {
		note("drafts are no longer reviewed, mark a pull request ready first")
	}
	return out, nil
}

func lower(list []string) []string {
	var out []string
	for _, v := range list {
		if v = strings.ToLower(v); !contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func repoRuleID(repo string) string { return "repo-" + strings.ReplaceAll(repo, "/", ".") }

// commands carries over how each reviewer is asked. 2.x chose that per
// repository from whether the reviewer was required, 3.0 has one answer.
func (s *Settings) commands(e env, st *v2State, byBot map[string]string, used []choice, note func(string, ...any)) error {
	duration := func(key, value string, fallback time.Duration) (v3.Duration, error) {
		if value == "" {
			return v3.Duration(fallback), nil
		}
		d, err := time.ParseDuration(value)
		if err != nil {
			if n, numErr := strconv.Atoi(value); numErr == nil {
				d, err = time.Duration(n)*time.Second, nil
			}
		}
		if err != nil || d < 0 {
			return 0, fmt.Errorf("invalid %s %q", key, value)
		}
		return v3.Duration(d), nil
	}
	primary := s.Reviewers[byBot[used[0].primary]]
	var err error
	if primary.Interval, err = duration("CRQ_MIN_INTERVAL", cmp.Or(strings.TrimSpace(st.Fleet.MinInterval), e.or("CRQ_MIN_INTERVAL", "")), 90*time.Second); err != nil {
		return err
	}
	if primary.Lease, err = duration("CRQ_INFLIGHT_TIMEOUT", e.or("CRQ_INFLIGHT_TIMEOUT", ""), 15*time.Minute); err != nil {
		return err
	}
	primary.Slots, primary.Command = 1, e.or("CRQ_REVIEW_CMD", "@coderabbitai review")
	s.Reviewers[byBot[used[0].primary]] = primary

	for _, co := range dialect.KnownCoReviewers() {
		login := bot(co.Login)
		if login == used[0].primary {
			continue
		}
		name, key := byBot[login], "CRQ_COBOT_"+strings.ToUpper(co.Name)
		r := s.Reviewers[name]
		r.Command = e.set(key+"_CMD", strings.TrimSpace(co.Command))
		if _, own := e[key+"_CMD"]; !own && co.LegacyCommandEnv != "" {
			r.Command = e.set(co.LegacyCommandEnv, r.Command)
		}
		trigger := strings.ToLower(e.or(key+"_TRIGGER", ""))
		explicit := trigger == "never" || trigger == "selfheal" || trigger == "always"
		modes := map[string]bool{}
		for _, c := range used {
			switch {
			case !contains(c.enabled, login):
			case explicit:
				modes[trigger] = true
			case contains(c.required, login) && co.RequiredTrigger != "":
				modes[co.RequiredTrigger] = true
			default:
				modes[cmp.Or(co.DefaultTrigger, "selfheal")] = true
			}
		}
		switch {
		case len(modes) == 0 && !explicit || modes["always"]:
			if modes["never"] || modes["selfheal"] {
				note("%s is now asked the same way everywhere. 2.x left it alone in repositories where it is optional", name)
			}
		case modes["selfheal"] || trigger == "selfheal":
			if r.SelfStart, err = duration(key+"_GRACE", e.or(key+"_GRACE", ""), 10*time.Minute); err != nil {
				return err
			}
		default:
			r.Command = "" // it reviews by itself, or not at all
		}
		s.Reviewers[name] = r
	}
	return nil
}

// fencePrefix marks an enrollment that a v3 journal switched off when it took
// the repository over. The rest is that journal's ID.
const fencePrefix = "crq-v3:"

func (s *Settings) repositories(e env, st *v2State, note func(string, ...any)) error {
	listed := map[string]bool{}
	s.Transferred = map[string]string{}
	for _, repo := range split(strings.ToLower(e["CRQ_REPOS"])) {
		listed[repo] = true
	}
	if len(listed) == 0 {
		gate, _, _ := strings.Cut(strings.ToLower(e.or("CRQ_REPO", "")), "/")
		s.Owners = lower(e.list("CRQ_SCOPE", gate))
	}
	for repo, enrolled := range st.Enrolled {
		id, transferred := strings.CutPrefix(enrolled.Reason, fencePrefix)
		if transferred = transferred && !enrolled.Enabled; transferred {
			s.Transferred[repo] = id
		}
		listed[repo] = enrolled.Enabled || transferred
	}
	excluded := split(strings.ToLower(e["CRQ_EXCLUDE"]))
	excluded = append(excluded, strings.ToLower(e.or("CRQ_REPO", "")))
	for old, current := range st.Aliases {
		if contains(excluded, old) {
			excluded = append(excluded, current)
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(listed)) {
		if _, missing := st.Missing[repo]; missing {
			note("%s was not found on GitHub and is left out", repo)
			continue
		}
		if !listed[repo] || contains(excluded, repo) {
			continue
		}
		if current := st.Aliases[repo]; current != "" {
			return fmt.Errorf("%s was renamed to %s, update CRQ_REPOS first", repo, current)
		}
		if !v3.ValidRepo(repo) {
			return fmt.Errorf("%q is not a repository name", repo)
		}
		s.Repos = append(s.Repos, v3.RepoSettings{Repo: repo, Autofix: st.autofix(repo)})
	}
	return nil
}

func (st *v2State) autofix(repo string) bool {
	if own, ok := st.RepoAutofix[repo]; ok {
		return own.Enabled
	}
	return st.Fleet.AutofixDefault == nil || *st.Fleet.AutofixDefault
}
