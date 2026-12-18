package migrate

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// Rollback transfers obligations, never a positive review verdict. Run it
// inside the enrollment release CAS while the v3 writer is stopped. The
// metered account handback is separate. A private copy can be used to
// rehearse the same operation while the account reservation is still held.
func Rollback(s *v3.State, st *state.State, now time.Time) error {
	if s == nil || st == nil || s.Imported == nil || s.Imported.FenceID == "" ||
		s.Now.After(now) || st.Version != state.SchemaVersion || st.Rev < s.Imported.Revision {
		return errors.New("rollback requires the stopped fenced journal and its current v2 state")
	}
	m := s.Imported
	if s.HasPendingReports() {
		return errors.New("reconcile every outstanding report action before rollback")
	}
	for _, repo := range m.Repos {
		e, ok := st.Enrollment(repo)
		if !ok || e.Enabled || e.Reason != state.V3FencePrefix+m.FenceID || st.ResolveRepo(repo) != repo {
			return fmt.Errorf("%s no longer has the matching v3 fence", repo)
		}
	}
	for _, r := range s.PendingReviews() {
		if m.Contains(r.Repo) {
			return fmt.Errorf("%s has an outstanding review, including any superseded head", r.Key())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Policy.Reviewers)) {
		cfg := s.Policy.Reviewers[name]
		if name != m.Primary && (s.Until[name].After(now) || s.Last[name].Add(time.Duration(cfg.Interval)).After(now)) {
			return fmt.Errorf("wait for the %s cooldown before restoring v2", name)
		}
	}
	delivered := map[string][]v3.Command{}
	commands := s.Commands()
	for _, c := range commands {
		if !m.Contains(c.Repo) || c.Unconfirmed() {
			return errors.New("reconcile every outstanding v3 delivery before rollback")
		}
		if c.Outcome.Status == "blocked" {
			if reset := c.Outcome.RetryAt; reset != nil && reset.After(now) {
				return fmt.Errorf("%s has an outstanding command retry window", c.Key())
			}
			continue
		}
		if c.Outcome.Status != "posted" && c.Outcome.Status != "adopted" || c.ReviewerConfig.Login == "" ||
			c.Outcome.CreatedAt.After(now) || s.Jobs[c.Key()] == nil {
			return errors.New("unrecognized v3 delivery, reconcile before restoring v2")
		}
		delivered[c.Key()] = append(delivered[c.Key()], c)
	}
	// Work on a private copy so one late conflict cannot partially mutate
	// the caller's enrollment release or the caller's dry-run state.
	next := state.Clone(*st)
	if next.Version != st.Version || next.Rev != st.Rev {
		return errors.New("could not copy v2 state for rollback")
	}
	for _, key := range s.Keys() {
		j := s.Jobs[key]
		p := j.Pull
		if !m.Contains(p.Repo) {
			continue
		}
		if j.HasImportedRuns() {
			return fmt.Errorf("%s has an outstanding imported review, reconcile before rollback", key)
		}
		if !j.VerifiedHead() || j.Work != nil && !j.Work.Acknowledged {
			return fmt.Errorf("%s needs a verified head and all fix receipts acknowledged", key)
		}
		if err := restoreJob(&next, m, j, delivered[key], now); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	if !m.SharedPrimary {
		restoreCharges(&next, m.Primary, commands)
	} else if receipt := next.V3PrimaryShares[m.FenceID]; receipt != 0 {
		// A recovered comment may be durable locally but not yet in v2.
		// The other charges were already settled at delivery. Replaying
		// those IDs could evict newer entries from v2's bounded ledger.
		for _, c := range commands {
			if c.Handoff == receipt && c.Reviewer == m.Primary && !c.ChargedAt.IsZero() && c.Outcome.CommentID > 0 {
				next.RecordPrimaryCharge(c.Outcome.CommentID)
				next.V3PrimaryShares[m.FenceID] = 0
				break
			}
		}
		if next.V3PrimaryShares[m.FenceID] != 0 {
			return errors.New("unknown shared metered receipt")
		}
	}
	*st = next
	return nil
}

// The account handback already counted these deliveries. Preserve their
// exact IDs in charge order so the bounded ledger retains the newest ones.
func restoreCharges(st *state.State, primary string, commands []v3.Command) {
	slices.SortStableFunc(commands, func(a, b v3.Command) int { return a.ChargedAt.Compare(b.ChargedAt) })
	for _, c := range commands {
		if c.Reviewer == primary && !c.ChargedAt.IsZero() {
			st.RecordPrimaryCharge(c.Outcome.CommentID)
		}
	}
}

func restoreJob(st *state.State, m *v3.Import, j *v3.Job, commands []v3.Command, now time.Time) error {
	p := j.Pull
	key, head := p.Key(), short(p.Head)
	old := m.Jobs[key]
	r := st.Round(p.Repo, p.PR)
	if _, active := st.WorkClaim(p.Repo, p.PR, now); active || st.ArchivedDispatchHeld(p.Repo, p.PR, now) ||
		r != nil && (r.CodexClaimedAt != nil || r.DispatchHeld(now) || r.Phase == state.PhaseReserved ||
			r.Phase == state.PhaseFired || r.Phase == state.PhaseReviewing) {
		return errors.New("v2 acquired work during the rollout")
	}
	if r != nil {
		for _, co := range r.CoBots {
			if co.ClaimedAt != nil {
				return errors.New("unreconciled v2 co-reviewer claim")
			}
		}
	}
	confirmation := j.Rounds[p.Head].ConfirmationAfter
	newConfirmation := confirmation.After(old.ConfirmationAfter)
	park := len(commands) != 0 || newConfirmation
	// A v2 short SHA alone cannot prove that the round belongs to this
	// full commit. Only a receipt already transferred from this journal
	// makes it safe to reuse a round on a repeated rollback.
	matching := r != nil && r.Head == head && r.Active()
	var current, transferred bool
	for _, c := range commands {
		if c.Head != p.Head || !c.Outcome.CreatedAt.After(confirmation) {
			continue
		}
		current = true
		if matching {
			id := r.Co(c.ReviewerConfig.Login).CommandID
			if c.Reviewer == m.Primary {
				id = r.CommandID
			}
			if id == c.Outcome.CommentID {
				transferred = true
				break
			}
		}
	}
	if current && !transferred || newConfirmation && (!matching || confirmation.After(stamp(r.ConfirmationAfter))) {
		fresh, err := st.Supersede(p.Repo, p.PR, head, now)
		if err != nil {
			return err
		}
		r = fresh
	}
	_, held := st.HeldPR(p.Repo, p.PR)
	switch {
	case !held && (park || j.Hold != ""):
		reason := "v3 hold, inspect the stopped journal before releasing"
		if park {
			reason = "reconcile v3 review commands and confirmation before releasing"
		}
		st.Hold(p.Repo, p.PR, reason, "crq-v3", now)
	case held && !park && j.Hold == "" && SameHold(*st, key, old):
		// A replacement v2 hold always wins, including one with the same text.
		st.Unhold(p.Repo, p.PR)
	}
	for _, h := range old.ReviewedHeads {
		st.NoteReviewedHead(p.Repo, p.PR, h)
	}
	seen := map[string]bool{}
	for _, h := range j.ReviewedCommits() {
		if slices.Contains(old.ReviewedHeads, h) {
			continue
		}
		// Keep an exact receipt for a second distinct commit sharing
		// a v2 abbreviation. Collapsing it would refund a review.
		id := short(h)
		if seen[id] {
			id = h
		}
		seen[id] = true
		st.NoteReviewedHead(p.Repo, p.PR, id)
	}
	for _, c := range commands {
		d, bot := c.Outcome, c.ReviewerConfig.Login
		// WrittenCommands is proof of authorship used by v2 cleanup.
		// An adopted trigger must never enter it, even when it answered.
		if d.Status == "posted" {
			if err := recordWritten(st, key, state.PostedCommand{ID: d.CommentID, Bot: bot, At: d.CreatedAt.UTC()}); err != nil {
				return err
			}
		}
		if c.Head != p.Head || !d.CreatedAt.After(confirmation) {
			// Historical receipts remain in the stopped journal. Never
			// associate them with a different commit or confirmation pass.
			continue
		}
		if c.Reviewer == m.Primary {
			t := d.CreatedAt.UTC()
			r.CommandID, r.FiredAt, r.CoOnly = d.CommentID, &t, false
		} else {
			r.SetCoCommand(bot, d.CommentID, d.CreatedAt)
		}
		if d.Status == "posted" {
			r.RecordPosted(bot, d.CommentID, d.CreatedAt)
		}
	}
	if park && r != nil && r.Head == head {
		if confirmation.After(stamp(r.ConfirmationAfter)) {
			r.ConfirmationAfter = &confirmation
			r.LastAttemptAt = &confirmation
		}
		st.PutRound(*r)
	}
	return nil
}

func short(head string) string {
	// The v2 queue and its distinct-head ledger use the same 9-char SHA.
	if len(head) > 9 {
		return head[:9]
	}
	return head
}

func recordWritten(st *state.State, key string, post state.PostedCommand) error {
	if st.WrittenCommands == nil {
		st.WrittenCommands = map[string][]state.PostedCommand{}
	}
	for _, prev := range st.WrittenCommands[key] {
		if prev.ID == post.ID {
			if login(prev.Bot) != login(post.Bot) || !prev.At.Equal(post.At) {
				return errors.New("conflicting v2 command receipt")
			}
			return nil
		}
	}
	st.WrittenCommands[key] = append(st.WrittenCommands[key], post)
	return nil
}
