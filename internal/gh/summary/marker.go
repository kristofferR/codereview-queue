// Package summary defines the ownership envelope shared by the report
// renderer and the single-attempt GitHub writer.
package summary

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const Marker = "<!-- crq:v3:summary "

const (
	noteStart = "> [!NOTE]\n> 🤖 **"
	noteEnd   = " responding on behalf of Kristoffer**\n\n"
)

// Described introduces the only text in a report that a model wrote.
const Described = "Written by the model named above, from the diff alone:"

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+-]{0,79}$`)

// Note attributes text that a model wrote. A comment without any has none.
func Note(model string) (string, error) {
	if model == "" {
		return "", nil
	}
	if !modelName.MatchString(model) || strings.TrimSpace(model) != model {
		return "", errors.New("invalid report attribution model")
	}
	return noteStart + model + noteEnd, nil
}

var archiveEscaper = strings.NewReplacer(
	"&", "&amp;", "<", "&lt;", ">", "&gt;", "@", "&#64;", "#", "&#35;", " ", "&#32;",
)

// Archived keeps commands, mentions and markup literal inside <pre><code>.
func Archived(text string) string { return archiveEscaper.Replace(text) }

// Block is one archived comment and the line that introduces it.
type Block struct {
	Caption string
	Payload string // as escaped by Archived
}

func (b Block) String() string {
	return b.Caption + "\n<pre><code>" + b.Payload + "</code></pre>\n"
}

// Blocks lists the archived comments in a report. Only the renderer's
// standalone HTML blocks can witness a public copy. Reject unknown markup
// rather than counting text inside an HTML comment, a fenced example, or an
// unclosed wrapper. The caller strips the envelope.
func Blocks(text string) ([]Block, bool) {
	const open, close = "<pre><code>", "</code></pre>"
	var blocks []Block
	var caption string
	details := false
	for text != "" {
		if rest, ok := strings.CutPrefix(text, open); ok {
			payload, tail, closed := strings.Cut(rest, close)
			if !closed || payload == "" || strings.Contains(payload, "<") || tail != "" && tail[0] != '\n' {
				return nil, false
			}
			blocks = append(blocks, Block{caption, payload})
			caption, text = "", strings.TrimPrefix(tail, "\n")
			continue
		}
		line, rest, _ := strings.Cut(text, "\n")
		text = rest
		switch {
		case line == "<details>" && !details:
			details = true
			title, after, _ := strings.Cut(text, "\n")
			inner, start := strings.CutPrefix(title, "<summary>")
			inner, end := strings.CutSuffix(inner, "</summary>")
			if !start || !end || strings.ContainsAny(inner, "<\r") {
				return nil, false
			}
			text = after
		case line == "</details>" && details:
			details = false
		case strings.ContainsAny(line, "<\r") || strings.Contains(line, "```") || strings.Contains(line, "~~~"):
			return nil, false
		case line != "":
			caption = line
		}
	}
	return blocks, !details
}

func HasArchive(payload, body string) bool {
	blocks, ok := Blocks(payload)
	return ok && slices.ContainsFunc(blocks, func(b Block) bool { return b.Payload == Archived(body) })
}

// PreservesArchive prevents a later update from erasing the last public
// copy of a cleaned-up comment. Review order can change between renders.
func PreservesArchive(previous, next string) bool {
	before, ok := Blocks(previous)
	after, valid := Blocks(next)
	if !ok || !valid {
		return false
	}
	counts := make(map[string]int)
	for _, b := range after {
		counts[b.Payload]++
	}
	for _, b := range before {
		if counts[b.Payload]--; counts[b.Payload] < 0 {
			return false
		}
	}
	return true
}

func Stamp(key, prologue, payload string) string {
	payload = strings.TrimRight(payload, "\n")
	digest := sha256.Sum256([]byte(key + "\n" + prologue + payload))
	return fmt.Sprintf("%s%s%x -->\n%s", prologue, Marker, digest, payload)
}

// Parse authenticates the shape and digest. The caller still has to
// verify GitHub authorship and the content expected for this operation.
func Parse(key, body string) (prologue, payload string, ok bool) {
	before, after, found := strings.Cut(body, Marker)
	if !found || strings.Contains(after, Marker) {
		return "", "", false
	}
	if before != "" {
		model := strings.TrimSuffix(strings.TrimPrefix(before, noteStart), noteEnd)
		note, err := Note(model)
		if err != nil || note != before {
			return "", "", false
		}
	}
	_, payload, found = strings.Cut(after, "\n")
	if !found || payload == "" || body != Stamp(key, before, payload) {
		return "", "", false
	}
	return before, payload, true
}
