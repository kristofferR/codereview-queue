package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// CommentDeletion names one review request by everything that identifies it.
// A comment that differs in any of it is somebody's words and stays.
type CommentDeletion struct {
	Repo      string
	PR        int
	CommentID int64
	Author    string
	Body      string
}

var requestBody = regexp.MustCompile(`^[^\r\n]+\n\n<!-- crq:v3-review [0-9a-f]{40}(?:[0-9a-f]{24})? [a-z0-9-]+ [1-9][0-9]* [0-9]+ -->$`)

// Valid admits only the exact form of a request the writer posts. That the
// writer did post this one is for its reserved receipt to say.
func (d CommentDeletion) Valid() bool {
	return validReportRepo(d.Repo) && d.PR > 0 && d.CommentID > 0 && reportLogin.MatchString(d.Author) &&
		validCommentBody(d.Body) && requestBody.MatchString(d.Body)
}

// DeleteRequestOnce sends one deletion. It reads the comment right before and
// refuses unless it is exactly the one named. Only a CommentRefusal proves the
// comment is still there.
func (g *GitHub) DeleteRequestOnce(ctx context.Context, d CommentDeletion) error {
	credential := g.authToken()
	if g.gatewayURL != "" || credential == "" || !d.Valid() {
		return &CommentRefusal{Status: http.StatusBadRequest, Local: true}
	}
	path := fmt.Sprintf("/repos/%s/issues/comments/%d", repoPath(d.Repo), d.CommentID)
	var live struct {
		ID       int64
		Body     string
		IssueURL string `json:"issue_url"`
		User     struct{ Login, Type string }
	}
	read, cancel := context.WithTimeout(ctx, 25*time.Second)
	err := g.request(read, http.MethodGet, path, nil, &live)
	cancel()
	var throttle *RateLimitError
	switch {
	case errors.As(err, &throttle):
		until := throttle.Until.UTC()
		if !until.After(time.Now()) {
			until = time.Now().UTC().Add(2 * time.Minute)
		}
		return &CommentRefusal{Status: http.StatusTooManyRequests, Local: true, RetryAt: until}
	case err != nil || ctx.Err() != nil || live.ID != d.CommentID || live.Body != d.Body || live.User.Type != "User" ||
		!strings.EqualFold(live.User.Login, d.Author) || !strings.HasSuffix(strings.ToLower(live.IssueURL), strings.ToLower(fmt.Sprintf("/repos/%s/issues/%d", d.Repo, d.PR))):
		return &CommentRefusal{Status: http.StatusConflict, Local: true}
	}
	r, err := g.writeOnce(ctx, http.MethodDelete, g.apiBase+path, nil, credential)
	if err != nil {
		return err
	}
	if r.Status != http.StatusNoContent {
		return errors.New("could not confirm the deletion")
	}
	return nil
}
