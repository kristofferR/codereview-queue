package writer

import (
	"cmp"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

type timelineView struct {
	Now       time.Time      `json:"now"`
	From      time.Time      `json:"from"`
	To        time.Time      `json:"to"`
	Reviewers []reviewerLane `json:"reviewers"`
	Agents    []agentSpan    `json:"agents"`
}

type reviewerLane struct {
	Name     string        `json:"name"`
	Title    string        `json:"title"`
	Slots    int           `json:"slots"`
	Requests []requestSpan `json:"requests"`
	Blocked  []blockedSpan `json:"blocked"`
	Planned  []plannedSpan `json:"planned"`
}

type requestSpan struct {
	Key      string    `json:"key"`
	Title    string    `json:"title"`
	Commit   string    `json:"commit"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end,omitzero"`
	State    string    `json:"state"`
	Expected time.Time `json:"expected,omitzero"`
}

type blockedSpan struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type plannedSpan struct {
	Key   string    `json:"key"`
	Title string    `json:"title"`
	Start time.Time `json:"start,omitzero"`
	End   time.Time `json:"end,omitzero"`
}

type agentSpan struct {
	Key     string    `json:"key"`
	Title   string    `json:"title"`
	Name    string    `json:"name,omitempty"`
	Machine string    `json:"machine,omitempty"`
	Runner  string    `json:"runner"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end,omitzero"`
}

type activityView struct {
	Items []activityItem `json:"items"`
	Next  uint64         `json:"next,omitempty"`
}

type activityItem struct {
	Seq   uint64    `json:"seq"`
	At    time.Time `json:"at"`
	Kind  string    `json:"kind"`
	Level string    `json:"level,omitempty"`
	Key   string    `json:"key,omitempty"`
	Repo  string    `json:"repo,omitempty"`
	Title string    `json:"title,omitempty"`
	Who   string    `json:"who,omitempty"`
	Text  string    `json:"text"`
}

func (c *control) historyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/timeline", func(w http.ResponseWriter, r *http.Request) {
		back, err := number(r, "minutes", 60, 1, 24*60)
		ahead, wrong := number(r, "ahead", 45, 0, 12*60)
		if err := cmp.Or(err, wrong); err != nil {
			fail(w, err)
			return
		}
		c.readJSON(w, func(s *v3.State, now time.Time) (any, error) {
			return c.board(s, now).timeline(time.Duration(back)*time.Minute, time.Duration(ahead)*time.Minute), nil
		})
	})
	mux.HandleFunc("GET /api/activity", func(w http.ResponseWriter, r *http.Request) {
		limit, err := number(r, "limit", 50, 1, 200)
		before, wrong := number(r, "before", 0, 1, 1<<62)
		if err := cmp.Or(err, wrong); err != nil {
			fail(w, err)
			return
		}
		q := r.URL.Query()
		repo, pr, one := strings.Cut(strings.ToLower(q.Get("key")), "#")
		c.readJSON(w, func(s *v3.State, _ time.Time) (any, error) {
			about := func(v3.Activity) bool { return true }
			if one {
				key := s.CurrentRepo(repo) + "#" + pr
				about = func(a v3.Activity) bool { return a.Key == key }
			} else if place := strings.ToLower(q.Get("repo")); place != "" {
				place = s.CurrentRepo(place)
				about = func(a v3.Activity) bool { return a.Repo == place || strings.HasPrefix(a.Key, place+"#") }
			}
			return activityOf(s, about, uint64(before), limit), nil
		})
	})
}

// number reads one whole number from the query.
func number(r *http.Request, name string, otherwise, least, most int) (int, error) {
	text := r.URL.Query().Get(name)
	if text == "" {
		return otherwise, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < least || n > most {
		return 0, errors.New(name + " is a number from " + strconv.Itoa(least) + " to " + strconv.Itoa(most))
	}
	return n, nil
}

// activityOf lists what happened, newest first. What one record did stays on
// one page, so the next one can begin with an earlier record.
func activityOf(s *v3.State, about func(v3.Activity) bool, before uint64, limit int) activityView {
	view := activityView{Items: []activityItem{}}
	for _, a := range slices.Backward(s.Activity()) {
		if before != 0 && a.Seq >= before || !about(a) {
			continue
		}
		if n := len(view.Items); n >= limit && view.Items[n-1].Seq != a.Seq {
			view.Next = view.Items[n-1].Seq
			break
		}
		text, level := a.Says()
		item := activityItem{Seq: a.Seq, At: a.At, Kind: a.Kind, Level: level, Key: a.Key, Repo: a.Repo, Who: a.Who, Text: text}
		if j := s.Jobs[a.Key]; j != nil {
			item.Title = j.Pull.Title
		}
		view.Items = append(view.Items, item)
	}
	return view
}

func (b *board) timeline(back, ahead time.Duration) timelineView {
	view := timelineView{Now: b.now, From: b.now.Add(-back), To: b.now.Add(ahead), Reviewers: []reviewerLane{}, Agents: []agentSpan{}}
	lanes := map[string]*reviewerLane{}
	for _, r := range b.reviewers() {
		view.Reviewers = append(view.Reviewers, reviewerLane{Name: r.Name, Title: r.Title, Slots: r.Slots, Requests: []requestSpan{}, Blocked: []blockedSpan{}, Planned: []plannedSpan{}})
	}
	for i := range view.Reviewers {
		lanes[view.Reviewers[i].Name] = &view.Reviewers[i]
	}
	for _, key := range b.s.Keys() {
		j := b.s.Jobs[key]
		for _, r := range b.requests(j) {
			if lane := lanes[r.reviewer]; lane != nil && (r.End.IsZero() || !r.End.Before(view.From)) {
				lane.Requests = append(lane.Requests, r.requestSpan)
			}
		}
		if w := j.Work; w != nil && w.Runner != "stack" && !w.Claimed.IsZero() {
			a := agentSpan{Key: key, Title: j.Pull.Title, Name: w.Agent, Machine: w.Machine, Runner: w.Runner, Start: w.Claimed}
			if w.Runner != "manual" {
				a.Machine = w.Host
			}
			if until := w.LeaseEnd(); w.Acknowledged || w.Terminal() {
				a.End = cmp.Or(w.Ended, w.Updated)
			} else if !b.now.Before(until) {
				a.End = until
			}
			if a.End.IsZero() || !a.End.Before(view.From) {
				view.Agents = append(view.Agents, a)
			}
		}
	}
	for name, lane := range lanes {
		slices.SortStableFunc(lane.Requests, func(x, y requestSpan) int { return x.Start.Compare(y.Start) })
		for _, s := range b.s.Blocked(name, view.From) {
			lane.Blocked = append(lane.Blocked, blockedSpan(s))
		}
		for _, p := range b.plan[name] {
			if !p.Start.After(view.To) {
				lane.Planned = append(lane.Planned, plannedSpan{p.Key(), b.s.Jobs[p.Key()].Pull.Title, p.Start, p.End})
			}
		}
	}
	slices.SortStableFunc(view.Agents, func(x, y agentSpan) int { return x.Start.Compare(y.Start) })
	return view
}

type askedSpan struct {
	reviewer string
	requestSpan
}

// requests lists what reviewers did or do on a pull request.
func (b *board) requests(j *v3.Job) []askedSpan {
	var out []askedSpan
	var next time.Time // when the commit after this one came
	if j.Pull.Closed {
		next = j.Updated
	}
	for _, round := range b.s.Rounds(j.Pull.Key()) {
		if next.IsZero() && round.Head != j.Pull.Head { // written by a program that kept no time for the newer one
			next = j.Updated
		}
		for _, r := range round.Reviews {
			span := askedSpan{r.Reviewer, requestSpan{Key: j.Pull.Key(), Title: j.Pull.Title, Commit: r.Head, Start: r.Asked, End: r.Answered, State: verdicts[r.Result]}}
			if span.Start.IsZero() {
				span.Start = r.Began
			}
			if span.Start.IsZero() { // nobody saw it begin
				span.Start = cmp.Or(r.Answered, r.Seen)
			}
			if span.Start.IsZero() {
				continue
			}
			slot, held := b.s.ReviewSlot(r.Request, b.now)
			switch {
			case !span.End.IsZero():
			case r.Result == "retry" || r.Result == "failed" || r.Result == "unavailable":
				if span.End = r.Seen; span.End.IsZero() {
					continue
				}
			case r.Result != "running" && !round.Cancelled.IsZero():
				span.End, span.State = round.Cancelled, "unanswered"
				if span.End.Before(span.Start) { // it was on its way then
					span.End = span.Start
				}
			case next.IsZero() && (held || r.Result == "running"):
				span.Expected, _ = b.s.Expected(r.Request, b.pace(r.Reviewer), b.now)
			default: // until its slot was given back, or nobody waited for it any more
				span.State = "unanswered"
				if span.End = slot; span.End.IsZero() {
					span.End = span.Start.Add(time.Hour)
				}
				if !next.IsZero() && next.Before(span.End) {
					span.End = next
				}
			}
			if span.End.IsZero() || !span.End.Before(span.Start) {
				out = append(out, span)
			}
		}
		if came := cmp.Or(round.Came, round.Started); !came.IsZero() {
			next = came
		}
	}
	return out
}
