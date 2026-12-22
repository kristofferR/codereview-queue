package github

import (
	"reflect"
	"testing"
)

func TestMergeGate(t *testing.T) {
	pass := func(name string) CISeen { return CISeen{Name: name, State: CIPass} }
	cases := []struct {
		name     string
		in       MergeSeen
		failed   []string
		pending  []string
		conflict bool
		behind   bool
		wait     string
		blocked  string
	}{
		{name: "green and clean", in: MergeSeen{CI: []CISeen{pass("test")}, State: "clean"}},
		{name: "nothing observed is not a gate", in: MergeSeen{}},
		{
			// Every check gates, not only required ones: a repository whose only
			// required check lints the description still has tests that matter.
			name:   "a failing optional check fails",
			in:     MergeSeen{CI: []CISeen{pass("lint"), {Name: "test", State: CIFail}}, Required: []string{"lint"}, State: "unstable"},
			failed: []string{"test"},
		},
		{
			// push and pull_request runs of one job share a name.
			name:   "duplicate names keep the worst",
			in:     MergeSeen{CI: []CISeen{pass("test"), {Name: "test", State: CIFail}}},
			failed: []string{"test"},
		},
		{
			name:    "a required check that has not reported is pending",
			in:      MergeSeen{CI: []CISeen{pass("test")}, Required: []string{"build"}, State: "blocked"},
			pending: []string{"build"},
			wait:    "waiting for CI: build",
		},
		{name: "unreadable CI waits", in: MergeSeen{CIUnknown: true, State: "clean"}, wait: "could not read CI for this head"},
		{name: "mergeability still computing", in: MergeSeen{State: "unknown"}, wait: "waiting for GitHub to compute mergeability"},
		{
			name: "unreadable threads cannot rule a person out",
			in:   MergeSeen{State: "clean", ThreadsUnknown: true},
			wait: "could not read review threads, so a person's open thread cannot be ruled out",
		},
		{name: "conflict", in: MergeSeen{State: "dirty"}, conflict: true},
		{name: "behind a strict base", in: MergeSeen{State: "behind"}, behind: true},
		{name: "draft", in: MergeSeen{State: "draft"}, blocked: "the pull request is a draft"},
		{
			name:    "protection blocks a green PR",
			in:      MergeSeen{CI: []CISeen{pass("test")}, State: "blocked"},
			blocked: "branch protection still blocks merging (a required check, a required approval, or another rule)",
		},
		{
			// The failure is a finding first; dismissing it must not make the
			// PR read as done while GitHub still refuses it.
			name:    "a failed required check stays blocked",
			in:      MergeSeen{CI: []CISeen{{Name: "test", State: CIFail}}, Required: []string{"test"}, State: "blocked"},
			failed:  []string{"test"},
			blocked: "branch protection still blocks merging (a required check, a required approval, or another rule)",
		},
		{
			name:    "changes requested",
			in:      MergeSeen{State: "clean", ChangesRequested: []string{"alice"}},
			blocked: "changes requested by alice",
		},
		{
			name:    "a person's open thread",
			in:      MergeSeen{State: "clean", PersonThreads: []string{"https://x/1"}},
			blocked: "1 unresolved review thread(s) from people: https://x/1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := MergeGate(tc.in)
			var failed []string
			for _, c := range g.Failed {
				failed = append(failed, c.Name)
			}
			if !reflect.DeepEqual(failed, tc.failed) || !reflect.DeepEqual(g.Pending, tc.pending) ||
				g.Conflict != tc.conflict || g.Behind != tc.behind || g.Wait != tc.wait || g.Blocked != tc.blocked {
				t.Errorf("MergeGate = failed %v pending %v conflict %t behind %t wait %q blocked %q",
					failed, g.Pending, g.Conflict, g.Behind, g.Wait, g.Blocked)
			}
		})
	}
}
