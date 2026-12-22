package dispatch

import (
	"slices"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/github"
)

// RequestBody is the exact text of the comment behind a command.
func RequestBody(c v3.Command) (string, bool) {
	t, ok := Job{Receipt: c.Receipt, ReservedAt: c.ReservedAt, ConfirmationAfter: c.ConfirmationAfter}.trigger()
	return t.body, ok
}

// remember puts back the request comments the writer deleted. Every check
// then reads the same history as before, so deleting a comment can never
// make a request look like it was not made.
func (j Job) remember(v *github.DispatchView) {
	for _, c := range j.Removed {
		body, ok := RequestBody(c)
		if !ok || slices.ContainsFunc(v.Comments, func(seen github.DispatchComment) bool { return seen.ID == c.Outcome.CommentID }) {
			continue
		}
		comment := github.DispatchComment{Owner: strings.EqualFold(c.Outcome.Actor, v.Viewer), IssueComment: gh.IssueComment{
			ID: c.Outcome.CommentID, Body: body, CreatedAt: c.Outcome.CreatedAt, UpdatedAt: c.Outcome.CreatedAt}}
		comment.User.Login = c.Outcome.Actor
		v.Comments = append(v.Comments, comment)
	}
}
