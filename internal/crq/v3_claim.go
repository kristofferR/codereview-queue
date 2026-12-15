package crq

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// A refused co-review POST can leave its retry backoff on a round that
// later ends. Older claims have no durable sender ID. Bind the inspection
// to the entire round, its location and one reviewer, never just a PR.
type expiredV2Claim struct {
	id      string
	round   Round
	bot     string
	archive int // -1 for the current terminal round
}

func terminalV2Round(r *Round) bool {
	return r.Phase == PhaseCompleted || r.Phase == PhaseExpired || r.Phase == PhaseAbandoned
}

func v2ClaimID(r Round, bot string, archived bool) string {
	data, err := json.Marshal(struct {
		Round    Round
		Bot      string
		Archived bool
	}{r, bot, archived})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("claim-%x", sha256.Sum256(data))
}

func expiredV2Claims(st *State, repo string, now time.Time) []expiredV2Claim {
	var claims []expiredV2Claim
	add := func(r Round, index int) {
		if !terminalV2Round(&r) {
			return
		}
		for bot, co := range r.CoBots {
			if co.ClaimedAt == nil || co.ClaimedAt.IsZero() || !co.ClaimedAt.Add(triggerClaimTTL).Before(now) {
				continue
			}
			if id := v2ClaimID(r, bot, index >= 0); id != "" {
				claims = append(claims, expiredV2Claim{id, r, bot, index})
			}
		}
	}
	for key, r := range st.Rounds {
		if (repo == "" || r.Repo == repo) && key == QueueKey(r.Repo, r.PR) {
			add(r, -1)
		}
	}
	for i := range st.Archive {
		if repo == "" || st.Archive[i].Repo == repo {
			add(st.Archive[i], i)
		}
	}
	slices.SortFunc(claims, func(a, b expiredV2Claim) int { return strings.Compare(a.id, b.id) })
	return claims
}

// A later round can legitimately have its own command for the same bot.
// Only an unambiguous, terminal receipt can account for a visible command.
func (c expiredV2Claim) commandOwners(st *State) map[int64]string {
	owners := make(map[int64]string)
	record := func(r *Round, archived bool) {
		if r == nil || r.PR != c.round.PR || r.Repo != c.round.Repo {
			return
		}
		// A retry replaces CoBots.CommandID. PostedCommands keeps its
		// predecessors, and normally includes the current command too.
		local := make(map[int64]bool)
		add := func(bot string, id int64) {
			if id > 0 {
				matched, known := local[id]
				local[id] = (!known || matched) && sameBot(bot, c.bot)
			}
		}
		for bot, co := range r.CoBots {
			add(bot, co.CommandID)
		}
		for _, posted := range r.PostedCommands {
			add(posted.Bot, posted.ID)
		}
		if _, attributed := local[r.CommandID]; !attributed {
			add("", r.CommandID)
		}
		var owner string
		if len(local) != 0 && terminalV2Round(r) && r.Head != "" && r.Seq != 0 && !r.EnqueuedAt.IsZero() {
			owner = v2ClaimID(*r, c.bot, archived)
		}
		for id, matches := range local {
			if _, duplicate := owners[id]; duplicate || !matches {
				owners[id] = ""
			} else {
				owners[id] = owner
			}
		}
	}
	record(st.Round(c.round.Repo, c.round.PR), false)
	for i := range st.Archive {
		record(&st.Archive[i], true)
	}
	return owners
}

func (c expiredV2Claim) triggerBodies(cfg Config) []string {
	if c.bot == dialect.NormalizeBotName(cfg.Bot) {
		return nil
	}
	// A reviewer or its configured command may have been removed.
	// Include the registry default even with an explicit empty override.
	bodies := cfg.coCommandBodies()[c.bot]
	if cb, ok := cfg.knownCoBot(c.bot); ok && sameBot(cb.Login, c.bot) {
		bodies = append(bodies, cb.Command)
		if co, ok := dialect.CoReviewerByName(cb.Name); ok {
			bodies = append(bodies, co.Command)
			bodies = append(bodies, co.TriggerAliases...)
		}
	}
	for i := range bodies {
		bodies[i] = strings.TrimSpace(bodies[i])
	}
	slices.Sort(bodies)
	return slices.DeleteFunc(slices.Compact(bodies), func(body string) bool { return body == "" })
}

func expiredV2ClaimBlock(st *State, repo string, now time.Time) error {
	for _, c := range expiredV2Claims(st, repo, now) {
		return fmt.Errorf("%s still has a %s trigger claim, inspect with crq debug recover-v2-write %s",
			QueueKey(c.round.Repo, c.round.PR), c.bot, c.id)
	}
	return nil
}

func findV2Claim(st *State, id string, now time.Time) (expiredV2Claim, error) {
	var found expiredV2Claim
	for _, c := range expiredV2Claims(st, "", now) {
		if c.id != id {
			continue
		}
		if found.id != "" {
			return expiredV2Claim{}, errors.New("ambiguous expired v2 claim")
		}
		found = c
	}
	r := found.round
	if found.id == "" || r.PR <= 0 || r.Head == "" || r.Seq == 0 || r.EnqueuedAt.IsZero() || !validRepoSlug(r.Repo) || r.Repo != NormalizeRepo(r.Repo) ||
		found.bot == "" || found.bot != dialect.NormalizeBotName(found.bot) {
		return expiredV2Claim{}, errors.New("unknown, changed or unexpired v2 claim")
	}
	return found, nil
}

func (c expiredV2Claim) blocked(st *State, now time.Time) string {
	r := c.round
	// ByHost identifies a reservation, not the later co-review poster.
	// Fence-aware writers persist a separate receipt before any POST.
	if len(v3LaggingWriters(st, now)) != 0 || st.Leader != nil && st.Leader.ExpiresAt.After(now) && strings.TrimSpace(st.Leader.Owner) == "" {
		return "cannot verify that all active v2 writers record their pending writes"
	}
	if _, exists := st.V2PendingWrites[c.id]; exists || pendingWriteBlock(st, r.Repo) != nil {
		return "reconcile pending v2 writes for this repository first"
	}
	if _, missing := st.RepoMissing(r.Repo); missing || st.ResolveRepo(r.Repo) != r.Repo || v3Fenced(st, r.Repo) || slices.Contains(st.V3PrimaryRepos, r.Repo) {
		return "repository ownership changed"
	}
	current := st.Round(r.Repo, r.PR)
	if current != nil && (current.Active() || archivedTriggerPostClaimed(current, now)) ||
		slices.Contains(st.BusyPulls(r.Repo, now), r.PR) || st.FireSlot != nil && st.FireSlot.Key == QueueKey(r.Repo, r.PR) {
		return "the pull request still has a live owner or trigger"
	}
	for i := range st.Archive {
		other := &st.Archive[i]
		if other.Repo == r.Repo && other.PR == r.PR && archivedTriggerPostClaimed(other, now) {
			return "another trigger for the pull request is still active"
		}
	}
	return ""
}

func (s *Service) recoverV2Claim(ctx context.Context, st *State, out V2WriteEvidence, confirmed bool, reason string) (V2WriteEvidence, error) {
	now := s.clock().UTC()
	c, err := findV2Claim(st, out.ID, now)
	if err != nil {
		return out, err
	}
	r := c.round
	admin, err := s.administers(ctx, r.Repo)
	if err != nil {
		return out, err
	}
	if !admin {
		return out, errNotAdministered
	}
	triggers := c.triggerBodies(s.cfgFor(*st, r.Repo))
	if len(triggers) == 0 {
		return out, errors.New("cannot verify this co-reviewer's trigger under current policy")
	}
	var actor struct {
		Viewer     struct{ Login string }
		Repository struct{ NameWithOwner, ViewerPermission string }
	}
	owner, name, _ := strings.Cut(r.Repo, "/")
	const query = `query($owner:String!, $name:String!){
		viewer { login }
		repository(owner:$owner,name:$name) { nameWithOwner viewerPermission }
	}`
	if err := s.gh.GraphQL(ctx, query, map[string]any{"owner": owner, "name": name}, &actor); err != nil {
		return out, err
	}
	out.Actor = actor.Viewer.Login
	if !validOwnerLogin(out.Actor) || actor.Repository.ViewerPermission != "ADMIN" || !strings.EqualFold(actor.Repository.NameWithOwner, r.Repo) {
		return out, errors.New("cannot verify this repository and its GitHub administrator")
	}
	co := r.Co(c.bot)
	out.Write = pendingWrite{Repo: r.Repo, PR: r.PR, Head: r.Head, Bot: c.bot, At: *co.ClaimedAt, Action: "co-review"}
	out.Blocked = c.blocked(st, now)
	comments, err := s.gh.ListIssueComments(ctx, r.Repo, r.PR)
	if err != nil {
		return out, err
	}
	owners := c.commandOwners(st)
	seen := make(map[int64]bool)
	for _, comment := range comments {
		if !slices.Contains(triggers, strings.TrimSpace(comment.Body)) || !comment.CreatedAt.IsZero() && comment.CreatedAt.Before(out.Write.At.Truncate(time.Second)) {
			continue
		}
		out.Comments = append(out.Comments, comment.ID)
		if owners[comment.ID] == "" || seen[comment.ID] || comment.CreatedAt.IsZero() ||
			!strings.EqualFold(comment.User.Login, out.Actor) || !comment.CreatedAt.Equal(comment.UpdatedAt) {
			out.Blocked = "verify the authorship and delivery of the matching command before recovery"
		}
		seen[comment.ID] = true
	}
	if !confirmed {
		return out, nil
	}
	if out.Blocked != "" {
		return out, errors.New(out.Blocked)
	}
	_, err = s.store.Update(ctx, func(current *State) error {
		now := s.clock().UTC()
		again, err := findV2Claim(current, out.ID, now)
		if err != nil {
			return err
		}
		if why := again.blocked(current, now); why != "" {
			return errors.New(why)
		}
		if !slices.Equal(triggers, again.triggerBodies(s.cfgFor(*current, r.Repo))) {
			return errors.New("reviewer policy changed during inspection")
		}
		bindings := again.commandOwners(current)
		for _, id := range out.Comments {
			if bindings[id] != owners[id] {
				return errors.New("trigger receipt changed during inspection")
			}
		}
		again.round.ClearCoClaim(again.bot)
		if again.archive >= 0 {
			current.Archive[again.archive] = again.round
		} else {
			current.Rounds[QueueKey(r.Repo, r.PR)] = again.round
		}
		return nil
	})
	if err == nil {
		out.Recovered, out.Reason = true, reason
		if s.log != nil {
			s.log.Printf("v2 claim %s reconciled by %s: %q", out.ID, out.Actor, reason)
		}
	}
	return out, err
}
