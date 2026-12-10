package crq

import (
	"strings"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// autoReviewSkip says why fleet auto-review leaves a pull request alone, or ""
// when it does not. Every unattended path that enqueues, previews or fixes asks
// this one question, so a rule cannot be honoured by one and missed by another.
// Manual `crq loop` and `crq review` never ask it.
func (c Config) autoReviewSkip(author, body string, labels []string, draft bool) string {
	switch {
	case c.SkipAuthors[dialect.NormalizeBotName(strings.ToLower(author))]:
		return "author is skipped"
	case c.SkipsReview(body):
		return "carries the skip marker"
	case c.hasSkipLabel(labels):
		return "carries a skip label"
	case draft && !c.ReviewDrafts:
		return "is a draft"
	}
	return ""
}

func (c Config) hasSkipLabel(labels []string) bool {
	for _, label := range labels {
		if c.SkipLabels[strings.ToLower(strings.TrimSpace(label))] {
			return true
		}
	}
	return false
}

// SkipsReview reports whether a pull request body asks the fleet not to review
// it.
//
// The marker has to be USED, not merely mentioned. A pull request that
// documents the marker — inside backticks, in the paragraph explaining what it
// does — was silently excluded from review and from fix sessions by the very
// text describing the feature. It went unreviewed for a day and nothing said
// why: the skip is a `continue`, so there is no round, no event and no log line
// to find.
//
// So code spans and fenced blocks are removed before looking. That is where a
// mention lives and an instruction does not: an instruction is an HTML comment
// in the prose, which is exactly what survives this.
func (c Config) SkipsReview(body string) bool {
	marker := c.SkipMarker
	if marker == "" {
		return false
	}
	return containsUnescapedMarker(stripCode(body), marker)
}

// containsUnescapedMarker distinguishes an HTML comment from a Markdown
// example written as \<!-- ... -->. Backslashes only escape ASCII punctuation,
// so configured prose markers keep their literal substring semantics.
func containsUnescapedMarker(body, marker string) bool {
	for from := 0; ; {
		offset := strings.Index(body[from:], marker)
		if offset < 0 {
			return false
		}
		at := from + offset
		if !markdownPunctuation(marker[0]) {
			return true
		}
		slashes := 0
		for i := at - 1; i >= 0 && body[i] == '\\'; i-- {
			slashes++
		}
		if slashes%2 == 0 {
			return true
		}
		// The next occurrence may overlap this one. Advance one byte, not one
		// marker, or an escaped prefix can hide a later unescaped match.
		from = at + 1
	}
}

func markdownPunctuation(b byte) bool {
	return strings.ContainsRune(`!"#$%&'()*+,-./:;<=>?@[\]^_`+"`"+`{|}~`, rune(b))
}

// stripCode removes fenced blocks, indented blocks and inline code spans from
// Markdown. Delimiter runs are significant in fenced blocks and spans: a
// four-backtick fence may contain triple backticks, and a double-backtick span
// may contain a single literal backtick.
func stripCode(body string) string {
	return stripCodeSpans(stripIndentedCode(stripFencedCode(body)))
}

func stripFencedCode(body string) string {
	var out strings.Builder
	var fence byte
	fenceLen := 0
	fenceQuoteDepth := 0
	// A fence is measured from its CONTAINER, not from the left edge. Inside a
	// list item the content column is already indented, so a documented block
	// written under "- Example" sits four or more absolute columns in and was
	// rejected as an opener — while the indented-code pass kept it, because
	// relative to the list it is not indented at all. The marker inside then
	// survived both passes and opted the pull request out of review.
	var listIndents []int
	for _, line := range strings.SplitAfter(body, "\n") {
		content, quoteDepth := markdownBlockQuoteContent(line)
		if fence == 0 {
			listIndents = trackListContainer(content, listIndents)
		}
		delimiter, run, tail, ok := markdownFence(dedent(content, containerIndentOf(listIndents)))
		if fence == 0 {
			if ok && (delimiter != '`' || !strings.Contains(tail, "`")) {
				fence, fenceLen = delimiter, run
				fenceQuoteDepth = quoteDepth
				if strings.HasSuffix(line, "\n") {
					out.WriteByte('\n')
				}
				continue
			}
			out.WriteString(line)
			continue
		}

		// A fenced block inside a block quote ends with that container. Do not
		// swallow following prose merely because its eventual fence resembles
		// a closing delimiter.
		if quoteDepth < fenceQuoteDepth {
			fence, fenceLen, fenceQuoteDepth = 0, 0, 0
			if ok && (delimiter != '`' || !strings.Contains(tail, "`")) {
				fence, fenceLen, fenceQuoteDepth = delimiter, run, quoteDepth
				if strings.HasSuffix(line, "\n") {
					out.WriteByte('\n')
				}
				continue
			}
			out.WriteString(line)
			continue
		}
		if quoteDepth == fenceQuoteDepth && ok && delimiter == fence && run >= fenceLen && strings.TrimSpace(tail) == "" {
			fence, fenceLen, fenceQuoteDepth = 0, 0, 0
		}
		if strings.HasSuffix(line, "\n") {
			out.WriteByte('\n')
		}
	}
	return out.String()
}

// markdownBlockQuoteContent removes CommonMark block-quote container markers
// so block constructs such as fenced code are recognized relative to their
// container. It also returns the nesting depth so a fence cannot outlive the
// quote that contains it.
func markdownBlockQuoteContent(line string) (string, int) {
	depth := 0
	for {
		start := 0
		for start < len(line) && start < 3 && line[start] == ' ' {
			start++
		}
		if start >= len(line) || line[start] != '>' {
			return line, depth
		}
		start++
		if start < len(line) && (line[start] == ' ' || line[start] == '\t') {
			start++
		}
		line = line[start:]
		depth++
	}
}

func stripIndentedCode(body string) string {
	type containerState struct {
		inParagraph bool
		listIndents []int
	}
	var out strings.Builder
	states := []containerState{{}}
	currentDepth := 0
	for _, line := range strings.SplitAfter(body, "\n") {
		content, depth := markdownBlockQuoteContent(line)
		effectiveDepth := depth
		if depth < currentDepth && strings.TrimSpace(content) != "" && states[currentDepth].inParagraph {
			// CommonMark permits a block-quote paragraph to continue lazily
			// without another `>` marker. Keep processing that line in the
			// active child container rather than mistaking its indentation for
			// an outer code block.
			effectiveDepth = currentDepth
		}
		if effectiveDepth > currentDepth {
			for len(states) <= effectiveDepth {
				states = append(states, containerState{})
			}
			for d := currentDepth + 1; d <= effectiveDepth; d++ {
				states[d] = containerState{}
			}
		}
		currentDepth = effectiveDepth
		state := &states[effectiveDepth]
		if strings.TrimSpace(content) == "" {
			out.WriteString(line)
			state.inParagraph = false
			continue
		}
		indent := markdownIndent(content)
		for len(state.listIndents) > 0 && indent < state.listIndents[len(state.listIndents)-1] {
			state.listIndents = state.listIndents[:len(state.listIndents)-1]
		}
		containerIndent := 0
		if len(state.listIndents) > 0 {
			containerIndent = state.listIndents[len(state.listIndents)-1]
		}
		if contentIndent, ok := markdownListContentIndent(content, containerIndent); ok {
			state.listIndents = append(state.listIndents, contentIndent)
			out.WriteString(line)
			state.inParagraph = continuesMarkdownParagraph(content)
			continue
		}
		relativeIndent := indent - containerIndent
		if relativeIndent >= 4 {
			// Indentation cannot interrupt a CommonMark paragraph. Without a
			// preceding blank line this is paragraph continuation, not an
			// indented code block. Indentation is relative to the active list
			// container: four absolute spaces can be ordinary list-item content.
			if state.inParagraph {
				out.WriteString(line)
				continue
			}
			if strings.HasSuffix(line, "\n") {
				out.WriteByte('\n')
			}
			continue
		}
		out.WriteString(line)
		state.inParagraph = continuesMarkdownParagraph(content)
	}
	return out.String()
}

// markdownListContentIndent returns the column where a list item's content
// starts. CommonMark measures an indented code block from that column, not from
// the left edge of the document.
func markdownListContentIndent(line string, containerIndent int) (int, bool) {
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	column, at := leadingIndent(line)
	if column < containerIndent || column-containerIndent > 3 || at >= len(line) {
		return 0, false
	}
	start := at
	switch line[at] {
	case '-', '+', '*':
		at++
	default:
		digits := 0
		for at < len(line) && line[at] >= '0' && line[at] <= '9' && digits < 9 {
			at++
			digits++
		}
		if digits == 0 || at >= len(line) || (line[at] != '.' && line[at] != ')') {
			return 0, false
		}
		at++
	}
	markerWidth := at - start
	if at == len(line) {
		return column + markerWidth + 1, true
	}
	if line[at] != ' ' && line[at] != '\t' {
		return 0, false
	}
	padding := 0
	for at < len(line) && (line[at] == ' ' || line[at] == '\t') {
		next := padding + 1
		if line[at] == '\t' {
			currentColumn := column + markerWidth + padding
			next = padding + 4 - currentColumn%4
		}
		if next > 4 {
			break
		}
		padding = next
		at++
	}
	if padding == 0 || (at < len(line) && (line[at] == ' ' || line[at] == '\t')) {
		padding = 1
	}
	return column + markerWidth + padding, true
}

func leadingIndent(line string) (columns, bytes int) {
	for bytes < len(line) {
		switch line[bytes] {
		case ' ':
			columns++
		case '\t':
			columns += 4 - columns%4
		default:
			return columns, bytes
		}
		bytes++
	}
	return columns, bytes
}

func continuesMarkdownParagraph(line string) bool {
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	indent := markdownIndent(line)
	if indent > 3 || indent >= len(line) {
		return false
	}
	text := line[indent:]
	if text[0] == '#' {
		end := 0
		for end < len(text) && text[end] == '#' {
			end++
		}
		if end <= 6 && (end == len(text) || text[end] == ' ' || text[end] == '\t') {
			return false
		}
	}
	return !markdownThematicBreak(text)
}

func markdownThematicBreak(text string) bool {
	var delimiter byte
	count := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case ' ', '\t':
			continue
		case '*', '-', '_':
			if delimiter == 0 {
				delimiter = text[i]
			}
			if text[i] != delimiter {
				return false
			}
			count++
		default:
			return false
		}
	}
	return count >= 3
}

func markdownIndent(line string) int {
	columns, _ := leadingIndent(line)
	return columns
}

// markdownFence recognizes a CommonMark fence delimiter: at most three leading
// spaces followed by a run of at least three backticks or tildes.
func markdownFence(line string) (delimiter byte, run int, tail string, ok bool) {
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	start := 0
	for start < len(line) && start < 3 && line[start] == ' ' {
		start++
	}
	if start >= len(line) || (line[start] != '`' && line[start] != '~') {
		return 0, 0, "", false
	}
	delimiter = line[start]
	end := start
	for end < len(line) && line[end] == delimiter {
		end++
	}
	if end-start < 3 {
		return 0, 0, "", false
	}
	return delimiter, end - start, line[end:], true
}

func stripCodeSpans(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		if text[i] != '`' || backtickEscaped(text, i) {
			out.WriteByte(text[i])
			i++
			continue
		}
		runEnd := i
		for runEnd < len(text) && text[runEnd] == '`' {
			runEnd++
		}
		run := runEnd - i
		closeEnd := matchingBacktickRun(text, runEnd, run)
		if closeEnd < 0 {
			out.WriteString(text[i:runEnd])
			i = runEnd
			continue
		}
		// Keep prose on either side from being joined into a false marker.
		out.WriteByte(' ')
		i = closeEnd
	}
	return out.String()
}

// matchingBacktickRun finds the run that CLOSES a span opened at start.
//
// Escaping is deliberately not consulted here. CommonMark does not process
// backslash escapes inside a code span, so `foo\` is closed by the backtick
// after the backslash — treating that one as escaped paired the opener with the
// NEXT span's opener instead, swallowing the real skip marker between them and
// letting a review fire on a pull request that had opted out.
func matchingBacktickRun(text string, start, want int) int {
	for i := start; i < len(text); {
		if text[i] != '`' {
			i++
			continue
		}
		end := i
		for end < len(text) && text[end] == '`' {
			end++
		}
		if end-i == want {
			return end
		}
		i = end
	}
	return -1
}

func backtickEscaped(text string, at int) bool {
	backslashes := 0
	for at > 0 && text[at-1] == '\\' {
		backslashes++
		at--
	}
	return backslashes%2 == 1
}

// trackListContainer maintains the stack of list-item content columns, so a
// fence can be recognised relative to the innermost one.
func trackListContainer(content string, indents []int) []int {
	if strings.TrimSpace(content) == "" {
		return indents
	}
	indent := markdownIndent(content)
	for len(indents) > 0 && indent < indents[len(indents)-1] {
		indents = indents[:len(indents)-1]
	}
	if at, ok := markdownListContentIndent(content, containerIndentOf(indents)); ok {
		return append(indents, at)
	}
	return indents
}

func containerIndentOf(indents []int) int {
	if len(indents) == 0 {
		return 0
	}
	return indents[len(indents)-1]
}

// dedent removes up to columns of leading whitespace, leaving the rest for the
// fence rules to judge. Anything shallower than the container is returned whole:
// it has left the list, and the caller's stack unwinds on the next line.
func dedent(line string, columns int) string {
	if columns <= 0 {
		return line
	}
	seen, at := 0, 0
	for at < len(line) && seen < columns {
		switch line[at] {
		case ' ':
			seen++
		case '\t':
			seen += 4 - seen%4
		default:
			return line
		}
		at++
	}
	return line[at:]
}
