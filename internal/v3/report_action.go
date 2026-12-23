package v3

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kristofferR/codereview-queue/internal/dialect"
)

// ReportGrant is the body-free identity of one explicitly approved action.
// Previous makes a returning A→B transition distinct from its earlier grant.
type ReportGrant struct {
	Target
	Kind     string `json:"kind"`
	Actor    string `json:"actor"`
	Digest   string `json:"digest"`
	Previous uint64 `json:"previous,omitempty"`
	// Auto marks an action under the repository's standing permission. View
	// identifies what the journal alone contributes to a summary, so the
	// writer can tell without reading GitHub that nothing changed.
	Auto bool   `json:"auto,omitempty"`
	View string `json:"view,omitempty"`

	SummaryID      int64  `json:"summary_id,omitempty"`
	BodyDigest     string `json:"body_digest,omitempty"`
	PreviousDigest string `json:"previous_digest,omitempty"`

	CommentID int64  `json:"comment_id,omitempty"`
	BotLogin  string `json:"bot_login,omitempty"`
	BotDigest string `json:"bot_digest,omitempty"`

	Rule      string `json:"rule,omitempty"`
	CheckID   string `json:"check_id,omitempty"`
	CheckName string `json:"check_name,omitempty"`
	JobID     int64  `json:"job_id,omitempty"`
	RunID     int64  `json:"run_id,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
}

func (g ReportGrant) ComputeDigest() string {
	g.Digest = ""
	data, _ := json.Marshal(g) // only strings and integers
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte("crq:v3:report:1\n"), data...)))
}

type ReportOutcome struct {
	Receipt   uint64 `json:"receipt"`
	Digest    string `json:"digest"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
	SummaryID int64  `json:"summary_id,omitempty"`
	CommentID int64  `json:"comment_id,omitempty"`
	JobID     int64  `json:"job_id,omitempty"`
	RunID     int64  `json:"run_id,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
}

type ReportRecord struct {
	Receipt        uint64         `json:"receipt"`
	Grant          ReportGrant    `json:"grant"`
	ReservedAt     time.Time      `json:"reserved_at"`
	JobRevision    uint64         `json:"job_revision"`
	PolicyRevision uint64         `json:"policy_revision"`
	Outcome        *ReportOutcome `json:"outcome,omitempty"`
	ReportedAt     time.Time      `json:"reported_at,omitzero"`
	restored       bool
	fence          bool // holds back reviews and fixes until it settles
}

// ReportLapse is how long after an automatic action a complete read without
// its effect settles it as failed. The gateway gives up on a request long
// before that, and the next action starts from what GitHub shows by then.
const ReportLapse = 15 * time.Minute

func (g ReportGrant) summary() bool { return g.Kind == "create" || g.Kind == "update" }
func (g ReportGrant) cleanup() bool { return g.Kind == "minimize" || g.Kind == "delete" }

// AutoReports is the repository's standing permission to keep its reports up
// to date.
func (s *State) AutoReports(repo string) bool {
	return s.Owns(repo) && appliesTo(s.repos, repo).AutoReport
}

// AutoCleanup also lets the writer fold away archived bot comments.
func (s *State) AutoCleanup(repo string) bool {
	return s.AutoReports(repo) && appliesTo(s.repos, repo).AutoCleanup
}

func (r ReportRecord) Pending() bool { return r.Outcome == nil || r.Outcome.Status == "uncertain" }

func (r ReportRecord) clone() ReportRecord {
	r.restored = false
	if r.Outcome != nil {
		o := *r.Outcome
		r.Outcome = &o
	}
	return r
}

func (s *State) ReportHistory() []ReportRecord {
	out := make([]ReportRecord, len(s.reports))
	for i, r := range s.reports {
		out[i] = r.clone()
	}
	return out
}

func (s *State) reportRecord(digest string) *ReportRecord {
	for i := len(s.reports) - 1; i >= 0; i-- {
		if s.reports[i].Grant.Digest == digest {
			return &s.reports[i]
		}
	}
	return nil
}

func (s *State) Report(digest string) (ReportGrant, *ReportOutcome, bool) {
	r := s.reportRecord(digest)
	if r == nil {
		return ReportGrant{}, nil, false
	}
	return r.Grant, r.clone().Outcome, true
}

func (s *State) ReportReceipt(digest string) uint64 {
	if r := s.reportRecord(digest); r != nil {
		return r.Receipt
	}
	return 0
}

func (s *State) ReportReservedAt(digest string) time.Time {
	if r := s.reportRecord(digest); r != nil {
		return r.ReservedAt
	}
	return time.Time{}
}

func (s *State) latestReport(key string) *ReportRecord {
	if j := s.Jobs[key]; j != nil && j.lastReport > 0 {
		return &s.reports[j.lastReport-1]
	}
	return nil
}

func (s *State) LastReport(key string) uint64 {
	if r := s.latestReport(key); r != nil {
		return r.Receipt
	}
	return 0
}

func (s *State) PendingReport(key string) *ReportGrant {
	if r := s.latestReport(key); r != nil && r.Pending() {
		g := r.Grant
		return &g
	}
	return nil
}

// A cleanup or a rerun changes the evidence a review or fix starts from, so
// those wait for it. A summary is only a view of that evidence. Earlier
// journals held everything back, and replay has to choose the same reviews.
func (s *State) reportFence(key string) *ReportGrant {
	if r := s.latestReport(key); r != nil && r.fence {
		return s.PendingReport(key)
	}
	return nil
}

func (s *State) HasPendingReports() bool {
	for _, r := range s.reports {
		if r.Pending() {
			return true
		}
	}
	return false
}

func (s *State) reportSummary(key string) *ReportRecord {
	for i := len(s.reports) - 1; i >= 0; i-- {
		r := &s.reports[i]
		if r.Grant.Key() == key && r.Outcome != nil && r.Outcome.Status == "confirmed" && r.Outcome.SummaryID > 0 {
			return r
		}
	}
	return nil
}

// LastSummary is the most recent attempt to publish the report of a PR.
func (s *State) LastSummary(key string) (ReportRecord, bool) {
	for i := len(s.reports) - 1; i >= 0; i-- {
		if r := s.reports[i]; r.Grant.Key() == key && r.Grant.summary() {
			return r.clone(), true
		}
	}
	return ReportRecord{}, false
}

func (s *State) ReportSummaryID(key string) int64 {
	if r := s.reportSummary(key); r != nil {
		return r.Outcome.SummaryID
	}
	return 0
}

var (
	reportDigest  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reportActor   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,99}$`)
	reportCheckID = regexp.MustCompile(`^[A-Za-z0-9_+/=-]{1,256}$`)
)

func (g ReportGrant) ValidReceipt() bool {
	if !ValidRepo(g.Repo) || g.PR <= 0 || !commitRE.MatchString(g.Head) && !reportDigest.MatchString(g.Head) ||
		!reportActor.MatchString(g.Actor) || g.Digest != g.ComputeDigest() ||
		g.View != "" && !g.summary() || g.Auto && !g.summary() && !g.cleanup() || g.View != "" && !reportDigest.MatchString(g.View) {
		return false
	}
	noBot := g.CommentID == 0 && g.BotLogin == "" && g.BotDigest == ""
	if g.Kind == "rerun" {
		return noBot && g.SummaryID == 0 && g.BodyDigest == "" && g.PreviousDigest == "" &&
			nameRE.MatchString(g.Rule) && reportCheckID.MatchString(g.CheckID) && len(g.CheckName) <= 1024 &&
			strings.TrimSpace(g.CheckName) != "" && utf8.ValidString(g.CheckName) && !strings.ContainsAny(g.CheckName, "\r\n\x00") &&
			g.JobID > 0 && g.RunID > 0 && g.Attempt > 0
	}
	if !reportDigest.MatchString(g.BodyDigest) || g.CheckID != "" || g.CheckName != "" || g.Rule != "" || g.JobID != 0 || g.RunID != 0 || g.Attempt != 0 {
		return false
	}
	switch g.Kind {
	case "create":
		return noBot && g.SummaryID == 0 && g.PreviousDigest == ""
	case "update":
		return noBot && g.SummaryID > 0 && reportDigest.MatchString(g.PreviousDigest) && g.PreviousDigest != g.BodyDigest
	case "minimize", "delete":
		bot, ok := strings.CutSuffix(strings.ToLower(g.BotLogin), "[bot]")
		return ok && reportActor.MatchString(bot) && reportDigest.MatchString(g.BotDigest) && g.PreviousDigest == "" &&
			g.SummaryID > 0 && g.CommentID > 0 && g.CommentID != g.SummaryID
	}
	return false
}

func (s *State) reserveReport(g ReportGrant) {
	j := s.Jobs[g.Key()]
	s.reports = append(s.reports, ReportRecord{Receipt: s.Seq, Grant: g, ReservedAt: s.Now,
		JobRevision: j.Revision, PolicyRevision: s.PolicyFor(j.Pull.Repo), fence: s.version < 21 || !g.summary()})
	j.lastReport = len(s.reports)
}

// A crash between sending and journaling looks just like a crash before
// sending. Only the process that reserved an action can attest to no send.
func (s *State) sealReplayedReports() {
	for i := range s.reports {
		if s.reports[i].Outcome == nil {
			s.reports[i].restored = true
		}
	}
}

func (s *State) acceptReported(o ReportOutcome) {
	r := s.reportRecord(o.Digest)
	r.Outcome, r.ReportedAt = &o, s.Now
}

// A push, restart or revoked grant may prevent a write. It cannot make
// positive readback of the original operation impossible to record.
func (s *State) checkReported(o ReportOutcome, at time.Time, version uint8) error {
	r := s.reportRecord(o.Digest)
	lapsed := r != nil && r.Grant.Auto && version >= 21 && o.Status == "blocked" && !at.Before(r.ReservedAt.Add(ReportLapse))
	if r == nil || r.Receipt != o.Receipt || !r.Pending() || (r.restored || r.Outcome != nil) && o.Status != "confirmed" && !lapsed {
		return errors.New("expected the outstanding report receipt, uncertain effects need positive confirmation")
	}
	g := r.Grant
	switch o.Status {
	case "blocked", "uncertain":
		if o.SummaryID != 0 || o.CommentID != 0 || o.JobID != 0 || o.RunID != 0 || o.Attempt != 0 ||
			strings.TrimSpace(o.Reason) == "" || len(o.Reason) > 256 || !utf8.ValidString(o.Reason) || strings.ContainsAny(o.Reason, "\r\n\x00") {
			return errors.New("an unconfirmed report needs a short reason and no result IDs")
		}
	case "confirmed":
		if o.Reason != "" || o.JobID != g.JobID || o.RunID != g.RunID || o.Attempt != g.Attempt || o.CommentID != g.CommentID ||
			g.Kind == "create" && o.SummaryID <= 0 || g.Kind != "create" && o.SummaryID != g.SummaryID {
			return errors.New("confirmation does not match the approved report action")
		}
	default:
		return errors.New("invalid report outcome")
	}
	return nil
}

// CanReport is the live sender's final guard. Lost responses are reconciled
// by reading the original effect, never by sending again.
func (s *State) CanReport(digest string, now time.Time) error {
	r := s.reportRecord(digest)
	if r == nil || r.restored || r.Outcome != nil || now.Before(s.Now) || r.PolicyRevision != s.PolicyFor(r.Grant.Repo) {
		return errors.New("no live report reservation")
	}
	if j := s.Jobs[r.Grant.Key()]; j == nil || j.Revision != r.JobRevision {
		return errors.New("report evidence changed after reservation")
	}
	return s.checkReport(r.Grant, now, r.Receipt, JournalVersion)
}

func (s *State) checkReport(g ReportGrant, now time.Time, except uint64, version uint8) error {
	if !g.ValidReceipt() {
		return errors.New("invalid report approval")
	}
	if !s.Owns(g.Repo) {
		return errors.New("report requires an active in-scope writer")
	}
	key := g.Key()
	last := s.LastReport(key)
	if except == 0 && (g.Previous != last || s.PendingReport(key) != nil) || except != 0 && except != last {
		return errors.New("stale approval or pending report on this pull request")
	}
	j := s.Jobs[key]
	if j == nil || j.Pull.Target != g.Target || !j.VerifiedHead() || j.Pull.ObservationOnly {
		return errors.New("report needs a verified head in an administered repository")
	}
	if g.Auto && (!s.AutoReports(g.Repo) || g.cleanup() && !s.AutoCleanup(g.Repo)) {
		return errors.New("automatic reports are off for this repository")
	}
	if g.summary() {
		// The report describes any state, including a hold, running reviews
		// and a closed PR. Only a new one needs a PR that crq reviews.
		if g.Kind == "create" && (j.Pull.Closed || j.Pull.Draft || j.Pull.SkipReason != "") {
			return errors.New("a new report needs an eligible open pull request")
		}
		return s.checkSummary(g)
	}
	if err := s.cleanupReady(j); err != nil {
		return err
	}
	d := s.decide(j, now, s.occupied(now))
	if g.Kind == "rerun" {
		if j.Pull.Closed || d.Unverified {
			return errors.New("a rerun needs a verified decision on an open pull request")
		}
		for i := range s.reports {
			r := &s.reports[i]
			if r.Receipt != except && r.Grant.RunID == g.RunID && (r.Outcome == nil || r.Outcome.Status != "blocked") {
				return errors.New("workflow rerun already reserved or confirmed")
			}
		}
		for _, c := range d.RetryChecks {
			if c.ID == g.CheckID && c.Name == g.CheckName && c.AppSlug == "github-actions" && c.State == "fail" && c.Rule == g.Rule {
				return nil
			}
		}
		return errors.New("no matching failed check approved by policy")
	}
	if err := s.checkSummary(g); err != nil {
		return err
	}
	if g.cleanup() {
		c, ok := s.CleanupCandidates(d)[g.CommentID]
		// Earlier journals deleted comments that are only minimized now.
		if !ok || c.Action != g.Kind && version >= 21 || !strings.EqualFold(c.Login, g.BotLogin) ||
			fmt.Sprintf("%x", sha256.Sum256([]byte(c.Review.Body))) != g.BotDigest {
			return errors.New("cleanup requires matching review evidence and policy")
		}
	}
	return nil
}

// checkSummary keeps every action on the one comment crq published last.
func (s *State) checkSummary(g ReportGrant) error {
	previous := s.reportSummary(g.Key())
	if previous == nil {
		return nil
	}
	expected := g.BodyDigest
	if g.Kind == "update" {
		expected = g.PreviousDigest
	}
	if g.SummaryID != previous.Outcome.SummaryID || !strings.EqualFold(g.Actor, previous.Grant.Actor) || expected != previous.Grant.BodyDigest {
		return errors.New("summary identity or previous content changed")
	}
	return nil
}

type CleanupCandidate struct {
	Action string
	Login  string
	Review *Review
}

// CleanupCandidates applies the same evidence rules during preview and
// replay. The gateway also requires the exact live comment and its archive.
// A round is finished once a newer commit replaced it, the current one is
// done or the PR is closed. A comment with an open finding always stays.
func (s *State) CleanupCandidates(d Decision) map[int64]CleanupCandidate {
	j, policy := s.Jobs[d.Pull.Key()], s.Policy
	if j == nil || j.Pull.Target != d.Pull.Target || j.Unverified {
		return nil
	}
	finished := d.Pull.Closed || d.Action == "done" && len(d.Findings) == 0
	open := map[findingKey]bool{}
	for _, f := range d.Findings {
		open[findingKey{f.Head, f.ID}] = true
	}
	once := map[string]string{}
	for _, r := range d.Reviewers {
		if r.Once {
			once[r.Name] = r.AnsweredHead
		}
	}
	// A bot can edit one comment across heads. A once-per-PR rule can
	// still depend on an earlier head, even after a newer comment appeared.
	current := map[int64]bool{}
	for _, p := range d.Pull.PriorSummaries {
		if p.Head == once[p.Reviewer] {
			current[p.CommentID] = true
		}
	}
	latest := map[int64]*Review{}
	edited, actionable := map[int64]bool{}, map[int64]bool{}
	for i := range j.History {
		r := &j.History[i]
		if r.CommentID <= 0 {
			continue
		}
		if r.Head == d.Pull.Head || r.Head == once[r.Reviewer] {
			current[r.CommentID] = true
		}
		for _, f := range r.Findings {
			actionable[r.CommentID] = actionable[r.CommentID] || open[findingKey{f.Head, f.ID}]
		}
		old := latest[r.CommentID]
		edited[r.CommentID] = edited[r.CommentID] || old != nil && old.Body != r.Body
		if old == nil || !r.Observed.Before(old.Observed) {
			latest[r.CommentID] = r
		}
	}
	out := make(map[int64]CleanupCandidate)
	for id, r := range latest {
		bot := policy.Reviewers[r.Reviewer]
		if r.Handoff != 0 || r.Body == "" || r.Result != "clean" && r.Result != "findings" || actionable[id] ||
			r.Head == d.Pull.Head && !finished || !strings.HasSuffix(strings.ToLower(bot.Login), "[bot]") {
			continue
		}
		action := bot.Cleanup
		// A minimized comment still counts as evidence and stays editable.
		if action == "delete" && (current[id] || edited[id] || dialect.V3Reused(bot.Login, r.Body)) {
			action = "minimize"
		}
		if action == "minimize" || action == "delete" {
			out[id] = CleanupCandidate{action, bot.Login, r}
		}
	}
	return out
}

// cleanupReady keeps the evidence still while anybody works from it.
func (s *State) cleanupReady(j *Job) error {
	if j.HasImportedRuns() || j.Pull.Draft || j.Pull.SkipReason != "" || j.Hold != "" || s.workOwner(j.Pull) != nil {
		return errors.New("report needs a verified, eligible head without active work")
	}
	for _, p := range s.PendingReviews() {
		if p.Key() == j.Pull.Key() {
			return errors.New("review activity still pending")
		}
	}
	return nil
}

// CleanupDue reports a finished comment that automatic cleanup has not dealt
// with yet, as far as the journal knows.
func (s *State) CleanupDue(key string, now time.Time) bool {
	j := s.Jobs[key]
	if j == nil || !s.AutoCleanup(j.Pull.Repo) || !j.VerifiedHead() || s.cleanupReady(j) != nil {
		return false
	}
	due := s.CleanupCandidates(s.decide(j, now, s.occupied(now)))
	for _, r := range s.reports {
		if r.Grant.Key() == key && r.Outcome != nil && r.Outcome.Status == "confirmed" {
			delete(due, r.Outcome.CommentID)
		}
	}
	return len(due) > 0
}
