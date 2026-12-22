package v3

import (
	"strings"
	"testing"
)

func TestDescriptionBelongsToOneCommit(t *testing.T) {
	j, p := nativeJournal(t)
	good := ChangeText{Target: p.Target, BaseBranch: p.BaseBranch, Model: "GPT-6-Astra", Before: "It crashed.", After: "It waits.", Points: []string{"More."}, Seen: 2, Files: 3}
	for reason, edit := range map[string]func(*ChangeText){
		"moved on":         func(c *ChangeText) { c.Head = strings.Repeat("f", 40) },
		"has moved on":     func(c *ChangeText) { c.BaseBranch = "release" },
		"full name":        func(c *ChangeText) { c.Model = "" },
		"model's full":     func(c *ChangeText) { c.Model = "GPT**\n@team" },
		"before and after": func(c *ChangeText) { c.After = strings.Repeat("x", 601) },
		"short, plain":     func(c *ChangeText) { c.Before = "two\nlines" },
		"number of files":  func(c *ChangeText) { c.Seen = 4 },
		"plain points":     func(c *ChangeText) { c.Points = []string{" "} },
		"plain before":     func(c *ChangeText) { c.Points = make([]string, 7) },
	} {
		bad := good
		edit(&bad)
		j.refuses(Event{ChangeText: &bad}, reason)
	}
	if j.s.Check(Event{Version: 20, At: j.s.Now, ChangeText: &good}) == nil {
		t.Fatal("an older journal version admitted a description")
	}
	j.record(Event{ChangeText: &good})
	for _, s := range j.both() {
		if got := s.Jobs[p.Key()].Described(); got == nil || got.After != good.After {
			t.Fatal("description lost")
		}
	}
	p.Head = strings.Repeat("f", 40)
	j.record(Event{Pull: &p, Snapshot: true})
	for _, s := range j.both() {
		if s.Jobs[p.Key()].Described() != nil {
			t.Fatal("described a commit the model never saw")
		}
	}
}
