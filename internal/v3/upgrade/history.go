package upgrade

import (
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
	// Holds are the reasons people gave, by pull request.
	Holds map[string]string
	// Last and Until are the metered reviewer's last request and cooldown.
	Primary     string
	Last, Until time.Time
	Outages     []v3.Outage
	Returns     []v3.Outage // accounts that were out and came back
	// Answered and Noticed date each account's last answer and last notice
	// that it cannot review, by account key.
	Answered, Noticed map[string]time.Time
	Notes             []string
}

const dispatchTTL = 10 * time.Minute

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

// readHistory reads what is worth keeping for the repositories that wanted
// selects. now bounds timestamps another machine may have written ahead of it.
func readHistory(st *v2State, reviewers map[string]v3.Reviewer, primaryLogin string, wanted func(repo string) bool, now time.Time) (*History, error) {
	h := &History{Jobs: map[string]v3.ImportedJob{}, Holds: map[string]string{}, Answered: map[string]time.Time{}, Noticed: map[string]time.Time{}}
	byBot := map[string]string{}
	for name, r := range reviewers {
		if r.Login != "" {
			byBot[bot(r.Login)] = name
		}
	}
	h.Primary = byBot[bot(primaryLogin)]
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

	var live []string
	busy := func(key string, d *v2Dispatch) {
		if d != nil && selected(key) && now.Sub(d.Heartbeat) < dispatchTTL {
			live = append(live, key+" on "+d.Host)
		}
	}
	for key, d := range st.Dispatches {
		busy(key, &d)
	}
	for key, r := range st.Rounds {
		busy(key, r.Dispatch)
	}
	if len(live) > 0 {
		slices.Sort(live)
		return nil, fmt.Errorf("a fix session is still running, stop crq autofix and let it finish: %s", strings.Join(slices.Compact(live), ", "))
	}
	for _, key := range slices.Sorted(maps.Keys(st.WorkClaims)) {
		if c := st.WorkClaims[key]; selected(key) && c.ExpiresAt.After(now) {
			h.Notes = append(h.Notes, fmt.Sprintf("%s is being worked on (%s). That agent keeps its checkout and claims the pull request again with crq next", key, c.By))
		}
	}

	for key, hold := range st.Holds {
		if selected(key) {
			edit(key, func(j *v3.ImportedJob) { j.Hold = true })
			h.Holds[key] = strings.TrimSpace(hold.Reason)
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
	uncertain := func(key string) { edit(key, func(j *v3.ImportedJob) { j.Uncertain = true }) }
	for key, r := range st.Rounds {
		if repo, ok := pullKey(key); !ok || key != v3.Key(strings.ToLower(r.Repo), r.PR) {
			return nil, fmt.Errorf("the round for %q names another pull request", key)
		} else if !wanted(repo) {
			continue
		}
		if !v2Head.MatchString(r.Head) {
			return nil, fmt.Errorf("%s has no usable commit", key)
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
	rounds := slices.Collect(maps.Values(st.Rounds))
	for i, r := range append(rounds, st.Archive...) {
		key := v3.Key(strings.ToLower(r.Repo), r.PR)
		if !selected(key) || !v2Head.MatchString(r.Head) {
			continue
		}
		if x.round(key, r) && i < len(rounds) {
			uncertain(key)
		}
		if !r.merged() {
			for login, co := range r.CoBots {
				if !co.SeenActiveAt.IsZero() || !co.AnsweredAt.IsZero() {
					active(key, login)
				}
			}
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
	for _, w := range st.PendingWrites {
		if key := v3.Key(strings.ToLower(w.Repo), w.PR); selected(key) {
			uncertain(key)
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
				j.Uncertain = true
			}
			if c.At.IsZero() {
				c.Head = "" // never invent when it was asked
			}
			j.Commands = append(j.Commands, c.ImportedCommand)
		})
	}

	h.Last = past(st.LastFired)
	hold := st.SlotHoldUntil
	if st.FireSlot != nil && st.FireSlot.HoldUntil.After(hold) {
		hold = st.FireSlot.HoldUntil
	}
	if !st.SlotLastFired.IsZero() {
		h.Last = past(st.SlotLastFired) // LastFired only mirrors the slot
	}
	for _, until := range []time.Time{st.Account.BlockedUntil, hold} {
		if until.After(now) && until.After(h.Until) {
			h.Until = until.UTC()
		}
	}
	h.accounts(st, byBot, wanted, past)
	return h, nil
}

func (h *History) accounts(st *v2State, byBot map[string]string, wanted func(string) bool, past func(time.Time) time.Time) {
	owners := map[string]bool{}
	for repo := range st.Enrolled {
		if owner, _, _ := strings.Cut(repo, "/"); wanted(repo) {
			owners[owner] = true
		}
	}
	for key := range h.Jobs {
		owner, _, _ := strings.Cut(key, "/")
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
			o.Back = n.At
			for _, at := range []time.Time{n.RestoredAt, n.BackAt} {
				if at.After(n.At) {
					o.Back = at
				}
			}
			o.Back = past(o.Back)
			h.Returns = append(h.Returns, o)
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
