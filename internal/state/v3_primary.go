package state

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"time"
)

const V3FencePrefix = "crq-v3:"

// V2PendingWrite survives cancellation, round eviction and writer restarts.
// IDs identify one request (one batch for tidy), never a reusable PR slot.
type V2PendingWrite struct {
	Action     string    `json:"action"`
	Repo       string    `json:"repo"`
	PR         int       `json:"pr"`
	Writer     string    `json:"writer"`
	At         time.Time `json:"at"`
	Head       string    `json:"head,omitempty"`
	Bot        string    `json:"bot,omitempty"`
	CommentIDs []int64   `json:"comment_ids,omitempty"`
	// Retirement survives archive eviction. It does not prove a POST landed.
	Merged  bool `json:"merged,omitempty"`
	unknown unknownFields
}

var pendingWriteFields = jsonFieldNames(reflect.TypeOf(V2PendingWrite{}))

// RecordPrimaryCharge returns true only for the first accounting of a GitHub
// command. A late POST and a replacement round's adoption can arrive in either
// order, even after the pending receipt and archive entry have gone.
func (s *State) RecordPrimaryCharge(commandID int64) bool {
	if commandID <= 0 {
		return true // A missing ID cannot establish a duplicate.
	}
	if slices.Contains(s.V2PrimaryCharges, commandID) {
		return false
	}
	s.V2PrimaryCharges = append(s.V2PrimaryCharges, commandID)
	if len(s.V2PrimaryCharges) > FireLogMax {
		s.V2PrimaryCharges = s.V2PrimaryCharges[len(s.V2PrimaryCharges)-FireLogMax:]
	}
	return true
}

// An older one-shot process can finish and release its slot before settlement.
// The writer history is bounded, so absence beyond that window proves nothing.
func (s *State) MayHaveLegacyCharge(since, now time.Time) bool {
	if now.Sub(since) >= writerHistory || len(s.LaggingRoleWriters(CapsPrimaryAdoption, now, "autoreview", "autofix")) > 0 {
		return true
	}
	for _, seen := range s.Writers {
		if seen.Caps < CapsPrimaryAdoption {
			return true
		}
	}
	return false
}

func (w *V2PendingWrite) UnmarshalJSON(raw []byte) error {
	type plain V2PendingWrite
	var decoded plain
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	unknown, err := captureUnknown(raw, pendingWriteFields)
	if err != nil {
		return err
	}
	*w = V2PendingWrite(decoded)
	w.unknown = unknown
	return nil
}

func (w V2PendingWrite) MarshalJSON() ([]byte, error) {
	type plain V2PendingWrite
	return mergeUnknown(plain(w), w.unknown)
}

func (w V2PendingWrite) Metered() bool {
	return w.Action == "primary" || w.Action == "calibration"
}

var v3FenceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func ValidV3FenceID(id string) bool { return v3FenceID.MatchString(id) }

// V3PrimaryHoldUntil makes even v2 clients predating the ownership record
// see an occupied slot. A takeover survives restarts and has no lease expiry.
func V3PrimaryHoldUntil() time.Time {
	return time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
}

// ActivePrimary returns a metered review that has not finished, including
// reviews that acknowledged the command and already released the slot.
func (s *State) ActivePrimary() string {
	for key, r := range s.Rounds {
		if r.Phase == PhaseReserved || !r.CoOnly && (r.Phase == PhaseFired || r.Phase == PhaseReviewing) {
			return key
		}
	}
	return ""
}

// HasV3PrimaryGrant distinguishes the compatibility hold from an ordinary
// review slot. Importers must verify the complete sorted scope before
// discounting the hold in a private snapshot.
func (s *State) HasV3PrimaryGrant(id string, epoch int64, repos []string, now time.Time) bool {
	for _, w := range s.V2PendingWrites {
		if w.Metered() {
			return false
		}
	}
	if !ValidV3FenceID(id) || id != s.V3PrimaryOwner || epoch <= 0 || epoch != s.V3PrimaryEpoch ||
		s.V3PrimarySince == nil || s.V3PrimarySince.IsZero() || s.V3PrimarySince.After(now) ||
		s.FireSlot != nil || s.FireSlotHoldLastFired != nil || s.FireSlotHoldUntil == nil ||
		!s.FireSlotHoldUntil.Equal(V3PrimaryHoldUntil()) || s.ActivePrimary() != "" ||
		len(repos) == 0 || !slices.Equal(repos, s.V3PrimaryRepos) {
		return false
	}
	for i, repo := range repos {
		if repo == "" || s.ResolveRepo(repo) != repo || i > 0 && repo <= repos[i-1] {
			return false
		}
		rec, ok := s.Enrollment(repo)
		if !ok || rec.Enabled || rec.Reason != V3FencePrefix+id {
			return false
		}
	}
	return true
}
