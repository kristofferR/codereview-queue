package writer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/state"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/catalog"
	"github.com/kristofferR/codereview-queue/internal/v3/journal"
	"github.com/kristofferR/codereview-queue/internal/v3/migrate"
)

// Persist the prior enrollments before fencing. A crash between the remote
// transaction and local seed must leave enough information to give them back.
type handover struct {
	Nonce    string         `json:"nonce"`
	Host     string         `json:"host"`
	Transfer crq.V3Transfer `json:"transfer"`
}

const handoverFile = "handover.json"
const frozenFile = "frozen-v2.json"

type rolloutStatus struct {
	Mode          string          `json:"mode"`
	ID            string          `json:"id,omitempty"`
	Repos         []string        `json:"repos"`
	Metered       bool            `json:"metered"`
	SharedPrimary bool            `json:"shared_primary,omitempty"`
	NewRepos      []string        `json:"new_repos,omitempty"`
	CarryQueue    bool            `json:"carry_queue,omitempty"`
	Revision      int64           `json:"revision"`
	Historical    int             `json:"historical_jobs"`
	Epoch         int64           `json:"primary_epoch,omitempty"`
	Observation   *cutoverPreview `json:"observation,omitempty"`
}

func cutoverCommand(ctx context.Context, dir string, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("expected cutover check, take, rollback-check or rollback")
	}
	mode := args[0]
	fs := flag.NewFlagSet("cutover", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scope := fs.String("repos", "", "explicit comma-separated owner/repo list")
	primary := fs.String("primary", "", "v2 primary login")
	metered := fs.Bool("metered", false, "transfer the account-wide primary slot")
	shared := fs.Bool("shared-primary", false, "reserve the metered reviewer with v2 for each command")
	carry := fs.Bool("carry-queue", false, "transfer unsent reviews in queue order")
	add := fs.String("new-repos", "", "subset of --repos currently outside v2, with unattended fixes disabled")
	var observe bool
	var fixerReport string
	if mode == "check" {
		fs.BoolVar(&observe, "observe", false, "compare open PRs with the proposed transfer in memory")
		fs.Func("fixer-report", "saved fixer --check-host report", func(value string) error {
			if value == "" || fixerReport != "" {
				return errors.New("supply exactly one fixer report")
			}
			fixerReport = value
			return nil
		})
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	var baseline v3.Policy
	var repos []string
	var scan *cutoverScan
	switch mode {
	case "check", "take":
		if fs.NArg() != 1 || *scope == "" || *metered && *shared {
			return errors.New("expected cutover check|take --repos owner/repo,... [--metered | --shared-primary] [--new-repos LIST] [--carry-queue] BASELINE")
		}
		if observe {
			scan = &cutoverScan{}
		}
		if fixerReport != "" {
			if !observe || fixerReport == "-" && fs.Arg(0) == "-" {
				return errors.New("--fixer-report requires cutover check --observe and at most one input on stdin")
			}
			data, err := readInput(fixerReport, in)
			if err != nil {
				return err
			}
			if scan.host, err = parseFixerReport(data); err != nil {
				return err
			}
		}
		repos = strings.Split(strings.ToLower(*scope), ",")
		slices.Sort(repos)
		for i, repo := range repos {
			if !v3.ValidRepo(repo) || i != 0 && repos[i-1] == repo {
				return errors.New("expected unique owner/repo names")
			}
		}
		var err error
		baseline, err = readPolicy(fs.Arg(0), in)
		if err != nil {
			return err
		}
		if baseline.Reviewers == nil {
			baseline.Reviewers = catalog.Reviewers()
		}
		if err := baseline.Validate(); err != nil {
			return err
		}
	case "rollback-check", "rollback":
		if len(args) != 1 {
			return errors.New("rollback uses the stopped writer's journal and saved enrollment")
		}
	default:
		return errors.New("unknown cutover operation")
	}
	f, err := openFleet(gatewayClient)
	if err != nil {
		return err
	}
	if mode == "check" || mode == "take" {
		t := crq.V3Transfer{Repos: repos, Metered: *metered, SharedPrimary: *shared, CarryQueue: *carry}
		if *add != "" {
			t.NewRepos = strings.Split(strings.ToLower(*add), ",")
			slices.Sort(t.NewRepos)
		}
		if scan != nil {
			client, _, err := gatewayClient("crq-v3-shadow")
			if err != nil {
				return err
			}
			client.LimitThrottleWait(5 * time.Second)
			scan.client = client
		}
		result, err := f.takeScoped(ctx, dir, mode == "check", baseline, *primary, t, scan)
		if err != nil {
			return err
		}
		return printJSON(out, result)
	}
	result, err := f.restore(ctx, dir, mode == "rollback-check")
	if err != nil {
		return err
	}
	return printJSON(out, result)
}

func (f *fleet) takeScoped(ctx context.Context, dir string, check bool, baseline v3.Policy, primary string, t crq.V3Transfer, scan *cutoverScan) (rolloutStatus, error) {
	repos := t.Repos
	result := rolloutStatus{Mode: "check", Repos: repos, Metered: t.Metered, SharedPrimary: t.SharedPrimary, NewRepos: t.NewRepos, CarryQueue: t.CarryQueue}
	if scan != nil && !check {
		return result, errors.New("observation requires cutover check")
	}
	for _, repo := range t.NewRepos {
		owner, name, _ := strings.Cut(repo, "/")
		if !v3.ValidRepo(repo) || !slices.Contains(repos, repo) {
			return result, errors.New("new repositories must be included in the transfer scope")
		}
		var view struct {
			Repository struct {
				NameWithOwner, ViewerPermission string
				IsArchived                      bool
			}
		}
		const query = `query EnrollV3($owner:String!, $name:String!) {
			repository(owner:$owner, name:$name) { nameWithOwner viewerPermission isArchived }
		}`
		if err := f.client.GraphQL(ctx, query, map[string]any{"owner": owner, "name": name}, &view); err != nil {
			return result, err
		}
		if !strings.EqualFold(repo, view.Repository.NameWithOwner) || view.Repository.ViewerPermission != "ADMIN" || view.Repository.IsArchived {
			return result, fmt.Errorf("%s requires active administrator access under its current name", repo)
		}
	}
	var store *journal.Store
	t.ID, t.Previous = "preview", map[string]crq.RepoEnrollment{}
	h := handover{Transfer: t}
	if !check {
		var err error
		store, err = journal.Open(dir)
		if err != nil {
			return result, err
		}
		defer store.Close()
		var empty bool
		store.Read(func(s *v3.State) { empty = s.Seq == 0 })
		if !empty {
			return result, errors.New("takeover requires a fresh dedicated journal")
		}
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return result, err
		}
		h.Nonce = fmt.Sprintf("%x", nonce)
		h.Transfer.ID, h.Host, err = ownershipID(dir, h.Nonce)
		if err != nil {
			return result, err
		}
	}
	before, err := f.load(ctx)
	if err != nil {
		return result, err
	}
	for _, repo := range repos {
		if rec, ok := before.Enrollment(repo); ok {
			h.Transfer.Previous[repo] = rec
		}
	}
	// Exercise every gate, including the actual importer, before the CAS.
	original := before // PrepareV3 copies the maps it changes, including the temporary queue holds.
	now := time.Now().UTC()
	if err := f.service.PrepareV3(&before, h.Transfer, now); err != nil {
		return result, err
	}
	_, seed, err := f.makeSeed(before, h, baseline, primary, now)
	if err != nil {
		return result, err
	}
	for _, repo := range repos {
		if err := f.check(before, &seed, repo, now); err != nil {
			return result, err
		}
	}
	result.Historical, result.Revision = len(seed.Jobs), before.Rev
	if err := f.client.CheckCommentGateway(ctx); err != nil {
		return result, err
	}
	if check {
		if scan != nil {
			result.Observation, err = scan.preview(ctx, original, seed, now, f.service.ConfigIn(before, ""))
		}
		return result, err
	}
	data, err := json.Marshal(h)
	if err != nil {
		return result, err
	}
	if err := saveOnce(dir, handoverFile, data); err != nil {
		return result, err
	}
	frozen, err := f.service.TakeV3(ctx, h.Transfer)
	if err != nil {
		return result, fmt.Errorf("check the saved rollout ID before retrying a possible transfer: %w", err)
	}
	data, seed, err = f.makeSeed(frozen, h, baseline, primary, time.Now().UTC())
	if err == nil {
		err = saveOnce(dir, frozenFile, data)
	}
	if err == nil {
		err = store.Apply(v3.Event{Import: &seed})
	}
	if err != nil {
		return result, fmt.Errorf("v2 is fenced, keep this directory and run cutover rollback: %w", err)
	}
	result.Mode, result.ID, result.Epoch = "fenced", seed.FenceID, seed.PrimaryEpoch
	result.Historical, result.Revision = len(seed.Jobs), seed.Revision
	return result, nil
}

func (f *fleet) makeSeed(st crq.State, h handover, baseline v3.Policy, primary string, now time.Time) ([]byte, v3.Import, error) {
	// V2 must keep the queue barriers until rollback. Its private export
	// carries the operator holds and the original queue without barriers.
	export := st
	if err := h.Transfer.ClearQueueHolds(&export); err != nil {
		return nil, v3.Import{}, err
	}
	data, err := json.Marshal(export)
	if err != nil {
		return nil, v3.Import{}, err
	}
	plan := migrate.Plan
	if h.Transfer.SharedPrimary {
		plan = migrate.PlanShared
	}
	m, err := plan(data, baseline, primary, now, h.Transfer.Repos)
	if err != nil {
		return nil, m, err
	}
	for _, repo := range m.Repos {
		if err := crq.CheckV3Fence(st, repo, h.Transfer.ID, now); err != nil {
			return nil, m, err
		}
	}
	if h.Transfer.Metered != (m.PrimaryEpoch > 0) || h.Transfer.Metered && !st.HasV3PrimaryGrant(h.Transfer.ID, m.PrimaryEpoch, m.Repos, now) {
		return nil, m, errors.New("metered grant missing from frozen state")
	}
	m.FenceID, m.WriterHost = h.Transfer.ID, h.Host
	m.SharedPrimary, m.CarryQueue, m.NewRepos = h.Transfer.SharedPrimary, h.Transfer.CarryQueue, h.Transfer.NewRepos
	for _, repo := range m.NewRepos {
		if !slices.Contains(m.AutofixDisabled, repo) {
			m.AutofixDisabled = append(m.AutofixDisabled, repo)
		}
	}
	slices.Sort(m.AutofixDisabled)
	m.InflightTimeout = v3.Duration(f.service.ConfigIn(st, "").InflightTimeout)
	if m.WriterHost == "" {
		m.WriterHost = "preview"
	}
	e := v3.Event{At: now, Version: v3.JournalVersion, Import: &m}
	if err := v3.New().Check(e); err != nil {
		return nil, m, err
	}
	encoded, err := json.Marshal(e)
	if err != nil || len(encoded)+128 > v3.MaxRecordSize {
		return nil, m, errors.New("import exceeds the writer record limit")
	}
	return data, m, nil
}

func saveOnce(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".handover-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Link(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func readTransfer(dir string, m *v3.Import) (handover, error) {
	var h handover
	data, err := os.ReadFile(filepath.Join(dir, handoverFile))
	if err != nil {
		return h, err
	}
	if err := v3.Decode(data, &h); err != nil {
		return h, err
	}
	id, host, err := ownershipID(dir, h.Nonce)
	if err != nil || id != h.Transfer.ID || host != h.Host {
		return h, errors.New("rollout belongs to a different directory or host")
	}
	if m != nil {
		frozen, err := os.ReadFile(filepath.Join(dir, frozenFile))
		if err != nil || !strings.EqualFold(fmt.Sprintf("%x", sha256.Sum256(frozen)), m.SHA256) || id != m.FenceID || host != m.WriterHost ||
			h.Transfer.Metered != (m.PrimaryEpoch > 0) || !slices.Equal(m.Repos, h.Transfer.Repos) ||
			h.Transfer.SharedPrimary != m.SharedPrimary || h.Transfer.CarryQueue != m.CarryQueue || !slices.Equal(h.Transfer.NewRepos, m.NewRepos) {
			return h, errors.New("handover, frozen export and journal do not match")
		}
	}
	return h, nil
}

func (c *control) activate(ctx context.Context, dir, id string, watch []string, connect func() (*fleet, error)) error {
	var m *v3.Import
	c.store.Read(func(s *v3.State) { m = s.Imported })
	if id == "" {
		if m != nil && m.FenceID != "" {
			return errors.New("a transferred journal requires --active with its original ID")
		}
		return nil
	}
	repos := slices.Clone(watch)
	slices.Sort(repos)
	if m == nil || m.FenceID != id || c.intake == nil || !slices.Equal(m.Repos, repos) {
		return errors.New("active writer requires the exact transferred journal, rollout ID and watch list")
	}
	if _, err := readTransfer(dir, m); err != nil {
		return err
	}
	for repo, host := range c.fixHosts {
		if host != m.WriterHost || slices.Contains(m.AutofixDisabled, repo) {
			return fmt.Errorf("autofix disabled or not assigned to this host for %s", repo)
		}
	}
	f, err := connect()
	if err != nil {
		return err
	}
	a, err := f.bind(ctx, m)
	if err != nil {
		return err
	}
	// A missing journal after activation cannot be treated as an interrupted
	// takeover with zero receipts. Mark this before the first external action.
	if err := saveOnce(dir, "activated", []byte(id)); err != nil {
		data, readErr := os.ReadFile(filepath.Join(dir, "activated"))
		if !errors.Is(err, os.ErrExist) || readErr != nil || string(data) != id {
			return err
		}
		if err := syncDirectory(dir); err != nil {
			return err
		}
	}
	c.active = a
	return nil
}

func (f *fleet) restore(ctx context.Context, dir string, preview bool) (rolloutStatus, error) {
	var result rolloutStatus
	store, err := journal.Open(dir)
	if err != nil {
		return result, err
	}
	defer store.Close()
	store.Read(func(s *v3.State) {
		result, err = f.restoreStopped(ctx, dir, preview, s)
	})
	return result, err
}

func (f *fleet) restoreStopped(ctx context.Context, dir string, preview bool, s *v3.State) (rolloutStatus, error) {
	result := rolloutStatus{Mode: "rollback-check"}
	h, err := readTransfer(dir, s.Imported)
	if err != nil {
		return result, err
	}
	t := h.Transfer
	result.ID, result.Repos, result.Metered = t.ID, t.Repos, t.Metered
	result.SharedPrimary, result.CarryQueue, result.NewRepos = t.SharedPrimary, t.CarryQueue, t.NewRepos
	var usage crq.V3PrimaryUsage
	if m := s.Imported; m != nil {
		result.Epoch = m.PrimaryEpoch
		if t.Metered || t.SharedPrimary {
			usage.BlockedUntil = s.Until[m.Primary]
		}
		if t.Metered {
			for _, cmd := range s.Commands() {
				if cmd.Reviewer == m.Primary && !cmd.ChargedAt.IsZero() {
					usage.Fires = append(usage.Fires, cmd.ChargedAt)
				}
			}
		}
	} else {
		// The remote CAS may have succeeded before the seed reached disk.
		if _, err := os.Lstat(filepath.Join(dir, "activated")); !errors.Is(err, os.ErrNotExist) || s.Seq != 0 {
			return result, errors.New("missing original journal, restore a verified backup before rollback")
		}
		if t.Metered {
			current, err := f.load(ctx)
			if err != nil {
				return result, err
			}
			result.Epoch = current.V3PrimaryEpoch
		}
	}
	st, err := f.service.RestoreV2(ctx, t, result.Epoch, usage, preview, func(st *state.State, now time.Time) error {
		if s.Imported == nil {
			return nil
		}
		return migrate.Rollback(s, st, now)
	})
	if err != nil {
		return result, err
	}
	if !preview {
		result.Mode = "restored"
	}
	result.Revision = st.Rev
	return result, nil
}
