package autofix

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	bad := errors.New("expected a complete review with findings only on supplied files")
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
		if id < 1 || id > len(r.lines) || seen[id] {
			return ReviewResult{}, bad
		}
		seen[id] = true
	}
	if status != "unavailable" && (len(seen) == 0 || len(seen) != len(r.lines)) {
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
			line < 0 || line > r.lines[file-1] || line == 0 && r.lines[file-1] > 0 ||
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
	out.Body = strings.TrimSpace(notes.String())
	return out, nil
}
