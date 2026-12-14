// Package migrate builds a cutover from a frozen v2 export. It never opens
// the live v2 store, whose loader can migrate old schemas.
package migrate

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Report contains a candidate policy, never a certification that a live fleet
// can be switched. A snapshot cannot tell us whether another writer started.
type Report struct {
	Revision      int64                  `json:"revision"`
	Primary       string                 `json:"primary"`
	Policy        v3.Policy              `json:"policy"`
	Blockers      []string               `json:"blockers"`
	Held          []string               `json:"held,omitempty"`
	Active        map[string]state.Phase `json:"active,omitempty"`
	Claimed       []string               `json:"claimed,omitempty"`
	BlockedUntil  *time.Time             `json:"blocked_until,omitempty"`
	PacedUntil    *time.Time             `json:"paced_until,omitempty"`
	SlotHeld      bool                   `json:"slot_held,omitempty"`
	SlotUntil     *time.Time             `json:"slot_until,omitempty"`
	Queue         map[string]Queued      `json:"queue,omitempty"`
	WeeklyFires   int                    `json:"weekly_fires"`
	WeeklyLimit   *int                   `json:"weekly_limit,omitempty"`
	ReviewedHeads map[string]int         `json:"reviewed_head_counts,omitempty"`
}

type Queued struct {
	Head     string     `json:"head"`
	Sequence int64      `json:"sequence"`
	Attempts int        `json:"attempts"`
	RetryAt  *time.Time `json:"retry_at,omitempty"`
}

// Preview takes the JSON emitted by v2's debug state command. The baseline
// supplies the effective host defaults that v2 never stored in its state ref.
// hostPrimary is the host's CRQ_BOT login; empty uses the v2 CodeRabbit default.
// A fleet CRQ_BOT override takes precedence over hostPrimary.
func Preview(data []byte, baseline v3.Policy, hostPrimary string, now time.Time) (Report, error) {
	old, err := decodeExport(data)
	if err != nil {
		return Report{}, err
	}
	return preview(old, baseline, hostPrimary, now)
}

// Keep the v2 field declarations as the schema while bypassing tolerant
// unmarshal methods for records that can confer ownership or allow a post.
type round state.Round
type dispatch state.DispatchClaim
type coBot state.CoBotRound

type exportedRound struct {
	round
	CoBots   map[string]coBot `json:"cobots"`
	Dispatch *dispatch        `json:"dispatch"`
}

func (r exportedRound) restore() state.Round {
	result := state.Round(r.round)
	result.Dispatch = (*state.DispatchClaim)(r.Dispatch)
	if len(r.CoBots) > 0 {
		result.CoBots = make(map[string]state.CoBotRound, len(r.CoBots))
		for name, co := range r.CoBots {
			result.CoBots[name] = state.CoBotRound(co)
		}
	}
	return result
}

func decodeExport(data []byte) (state.State, error) {
	// Bypass v2's tolerant decoders for policy-bearing records. They preserve
	// unknown settings on write, but here those settings would disappear.
	type snapshot state.State
	type defaults state.FleetDefaults
	type override state.RepoReviewers
	type quota state.AccountQuota
	type solver state.SolverSettings
	type autofix state.RepoAutofixSwitch
	type enrollment state.RepoEnrollment
	type slot state.FireSlot
	type claim state.WorkClaim
	var source struct {
		snapshot
		Rounds     map[string]exportedRound `json:"rounds"`
		Archive    []exportedRound          `json:"archive"`
		FireSlot   *slot                    `json:"fire_slot"`
		WorkClaims map[string]claim         `json:"work_claims"`
		Dispatches map[string]dispatch      `json:"dispatches"`
		Account    *quota                   `json:"account"`
		Fleet      struct {
			defaults
			Solver solver `json:"solver"`
		} `json:"fleet"`
		Repos       map[string]override   `json:"repos"`
		RepoSolver  map[string]solver     `json:"repo_solver"`
		RepoAutofix map[string]autofix    `json:"repo_autofix"`
		Enrolled    map[string]enrollment `json:"enrolled"`
		// Older installations carried these names across the drain → autofix
		// rename. V2 no longer reads them. In particular, a stale repo_drain
		// switch cannot overrule a current repo_autofix decision.
		Drain     *state.AutofixHealth           `json:"drain"`
		Drains    map[string]state.AutofixHealth `json:"drains"`
		RepoDrain map[string]autofix             `json:"repo_drain"`
	}
	if err := v3.Decode(data, &source); err != nil {
		return state.State{}, fmt.Errorf("decode v2 export: %w", err)
	}
	if source.Version != 7 || source.Account == nil || source.Rounds == nil || source.Rev < 0 {
		return state.State{}, errors.New("expected a complete v2 schema 7 export from crq debug state")
	}
	old := state.State(source.snapshot)
	old.FireSlot = (*state.FireSlot)(source.FireSlot)
	old.Rounds = make(map[string]state.Round, len(source.Rounds))
	for key, r := range source.Rounds {
		old.Rounds[key] = r.restore()
	}
	for _, r := range source.Archive {
		old.Archive = append(old.Archive, r.restore())
	}
	old.WorkClaims = make(map[string]state.WorkClaim, len(source.WorkClaims))
	for key, c := range source.WorkClaims {
		old.WorkClaims[key] = state.WorkClaim(c)
	}
	old.Dispatches = make(map[string]state.DispatchClaim, len(source.Dispatches))
	for key, c := range source.Dispatches {
		old.Dispatches[key] = state.DispatchClaim(c)
	}
	old.Account, old.Fleet = state.AccountQuota(*source.Account), state.FleetDefaults(source.Fleet.defaults)
	old.Fleet.Solver = state.SolverSettings(source.Fleet.Solver)
	old.Repos = make(map[string]state.RepoReviewers, len(source.Repos))
	for repo, settings := range source.Repos {
		old.Repos[repo] = state.RepoReviewers(settings)
	}
	old.RepoSolver = make(map[string]state.SolverSettings, len(source.RepoSolver))
	for repo, settings := range source.RepoSolver {
		old.RepoSolver[repo] = state.SolverSettings(settings)
	}
	old.RepoAutofix = make(map[string]state.RepoAutofixSwitch, len(source.RepoAutofix))
	for repo, settings := range source.RepoAutofix {
		old.RepoAutofix[repo] = state.RepoAutofixSwitch(settings)
	}
	old.Enrolled = make(map[string]state.RepoEnrollment, len(source.Enrolled))
	for repo, settings := range source.Enrolled {
		old.Enrolled[repo] = state.RepoEnrollment(settings)
	}
	return old, nil
}

func preview(old state.State, baseline v3.Policy, hostPrimary string, now time.Time) (Report, error) {
	if err := baseline.Validate(); err != nil {
		return Report{}, fmt.Errorf("invalid baseline: %w", err)
	}
	inherited := map[string]v3.Selection{}
	for _, rule := range baseline.Rules {
		if rule.Expires != nil || !reflect.DeepEqual(rule.Scope, v3.Scope{}) {
			return Report{}, errors.New("use permanent unscoped rules for the v2 host baseline")
		}
		maps.Copy(inherited, rule.Reviewers)
	}
	if !hasGate(inherited) {
		return Report{}, errors.New("baseline must require at least one reviewer")
	}

	// Resolve by login, since a v3 key is an operator-chosen name. Reject
	// ambiguity rather than moving a requirement to the wrong reviewer.
	names := map[string]string{}
	for name, reviewer := range baseline.Reviewers {
		if reviewer.Login != "" {
			key := login(reviewer.Login)
			if key == "" || names[key] != "" {
				return Report{}, errors.New("ambiguous GitHub logins in baseline")
			}
			names[key] = name
		}
	}
	f := old.Fleet
	primary := strings.TrimSpace(f.Env["CRQ_BOT"])
	if primary == "" {
		primary = strings.TrimSpace(hostPrimary)
	}
	if primary == "" {
		primary = dialect.CodeRabbitLogin
	}
	primary = names[login(primary)]
	if primary == "" || inherited[primary].Mode == "" || inherited[primary].Mode == "off" {
		return Report{}, errors.New("baseline must include the active v2 primary reviewer")
	}
	// A repository can enable a reviewer that the host baseline never
	// mentioned. Such reviewers still inherit their v2 review-once default.
	onceDefault := map[string]bool{}
	for name, cfg := range baseline.Reviewers {
		co, _ := dialect.CoReviewerByName(cfg.Login)
		onceDefault[name] = co.DefaultOnce
	}
	onceList, onceSet := f.Env["CRQ_REVIEW_ONCE"]
	if onceSet {
		clear(onceDefault)
		for _, raw := range strings.Split(onceList, ",") {
			bot := strings.TrimSpace(raw)
			if bot == "" {
				continue
			}
			if co, known := dialect.CoReviewerByName(strings.ToLower(bot)); known {
				bot = co.Login
			}
			id := names[login(bot)]
			if id == "" {
				return Report{}, errors.New("review-once setting names a reviewer missing from the baseline catalog")
			}
			onceDefault[id] = true
		}
	}
	out := Report{Revision: old.Rev, Primary: primary, Policy: baseline, Blockers: []string{}}
	out.Policy.Rules = slices.Clone(baseline.Rules)
	interval := f.MinInterval
	if interval == "" {
		interval = f.Env["CRQ_MIN_INTERVAL"]
	}
	if interval != "" {
		interval, err := time.ParseDuration(strings.TrimSpace(interval))
		if err != nil || interval < 0 {
			return Report{}, errors.New("invalid v2 metered review interval")
		}
		out.Policy.Reviewers = maps.Clone(baseline.Reviewers)
		reviewer := out.Policy.Reviewers[primary]
		reviewer.Interval = v3.Duration(interval)
		out.Policy.Reviewers[primary] = reviewer
	}

	// V2 inherits co-reviewers and requirements separately. A required login
	// outside its registry has no optional trigger when a rule drops the gate.
	layer := func(id, repo string, ov state.RepoReviewers) error {
		if ov.SetOnce {
			out.Blockers = append(out.Blockers, repo+" has a review-once override")
		}
		if !ov.SetRequired && !ov.SetCoBots && !ov.PrimaryOff && !ov.SetOnce && !(repo == "" && onceSet) {
			return nil
		}
		enabled, required := map[string]bool{}, map[string]bool{}
		for name, sel := range inherited {
			_, co := dialect.CoReviewerByName(baseline.Reviewers[name].Login)
			enabled[name] = !ov.SetCoBots && (sel.Mode == "optional" || sel.Mode == "required" && co)
			required[name] = !ov.SetRequired && sel.Mode == "required"
		}
		if ov.SetCoBots {
			for _, bot := range ov.CoBots {
				co, ok := dialect.CoReviewerByName(bot)
				if !ok {
					return fmt.Errorf("%s names an unsupported v2 co-reviewer", id)
				}
				enabled[names[login(co.Login)]] = true
			}
		}
		if ov.SetRequired {
			for _, bot := range ov.Required {
				required[names[login(bot)]] = true
			}
		}
		once := map[string]bool{}
		if ov.SetOnce {
			for _, bot := range ov.Once {
				once[names[login(bot)]] = true
			}
		}
		if enabled[""] || required[""] || once[""] {
			return fmt.Errorf("%s names a reviewer missing from the baseline catalog", id)
		}
		enabled[primary] = !ov.PrimaryOff
		required[primary] = !ov.PrimaryOff && required[primary]
		next := make(map[string]v3.Selection)
		for name := range baseline.Reviewers {
			sel := inherited[name]
			switch {
			case required[name]:
				// A newly added gate must not silently time out under a
				// deadline inherited from the baseline.
				if sel.Mode != "required" {
					sel.Mode, sel.MustAnswer = "required", true
				}
			case enabled[name]:
				sel.Mode, sel.MustAnswer = "optional", false
			case sel.Mode != "":
				sel = v3.Selection{Mode: "off"}
			default:
				continue
			}
			if ov.SetOnce {
				sel.Once = once[name] && sel.Mode != "off"
			} else if sel.Mode != "off" && (onceSet || inherited[name].Mode == "" || inherited[name].Mode == "off") {
				sel.Once = onceDefault[name]
			}
			next[name] = sel
		}
		if !hasGate(next) {
			out.Blockers = append(out.Blockers, id+" leaves no required reviewer")
		}
		out.Policy.Rules = append(out.Policy.Rules, v3.Rule{ID: id, Scope: v3.Scope{Repo: repo}, Reviewers: next})
		if repo == "" {
			inherited = next
		}
		return nil
	}
	if err := layer("v2-fleet", "", state.RepoReviewers{
		CoBots: f.CoBots, SetCoBots: f.SetCoBots, Required: f.Required, SetRequired: f.SetRequired,
	}); err != nil {
		return Report{}, err
	}
	if limit := f.Solver.MaxReviewRounds; limit != nil {
		out.Policy.Rules = append(out.Policy.Rules, v3.Rule{ID: "v2-head-limit", MaxReviewRounds: limit})
	}
	repoStart := len(out.Policy.Rules)
	for i, repo := range slices.Sorted(maps.Keys(old.Repos)) {
		if !v3.ValidRepo(repo) {
			return Report{}, errors.New("invalid v2 repository override")
		}
		if err := layer(fmt.Sprintf("v2-repo-%d", i+1), repo, old.Repos[repo]); err != nil {
			return Report{}, err
		}
	}
	for i, repo := range slices.Sorted(maps.Keys(old.RepoSolver)) {
		if limit := old.RepoSolver[repo].MaxReviewRounds; limit != nil {
			if !v3.ValidRepo(repo) {
				return Report{}, errors.New("invalid v2 repository solver override")
			}
			out.Policy.Rules = append(out.Policy.Rules, v3.Rule{ID: fmt.Sprintf("v2-head-limit-%d", i+1), Scope: v3.Scope{Repo: repo}, MaxReviewRounds: limit})
		}
	}
	if err := out.Policy.Validate(); err != nil {
		return Report{}, err
	}
	// V3 commands come only from the baseline. V2 may instead have observed
	// an automatic review, waited before posting or skipped subsequent heads.
	checkTriggers := func(selections map[string]v3.Selection) bool {
		for name, sel := range selections {
			cfg := baseline.Reviewers[name]
			co, _ := dialect.CoReviewerByName(cfg.Login)
			if sel.Mode != "off" && (co.DefaultOnce || name != primary && cfg.Command != "") {
				return true
			}
		}
		return false
	}
	if checkTriggers(inherited) || slices.ContainsFunc(out.Policy.Rules[repoStart:], func(rule v3.Rule) bool {
		return checkTriggers(rule.Reviewers)
	}) {
		out.Blockers = append(out.Blockers, "verify co-reviewer trigger modes and review-once defaults before enabling commands")
	}
	if err := out.inspect(old, primary, now); err != nil {
		return Report{}, err
	}
	return out, nil
}

func login(s string) string { return dialect.NormalizeBotName(strings.ToLower(strings.TrimSpace(s))) }

func hasGate(choices map[string]v3.Selection) bool {
	for _, c := range choices {
		if c.Mode == "required" {
			return true
		}
	}
	return false
}

func (r *Report) inspect(s state.State, primary string, now time.Time) error {
	r.Held = slices.Sorted(maps.Keys(s.Holds))
	r.Active = map[string]state.Phase{}
	r.Queue = map[string]Queued{}
	r.ReviewedHeads = map[string]int{}
	r.WeeklyFires, r.WeeklyLimit = s.WeeklyFires(now), s.Fleet.WeeklyLimit
	if raw, ok := s.Fleet.Env["CRQ_WEEKLY_LIMIT"]; ok && r.WeeklyLimit == nil {
		limit, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || limit < 0 {
			return errors.New("invalid v2 weekly review allowance")
		}
		r.WeeklyLimit = &limit
	}
	for key, heads := range s.ReviewedHeads {
		r.ReviewedHeads[key] = len(heads)
	}
	claims := map[string]bool{}
	for key, round := range s.Rounds {
		switch {
		case round.Active():
			r.Active[key] = round.Phase
			r.Queue[key] = Queued{round.Head, round.Seq, round.Attempts, round.RetryAt}
		case round.Phase != state.PhaseCompleted && round.Phase != state.PhaseExpired && round.Phase != state.PhaseAbandoned:
			return errors.New("unknown v2 round phase")
		}
		if round.DispatchHeld(now) {
			claims[key] = true
		}
	}
	for _, round := range s.Archive {
		if round.DispatchHeld(now) {
			claims[state.Key(round.Repo, round.PR)] = true
		}
	}
	for key, claim := range s.Dispatches {
		if claim.Live(now) {
			claims[key] = true
		}
	}
	for key, claim := range s.WorkClaims {
		if claim.Live(now) {
			claims[key] = true
		}
	}
	r.Claimed = slices.Sorted(maps.Keys(claims))
	for _, keys := range [][]string{r.Held, r.Claimed, slices.Collect(maps.Keys(r.Active)), slices.Collect(maps.Keys(r.ReviewedHeads))} {
		for _, key := range keys {
			repo, number, _ := strings.Cut(key, "#")
			pr, err := strconv.Atoi(number)
			if !v3.ValidRepo(repo) || err != nil || pr < 1 {
				return errors.New("invalid v2 pull request key")
			}
		}
	}
	if until := s.Account.BlockedUntil; until != nil && until.After(now) {
		r.BlockedUntil = until
	}
	// Restore the true pacing anchor on this local copy. V2 also uses
	// LastFired as a temporary mirror of the slot hold for older readers.
	held := s.SlotHeld(now)
	r.SlotHeld = held
	if held && s.FireSlot != nil {
		r.SlotUntil = s.FireSlot.HoldUntil
	}
	if t := s.FireSlotHoldUntil; s.V3PrimaryOwner == "" && t != nil && t.After(now) && t.After(stamp(r.SlotUntil)) {
		r.SlotUntil = t
	}
	s.ClearSlotHold()
	if s.LastFired != nil {
		until := s.LastFired.Add(time.Duration(r.Policy.Reviewers[primary].Interval))
		if until.After(now) {
			r.PacedUntil = &until
		}
	}
	add := func(blocked bool, message string) {
		if blocked {
			r.Blockers = append(r.Blockers, message)
		}
	}
	add(s.Leader != nil && s.Leader.ExpiresAt.After(now), "v2 autoreview leader is still active")
	add(held && s.V3PrimaryOwner == "", "v2 still holds the metered review slot")
	add(s.V3PrimaryOwner != "", "return the v3 metered account reservation before restoring v2")
	add(r.BlockedUntil != nil, "wait for the v2 account quota window")
	add(r.PacedUntil != nil, "wait for the v2 metered pacing window")
	add(len(r.Held) > 0, "preserve held PRs before enabling review")
	add(len(r.Active) > 0, "drain or reconcile active v2 rounds")
	add(len(r.Claimed) > 0, "wait for interactive and autofix claims to end")
	add(len(s.Rounds)+len(s.Archive)+len(s.WrittenCommands)+len(s.TidiedCommands)+len(s.CoActivity)+len(s.CoAnswers)+len(s.ReviewedHeads) > 0,
		"reconcile prior commands and review evidence before requesting reviews")
	add(len(s.Enrolled)+len(s.MissingRepos)+len(s.RepoAliases) > 0, "review repository enrollment, exclusions and renames separately")
	add(len(s.RepoSolver)+len(s.RepoAutofix)+len(s.OnePass)+len(s.OnePassEvidence) > 0 ||
		!s.Fleet.Solver.Empty() || s.Fleet.AutofixDefault != nil, "autofix, solver and campaign settings require manual review")
	add(r.WeeklyLimit != nil && *r.WeeklyLimit > 0, "the v2 weekly forecast becomes a rolling limit on imported primary handoffs")
	_, recordedPrimary := s.Fleet.Env["CRQ_BOT"]
	add(len(s.Fleet.Env) > 1 || len(s.Fleet.Env) == 1 && !recordedPrimary,
		"additional fleet environment settings require manual review")
	return nil
}
