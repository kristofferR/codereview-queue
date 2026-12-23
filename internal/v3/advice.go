package v3

import "time"

// Advice describes a saved review decision. It carries no authority to change
// policy, label the PR, publish work or acknowledge a receipt.
type Advice struct {
	AdvisoryLabels  []string         `json:"advisory_labels,omitempty"`
	DecisionPacket  *DecisionPacket  `json:"decision_packet,omitempty"`
	SuggestedChecks []SuggestedCheck `json:"suggested_checks,omitempty"`
}

// Only fixed text and reviewer identifiers may appear in the inspection API.
// In particular, never copy the operator's hold reason or any review body.
type DecisionPacket struct {
	Kind      string   `json:"kind"`
	Question  string   `json:"question"`
	Options   []string `json:"options"`
	Reviewers []string `json:"reviewers,omitempty"`
}

func (s *State) describe(j *Job, now time.Time, used map[string]occupancy) Decision {
	d := s.decide(j, now, used)
	if !d.Unverified && !j.Pull.Closed && !j.Pull.Draft && j.Pull.SkipReason == "" {
		d.SuggestedChecks = s.Policy.suggestChecks(j.Pull, now)
	}
	switch d.Action {
	case "done":
		d.AdvisoryLabels = []string{"crq:ready"}
	case "fix":
		d.AdvisoryLabels = []string{"crq:changes-needed"}
	case "advance", "blocked":
		d.DecisionPacket = s.ruling(j, d)
		if d.DecisionPacket != nil {
			d.AdvisoryLabels = []string{"crq:decision-needed"}
		}
	}
	return d
}

func (s *State) ruling(j *Job, d Decision) *DecisionPacket {
	ask := func(kind, question string, options ...string) *DecisionPacket {
		return &DecisionPacket{Kind: kind, Question: question, Options: options}
	}
	if w := s.workOwner(j.Pull); w != nil && (w.Key() == j.Pull.Key() || j.Hold == "" && d.Blame.Code != "round_cancelled") {
		if w.Key() != j.Pull.Key() {
			return ask("stack_work", "How should the reserved stack work be handled?",
				"Inspect the owning pull request", "Keep this layer waiting")
		}
		if w.Phase == "question" && d.Work != nil && !d.Work.Expired && !w.CancelRequested && !w.Pushed {
			return ask("worker_question", "How should the owner respond to the worker?",
				"Answer in the existing session", "Request cancellation and verify it stopped")
		}
		return ask("reconcile_work", "What happened to the reserved work?",
			"Inspect the existing receipt and checkout", "Keep ownership until the result is verified")
	}
	switch {
	case j.Hold != "":
		return ask("hold", "Should this review stay on hold?",
			"Keep the hold", "Inspect the reason before deciding whether to release it")
	case j.Pull.Draft || j.Pull.SkipReason != "":
		return nil
	case d.Blame.Code == "round_cancelled":
		return ask("round_cancelled", "Should this commit be reviewed after all?",
			"Go on with the round, with crq cancel --undo", "Push the next change, which starts a new round")
	case j.Rounds[j.Pull.Head].repeatedDismissal:
		return ask("disputed_findings", "How should the repeated findings be resolved?",
			"Prepare a change on a new head", "Request a maintainer ruling on the findings")
	}

	var required bool
	var mandatory, expired, denied, stalled []string
	for _, r := range d.Reviewers {
		if r.Status == "skipped" {
			required = true
		}
		if r.Mode != "required" {
			continue
		}
		required = true
		switch r.Status {
		case "stalled":
			stalled = append(stalled, r.Name)
		case "timed_out":
			expired = append(expired, r.Name)
			if r.MustAnswer {
				mandatory = append(mandatory, r.Name)
			}
		case "budget", "unavailable":
			denied = append(denied, r.Name)
		}
	}
	var packet *DecisionPacket
	switch {
	case !required:
		return ask("review_policy", "Who should review this change?",
			"Select a required reviewer", "Keep the change blocked")
	case len(stalled) > 0:
		packet = ask("review_stalled", "Why is the required review still unacknowledged after one retry?",
			"Inspect reviewer availability and the recorded commands", "Wait for authenticated review activity")
		packet.Reviewers = stalled
	case len(mandatory) > 0:
		packet = ask("mandatory_timeout", "How should the missing mandatory review be handled?",
			"Investigate the reviewer and outstanding requests", "Keep the change blocked")
		packet.Reviewers = mandatory
	case d.Action == "advance":
		packet = ask("incomplete_round", "How should work continue with missing reviews?",
			"Inspect available feedback before preparing another revision", "Wait for late findings")
		packet.Reviewers = expired
	case len(denied) > 0:
		packet = ask("review_unavailable", "How should the unmet review requirement be handled?",
			"Inspect reviewer availability and budget", "Keep the change blocked")
		packet.Reviewers = denied
	case d.OnlyToStart:
		packet = ask("review_to_start", "Who starts the review by this model reviewer?",
			"Run the command in its start field", "Keep the change blocked")
		packet.Reviewers = []string{d.Blame.Reviewer}
	default:
		return ask("merge_gate", "What does the merge gate require?",
			"Inspect required approvals and branch rules", "Keep the change blocked")
	}
	return packet
}
