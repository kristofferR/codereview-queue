package upgrade

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
)

type object = map[string]any

func at(minute int) time.Time { return time.Date(2026, 12, 1, 10, minute, 0, 0, time.UTC) }

func history(t *testing.T, st object) (*History, error) {
	t.Helper()
	st["v"], st["rev"] = 7, 1
	if st["rounds"] == nil {
		st["rounds"] = object{}
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	old, err := readV2(data)
	if err != nil {
		t.Fatal(err)
	}
	return readHistory(old, catalog.Reviewers(), "coderabbitai[bot]", func(repo string) bool { return repo == "o/r" }, at(60))
}

func round(pr int, phase string, extra object) object {
	r := object{"repo": "o/r", "pr": pr, "head": "abcdef123", "phase": phase, "seq": 4, "enqueued_at": at(10)}
	for k, v := range extra {
		r[k] = v
	}
	return r
}

// What 2.x asked for must never be asked again, and what it finished must
// not look unfinished.
func TestHistoryKeepsWhatWasAsked(t *testing.T) {
	asked := func(reviewer string, id int64, minute int) v3.ImportedCommand {
		return v3.ImportedCommand{Reviewer: reviewer, Head: "abcdef123", ID: id, At: at(minute)}
	}
	for name, tc := range map[string]struct {
		round object
		want  v3.ImportedJob
	}{
		"a review still running": {
			round(1, "reviewing", object{"command_id": 11, "fired_at": at(20), "cobots": object{"chatgpt-codex-connector": object{"command_id": 12, "commanded_at": at(21)}}}),
			v3.ImportedJob{Head: "abcdef123", Commands: []v3.ImportedCommand{asked("coderabbit", 11, 20), asked("codex", 12, 21)}},
		},
		"a finished round keeps its old reservation": {
			round(1, "completed", object{"command_id": 11, "fired_at": at(20), "token": "old"}),
			v3.ImportedJob{Head: "abcdef123", Finalized: true, Commands: []v3.ImportedCommand{asked("coderabbit", 11, 20)}},
		},
		"finished, then the reviewers changed": {
			round(1, "completed", object{"reviewers_changed": true}),
			v3.ImportedJob{Head: "abcdef123"},
		},
		"waiting for its turn": {
			round(1, "awaiting_retry", object{"retry_at": at(70), "dispatch_hold_retry_at": at(80)}),
			v3.ImportedJob{Head: "abcdef123", Queued: true, Sequence: 4, RetryAt: at(80)},
		},
		"stopped while posting": {
			round(1, "reserved", object{"token": "t"}),
			v3.ImportedJob{Head: "abcdef123", Queued: true, Sequence: 4, Uncertain: true},
		},
		"stopped while posting to a co-reviewer": {
			round(1, "reviewing", object{"cobots": object{"cursor": object{"claimed_at": at(20), "seen_active_at": at(5)}}}),
			v3.ImportedJob{Head: "abcdef123", Uncertain: true, KnownActive: []string{"bugbot"}},
		},
		"a request without a date": {
			round(1, "completed", object{"posted_commands": []object{{"id": 13, "bot": "coderabbitai[bot]"}}}),
			v3.ImportedJob{Head: "abcdef123", Finalized: true, Uncertain: true, Commands: []v3.ImportedCommand{{Reviewer: "coderabbit", ID: 13}}},
		},
		"only a co-reviewer was asked": {
			round(1, "reviewing", object{"co_only": true, "command_id": 12, "fired_at": at(20), "cobots": object{"chatgpt-codex-connector": object{"command_id": 12, "commanded_at": at(20)}}}),
			v3.ImportedJob{Head: "abcdef123", Commands: []v3.ImportedCommand{asked("codex", 12, 20)}},
		},
		"a clock ahead of ours": {
			round(1, "reviewing", object{"command_id": 11, "fired_at": at(65)}),
			v3.ImportedJob{Head: "abcdef123", Commands: []v3.ImportedCommand{asked("coderabbit", 11, 60)}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := history(t, object{"rounds": object{"o/r#1": tc.round}})
			if err != nil {
				t.Fatal(err)
			}
			if got := h.Jobs["o/r#1"]; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestHistoryOutlivesTheRound(t *testing.T) {
	merged := round(3, "abandoned", object{"note": "merged", "cobots": object{"cursor": object{"answered_at": at(1)}}})
	h, err := history(t, object{
		"rounds":            object{"o/r#1": round(1, "completed", nil), "p/other#9": object{"repo": "p/other", "pr": 9, "head": "x", "phase": "fired"}},
		"archive":           []object{round(1, "abandoned", object{"head": "1111111", "command_id": 20, "fired_at": at(2)}), merged},
		"written_commands":  object{"o/r#1": []object{{"id": 20, "bot": "coderabbitai", "at": at(3)}, {"id": 21, "bot": "coderabbitai", "at": at(4)}}},
		"tidied_commands":   object{"o/r#2": []object{{"id": 30, "bot": "cursor[bot]", "at": at(5)}}},
		"reviewed_heads":    object{"o/r#1": []string{"2222222", "1111111", "2222222"}},
		"co_answers":        object{"o/r#2": object{"cursor": at(6)}},
		"v2_pending_writes": object{"w": object{"repo": "o/r", "pr": 4}},
		"holds":             object{"o/r#5": object{"reason": " waiting on the API "}, "p/other#9": object{"reason": "elsewhere"}},
		"work_claims":       object{"o/r#1": object{"by": "mac", "expires_at": at(90)}},
		"last_fired":        at(50), "account": object{"blocked_until": at(75)},
		"co_unable": object{
			"greptile-apps": object{"o": object{"at": at(30), "answered_at": at(20), "manual": true, "reason": "no credits"}},
			"cursor":        object{"o": object{"at": at(30), "answered_at": at(40), "back_at": at(41)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	one := h.Jobs["o/r#1"]
	// Two records of one comment agree on its commit and its earliest time.
	want := []v3.ImportedCommand{{Reviewer: "coderabbit", Head: "1111111", ID: 20, At: at(2)}, {Reviewer: "coderabbit", ID: 21, At: at(4)}}
	if !reflect.DeepEqual(one.Commands, want) || one.Uncertain || !slices.Equal(one.ReviewedHeads, []string{"1111111", "2222222"}) {
		t.Fatalf("archived requests: %+v", one)
	}
	if two := h.Jobs["o/r#2"]; !two.Uncertain || !slices.Equal(two.KnownActive, []string{"bugbot"}) {
		t.Fatalf("a request with no round behind it: %+v", two)
	}
	if len(h.Jobs["o/r#3"].KnownActive) != 0 || !h.Jobs["o/r#4"].Uncertain {
		t.Fatalf("merged %+v, interrupted write %+v", h.Jobs["o/r#3"], h.Jobs["o/r#4"])
	}
	if !h.Jobs["o/r#5"].Hold || h.Holds["o/r#5"] != "waiting on the API" || len(h.Holds) != 1 {
		t.Fatalf("holds: %+v", h.Holds)
	}
	if len(h.Notes) != 1 || !strings.Contains(h.Notes[0], "o/r#1") {
		t.Fatalf("notes: %v", h.Notes)
	}
	if !h.Last.Equal(at(50)) || !h.Until.Equal(at(75)) {
		t.Fatalf("pacing %v, cooldown %v", h.Last, h.Until)
	}
	if out := []v3.Outage{{Reviewer: "greptile", Owner: "o", Since: at(30), Manual: true, Means: "marked out by hand: no credits"}}; !reflect.DeepEqual(h.Outages, out) {
		t.Fatalf("accounts out: %+v", h.Outages)
	}
	if back := []v3.Outage{{Reviewer: "bugbot", Owner: "o", Back: at(41)}}; !reflect.DeepEqual(h.Returns, back) {
		t.Fatalf("accounts back: %+v", h.Returns)
	}
}

func TestHistoryRefusesWhatItCannotCarry(t *testing.T) {
	for want, st := range map[string]object{
		"still running":    {"rounds": object{"o/r#1": round(1, "completed", object{"dispatch": object{"host": "box", "heartbeat": at(55)}})}},
		"contradicts":      {"rounds": object{"o/r#1": round(1, "completed", object{"command_id": 5, "fired_at": at(1)}), "o/r#2": round(2, "completed", object{"command_id": 5, "fired_at": at(1)})}},
		"unknown state":    {"rounds": object{"o/r#1": round(1, "levitating", nil)}},
		"another pull":     {"rounds": object{"o/r#2": round(1, "completed", nil)}},
		"no usable commit": {"rounds": object{"o/r#1": round(1, "completed", object{"head": ""})}},
	} {
		if _, err := history(t, st); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	if _, err := readV2([]byte(`{"v":8,"rounds":{}}`)); err == nil {
		t.Error("read a layout it does not know")
	}
}
