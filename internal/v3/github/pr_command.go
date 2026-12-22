package github

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// PersonComment is an issue comment by someone GitHub lists as an owner,
// member or collaborator. That alone does not show write access. The body is
// untrusted and must never be journaled.
type PersonComment struct {
	NodeID, Author, Body string
	ID                   int64
	CreatedAt            time.Time
	Edited               bool
}

func (s snapshot) personComments() []PersonComment {
	var out []PersonComment
	for _, c := range s.comments.Nodes {
		id, err := c.FullDatabaseID.Int64()
		if err != nil || id < 1 || c.ID == "" || c.Author.Type != "User" || c.Author.Login == "" || c.CreatedAt.IsZero() {
			continue
		}
		switch c.AuthorAssociation {
		case "OWNER", "MEMBER", "COLLABORATOR":
			out = append(out, PersonComment{NodeID: c.ID, Author: c.Author.Login, Body: c.Body, ID: id,
				CreatedAt: c.CreatedAt, Edited: !c.LastEditedAt.IsZero()})
		}
	}
	return out
}

const writeAccessQuery = `query CommandAccess($comment:ID!, $owner:String!, $name:String!, $login:String!) {
  node(id:$comment) {
    ... on IssueComment {
      fullDatabaseId body createdAt lastEditedAt
      author { login __typename ... on User { id } }
      pullRequest { number }
      repository { nameWithOwner }
    }
  }
  repository(owner:$owner, name:$name) {
    nameWithOwner
    collaborators(first:100, query:$login) { edges { permission node { id } } }
  }
}`

// HasWriteAccess asks GitHub who wrote this comment and what that account may
// do in the repository. The two are matched by account ID, because a login
// can change hands. An error means the answer is unknown, never yes or no.
func HasWriteAccess(ctx context.Context, client Observer, repo string, pr int, c PersonComment) (bool, error) {
	owner, name, _ := strings.Cut(repo, "/")
	var r struct {
		Node struct {
			FullDatabaseID          json.Number
			Body                    string
			CreatedAt, LastEditedAt time.Time
			Author                  struct {
				actor
				ID string
			}
			PullRequest struct{ Number int }
			Repository  struct{ NameWithOwner string }
		}
		Repository struct {
			NameWithOwner string
			Collaborators *struct {
				Edges []struct {
					Permission string
					Node       struct{ ID string }
				}
			}
		}
	}
	vars := map[string]any{"comment": c.NodeID, "owner": owner, "name": name, "login": c.Author}
	if err := client.GraphQL(ctx, writeAccessQuery, vars, &r); err != nil {
		return false, err
	}
	n := r.Node
	id, err := n.FullDatabaseID.Int64()
	if err != nil || id != c.ID || n.Body != c.Body || !n.CreatedAt.Equal(c.CreatedAt) || n.LastEditedAt.IsZero() == c.Edited ||
		n.Author.Type != "User" || n.Author.ID == "" || !strings.EqualFold(n.Author.Login, c.Author) || n.PullRequest.Number != pr ||
		!strings.EqualFold(n.Repository.NameWithOwner, repo) {
		return false, errors.New("the comment changed since it was read")
	}
	if !strings.EqualFold(r.Repository.NameWithOwner, repo) || r.Repository.Collaborators == nil {
		return false, errors.New("could not read who may write to the repository")
	}
	for _, edge := range r.Repository.Collaborators.Edges {
		if edge.Node.ID == n.Author.ID {
			switch edge.Permission {
			case "ADMIN", "MAINTAIN", "WRITE":
				return true, nil
			}
			return false, nil
		}
	}
	return false, nil
}
