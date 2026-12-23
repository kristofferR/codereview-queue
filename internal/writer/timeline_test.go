package writer

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// A request nobody ever answered does not run for ever.
func TestTimelineEndsWhatNobodyAnswered(t *testing.T) {
	q := newEvening(t)
	q.clock(20, 0)
	silent, pushed := q.pull("example/app", 300, "Never answered"), q.pull("example/app", 301, "Pushed meanwhile")
	silent.Labels, pushed.Labels = []string{"large"}, []string{"large"}
	q.see(silent)
	q.ask("codex", silent)
	q.ask("coderabbit", silent)
	start := q.at
	q.clock(20, 5)
	q.see(pushed)
	q.ask("codex", pushed)
	q.clock(20, 10)
	pushed.Head = strings.Repeat("e", 40)
	q.see(pushed)
	spans := func(name string) []string {
		view, out := (&control{}).board(q.s, q.at).timeline(12*time.Hour, 0), []string{}
		lane := view.Reviewers[slices.IndexFunc(view.Reviewers, func(l reviewerLane) bool { return l.Name == name })]
		for _, r := range lane.Requests {
			if strings.HasPrefix(r.Key, "example/app#30") {
				out = append(out, fmt.Sprint(r.Key, " ", r.State, " ", r.End.Format(time.TimeOnly)))
			}
		}
		return out
	}
	if got := spans("coderabbit"); !slices.Equal(got, []string{"example/app#300 asked 00:00:00"}) {
		t.Fatal(got)
	}
	if got := spans("codex"); !slices.Equal(got, []string{"example/app#300 asked 00:00:00", "example/app#301 unanswered 20:10:00"}) {
		t.Fatal(got)
	}
	q.clock(23, 0)
	q.do(v3.Event{Tick: true})
	if got, ends := spans("coderabbit"), start.Add(time.Hour).Format(time.TimeOnly); !slices.Equal(got, []string{"example/app#300 unanswered " + ends}) {
		t.Fatal(got, ends)
	}
}

func TestTimelineEndsWithTheWork(t *testing.T) {
	q := newEvening(t)
	q.clock(20, 0)
	p := q.pull("example/app", 302, "Conflicts")
	p.Merge, p.Conflict, p.Reason = "fix", true, "merge conflict"
	q.see(p, q.review(p, "codex", "clean"), q.review(p, "coderabbit", "running"))
	claim := v3.WorkEvent{Target: p.Target, Action: "claim", Host: "agent-1", Machine: "desk", Runner: "manual", Lease: v3.Duration(v3.ManualLease), FixBase: p.Head}
	receipt := q.do(v3.Event{Work: &claim})
	q.clock(20, 5)
	done := v3.WorkEvent{Target: p.Target, Action: "finished", Host: "agent-1", Receipt: receipt}
	q.do(v3.Event{Work: &done})
	q.clock(20, 25)
	done.Action = "ack"
	q.do(v3.Event{Work: &done})
	p.Head, p.Draft = strings.Repeat("e", 40), true // no round begins on a draft
	q.see(p)
	q.clock(20, 35)
	p.Title = "Conflicts, again"
	q.see(p) // which is no news about the commit before
	view := (&control{}).board(q.s, q.at).timeline(time.Hour, 0)
	if len(view.Agents) != 1 || view.Agents[0].End.Format("15:04") != "20:05" {
		t.Fatalf("%+v", view.Agents)
	}
	var got []string
	for _, lane := range view.Reviewers {
		for _, r := range lane.Requests {
			if r.Key == p.Key() {
				got = append(got, fmt.Sprint(lane.Name, " ", r.State, " ", r.Start.Format("15:04"), " ", r.End.Format("15:04")))
			}
		}
	}
	if !slices.Equal(got, []string{"coderabbit unanswered 20:00 20:25", "codex clean 20:00 20:00"}) {
		t.Fatal(got)
	}
}

func TestActivityComesInPages(t *testing.T) {
	q := newEvening(t)
	all := func(v3.Activity) bool { return true }
	whole := activityOf(q.s, all, 0, 200)
	if whole.Next != 0 || len(whole.Items) != len(q.s.Activity()) {
		t.Fatal(len(whole.Items), whole.Next)
	}
	var paged []activityItem
	for before := uint64(0); ; {
		page := activityOf(q.s, all, before, 3)
		paged = append(paged, page.Items...)
		if before = page.Next; before == 0 {
			break
		}
	}
	if !slices.Equal(paged, whole.Items) {
		t.Fatal("a page lost or repeated something", len(paged), len(whole.Items))
	}
	one := activityOf(q.s, func(a v3.Activity) bool { return a.Key == "example/app#80" }, 0, 50)
	var said []string
	for _, item := range slices.Backward(one.Items) {
		said = append(said, item.Text)
	}
	if got := strings.Join(said, ", "); got != "crq began to follow it, Asked Codex, Asked CodeRabbit, Codex found nothing, CodeRabbit found nothing, Merged" {
		t.Fatal(got)
	}
}

func TestHistoryRoutesReadTheirNumbers(t *testing.T) {
	c := &control{}
	mux := http.NewServeMux()
	c.historyRoutes(mux)
	for _, path := range []string{"timeline?minutes=0", "timeline?minutes=x", "timeline?ahead=-1", "activity?limit=0", "activity?limit=201", "activity?before=x"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/"+path, nil))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "is a number from") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}
