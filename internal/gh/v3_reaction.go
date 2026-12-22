package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

type reactionRequest struct {
	Repo      string `json:"repo"`
	CommentID int64  `json:"comment_id"`
	Content   string `json:"content"`
}

// CheckReactionGateway verifies, without reacting, that this client can send a
// reaction once, as CheckCommentGateway does for comments.
func (g *GitHub) CheckReactionGateway(ctx context.Context) error {
	if g.gatewayURL == "" {
		return g.CheckCommentGateway(ctx)
	}
	_, err := g.commentGateway(ctx, http.MethodGet, "reaction", nil, http.StatusNoContent)
	return err
}

// ReactOnce adds one reaction to an issue comment. Like a comment, it is sent
// once and never retried after an ambiguous outcome.
func (g *GitHub) ReactOnce(ctx context.Context, repo string, commentID int64, content string) error {
	if g.gatewayURL == "" {
		return g.ForwardReactionOnce(ctx, repo, commentID, content)
	}
	payload, err := json.Marshal(reactionRequest{repo, commentID, content})
	if err != nil {
		return err
	}
	_, err = g.commentGateway(ctx, http.MethodPost, "reaction", payload, http.StatusCreated)
	return err
}

// ForwardReactionOnce is the server half of ReactOnce. It only adds the two
// reactions that answer a pull request command.
func (g *GitHub) ForwardReactionOnce(ctx context.Context, repo string, commentID int64, content string) error {
	if g.gatewayURL != "" || !validReportRepo(repo) || commentID < 1 || content != "+1" && content != "confused" {
		return &CommentRefusal{Status: http.StatusBadRequest, Local: true}
	}
	payload, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/repos/%s/issues/comments/%d/reactions", g.apiBase, repoPath(repo), commentID)
	r, err := g.writeOnce(ctx, http.MethodPost, url, payload, "")
	if err != nil {
		return err
	}
	// GitHub answers 200 when this account had already left the reaction.
	if r.Status != http.StatusCreated && r.Status != http.StatusOK {
		return fmt.Errorf("could not confirm the reaction (HTTP %d)", r.Status)
	}
	return nil
}
