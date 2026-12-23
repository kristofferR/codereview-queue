package upgrade

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// fixing is how 2.x ran its fix sessions in one place.
type fixing struct {
	models     []string // the first one, and what it fell back to
	effort     string
	attempts   int
	severities []string // none for all of them
	prompt     string
	forks      bool
	ask        string
}

func (f fixing) with(sv v2Solver) fixing {
	switch {
	case sv.SetModels || len(sv.Models) > 0:
		f.models = sv.Models
	case sv.Model != "":
		f.models = []string{sv.Model}
	}
	if sv.SetEffort || sv.Effort != "" {
		f.effort = sv.Effort
	}
	if sv.MaxAttempts != nil {
		f.attempts = *sv.MaxAttempts
	}
	if sv.SetSeverities || len(sv.Severities) > 0 {
		f.severities = append([]string{}, sv.Severities...)
	}
	if sv.SetPrompt || sv.Prompt != "" {
		f.prompt = strings.TrimSpace(sv.Prompt)
	}
	if sv.Forks != nil {
		f.forks = *sv.Forks
	}
	if sv.SetAskMode || sv.AskMode != "" {
		f.ask = sv.AskMode
	}
	return f
}

func hostFixing(e env) fixing {
	f := fixing{models: e.list("CRQ_FIX_MODELS", e["CRQ_FIX_MODEL"]), effort: e.or("CRQ_FIX_EFFORT", ""), attempts: 5,
		prompt: e.or("CRQ_FIX_PROMPT", ""), ask: e.or("CRQ_FIX_ASK", "")}
	if n, err := strconv.Atoi(e.or("CRQ_DISPATCH_MAX_ATTEMPTS", "5")); err == nil && n > 0 {
		f.attempts = n
	}
	if raw, ok := e["CRQ_FIX_SEVERITIES"]; ok && strings.TrimSpace(raw) != "" {
		f.severities = split(strings.ToLower(raw))
	}
	f.forks, _ = strconv.ParseBool(e.or("CRQ_DISPATCH_FORKS", "false"))
	return f
}

// from is the least serious finding that a fix starts for, counted down from the
// most serious one that 2.x fixed.
func (f fixing) from() string {
	levels := slices.Clone(v3.FixSeverities)
	slices.Reverse(levels)
	chosen := func(severity string) bool { return len(f.severities) == 0 || contains(f.severities, severity) }
	last := max(0, slices.IndexFunc(levels, chosen))
	for last+1 < len(levels) && chosen(levels[last+1]) {
		last++
	}
	return levels[last]
}

// restricted reports a list of severities that leaves something out.
func (f fixing) restricted() bool {
	return len(f.severities) > 0 && slices.ContainsFunc(append([]string{dialect.SeverityUnknown}, v3.FixSeverities...), func(severity string) bool { return !contains(f.severities, severity) })
}

// options are f in the terms of 3.0, and what a person has to know about that.
// where names its place there.
func (f fixing) options(where string) (v3.Fixes, []string) {
	var notes []string
	note := func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) }
	out := v3.Fixes{Attempts: min(max(f.attempts, 1), v3.MaxFixAttempts)}
	if len(f.models) > 0 {
		if v3.ValidModel(f.models[0]) {
			out.Model = f.models[0]
			note("fixes in %s use the model %s. The fixer's file has to allow that name under models, or nothing is fixed there", where, out.Model)
		} else {
			note("the model %q for fixes in %s cannot be taken over", f.models[0], where)
		}
	}
	if len(f.models) > 1 {
		note("3.0 never fixes with another model instead, so these are left out for %s: %s", where, strings.Join(f.models[1:], ", "))
	}
	if slices.Contains(v3.FixEfforts, f.effort) || f.effort == "" {
		out.Effort = f.effort
	} else {
		note("the effort %q for fixes in %s cannot be taken over", f.effort, where)
	}
	if f.attempts != out.Attempts {
		note("fixes in %s are tried at most %d times, and not %d", where, out.Attempts, f.attempts)
	}
	if out.From = f.from(); f.restricted() {
		note("2.x fixed only these severities in %s: %s. 3.0 starts a fix for a finding from %s on or without a severity, and then fixes everything that is open. Change that with crq repos add --fix-from", where, strings.Join(f.severities, ", "), out.From)
	}
	if f.prompt != "" {
		note("extra instructions for fixes in %s are left out. Put them into the fixer's file, under instructions", where)
	}
	if f.forks {
		note("2.x also fixed pull requests from forks in %s. 3.0 never does", where)
	}
	if f.ask != "" {
		note("how readily a fix asks in %s is left out. Put that into the fixer's file, under instructions", where)
	}
	return out, notes
}

// fixOptions takes over how fixes are made, for everything and for each
// repository that differs from that.
func (s *Settings) fixOptions(e env, st *v2State, note func(string, ...any)) {
	base := hostFixing(e).with(st.Fleet.Solver)
	s.Fixes = map[string]v3.Options{}
	if !slices.ContainsFunc(s.Repos, func(r v3.RepoSettings) bool { return r.Autofix }) && !(len(s.Owners) > 0 && s.AutofixDefault) {
		return // nothing was fixed, so there is nothing to say
	}
	everywhere, notes := base.options("every repository")
	if o := differs(everywhere, v3.Fixes{Attempts: 5, From: v3.FixSeverities[0]}); o != (v3.Options{}) {
		s.Fixes[v3.Everywhere] = o
	}
	for _, repo := range slices.Sorted(maps.Keys(st.RepoSolver)) {
		if reviewed, journal := s.scope(repo); !reviewed && journal == "" || !st.autofix(repo) {
			continue
		}
		here, known := base.with(st.RepoSolver[repo]), base
		own, said := here.options(repo)
		if o := differs(own, everywhere); o != (v3.Options{}) {
			s.Fixes[repo] = o
		}
		// Leave out what was said for every repository. A note does not show what
		// is in the instructions, so other ones here need a note of their own.
		if here.prompt != base.prompt {
			known.prompt = ""
		}
		if here.ask != base.ask {
			known.ask = ""
		}
		if here.prompt == "" && base.prompt != "" {
			said = append(said, "fixes in "+repo+" had no extra instructions. Give it an entry of its own in the fixer's file, without those of every repository")
		}
		_, before := known.options(repo)
		notes = append(notes, slices.DeleteFunc(said, func(text string) bool { return contains(before, text) })...)
	}
	for _, text := range notes {
		note("%s", text)
	}
}

func differs(f, from v3.Fixes) v3.Options {
	var o v3.Options
	if f.Model != from.Model {
		o.FixModel = &f.Model
	}
	if f.Effort != from.Effort {
		o.FixEffort = &f.Effort
	}
	if f.Attempts != from.Attempts {
		o.FixAttempts = &f.Attempts
	}
	if f.From != from.From {
		o.FixFrom = &f.From
	}
	return o
}
