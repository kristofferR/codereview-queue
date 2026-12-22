package autofix

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

const reviewSchema = `{
  "type":"object", "required":["result","reviewed","findings"], "additionalProperties":false,
  "properties":{
    "result":{"type":"string","enum":["clean","findings","unavailable"]},
    "reviewed":{"type":"array","items":{"type":"integer"}},
    "findings":{"type":"array","items":{
      "type":"object","required":["file","line","title","detail"],"additionalProperties":false,
      "properties":{"file":{"type":"integer"},"line":{"type":"integer"},"title":{"type":"string"},"detail":{"type":"string"}}
    }}
  }
}`

// ReviewResult contains no worker-supplied routing fields. The coordinator
// alone attaches a request, receipt and timestamp to a queued result.
type ReviewResult struct {
	Result   string       `json:"result"`
	Findings []v3.Finding `json:"findings,omitempty"`
	Body     string       `json:"body,omitempty"`
}

func (r ReviewInput) Review(ctx context.Context, m Model, reviewer string, until time.Time) (ReviewResult, error) {
	if err := m.ValidateCodex(); err != nil {
		return ReviewResult{}, err
	}
	if len(r.prompt) == 0 || reviewer == "" || until.IsZero() {
		return ReviewResult{}, errors.New("review requires an input, reviewer and deadline")
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	data, err := codexResponse(ctx, m, r.prompt, reviewSchema, until)
	if err != nil {
		return ReviewResult{}, err
	}
	return r.result(reviewer, data)
}

func (r ReviewInput) result(reviewer string, data []byte) (ReviewResult, error) {
	bad := errors.New("expected a complete review with findings only on lines the model was shown")
	var status string
	var reviewed []int
	var findings []json.RawMessage
	fields := map[string]any{"result": &status, "reviewed": &reviewed, "findings": &findings}
	if len(data) > 64<<10 || !utf8.Valid(data) || strictFields(data, fields) != nil || len(fields) != 0 ||
		(status != "clean" && status != "findings" && status != "unavailable") ||
		(status == "findings") != (len(findings) > 0) || len(findings) > 32 {
		return ReviewResult{}, bad
	}
	seen := make(map[int]bool)
	for _, id := range reviewed {
		if id < 1 || id > len(r.seen) || seen[id] {
			return ReviewResult{}, bad
		}
		seen[id] = true
	}
	if status != "unavailable" && (len(seen) == 0 || len(seen) != len(r.seen)) {
		return ReviewResult{}, bad
	}
	out := ReviewResult{Result: status}
	var notes strings.Builder
	ids := make(map[string]bool)
	for _, raw := range findings {
		var file, line int
		var title, detail string
		fields := map[string]any{"file": &file, "line": &line, "title": &title, "detail": &detail}
		if strictFields(raw, fields) != nil || len(fields) != 0 || !seen[file] ||
			!shown(r.seen[file-1], line) ||
			len(title) > 240 || strings.TrimSpace(title) == "" || strings.ContainsAny(title, "\r\n\x00") ||
			strings.TrimSpace(detail) == "" || strings.ContainsRune(detail, 0) {
			return ReviewResult{}, bad
		}
		path := r.scope.Files[file-1]
		hash := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%d\x00%s", reviewer, r.scope.Head, path, line, title))
		id := fmt.Sprintf("local:%x", hash[:12])
		if ids[id] {
			return ReviewResult{}, bad
		}
		ids[id] = true
		out.Findings = append(out.Findings, v3.Finding{ID: id, Title: title, Head: r.scope.Head, Path: path, Line: line})
		fmt.Fprintf(&notes, "%s (%s)\n%s\n\n", title, id, detail)
	}
	missing := listNotShown(r.scope.NotShown)
	switch {
	case status == "unavailable":
		notes.WriteString("The model could not complete the review.\n\n")
	case status == "clean" && slices.ContainsFunc(r.scope.NotShown, func(m NotShown) bool { return m.BlocksClean }):
		// It found nothing in what it saw. That says nothing about the rest.
		out.Result = "unavailable"
		notes.WriteString("The model found nothing in the files it saw, but some text changes could not be shown to it.\n\n")
	}
	if missing != "" {
		notes.WriteString("Changed but not shown to the model: " + missing)
	}
	out.Body = strings.TrimSpace(notes.String())
	return out, nil
}

// shown accepts a line the model was given, or zero if there is none.
func shown(lines []span, line int) bool {
	return line == 0 && len(lines) == 0 || slices.ContainsFunc(lines, func(s span) bool { return line >= s.from && line <= s.to })
}
