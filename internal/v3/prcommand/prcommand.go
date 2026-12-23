// Package prcommand reads `/crq` commands from pull request comments and
// words the answers. A comment is untrusted. Only its first line is read,
// only the words listed here mean anything, and no other text is returned.
package prcommand

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/v3"
)

const (
	prefix = "/crq"

	Accepted = "+1"
	Refused  = "confused"
)

// Parse reports whether body is addressed to crq. A quote, a code block or an
// indented line is not, because the command has to open the comment. name is
// empty when crq is addressed without a command it knows. reviewer is still
// the person's text and must be matched against the policy before any use.
func Parse(body string) (name, reviewer string, ok bool) {
	line, _, _ := strings.Cut(body, "\n")
	words := strings.Fields(line)
	if !strings.HasPrefix(line, prefix) || words[0] != prefix || strings.Contains(body, "<!-- crq:") {
		return "", "", false
	}
	if len(words) == 1 {
		return "", "", true
	}
	args := words[2:]
	switch name = strings.ToLower(words[1]); name {
	case v3.CommandReview, v3.CommandExplain, v3.CommandResume, v3.CommandCancel:
		if len(args) == 0 {
			return name, "", true
		}
	case v3.CommandReReview:
		if len(args) == 0 {
			return name, "", true
		}
		if len(args) == 1 {
			return name, args[0], true
		}
	case v3.CommandStop:
		return name, "", true // the reason stays in the comment
	}
	return "", "", true
}

const syntax = "Use `/crq review`, `/crq re-review [reviewer]`, `/crq explain`, `/crq cancel`, `/crq stop [reason]` or `/crq resume` as the first line of a new comment."

var refusals = map[string]string{
	v3.RefusedEdited:          "crq does not run edited comments. Post the command as a new comment.",
	v3.RefusedUnknownCommand:  syntax,
	v3.RefusedUnknownReviewer: "No reviewer by that name is enabled on this pull request. `/crq explain` lists the ones that are.",
	v3.RefusedHeld:            "This pull request is on hold. `/crq resume` lifts the hold.",
	v3.RefusedNotHeld:         "This pull request is not on hold.",
	v3.RefusedNewerHold:       "The hold was placed after this comment was written. Post `/crq resume` again to lift it.",
	v3.RefusedOperatorHold:    "Only the crq operator can lift this hold.",
	v3.RefusedExcluded:        "crq does not ask for reviews on this pull request while it is a draft or excluded.",
	v3.RefusedBehind:          "The branch has to catch up with its base before crq asks for another review.",
	v3.RefusedNothingOwed:     "Every required reviewer has answered on this commit. `/crq re-review` asks for a fresh pass.",
	v3.RefusedFindings:        "Findings are still open. Once they are settled on this commit, crq asks for a fresh pass by itself.",
	v3.RefusedConfirmed:       "This commit already had its fresh pass. Push a new commit to get another review.",
	v3.RefusedOnePass:         "This repository reviews each commit once. Push a new commit to get another review.",
	v3.RefusedFixing:          "A fix is in progress on this pull request. Its commit gets a new review.",
	v3.RefusedNoAnswer:        "There is no review of this commit to repeat yet. `/crq review` asks for one.",
	v3.RefusedCannotAsk:       "crq cannot ask for this review again, because that reviewer only starts by itself. Push a new commit, or name another reviewer.",
	v3.RefusedMerging:         "This commit is already being merged, and crq cannot stop that any more.",
	v3.RefusedNoRound:         "No review of this commit is under way or due, so there is nothing to cancel.",
	v3.RefusedCancelled:       "The review round of this commit was cancelled. `/crq review` starts it again.",
	v3.RefusedNewerCommit:     "crq first saw the current commit after this comment was written. Post `/crq cancel` again to cancel the review round of this one.",
}

// Refusal words the reply to a command that did not run. It is empty for
// someone without write access, who gets no comment out of crq.
func Refusal(reason string) string { return refusals[reason] }

// Explain is the public part of `crq why`: the action, the reason and which
// required reviewers have not answered.
func Explain(d v3.Decision) string {
	reason := d.Reason
	if d.Hold != "" {
		reason = "on hold" // an operator's reason is not for the pull request
	} else if r := d.ToStart(); r != nil && strings.Contains(reason, r.Start) {
		reason = r.Name + " is a model reviewer that somebody has to start" // it may name another repository
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s** at %s: %s", d.Action, inert(d.Pull.Head[:min(12, len(d.Pull.Head))]), inert(reason))
	var pending, answered []string
	for _, r := range d.Reviewers {
		if r.AnsweredHead != "" {
			answered = append(answered, r.Name)
		} else if r.Mode == "required" {
			state := strings.ReplaceAll(r.Status, "_", " ")
			if !r.RetryAfter.IsZero() {
				state += " until " + r.RetryAfter.UTC().Format("2006-01-02 15:04 UTC")
			}
			pending = append(pending, r.Name+" ("+state+")")
		}
	}
	if len(pending) > 0 {
		b.WriteString("\n\nWaiting for: " + strings.Join(pending, ", "))
	}
	if len(answered) > 0 {
		b.WriteString("\n\nAnswered: " + strings.Join(answered, ", "))
	}
	return b.String()
}

// Body is the whole reply. The marker names the comment it answers and keeps
// crq from reading its own words as a command.
func Body(text string, commentID int64) string {
	return fmt.Sprintf("**crq** (automated reply)\n\n%s\n\n<!-- crq:v3-command-reply %d -->", text, commentID)
}

// inert makes text that someone else may have chosen, such as the name of a
// failed check, safe to post under crq's account. A code span renders no
// links, mentions or markup. Bots read the raw text, so it also cannot hold
// a marker, a mention or a review command.
func inert(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune("`@<>", r):
			return -1
		case !unicode.IsPrint(r):
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if startsReview(text) {
		return "see `crq why`"
	}
	if runes := []rune(text); len(runes) > 200 {
		text = string(runes[:200]) + "…"
	}
	if text == "" {
		return "see `crq why`"
	}
	return "`" + text + "`"
}

// startsReview reports text that would make a review bot start.
func startsReview(text string) bool {
	text = strings.ToLower(text)
	for _, source := range dialect.V3Sources() {
		commands := []string{source.Command}
		if co, ok := dialect.CoReviewerByName(source.Login); ok {
			commands = append(commands, co.TriggerAliases...)
		}
		for _, command := range commands {
			if command != "" && strings.Contains(text, strings.ToLower(command)) {
				return true
			}
		}
	}
	return false
}
