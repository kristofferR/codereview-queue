package crq

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/dialect"
	ghapi "github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/state"
)

type pendingWrite = state.V2PendingWrite

func (s *Service) rememberWrite(st *State, id string, w pendingWrite) {
	if st.V2PendingWrites == nil {
		st.V2PendingWrites = make(map[string]pendingWrite)
	}
	w.Repo, w.Writer, w.At = NormalizeRepo(w.Repo), s.cfg.WriterID(), s.clock().UTC()
	st.V2PendingWrites[id] = w
}

func coWriteID(token, login string) string {
	return token + ":" + dialect.NormalizeBotName(login)
}

func (s *Service) rememberCoWrite(st *State, round Round, token, login string) {
	s.rememberWrite(st, coWriteID(token, login), pendingWrite{
		Action: "co-review", Repo: round.Repo, PR: round.PR, Head: round.Head, Bot: login,
	})
}

// A response that explicitly refused the mutation is conclusive. A timeout,
// a disconnected gateway or a server error might follow a successful write.
func definiteWrite(err error) bool {
	if err == nil || errors.Is(err, ghapi.ErrNotFound) || ghapi.IsThrottled(err) {
		return true
	}
	var api *ghapi.APIError
	return errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != 408
}

func (s *Service) finishWrite(ctx context.Context, id string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workClaimReleaseLimit)
	defer cancel()
	_, err := s.store.Update(releaseCtx, func(st *State) error {
		w, ok := st.V2PendingWrites[id]
		if !ok {
			return ErrNoChange
		}
		delete(st.V2PendingWrites, id)
		st.ReleaseWorkClaim(w.Repo, w.PR, id, false)
		return nil
	})
	if err != nil && s.log != nil {
		s.log.Printf("warning: releasing v2 write %s: %v", id, err)
	}
}

// An empty repository asks about the shared account, across all projects.
func pendingWriteBlock(st *State, repo string) error {
	for id, w := range st.V2PendingWrites {
		if repo == "" && w.Metered() || repo != "" && w.Repo == repo {
			return fmt.Errorf("%s has an unconfirmed v2 %s by %s at %s; inspect with crq debug recover-v2-write %s",
				QueueKey(w.Repo, w.PR), w.Action, w.Writer, w.At.Format(time.RFC3339), id)
		}
	}
	return nil
}

// V2WriteEvidence is deliberately descriptive. An absent comment does not
// prove that a stopped process's request was never accepted.
type V2WriteEvidence struct {
	ID        string       `json:"id"`
	Write     pendingWrite `json:"write"`
	Head      string       `json:"current_head,omitempty"`
	Merged    bool         `json:"merged"`
	Comments  []int64      `json:"visible_comment_ids"`
	Blocked   string       `json:"blocked,omitempty"`
	Recovered bool         `json:"recovered"`
	Reason    string       `json:"reason,omitempty"`
}

func senderBlock(st *State, id string, w pendingWrite, now time.Time) string {
	if st.Leader != nil && st.Leader.ExpiresAt.After(now) && st.Leader.Owner == w.Writer {
		return "the sender still holds the autoreview lease"
	}
	if w.Action == "primary" && st.SlotHeld(now) {
		return "the shared account still has an active fire slot"
	}
	if c, ok := st.WorkClaim(w.Repo, w.PR, now); ok && c.Owner == id {
		return "the sender still holds its work claim"
	}
	return ""
}

// RecoverV2Write is read-only unless the operator explicitly confirms that
// the sender stopped and the remote outcome was reconciled. No request is
// retried here. A pending record can outlive ordinary lease expiry forever.
func (s *Service) RecoverV2Write(ctx context.Context, id string, confirmed bool, reason string) (V2WriteEvidence, error) {
	out := V2WriteEvidence{ID: id, Comments: []int64{}}
	reason = strings.TrimSpace(reason)
	if confirmed != (reason != "") || confirmed && s.cfg.DryRun {
		return out, errors.New("recovery requires explicit confirmation, a reason and a writable service")
	}
	st, _, err := s.store.Load(ctx)
	if err != nil {
		return out, err
	}
	w, ok := st.V2PendingWrites[id]
	if !ok || id == "" || checkRepoShape(w.Repo) != nil || w.PR <= 0 {
		return out, errors.New("unknown or invalid pending v2 write")
	}
	out.Write, out.Blocked = w, senderBlock(&st, id, w, s.clock())
	admin, err := s.administers(ctx, w.Repo)
	if err != nil {
		return out, err
	}
	if !admin {
		return out, errNotAdministered
	}
	switch w.Action {
	case "merge":
		pull, err := s.gh.GetPull(ctx, w.Repo, w.PR)
		if err != nil {
			return out, err
		}
		out.Head, out.Merged = pull.Head.SHA, pull.Merged
	case "tidy":
		for _, comment := range w.CommentIDs {
			_, err := s.gh.GetIssueComment(ctx, w.Repo, comment)
			if errors.Is(err, ghapi.ErrNotFound) {
				continue
			}
			if err != nil {
				return out, err
			}
			out.Comments = append(out.Comments, comment)
		}
	case "primary", "co-review", "calibration":
		comments, err := s.gh.ListIssueComments(ctx, w.Repo, w.PR)
		if err != nil {
			return out, err
		}
		cfg := s.cfgFor(st, w.Repo)
		triggers := cfg.triggerBodies()
		for _, comment := range comments {
			if comment.CreatedAt.Before(w.At.Truncate(time.Second)) {
				continue
			}
			if w.Action == "primary" && isTriggerBody(triggers, cfg.Bot, comment.Body) ||
				w.Action == "co-review" && isTriggerBody(triggers, w.Bot, comment.Body) ||
				w.Action == "calibration" && strings.TrimSpace(comment.Body) == cfg.RateLimitCommand {
				out.Comments = append(out.Comments, comment.ID)
			}
		}
	default:
		return out, errors.New("unknown v2 operation")
	}
	if !confirmed {
		return out, nil
	}
	_, err = s.store.Update(ctx, func(current *State) error {
		now := s.clock().UTC()
		if !reflect.DeepEqual(w, current.V2PendingWrites[id]) {
			return errors.New("pending write changed while inspecting GitHub")
		}
		if why := senderBlock(current, id, w, now); why != "" {
			return errors.New(why)
		}
		if w.Action == "tidy" {
			current.ForgetTidied(w.Repo, w.PR, out.Comments...)
		}
		if w.Action == "primary" {
			// The sender never committed this attempt. Charge it
			// conservatively rather than granting a free review on rollback.
			current.NoteFire(now)
			if current.LastFired == nil || current.LastFired.Before(now) {
				current.LastFired = &now
			}
		}
		delete(current.V2PendingWrites, id)
		return nil
	})
	if err == nil {
		out.Recovered, out.Reason = true, reason
		if s.log != nil {
			s.log.Printf("v2 pending write %s reconciled by %s: %q", id, s.cfg.WriterID(), reason)
		}
	}
	return out, err
}
