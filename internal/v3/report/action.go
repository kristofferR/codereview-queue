package report

import (
	"crypto/sha256"
	"fmt"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

const (
	Create      = "create"
	Update      = "update"
	Minimize    = "minimize"
	Delete      = "delete"
	Rerun       = "rerun"
	Unchanged   = "unchanged"
	Unavailable = "unavailable"

	Confirmed = "confirmed"
	Blocked   = "blocked"
	Uncertain = "uncertain"
	// Absent is an unconfirmed action whose effect a complete read did not show.
	Absent = "absent"
)

// Action keeps private issue text in the live preview only. Its grant
// suffices for journal replay and read-only reconciliation.
type Action struct {
	v3.ReportGrant
	Body         string `json:"body,omitempty"`
	PreviousBody string `json:"previous_body,omitempty"`
	BotBody      string `json:"bot_body,omitempty"`

	// A rerun has no body. Still distinguish the in-memory preview from
	// its durable receipt, so recovery cannot replay it as a fresh write.
	prepared bool
}

type Result struct {
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	SummaryID int64  `json:"summary_id,omitempty"`
	CommentID int64  `json:"comment_id,omitempty"`
	JobID     int64  `json:"job_id,omitempty"`
	RunID     int64  `json:"run_id,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
}

func (a Action) Receipt() Action {
	return Action{ReportGrant: a.ReportGrant}
}

func BodyDigest(body string) string {
	if body == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}

func (a Action) Seal() Action {
	a.prepared = true
	a.BodyDigest = BodyDigest(a.Body)
	a.PreviousDigest = BodyDigest(a.PreviousBody)
	a.BotDigest = BodyDigest(a.BotBody)
	a.Digest = a.ComputeDigest()
	return a
}
