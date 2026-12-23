// Package upgrade turns what an earlier crq knew into a native v3 journal:
// a 2.x installation, or the journals that were transferred from one. It only
// reads its inputs, so the old installation stays usable until the new
// journal has proved itself.
package upgrade

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// v2Schema is the only layout 2.2.0 writes. A newer one could carry facts
// this reader would silently drop.
const v2Schema = 7

// v2State is the part of a 2.x state export that 3.0 keeps.
type v2State struct {
	Version   int                `json:"v"`
	Rev       int64              `json:"rev"`
	Rounds    map[string]v2Round `json:"rounds"`
	Archive   []v2Round          `json:"archive"`
	LastFired time.Time          `json:"last_fired"`
	// The pacing anchor while LastFired mirrors a held slot.
	SlotLastFired time.Time `json:"fire_slot_hold_last_fired"`
	SlotHoldUntil time.Time `json:"fire_slot_hold_until"`
	FireSlot      *struct {
		Key       string    `json:"key"`
		Since     time.Time `json:"since"`
		HoldUntil time.Time `json:"hold_until"`
	} `json:"fire_slot"`
	Account struct {
		BlockedUntil time.Time `json:"blocked_until"`
	} `json:"account"`
	Leader struct {
		Owner     string    `json:"owner"`
		ExpiresAt time.Time `json:"expires_at"`
	} `json:"leader"`
	Holds map[string]struct {
		Reason string `json:"reason"`
		By     string `json:"by"`
	} `json:"holds"`
	PrimaryOwner string `json:"v3_primary_owner"` // the journal with the metered account
	Hosts        map[string]struct {
		Host     string               `json:"host"`
		RoleSeen map[string]time.Time `json:"role_seen"`
	} `json:"host_reports"`

	Fleet struct {
		v2Reviewers
		MinInterval    string            `json:"min_interval"`
		AutofixDefault *bool             `json:"autofix_default"`
		Solver         v2Solver          `json:"solver"`
		Env            map[string]string `json:"env"`
	} `json:"fleet"`
	Repos       map[string]v2Reviewers `json:"repos"`
	RepoSolver  map[string]v2Solver    `json:"repo_solver"`
	RepoAutofix map[string]v2Switch    `json:"repo_autofix"`
	Enrolled    map[string]v2Switch    `json:"enrolled"`
	Missing     map[string]struct{}    `json:"missing_repos"`
	Aliases     map[string]string      `json:"repo_aliases"`
	OnePass     map[string]struct{}    `json:"one_pass"`
	Campaigns   map[string]struct{}    `json:"one_pass_evidence"`

	CoActivity    map[string]map[string]time.Time `json:"co_activity"`
	CoAnswers     map[string]map[string]time.Time `json:"co_answers"`
	ReviewedHeads map[string][]string             `json:"reviewed_heads"`
	CoUnable      map[string]map[string]v2Unable  `json:"co_unable"`
	Dispatches    map[string]v2Dispatch           `json:"dispatches"`
	WorkClaims    map[string]v2Claim              `json:"work_claims"`
	Written       map[string][]v2Command          `json:"written_commands"`
	Tidied        map[string][]v2Command          `json:"tidied_commands"`
	PendingWrites map[string]struct {
		Repo   string
		PR     int
		Merged bool
	} `json:"v2_pending_writes"`
}

type v2Reviewers struct {
	CoBots       []string `json:"cobots"`
	Required     []string `json:"required"`
	PrimaryOff   bool     `json:"primary_off"`
	Once         []string `json:"once"`
	SetCoBots    bool     `json:"set_cobots"`
	SetRequired  bool     `json:"set_required"`
	SetOnce      bool     `json:"set_once"`
	BlockWhenOut []string `json:"block_when_out"`
}

type v2Solver struct {
	MaxReviewRounds *int     `json:"max_review_rounds"`
	SkipAuthors     []string `json:"skip_authors"`
	SetSkipAuthors  bool     `json:"set_skip_authors"`
	OnePass         bool     `json:"one_pass"`
	SetOnePass      bool     `json:"set_one_pass"`

	Models        []string `json:"models"`
	SetModels     bool     `json:"set_models"`
	Model         string   `json:"model"`
	Effort        string   `json:"effort"`
	SetEffort     bool     `json:"set_effort"`
	Prompt        string   `json:"prompt"`
	SetPrompt     bool     `json:"set_prompt"`
	MaxAttempts   *int     `json:"max_attempts"`
	Severities    []string `json:"severities"`
	SetSeverities bool     `json:"set_severities"`
	AskMode       string   `json:"ask_mode"`
	SetAskMode    bool     `json:"set_ask_mode"`
	Forks         *bool    `json:"forks"`
}

type v2Switch struct {
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason"`
}

type v2Command struct {
	ID  int64     `json:"id"`
	Bot string    `json:"bot"`
	At  time.Time `json:"at"`
}

type v2Round struct {
	Repo              string             `json:"repo"`
	PR                int                `json:"pr"`
	Head              string             `json:"head"` // abbreviated
	Seq               int64              `json:"seq"`
	Phase             string             `json:"phase"`
	EnqueuedAt        time.Time          `json:"enqueued_at"`
	FiredAt           time.Time          `json:"fired_at"`
	LastAttemptAt     time.Time          `json:"last_attempt_at"`
	RetryAt           time.Time          `json:"retry_at"`
	ConfirmationAfter time.Time          `json:"confirmation_after"`
	CommandID         int64              `json:"command_id"`
	CoOnly            bool               `json:"co_only"`
	ReviewersChanged  bool               `json:"reviewers_changed"`
	Token             string             `json:"token"`
	Posted            []v2Command        `json:"posted_commands"`
	CoBots            map[string]v2CoBot `json:"cobots"`
	Note              string             `json:"note"`
	Dispatch          *v2Dispatch        `json:"dispatch"`
	Dismissed         map[string]string  `json:"dismissed"`
	PrimaryAnsweredAt time.Time          `json:"primary_answered_at"`
	PrimaryAnsweredBy string             `json:"primary_answered_by"`
	// The queue state a running fix session hides.
	HeldRetryAt time.Time `json:"dispatch_hold_retry_at"`
	// Codex's fields from before every co-reviewer had its own record.
	CodexCommandID   int64     `json:"codex_command_id"`
	CodexCommandedAt time.Time `json:"codex_commanded_at"`
	CodexClaimedAt   time.Time `json:"codex_claimed_at"`
}

type v2CoBot struct {
	CommandID    int64     `json:"command_id"`
	CommandedAt  time.Time `json:"commanded_at"`
	ClaimedAt    time.Time `json:"claimed_at"`
	SeenActiveAt time.Time `json:"seen_active_at"`
	AnsweredAt   time.Time `json:"answered_at"`
}

type v2Unable struct {
	At         time.Time `json:"at"`
	Repo       string    `json:"repo"`
	PR         int       `json:"pr"`
	AnsweredAt time.Time `json:"answered_at"`
	Manual     bool      `json:"manual"`
	Reason     string    `json:"reason"`
	RestoredAt time.Time `json:"restored_at"`
	BackAt     time.Time `json:"back_at"`
}

type v2Dispatch struct {
	Host      string    `json:"host"`
	Heartbeat time.Time `json:"heartbeat"`
}

type v2Claim struct {
	By        string    `json:"by"`
	ExpiresAt time.Time `json:"expires_at"`
}

// readV2 reads a state export. Unknown fields are allowed: the export is a
// record of the past, and nothing is written back to it.
func readV2(data []byte) (*v2State, error) {
	st := new(v2State)
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("read the 2.x state: %w", err)
	}
	if st.Version != v2Schema {
		return nil, fmt.Errorf("the state uses layout %d, upgrade to crq 2.2.0 first (layout %d)", st.Version, v2Schema)
	}
	if st.Rounds == nil || st.Rev < 0 {
		return nil, errors.New("the 2.x state is incomplete, export it with crq debug state")
	}
	return st, nil
}
