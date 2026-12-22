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
	set := &Settings{Primary: "coderabbit", Reviewers: catalog.Reviewers(), Repos: []v3.RepoSettings{{Repo: "o/r"}, {Repo: "o/moved"}}, Transferred: map[string]string{"o/moved": "v3-m"}}
	rabbit := set.Reviewers["coderabbit"]
	rabbit.Lease = v3.Duration(15 * time.Minute)
	set.Reviewers["coderabbit"] = rabbit
	return readHistory(old, set, at(60))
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
		"answered, then the commit changed": {
			round(1, "queued", object{"primary_answered_by": "coderabbitai", "primary_answered_at": at(7), "cobots": object{"cursor": object{"answered_at": at(8)}}}),
			v3.ImportedJob{Head: "abcdef123", Queued: true, Sequence: 4, KnownActive: []string{"bugbot"},
				Answered: map[string]v3.Witness{"coderabbit": {Head: "abcdef123", Observed: at(7)}, "bugbot": {Head: "abcdef123", Observed: at(8)}}},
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
		"rounds": object{"o/r#1": round(1, "completed", nil), "o/r#7": round(7, "abandoned", object{"note": "merged"}), "p/other#9": object{"repo": "p/other", "pr": 9, "head": "x", "phase": "fired"}},
		"archive": []object{round(1, "abandoned", object{"head": "1111111", "command_id": 20, "fired_at": at(2)}), merged,
			round(6, "abandoned", object{"cobots": object{"cursor": object{"claimed_at": at(1)}}}),
			round(7, "abandoned", object{"cobots": object{"cursor": object{"claimed_at": at(1)}}})},
		"written_commands":  object{"o/r#1": []object{{"id": 20, "bot": "coderabbitai", "at": at(3)}, {"id": 21, "bot": "coderabbitai", "at": at(4)}}},
		"tidied_commands":   object{"o/r#2": []object{{"id": 30, "bot": "cursor[bot]", "at": at(5)}}},
		"reviewed_heads":    object{"o/r#1": []string{"2222222", "1111111", "2222222"}},
		"co_answers":        object{"o/r#2": object{"cursor": at(6)}},
		"v2_pending_writes": object{"w": object{"repo": "o/r", "pr": 4}},
		"holds": object{"o/r#5": object{"reason": " waiting on the API "}, "p/other#9": object{"reason": "elsewhere"},
			"o/moved#1": object{"reason": "queued work transferred to crq-v3", "by": "crq-v3"}, "o/moved#2": object{"by": "op"}},
		"last_fired": at(50), "account": object{"blocked_until": at(75)},
		"co_unable": object{
			"greptile-apps": object{"o": object{"at": at(30), "answered_at": at(20), "manual": true, "reason": "no credits"}},
			"cursor":        object{"o": object{"at": at(30), "answered_at": at(40), "back_at": at(41)}},
			// Read after a newer answer, so it never marked the account out.
			"macroscopeapp": object{"o": object{"at": at(30), "answered_at": at(40)}},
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
	if two := h.Jobs["o/r#2"]; !two.Uncertain || !slices.Equal(two.KnownActive, []string{"bugbot"}) || !two.Answered["bugbot"].Observed.Equal(at(6)) {
		t.Fatalf("a request with no round behind it: %+v", two)
	}
	// Its round was replaced while a trigger was being sent.
	if !h.Jobs["o/r#6"].Uncertain || h.Jobs["o/r#7"].Uncertain {
		t.Fatalf("interrupted trigger %+v, on a merged one %+v", h.Jobs["o/r#6"], h.Jobs["o/r#7"])
	}
	if len(h.Jobs["o/r#3"].KnownActive) != 0 || !h.Jobs["o/r#4"].Uncertain {
		t.Fatalf("merged %+v, interrupted write %+v", h.Jobs["o/r#3"], h.Jobs["o/r#4"])
	}
	// A person's hold on a transferred repository is kept for the journal to
	// answer for. The barrier 2.x put there itself is not.
	if five := h.Jobs["o/r#5"]; !five.Hold || five.HoldReason != "waiting on the API" || len(h.Holds) != 2 || h.Holds["o/moved#2"] == "" {
		t.Fatalf("holds: %+v", h.Holds)
	}
	if len(h.Notes) != 0 || len(h.Blockers) != 0 {
		t.Fatalf("notes: %v, blockers %v", h.Notes, h.Blockers)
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
	if !h.InService["macroscope/o"].Equal(at(40)) || !h.InService["greptile/o"].Equal(at(20)) {
		t.Fatalf("accounts in service: %+v", h.InService)
	}
}

// The metered reviewer takes one request at a time, and 2.x wrote that down
// in more than one way.
func TestHistoryReadsTheMeteredSlot(t *testing.T) {
	forever := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	fired := object{"o/r#1": round(1, "fired", object{"command_id": 5, "fired_at": at(55)})}
	for name, tc := range map[string]struct {
		state       object
		last, until time.Time
		owner       string
	}{
		"a review in its slot":      {object{"rounds": fired, "last_fired": at(55), "fire_slot": object{"key": "o/r#1", "since": at(54)}}, at(55), at(70), ""},
		"answered, slot released":   {object{"rounds": object{"o/r#1": round(1, "reviewing", object{"command_id": 5, "fired_at": at(55)})}, "last_fired": at(55), "fire_slot": object{"key": "o/r#1", "since": at(54)}}, at(55), time.Time{}, ""},
		"held past its round":       {object{"last_fired": at(66), "fire_slot_hold_until": at(66), "fire_slot_hold_last_fired": at(51)}, at(51), at(66), ""},
		"given to a journal":        {object{"last_fired": forever, "fire_slot_hold_until": forever, "v3_primary_owner": "v3-m"}, time.Time{}, time.Time{}, "v3-m"},
		"given away, still blocked": {object{"last_fired": forever, "fire_slot_hold_until": forever, "v3_primary_owner": "v3-m", "account": object{"blocked_until": at(80)}}, time.Time{}, at(80), "v3-m"},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := history(t, tc.state)
			if err != nil {
				t.Fatal(err)
			}
			if !h.Last.Equal(tc.last) || !h.Until.Equal(tc.until) || h.PrimaryOwner != tc.owner {
				t.Fatalf("last %v until %v owner %q", h.Last, h.Until, h.PrimaryOwner)
			}
		})
	}
}

func TestHistoryWaitsForRunningWork(t *testing.T) {
	alive := object{"host": "box", "heartbeat": at(55)}
	for name, st := range map[string]object{
		"a fix session":                   {"rounds": object{"o/r#1": round(1, "completed", object{"dispatch": alive})}},
		"one that already pushed":         {"archive": []object{round(1, "abandoned", object{"dispatch": alive})}},
		"one without a round":             {"dispatches": object{"o/r#1": alive}},
		"an agent between two calls":      {"work_claims": object{"o/r#1": object{"by": "mac", "expires_at": at(90)}}},
		"an agent where nobody looks":     {"work_claims": object{"p/o/r#1": object{}, "p/unlisted#1": object{"by": "o/r#1", "expires_at": at(90)}}},
		"a request nobody reacted to":     {"rounds": object{"o/r#1": round(1, "fired", object{"command_id": 11, "fired_at": at(50)}), "o/r#2": round(2, "fired", object{"co_only": true, "command_id": 12, "fired_at": at(50)})}},
		"a comment sent elsewhere":        {"v2_pending_writes": object{"o/r#1": object{"repo": "p/other", "pr": 3}, "moved": object{"repo": "o/moved", "pr": 4}}},
		"one on a merged pull request":    {"v2_pending_writes": object{"w": object{"repo": "o/r", "pr": 1, "merged": true}}},
		"one that a merge caught up with": {"v2_pending_writes": object{"w": object{"repo": "o/r", "pr": 1}}, "archive": []object{round(1, "abandoned", object{"note": "merged"})}},
	} {
		h, err := history(t, st)
		if err != nil || len(h.Blockers) != 1 || !strings.Contains(h.Blockers[0], "o/r#1") {
			t.Errorf("%s: %+v, %v", name, h, err)
		}
	}
	// Its answer can concern the shared account, wherever it was asked.
	h, err := history(t, object{"rounds": object{"p/other#2": object{"repo": "p/other", "pr": 2, "head": "abcdef123", "phase": "fired", "command_id": 11},
		"o/moved#3": object{"repo": "o/moved", "pr": 3, "head": "abcdef123", "phase": "fired", "command_id": 12}}})
	if err != nil || len(h.Blockers) != 1 || !strings.Contains(h.Blockers[0], "asked for on p/other#2") {
		t.Errorf("a request where nobody looks: %+v, %v", h, err)
	}
	h, err = history(t, object{"work_claims": object{"o/r#1": object{"expires_at": at(59)}, "o/moved#1": object{"expires_at": at(90)}},
		"rounds": object{"o/r#2": round(2, "completed", object{"dismissed": object{"f1": "wrong", "f2": "fine"}}), "o/r#3": round(3, "abandoned", object{"dismissed": object{"f1": "wrong"}})}})
	if err != nil || len(h.Blockers) != 1 || !strings.Contains(h.Blockers[0], "o/r#2 has 2 findings") {
		t.Errorf("expired, foreign and dismissed: %+v, %v", h, err)
	}
	// Nothing happens on a held one until somebody looks at it.
	h, err = history(t, object{"holds": object{"o/r#2": object{"reason": "later"}}, "rounds": object{"o/r#2": round(2, "completed", object{"dismissed": object{"f1": "wrong"}})}})
	if err != nil || len(h.Blockers) != 0 {
		t.Errorf("held and dismissed: %+v, %v", h, err)
	}
}

func TestHistoryRefusesWhatItCannotCarry(t *testing.T) {
	for want, st := range map[string]object{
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
