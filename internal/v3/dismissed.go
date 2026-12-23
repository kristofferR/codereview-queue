package v3

import (
	"slices"
	"strings"
)

// Dismissal is a finding that somebody ruled out by hand, and why.
type Dismissal struct {
	Title  string `json:"title"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	Detail string `json:"detail,omitempty"` // what the reviewer wrote about it
	Reason string `json:"reason"`
}

// They share the model's input with the code under review.
const (
	maxDismissals     = 30
	maxDismissalBytes = 1000 // of one detail or reason
)

// Dismissed is what r's reviewer reported on this pull request, on any commit,
// and somebody dismissed. The latest comes first.
func (s *State) Dismissed(r Request) []Dismissal {
	j := s.Jobs[r.Key()]
	if j == nil {
		return nil
	}
	type report struct{ head, id string }
	reported := map[report][]Dismissal{}
	for _, review := range j.History {
		for _, f := range review.Findings {
			if id := (report{review.Head, f.ID}); review.Reviewer == r.Reviewer {
				reported[id] = append(reported[id], Dismissal{Title: f.Title, Path: f.Path, Line: f.Line, Detail: brief(review.detail(f))})
			}
		}
	}
	var out []Dismissal
	for _, ruling := range j.Resolutions {
		id := report{ruling.Head, ruling.ID}
		if again := reported[id]; len(again) > 0 {
			d := again[0]
			if d.Reason = brief(ruling.Reason); len(again) > 1 {
				reported[id] = again[1:] // the next ruling is about the next report of it
			}
			out = append(out, d)
		}
	}
	slices.Reverse(out)
	return out[:min(len(out), maxDismissals)]
}

func brief(text string) string {
	const cut = "…"
	if len(text) > maxDismissalBytes {
		text = strings.ToValidUTF8(text[:maxDismissalBytes-len(cut)], "") + cut
	}
	return text
}

// Section starts what a worker's report says about one finding. NotShown ends
// it, if there were files that the worker did not see.
func (f Finding) Section() string { return f.Title + " (" + f.ID + ")\n" }

const NotShown = "Changed but not shown to the model: "

// detail is what a worker's report says about f.
func (r Review) detail(f Finding) string {
	_, text, _ := strings.Cut(r.Body, f.Section())
	for _, next := range r.Findings {
		text, _, _ = strings.Cut(text, next.Section())
	}
	text, _, _ = strings.Cut(text, "\n\n"+NotShown)
	return strings.TrimSpace(text)
}
