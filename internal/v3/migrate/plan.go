package migrate

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Plan converts a frozen export into one journal operation. It certifies
// neither ownership nor freshness. The installer must fence the v2 writers
// separately and bind their fence ID to the seed.
func Plan(data []byte, baseline v3.Policy, primary string, now time.Time, repos []string) (v3.Import, error) {
	return plan(data, baseline, primary, now, repos, false)
}

// PlanShared does not transfer the account. Unrelated live v2 posts
// prevent taking the next slot but need not prevent enrolling a repository.
func PlanShared(data []byte, baseline v3.Policy, primary string, now time.Time, repos []string) (v3.Import, error) {
	return plan(data, baseline, primary, now, repos, true)
}

func plan(data []byte, baseline v3.Policy, primary string, now time.Time, repos []string, shared bool) (v3.Import, error) {
	old, err := decodeExport(data)
	if err != nil {
		return v3.Import{}, err
	}
	repos = slices.Clone(repos)
	slices.Sort(repos)
	var epoch int64
	// Only the account owner's exact scope may import its grant. A separate
	// primary-off writer may coexist, even after the owner's setup window.
	otherOwner := false
	if old.V3PrimaryOwner != "" || old.V3PrimarySince != nil || len(old.V3PrimaryRepos) != 0 ||
		stamp(old.FireSlotHoldUntil).Equal(state.V3PrimaryHoldUntil()) {
		if !old.HasV3PrimaryGrant(old.V3PrimaryOwner, old.V3PrimaryEpoch, old.V3PrimaryRepos, now) ||
			shared || old.V3PrimaryHandoff != 0 && slices.Equal(repos, old.V3PrimaryRepos) {
			return v3.Import{}, errors.New("invalid v3 primary reservation")
		}
		otherOwner = !slices.Equal(repos, old.V3PrimaryRepos)
		if !otherOwner {
			if now.Sub(*old.V3PrimarySince) > 15*time.Minute {
				return v3.Import{}, errors.New("expected a fresh v3 primary reservation")
			}
			epoch = old.V3PrimaryEpoch
			old.V3PrimaryOwner, old.FireSlotHoldUntil = "", nil
		}
	}
	report, err := preview(old, baseline, primary, now)
	if err != nil {
		return v3.Import{}, err
	}
	// V2's weekly threshold is a forecast. Keep it in the preview only.
	// Import.WeeklyLimit is a binding cap on replay of older journals.
	seed := v3.Import{
		SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Revision: old.Rev,
		Repos: repos, Primary: report.Primary, PrimaryEpoch: epoch,
		Policy: v3.Policy{Reviewers: report.Policy.Reviewers}, Jobs: map[string]v3.ImportedJob{},
	}
	metered := false
	for i, repo := range seed.Repos {
		if !v3.ValidRepo(repo) || i > 0 && seed.Repos[i-1] == repo {
			return v3.Import{}, errors.New("invalid or repeated v2 import repository")
		}
		if err := checkRepo(&old, repo); err != nil {
			return v3.Import{}, fmt.Errorf("%s: %w", repo, err)
		}
		if otherOwner && slices.Contains(old.V3PrimaryRepos, repo) {
			return v3.Import{}, fmt.Errorf("%s is part of a different v3 primary reservation", repo)
		}
		if !old.AutofixEnabled(repo) {
			seed.AutofixDisabled = append(seed.AutofixDisabled, repo)
		}
		// Clone the layers in their original order. No rule from the host
		// baseline or fleet should affect a repository outside this import.
		var mode string
		for n, rule := range report.Policy.Rules {
			if rule.Scope.Repo != "" && rule.Scope.Repo != repo {
				continue
			}
			if rule.BudgetCents != nil && len(seed.Repos) > 1 {
				return v3.Import{}, errors.New("cannot split a shared host budget across repositories")
			}
			rule.ID, rule.Scope.Repo = fmt.Sprintf("v2-%d-%d", i+1, n+1), repo
			if sel, ok := rule.Reviewers[seed.Primary]; ok {
				mode = sel.Mode
			}
			seed.Policy.Rules = append(seed.Policy.Rules, rule)
		}
		metered = metered || mode != "off"
	}
	if metered && !shared && old.ActivePrimary() != "" {
		return v3.Import{}, errors.New("v2 still has a live metered review")
	}
	if metered && otherOwner {
		return v3.Import{}, errors.New("the primary reservation belongs to a different scope")
	}
	for _, id := range slices.Sorted(maps.Keys(old.V2PendingWrites)) {
		w := old.V2PendingWrites[id]
		if seed.Contains(w.Repo) || metered && !shared && w.Metered() {
			return v3.Import{}, fmt.Errorf("%s has a pending v2 write, inspect with crq debug recover-v2-write %s", state.Key(w.Repo, w.PR), id)
		}
	}
	if until := report.BlockedUntil; until != nil && until.After(now) {
		seed.Until = *until
	}
	// In shared mode v2 enforces the live slot. Acknowledgement can
	// shorten its lifetime without changing the account cooldown.
	if until := report.SlotUntil; !shared && until != nil && until.After(now) && until.After(seed.Until) {
		seed.Until = *until
	}
	old.ClearSlotHold()
	seed.Last = stamp(old.LastFired)
	for _, fire := range old.Account.Fires {
		if !fire.Before(now.Add(-7 * 24 * time.Hour)) {
			seed.Fires = append(seed.Fires, fire)
		}
	}
	slices.SortFunc(seed.Fires, time.Time.Compare)
	if err := jobs(&seed, &old, report.Claimed, now); err != nil {
		return v3.Import{}, err
	}
	if err := v3.New().Check(v3.Event{At: now, Import: &seed}); err != nil {
		return v3.Import{}, err
	}
	return seed, nil
}

func checkRepo(s *state.State, repo string) error {
	if _, missing := s.RepoMissing(repo); missing || s.RepoAliases[repo] != "" {
		return errors.New("reconcile missing or renamed v2 repository before importing")
	}
	if e, ok := s.Enrollment(repo); ok && !e.Enabled {
		if id, fenced := strings.CutPrefix(e.Reason, state.V3FencePrefix); !fenced || !state.ValidV3FenceID(id) {
			return errors.New("v2 enrollment is disabled")
		}
	}
	if _, exists := s.OnePassEvidence[repo]; exists || s.EffectiveSolver(repo).OnePass {
		return errors.New("finish the v2 one-pass campaign before importing")
	}
	for k, value := range s.Fleet.Env {
		switch k {
		case "CRQ_BOT", "CRQ_REVIEW_ONCE", "CRQ_MIN_INTERVAL", "CRQ_WEEKLY_LIMIT", "CRQ_FEEDBACK_BOTS", "CRQ_TIDY", "CRQ_TZ", "CRQ_REPOS", "CRQ_SCOPE":
		case "CRQ_EXCLUDE":
			for _, excluded := range strings.Split(value, ",") {
				if strings.EqualFold(repo, strings.TrimSpace(excluded)) {
					return errors.New("repository is excluded by v2")
				}
			}
		default:
			return errors.New("reconcile unsupported v2 fleet environment settings before importing")
		}
	}
	return nil
}

func stamp(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// Bind a later release to this exact operator action without storing the
// operator, notice token or private explanation in the v3 journal.
func holdFingerprint(s *state.State, key string) string {
	b, err := json.Marshal(struct {
		Hold  state.Hold
		Token string
	}{s.Holds[key], s.HoldTokens[key]})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// SameHold matches the action, including its notice token. An operator
// can replace a hold without changing the actor or explanation.
func SameHold(st state.State, key string, old v3.ImportedJob) bool {
	_, held := st.Holds[key]
	return held && old.Hold && old.HoldSHA256 != "" && old.HoldSHA256 == holdFingerprint(&st, key)
}

func jobs(m *v3.Import, s *state.State, claims []string, now time.Time) error {
	selected := func(key string) bool {
		repo, _, _ := strings.Cut(key, "#")
		return m.Contains(repo)
	}
	for _, key := range claims {
		if selected(key) {
			return fmt.Errorf("%s still has an active v2 work claim", key)
		}
	}
	for key := range s.OnePass {
		if selected(key) {
			return errors.New("reconcile pending v2 one-pass work before importing")
		}
	}
	for key := range s.Holds {
		if selected(key) {
			m.Jobs[key] = v3.ImportedJob{Hold: true, HoldSHA256: holdFingerprint(s, key)}
		}
	}
	for key, heads := range s.ReviewedHeads {
		if selected(key) {
			j := m.Jobs[key]
			slices.Sort(heads)
			j.ReviewedHeads = slices.Compact(heads)
			m.Jobs[key] = j
		}
	}
	names := map[string]string{}
	for name, cfg := range m.Policy.Reviewers {
		if cfg.Login != "" {
			names[login(cfg.Login)] = name
		}
	}
	index := commandIndex{names: names, byID: map[int64]command{}}
	for key, r := range s.Rounds {
		if key != state.Key(r.Repo, r.PR) {
			return errors.New("v2 round and pull request key disagree")
		}
		if !selected(key) {
			continue
		}
		j := m.Jobs[key]
		j.Head, j.ConfirmationAfter = r.Head, stamp(r.ConfirmationAfter)
		j.LastAttemptAt = stamp(r.LastAttemptAt)
		switch r.Phase {
		case state.PhaseQueued, state.PhaseAwaitingRetry:
			if r.Token != "" {
				return fmt.Errorf("%s has an unreconciled v2 reservation token", key)
			}
			j.Queued, j.Sequence = true, r.Seq
			if r.Phase == state.PhaseAwaitingRetry {
				if r.RetryAt == nil || r.RetryAt.IsZero() {
					return fmt.Errorf("%s has no v2 retry window", key)
				}
				j.RetryAt = *r.RetryAt
				if t := r.DispatchHoldRetryAt; t != nil && t.After(j.RetryAt) {
					j.RetryAt = *t
				}
			}
		case state.PhaseCompleted, state.PhaseExpired, state.PhaseAbandoned:
			// V2 keeps a same-head marker even after cancellation or timeout.
			j.Finalized = !r.ReviewersChanged
		default:
			return fmt.Errorf("%s still has a live v2 review", key)
		}
		m.Jobs[key] = j
		s.RememberCoActivity(r)
		if err := index.round(key, r, m.Primary); err != nil {
			return err
		}
	}
	for _, r := range s.Archive {
		key := state.Key(r.Repo, r.PR)
		if selected(key) {
			if !r.Merged() {
				s.RememberCoActivity(r)
			}
			if err := index.round(key, r, m.Primary); err != nil {
				return err
			}
		}
	}
	// Prior activity permits a self-healing trigger, never a verdict. The
	// unbounded indexes can outlive all archived rounds for a PR.
	for _, activity := range []map[string]map[string]time.Time{s.CoActivity, s.CoAnswers} {
		for key, bots := range activity {
			if !selected(key) {
				continue
			}
			j := m.Jobs[key]
			for bot, t := range bots {
				if name := names[login(bot)]; name != "" && !t.IsZero() && !t.After(now) {
					j.KnownActive = append(j.KnownActive, name)
				}
			}
			slices.Sort(j.KnownActive)
			j.KnownActive = slices.Compact(j.KnownActive)
			m.Jobs[key] = j
		}
	}
	for _, known := range []map[string][]state.PostedCommand{s.WrittenCommands, s.TidiedCommands} {
		for key, commands := range known {
			if selected(key) {
				if err := index.posts(key, "", commands); err != nil {
					return err
				}
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(index.byID)) {
		c := index.byID[id]
		j := m.Jobs[c.key]
		// An evicted receipt before this round is history. A newer one
		// could be a post whose acknowledgement never made it into v2.
		if r, ok := s.Rounds[c.key]; c.At.IsZero() || c.Head == "" && (!ok || !c.At.Before(r.EnqueuedAt)) {
			j.Uncertain = true
		}
		// Keep undated IDs as tombstones. An invented request time at
		// import would erase earlier, still-running checks from the snapshot.
		if c.At.IsZero() {
			c.Head = ""
		}
		j.Commands = append(j.Commands, c.ImportedCommand)
		m.Jobs[c.key] = j
	}
	return nil
}

type command struct {
	key string
	v3.ImportedCommand
}

type commandIndex struct {
	names map[string]string
	byID  map[int64]command
}

func (x *commandIndex) add(key, head, name string, id int64, at time.Time) error {
	if name == "" || id <= 0 {
		return fmt.Errorf("%s has an unknown v2 trigger or reviewer", key)
	}
	if prev, found := x.byID[id]; found {
		if prev.key != key || prev.Reviewer != name || prev.Head != "" && head != "" && prev.Head != head {
			return fmt.Errorf("%s has a conflicting v2 command receipt", key)
		}
		if head == "" {
			head = prev.Head
		}
		if !prev.At.IsZero() && (at.IsZero() || prev.At.Before(at)) {
			at = prev.At
		}
	}
	x.byID[id] = command{key, v3.ImportedCommand{Reviewer: name, Head: head, ID: id, At: at}}
	return nil
}

func (x *commandIndex) posts(key, head string, posts []state.PostedCommand) error {
	for _, p := range posts {
		if err := x.add(key, head, x.names[login(p.Bot)], p.ID, p.At); err != nil {
			return err
		}
	}
	return nil
}

func (x *commandIndex) round(key string, r state.Round, primary string) error {
	if r.Head == "" || r.PR < 1 {
		return errors.New("invalid v2 pull request or head")
	}
	if err := x.posts(key, r.Head, r.PostedCommands); err != nil {
		return err
	}
	if r.CodexClaimedAt != nil {
		return fmt.Errorf("%s has an unreconciled v2 co-reviewer post", key)
	}
	if r.CodexCommandID != 0 {
		if err := x.add(key, r.Head, x.names[login(dialect.CodexBotLogin)], r.CodexCommandID, stamp(r.CodexCommandedAt)); err != nil {
			return err
		}
	}
	for bot, co := range r.CoBots {
		if co.ClaimedAt != nil {
			return fmt.Errorf("%s has an unreconciled v2 co-reviewer post", key)
		}
		if co.CommandID != 0 {
			if err := x.add(key, r.Head, x.names[login(bot)], co.CommandID, stamp(co.CommandedAt)); err != nil {
				return err
			}
		}
	}
	if r.CommandID != 0 {
		if r.CoOnly {
			if c, known := x.byID[r.CommandID]; known && c.key == key && c.Head == r.Head && c.Reviewer != primary {
				return nil // Co-only rounds can mirror their first trigger.
			}
			return fmt.Errorf("%s has an unidentified v2 co-reviewer command", key)
		}
		return x.add(key, r.Head, primary, r.CommandID, stamp(r.FiredAt))
	}
	return nil
}
