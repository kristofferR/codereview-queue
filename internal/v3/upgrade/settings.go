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
	Primary   string // the metered reviewer
	Repos     []v3.RepoSettings
	Reviewers map[string]v3.Reviewer
	// Default applies to every repository without a rule of its own,
	// including ones added later.
	Default v3.Rule
	Rules   []v3.Rule
	Filters v3.Filters
	// AutofixDefault holds where a repository has no switch of its own.
	AutofixDefault bool
	// WriterAutofix are the repositories a crq-v3 writer was started with
	// --allow-autofix for. It fixes nowhere else, whatever 2.x's switch says.
	WriterAutofix []string
	// KeepRequests is set unless 2.x deleted its own answered requests.
	KeepRequests bool
	// OwnAutofix is what the repositories with their own switch for unattended
	// fixing set it to. The others followed AutofixDefault.
	OwnAutofix map[string]bool
	// Fixes are how they are made, for Everywhere and for the repositories that
	// differ from that.
	Fixes map[string]v3.Options
	// Transferred maps a repository to the journal that took it over from 2.x.
	Transferred map[string]string
	// Owners are accounts whose repositories are all reviewed without being
	// listed, except the ones in Excluded.
	Owners   []string
	Excluded map[string]string // repository to reason
	Renames  map[string]string // old name to current, for checkouts that keep the old one
	// Quiet are reviewers 2.x never asked where they were optional, although
	// it asks them elsewhere.
	Quiet    []string
	Blockers []string
	Notes    []string
}

// scope reports whether 2.x itself still reviews repo, and which journal took
// it over if one did.
func (s *Settings) scope(repo string) (reviewed bool, journal string) {
	owner, _, _ := strings.Cut(repo, "/")
	journal = s.Transferred[repo]
	_, excluded := s.Excluded[repo]
	return journal == "" && !excluded && (contains(s.Owners, owner) || slices.ContainsFunc(s.Repos, func(r v3.RepoSettings) bool { return r.Repo == repo })), journal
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
	out := &Settings{Reviewers: catalog.Reviewers(), AutofixDefault: st.autofix(""), KeepRequests: e.or("CRQ_TIDY", "0") != "1", OwnAutofix: map[string]bool{}}
	note := func(format string, args ...any) { out.Notes = append(out.Notes, fmt.Sprintf(format, args...)) }

	base, err := hostChoice(e)
	if err != nil {
		return nil, err
	}
	fleet := base.with(st.Fleet.v2Reviewers)
	choices := map[string]choice{"": fleet}
	for repo, ov := range st.Repos {
		choices[repo] = fleet.with(ov)
	}
	if err := out.repositories(e, st, note); err != nil {
		return nil, err
	}
	out.fixOptions(e, st, note)
	asked := usage{}
	for repo, c := range choices {
		if reviewed, journal := out.scope(repo); reviewed || journal != "" || repo == "" {
			asked.note(e, c)
		} else {
			delete(choices, repo)
		}
	}
	// An optional bot that 2.x never asks would be asked if it has a command.
	for _, repo := range slices.Sorted(maps.Keys(choices)) {
		c := choices[repo]
		c.enabled = slices.DeleteFunc(slices.Clone(c.enabled), func(name string) bool {
			co, _ := dialect.CoReviewerByName(name)
			if name == c.primary || contains(c.required, name) || !asked[name].asked || e.trigger(co, false) != "never" {
				return false
			}
			if reviewed, _ := out.scope(repo); reviewed || repo == "" {
				note("%s is now off in %s. 2.x never asked it where it was optional", co.Name, cmp.Or(repo, "repositories without a choice of their own"))
			}
			return true
		})
		choices[repo] = c
	}
	fleet = choices[""]
	delete(choices, "")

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
			if id := byBot[name]; id != "" {
				if _, asked := coReviewer(name); !asked && name != c.primary {
					r := out.Reviewers[id] // 2.x only waited for it
					r.Command, r.Slots, r.Interval = "", 0, 0
					out.Reviewers[id] = r
				}
				continue
			}
			id := customName(name)
			if _, taken := out.Reviewers[id]; taken || id == "" {
				return nil, fmt.Errorf("cannot name the custom reviewer %q", name)
			}
			byBot[name], out.Reviewers[id] = id, v3.Reviewer{Login: name + "[bot]", Cleanup: "keep"}
		}
	}
	out.Primary = byBot[fleet.primary]
	if err := out.commands(e, st, byBot, fleet.primary, asked, note); err != nil {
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
	// A repository reviewed through its owner has rules before it is listed.
	ruled := map[string]bool{}
	for _, r := range out.Repos {
		ruled[r.Repo] = true
	}
	for _, repo := range slices.Concat(slices.Collect(maps.Keys(choices)), slices.Collect(maps.Keys(st.RepoSolver))) {
		if reviewed, _ := out.scope(repo); reviewed {
			ruled[repo] = true
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(ruled)) {
		rule := v3.Rule{ID: v3.ReviewersRuleID(repo), Scope: v3.Scope{Repo: repo}}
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

	out.campaigns(st)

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

// command is what asks co for a review, if anything does.
func (e env) command(co dialect.CoReviewer) string {
	key := "CRQ_COBOT_" + strings.ToUpper(co.Name) + "_CMD"
	command := e.set(key, strings.TrimSpace(co.Command))
	if _, own := e[key]; !own && co.LegacyCommandEnv != "" {
		command = e.set(co.LegacyCommandEnv, command)
	}
	return command
}

// trigger is when 2.x asked co: always, never, or as "selfheal" once the bot
// had been given time to start by itself.
func (e env) trigger(co dialect.CoReviewer, required bool) string {
	switch mode := strings.ToLower(e.or("CRQ_COBOT_"+strings.ToUpper(co.Name)+"_TRIGGER", "")); {
	case e.command(co) == "":
		return "never"
	case mode == "never" || mode == "selfheal" || mode == "always":
		return mode
	case required && co.RequiredTrigger != "":
		return co.RequiredTrigger
	}
	return cmp.Or(co.DefaultTrigger, "selfheal")
}

// usage collects how 2.x asked each bot, over everything it reviews. A native
// journal has one answer per reviewer.
type usage map[string]struct{ asked, selfStart, always, required bool }

func (u usage) note(e env, c choice) {
	for _, name := range c.enabled {
		co, _ := dialect.CoReviewerByName(name)
		required := contains(c.required, name)
		mode, seen := e.trigger(co, required), u[name]
		seen.asked = seen.asked || mode != "never"
		seen.always = seen.always || mode == "always"
		seen.selfStart = seen.selfStart || mode == "selfheal"
		seen.required = seen.required || mode == "selfheal" && required
		u[name] = seen
	}
}

// commands carries over how each reviewer is asked and paced.
func (s *Settings) commands(e env, st *v2State, byBot map[string]string, primary string, used usage, note func(string, ...any)) error {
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
	metered := s.Reviewers[byBot[primary]]
	var err error
	if metered.Interval, err = duration("CRQ_MIN_INTERVAL", cmp.Or(strings.TrimSpace(st.Fleet.MinInterval), e.or("CRQ_MIN_INTERVAL", "")), 90*time.Second); err != nil {
		return err
	}
	if metered.Lease, err = duration("CRQ_INFLIGHT_TIMEOUT", e.or("CRQ_INFLIGHT_TIMEOUT", ""), 15*time.Minute); err != nil {
		return err
	}
	metered.Slots, metered.Command = 1, e.or("CRQ_REVIEW_CMD", "@coderabbitai review")
	s.Reviewers[byBot[primary]] = metered

	for _, co := range dialect.KnownCoReviewers() {
		login := bot(co.Login)
		if login == primary {
			continue
		}
		name, key, seen := byBot[login], "CRQ_COBOT_"+strings.ToUpper(co.Name), used[login]
		r := s.Reviewers[name]
		r.Command = e.command(co)
		if _, inUse := used[login]; inUse && !seen.asked {
			r.Command = "" // only its own reviews count
		}
		if e.trigger(co, false) == "never" && r.Command != "" {
			s.Quiet = append(s.Quiet, name)
		}
		if seen.selfStart {
			if r.SelfStart, err = duration(key+"_GRACE", e.or(key+"_GRACE", ""), 10*time.Minute); err != nil {
				return err
			}
			// Zero would mean that it never starts by itself.
			r.SelfStart = max(r.SelfStart, v3.Duration(time.Second))
			if seen.always {
				note("%s now gets %s to start by itself everywhere before it is asked. 2.x gave it that only where it was optional", name, time.Duration(r.SelfStart))
			}
			if seen.required {
				note("%s is required and will also be asked on pull requests it has not started on within %s. 2.x kept waiting for it there", name, time.Duration(r.SelfStart))
			}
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
	s.Transferred, s.Excluded = map[string]string{}, map[string]string{}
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
	if len(s.Owners) > 0 {
		// Repositories nobody listed, but that have a switch of their own.
		for repo := range st.RepoAutofix {
			owner, _, _ := strings.Cut(repo, "/")
			if _, decided := listed[repo]; !decided && contains(s.Owners, owner) {
				listed[repo] = true
			}
		}
		for repo := range st.Missing {
			if owner, _, _ := strings.Cut(repo, "/"); contains(s.Owners, owner) {
				listed[repo] = true
			}
		}
	}
	s.Renames = map[string]string{}
	for old, current := range st.Aliases {
		if _, reused := listed[old]; !reused && v3.ValidRepo(old) && v3.ValidRepo(current) && old != current {
			s.Renames[old] = current
		}
	}
	excluded := split(strings.ToLower(e["CRQ_EXCLUDE"]))
	excluded = append(excluded, strings.ToLower(e.or("CRQ_REPO", "")))
	for old, current := range st.Aliases {
		if contains(excluded, old) {
			excluded = append(excluded, current)
		}
	}
	for _, repo := range excluded {
		if repo != "" && !listed[repo] {
			listed[repo] = false
		}
	}
	for _, repo := range slices.Sorted(maps.Keys(listed)) {
		switch _, missing := st.Missing[repo]; {
		case missing:
			note("%s was not found on GitHub and is left out", repo)
			s.Excluded[repo] = "not found on GitHub"
		case contains(excluded, repo):
			s.Excluded[repo] = "excluded by CRQ_EXCLUDE in 2.x"
		case !listed[repo]:
			s.Excluded[repo] = cmp.Or(strings.TrimSpace(st.Enrolled[repo].Reason), "switched off in 2.x")
		}
		if own, has := st.RepoAutofix[repo]; has {
			s.OwnAutofix[repo] = own.Enabled
		}
		if s.Excluded[repo] != "" {
			continue
		}
		if current := st.Aliases[repo]; current != "" {
			return fmt.Errorf("%s was renamed to %s, update CRQ_REPOS first", repo, current)
		}
		if !v3.ValidRepo(repo) {
			return fmt.Errorf("%q is not a repository name", repo)
		}
		s.Repos = append(s.Repos, v3.RepoSettings{Repo: repo, Switches: v3.Switches{Autofix: st.autofix(repo)}})
	}
	return nil
}

// campaigns stops the migration in the middle of a one-pass campaign. Its
// progress has no counterpart, and forgetting it would buy a second review.
func (s *Settings) campaigns(st *v2State) {
	active := map[string]bool{}
	for _, r := range s.Repos {
		sv := st.RepoSolver[r.Repo]
		if !sv.SetOnePass {
			sv = st.Fleet.Solver
		}
		active[r.Repo] = sv.OnePass
	}
	for repo := range st.Campaigns {
		active[repo] = true
	}
	for key := range st.OnePass {
		repo, _, _ := strings.Cut(key, "#")
		active[repo] = true
	}
	for _, repo := range slices.Sorted(maps.Keys(active)) {
		if reviewed, _ := s.scope(repo); active[repo] && reviewed {
			s.Blockers = append(s.Blockers, repo+" is in a one-pass campaign, finish it and run crq solver clear "+repo)
		}
	}
}

func (st *v2State) autofix(repo string) bool {
	if own, ok := st.RepoAutofix[repo]; ok {
		return own.Enabled
	}
	return st.Fleet.AutofixDefault == nil || *st.Fleet.AutofixDefault
}
