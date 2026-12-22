package upgrade

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

// History is what the 2.x installation already asked for and spent. None of
// it is a verdict. It stops the new journal from asking twice.
type History struct {
	Jobs map[string]v3.ImportedJob
	// Holds are the reasons people gave, by pull request, also for
	// repositories a journal took over.
	Holds map[string]string
	// PrimaryOwner is the journal that holds the metered account for itself.
	PrimaryOwner string
	// Last and Until are the metered reviewer's last request and cooldown.
	Primary     string
	Last, Until time.Time
	Outages     []v3.Outage
	Returns     []v3.Outage // accounts that were out and came back
	// Answered and Noticed date each account's last answer and last notice
	// that it cannot review, by account key.
	Answered, Noticed map[string]time.Time
	// InService is the newest sign in 2.x that an account could review.
	InService map[string]time.Time
	Blockers  []string
	Notes     []string
}

const dispatchTTL = 10 * time.Minute

// transferHold is how 2.x parked its own queue while a journal took it over.
const transferHold = "queued work transferred to crq-v3"

// takenForGood marks a slot 2.x gave away with the metered account. It is
// ownership, not a cooldown.
var takenForGood = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

var v2Head = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// merged pull requests cannot reopen, so nothing on them can be asked again.
func (r v2Round) merged() bool {
	return r.Phase == "abandoned" && (r.Note == "merged" || r.Note == "pr merged")
}

func pullKey(key string) (repo string, ok bool) {
	repo, number, _ := strings.Cut(key, "#")
	n, err := strconv.Atoi(number)
	return repo, err == nil && n > 0 && v3.ValidRepo(repo) && key == v3.Key(repo, n)
}

// readHistory reads what is worth keeping for the repositories 2.x still
// reviews. A journal that took one over knows its history better. now bounds
// timestamps another machine may have written ahead of it.
func readHistory(st *v2State, set *Settings, now time.Time) (*History, error) {
	h := &History{Jobs: map[string]v3.ImportedJob{}, Holds: map[string]string{}, Answered: map[string]time.Time{}, Noticed: map[string]time.Time{}, InService: map[string]time.Time{}}
	wanted := func(repo string) bool {
		reviewed, _ := set.scope(repo)
		return reviewed
	}
	byBot := map[string]string{}
	for name, r := range set.Reviewers {
		if r.Login != "" {
			byBot[bot(r.Login)] = name
		}
	}
	h.Primary = set.Primary
	past := func(t time.Time) time.Time {
		if t.After(now) {
			return now
		}
		return t.UTC()
	}
	selected := func(key string) bool {
		repo, ok := pullKey(key)
		return ok && wanted(repo)
	}
	edit := func(key string, fn func(*v3.ImportedJob)) {
		j := h.Jobs[key]
		fn(&j)
		h.Jobs[key] = j
	}

	busy := map[string]string{}
	// An agent can work on a pull request that autoreview does not watch.
	ours := func(key string) bool {
		repo, ok := pullKey(key)
		return ok && set.Transferred[repo] == ""
	}
	running := func(key string, d *v2Dispatch) {
		if d != nil && ours(key) && now.Sub(d.Heartbeat) < dispatchTTL {
			busy[key] = "a fix session on " + d.Host
		}
	}
	for key, d := range st.Dispatches {
		running(key, &d)
	}
	for key, r := range st.Rounds {
		running(key, r.Dispatch)
	}
	for _, r := range st.Archive { // it goes on after its push replaced the round
		running(v3.Key(strings.ToLower(r.Repo), r.PR), r.Dispatch)
	}
	for key, c := range st.WorkClaims {
		if ours(key) && c.ExpiresAt.After(now) {
			busy[key] = "an agent (" + c.By + ")"
		}
	}
	for _, key := range slices.Sorted(maps.Keys(busy)) {
		h.Blockers = append(h.Blockers, fmt.Sprintf("%s is being worked on by %s, let it finish or run crq unclaim there", key, busy[key]))
	}

	for key, hold := range st.Holds {
		repo, ok := pullKey(key)
		reviewed, journal := set.scope(repo)
		if !ok || !reviewed && journal == "" || hold.By == "crq-v3" && hold.Reason == transferHold {
			continue
		}
		h.Holds[key] = cmp.Or(strings.TrimSpace(hold.Reason), "held in 2.x")
		if reviewed {
			edit(key, func(j *v3.ImportedJob) { j.Hold, j.HoldReason = true, h.Holds[key] })
		}
	}
	for key, heads := range st.ReviewedHeads {
		if selected(key) {
			edit(key, func(j *v3.ImportedJob) {
				for _, head := range heads {
					if v2Head.MatchString(head) && !slices.Contains(j.ReviewedHeads, head) {
						j.ReviewedHeads = append(j.ReviewedHeads, head)
					}
				}
				slices.Sort(j.ReviewedHeads)
			})
		}
	}
	active := func(key, login string) {
		if name := byBot[bot(login)]; name != "" {
			edit(key, func(j *v3.ImportedJob) {
				if !slices.Contains(j.KnownActive, name) {
					j.KnownActive = append(j.KnownActive, name)
					slices.Sort(j.KnownActive)
				}
			})
		}
	}

	x := commandIndex{byBot: byBot, primary: h.Primary, byID: map[int64]command{}, past: past}
	rounds := slices.Collect(maps.Values(st.Rounds))
	merged := map[string]bool{} // nothing can be asked there again
	for _, r := range append(rounds, st.Archive...) {
		if r.merged() {
			merged[v3.Key(strings.ToLower(r.Repo), r.PR)] = true
		}
	}
	uncertain := func(key string) {
		if !merged[key] {
			edit(key, func(j *v3.ImportedJob) { j.Uncertain = true })
		}
	}
	for key, r := range st.Rounds {
		repo, ok := pullKey(key)
		if !ok || key != v3.Key(strings.ToLower(r.Repo), r.PR) {
			return nil, fmt.Errorf("the round for %q names another pull request", key)
		} else if r.Phase == "fired" && r.CommandID > 0 && !r.CoOnly && ours(key) {
			// Its answer can concern the whole account, also from a repository
			// that is not watched. Only 2.x knows how to go on from here, and
			// does within minutes.
			h.Blockers = append(h.Blockers, fmt.Sprintf("%s was just asked for on %s and has not reacted yet. Start 2.x again until crq status shows it reviewing or waiting to retry", h.Primary, key))
		}
		if !wanted(repo) {
			continue
		}
		if !v2Head.MatchString(r.Head) {
			return nil, fmt.Errorf("%s has no usable commit", key)
		}
		if n := len(r.Dismissed); n > 0 && r.Phase != "abandoned" && h.Holds[key] == "" {
			// 2.x knew a finding only by a hash of its text. 3.0 would list it
			// again, and dismissing it again can buy another review.
			h.Blockers = append(h.Blockers, fmt.Sprintf("%s has %d findings dismissed in 2.x that cannot be carried over. Merge it, push to it or run crq hold on it", key, n))
		}
		edit(key, func(j *v3.ImportedJob) {
			j.Head, j.ConfirmationAfter, j.LastAttemptAt = r.Head, past(r.ConfirmationAfter), past(r.LastAttemptAt)
			switch r.Phase {
			case "queued", "awaiting_retry", "reserved":
				j.Queued, j.Sequence = true, r.Seq
				if j.RetryAt = r.RetryAt.UTC(); r.HeldRetryAt.After(j.RetryAt) {
					j.RetryAt = r.HeldRetryAt.UTC()
				}
			case "completed", "expired", "abandoned":
				j.Finalized = !r.ReviewersChanged
			}
		})
		switch r.Phase {
		case "reserved": // it may have posted without recording it
			uncertain(key)
		case "queued", "awaiting_retry":
			if r.Token != "" { // a finished round keeps an old one
				uncertain(key)
			}
		case "fired", "reviewing": // the commands below stay unanswered
		case "completed", "expired", "abandoned":
		default:
			return nil, fmt.Errorf("%s is in an unknown state %q", key, r.Phase)
		}
	}
	for _, r := range append(rounds, st.Archive...) {
		key := v3.Key(strings.ToLower(r.Repo), r.PR)
		if !selected(key) || !v2Head.MatchString(r.Head) {
			continue
		}
		// A post may still go through after its round was replaced.
		if x.round(key, r) {
			uncertain(key)
		}
		if !merged[key] {
			for login, co := range r.CoBots {
				if !co.SeenActiveAt.IsZero() || !co.AnsweredAt.IsZero() {
					active(key, login)
				}
			}
		}
	}
	answered := func(key, head, login string, at time.Time) {
		name := byBot[bot(login)]
		if at.IsZero() || name == "" {
			return
		}
		edit(key, func(j *v3.ImportedJob) {
			if at = past(at); !at.Before(j.Answered[name].Observed) {
				if j.Answered == nil {
					j.Answered = map[string]v3.Witness{}
				}
				j.Answered[name] = v3.Witness{Head: head, Observed: at}
			}
		})
	}
	for key, bots := range st.CoAnswers { // outlives the round that knew the commit
		for login, at := range bots {
			if selected(key) {
				answered(key, "an earlier commit", login, at)
			}
		}
	}
	for _, r := range append(rounds, st.Archive...) {
		key := v3.Key(strings.ToLower(r.Repo), r.PR)
		if !selected(key) || merged[key] {
			continue
		}
		answered(key, r.Head, r.PrimaryAnsweredBy, r.PrimaryAnsweredAt)
		for login, co := range r.CoBots {
			answered(key, r.Head, login, co.AnsweredAt)
		}
	}
	for _, index := range []map[string]map[string]time.Time{st.CoActivity, st.CoAnswers} {
		for key, bots := range index {
			for login, at := range bots {
				if selected(key) && !at.IsZero() {
					active(key, login)
				}
			}
		}
	}
	for _, index := range []map[string][]v2Command{st.Written, st.Tidied} {
		for key, posts := range index {
			if selected(key) {
				x.posts(key, "", posts)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(st.PendingWrites)) {
		w := st.PendingWrites[id]
		if key := v3.Key(strings.ToLower(w.Repo), w.PR); selected(key) && !w.Merged && !merged[key] {
			uncertain(key)
		} else if ours(key) {
			// Nobody would verify it, and it may be using the shared account.
			h.Blockers = append(h.Blockers, fmt.Sprintf("a comment on %s may have been sent, settle it with crq debug recover-v2-write %s", key, id))
		}
	}
	if len(x.conflicts) > 0 {
		slices.Sort(x.conflicts)
		return nil, fmt.Errorf("the 2.x state contradicts itself about these requests: %s", strings.Join(slices.Compact(x.conflicts), ", "))
	}
	for _, id := range slices.Sorted(maps.Keys(x.byID)) {
		c := x.byID[id]
		r, current := st.Rounds[c.key]
		edit(c.key, func(j *v3.ImportedJob) {
			// One without a commit from before this round is only history. A
			// newer one, or one without a date, may still be answered.
			if c.At.IsZero() || c.Head == "" && (!current || !c.At.Before(r.EnqueuedAt)) {
				j.Uncertain = !merged[c.key]
			}
			if c.At.IsZero() {
				c.Head = "" // never invent when it was asked
			}
			j.Commands = append(j.Commands, c.ImportedCommand)
		})
	}

	h.PrimaryOwner = st.PrimaryOwner
	h.Last = past(st.LastFired)
	if !st.SlotLastFired.IsZero() || st.LastFired.Equal(takenForGood) {
		h.Last = past(st.SlotLastFired) // LastFired only mirrors the slot
	}
	blocks := []time.Time{st.Account.BlockedUntil, st.SlotHoldUntil}
	if slot := st.FireSlot; slot != nil {
		blocks = append(blocks, slot.HoldUntil)
		if r, ok := st.Rounds[slot.Key]; ok && (r.Phase == "fired" || r.Phase == "reserved") {
			// Its review may still run, and only one may.
			sent := slot.Since
			if r.FiredAt.After(sent) {
				sent = r.FiredAt
			}
			blocks = append(blocks, sent.Add(time.Duration(set.Reviewers[h.Primary].Lease)))
		}
	}
	for _, until := range blocks {
		if until.After(now) && until.After(h.Until) && !until.Equal(takenForGood) {
			h.Until = until.UTC()
		}
	}
	h.accounts(st, set, byBot, past)
	return h, nil
}

func (h *History) accounts(st *v2State, set *Settings, byBot map[string]string, past func(time.Time) time.Time) {
	owners := map[string]bool{}
	for _, owner := range set.Owners {
		owners[owner] = true
	}
	for _, r := range set.Repos {
		owner, _, _ := strings.Cut(r.Repo, "/")
		owners[owner] = true
	}
	for _, login := range slices.Sorted(maps.Keys(st.CoUnable)) {
		name := byBot[bot(login)]
		for _, owner := range slices.Sorted(maps.Keys(st.CoUnable[login])) {
			n := st.CoUnable[login][owner]
			if name == "" || !owners[owner] || !v3.ValidRepo(owner+"/x") {
				continue
			}
			o := v3.Outage{Reviewer: name, Owner: owner}
			for _, at := range []time.Time{n.AnsweredAt, n.RestoredAt, n.BackAt} {
				later(h.InService, o.Key(), past(at))
			}
			later(h.Answered, o.Key(), past(n.AnsweredAt))
			if n.At.IsZero() {
				continue
			}
			if !n.Manual {
				later(h.Noticed, o.Key(), past(n.At))
			}
			if n.At.After(n.AnsweredAt) && n.At.After(n.RestoredAt) {
				o.Since, o.Manual, o.Means = past(n.At), n.Manual, "account cannot review"
				if co, ok := dialect.CoReviewerByName(strings.ToLower(login)); ok && co.UnableMeans != "" {
					o.Means = co.UnableMeans
				}
				if n.Manual {
					o.Means = strings.TrimSuffix("marked out by hand: "+strings.TrimSpace(n.Reason), ": ")
				} else if n.Repo != "" {
					o.Evidence = v3.Key(strings.ToLower(n.Repo), n.PR)
				}
				h.Outages = append(h.Outages, o)
				continue
			}
			// Only a recorded return retires what was asked before it. A
			// notice that was read after a newer answer never marked the
			// account out.
			for _, at := range []time.Time{n.RestoredAt, n.BackAt} {
				if at.After(n.At) && at.After(o.Back) {
					o.Back = past(at)
				}
			}
			if !o.Back.IsZero() {
				h.Returns = append(h.Returns, o)
			}
		}
	}
}

type command struct {
	key string
	v3.ImportedCommand
}

// commandIndex joins what several 2.x records say about the same comment.
type commandIndex struct {
	byBot     map[string]string
	primary   string
	byID      map[int64]command
	past      func(time.Time) time.Time
	conflicts []string
}

func (x *commandIndex) add(key, head, name string, id int64, at time.Time) {
	if id <= 0 || name == "" {
		return // a reviewer 3.0 does not know is never asked by it either
	}
	at = x.past(at)
	if prev, found := x.byID[id]; found {
		if prev.key != key || prev.Reviewer != name || prev.Head != "" && head != "" && prev.Head != head {
			x.conflicts = append(x.conflicts, key)
			return
		}
		if head == "" {
			head = prev.Head
		}
		if !prev.At.IsZero() && (at.IsZero() || prev.At.Before(at)) {
			at = prev.At
		}
	}
	x.byID[id] = command{key, v3.ImportedCommand{Reviewer: name, Head: head, ID: id, At: at}}
}

func (x *commandIndex) posts(key, head string, posts []v2Command) {
	for _, p := range posts {
		x.add(key, head, x.byBot[bot(p.Bot)], p.ID, p.At)
	}
}

// round indexes one round's requests and reports a post left half done.
func (x *commandIndex) round(key string, r v2Round) (interrupted bool) {
	x.posts(key, r.Head, r.Posted)
	x.add(key, r.Head, x.byBot[bot(dialect.CodexBotLogin)], r.CodexCommandID, r.CodexCommandedAt)
	interrupted = !r.CodexClaimedAt.IsZero()
	for login, co := range r.CoBots {
		interrupted = interrupted || !co.ClaimedAt.IsZero()
		x.add(key, r.Head, x.byBot[bot(login)], co.CommandID, co.CommandedAt)
	}
	if _, known := x.byID[r.CommandID]; !r.CoOnly || !known {
		// A round without a primary request can mirror its first trigger.
		x.add(key, r.Head, x.primary, r.CommandID, r.FiredAt)
	}
	return interrupted
}

// serviceTTL is how long 2.x considered a host's own report current.
const serviceTTL = 30 * time.Minute

// services lists what may still be running. A stopped service looks alive
// until its last report is old.
func (st *v2State) services(now time.Time) []string {
	var out []string
	if st.Leader.ExpiresAt.After(now) {
		out = append(out, "crq autoreview ("+st.Leader.Owner+")")
	}
	for name, h := range st.Hosts {
		for role, seen := range h.RoleSeen {
			if role != "serve" && now.Sub(seen) < serviceTTL {
				out = append(out, fmt.Sprintf("crq %s on %s, last seen %s", role, cmp.Or(h.Host, name), seen.UTC().Format(time.RFC3339)))
			}
		}
	}
	slices.Sort(out)
	return out
}
