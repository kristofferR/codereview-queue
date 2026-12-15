package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	"github.com/kristofferR/codereview-queue/internal/dialect"
	"github.com/kristofferR/codereview-queue/internal/engine"
	"github.com/kristofferR/codereview-queue/internal/v3"
	"github.com/kristofferR/codereview-queue/internal/v3/dispatch"
	"github.com/kristofferR/codereview-queue/internal/v3/migrate"
)

// Only the explicit handover and active paths open the production store.
// No direct GitHub client, git fallback or second copy of the credentials.
type fleet struct {
	client  dispatch.Client
	service *crq.Service
	store   crq.StateStore
}

func openFleet() (*fleet, error) {
	if strings.TrimSpace(os.Getenv("CRQ_STATE_GIT_FALLBACK")) == "1" {
		return nil, errors.New("v3 handover requires the GitHub gateway for v2 state")
	}
	cfg, err := crq.LoadGatewayConfig()
	if err != nil {
		return nil, err
	}
	if cfg.DryRun {
		return nil, errors.New("live ownership is unavailable in dry-run mode")
	}
	client, err := crq.NewGatewayClient()
	if err != nil {
		return nil, err
	}
	client.EnableRequestLog("crq-v3@" + cfg.Host)
	store := crq.NewGitStateStore(cfg, client, nil)
	return &fleet{client, crq.NewService(cfg, client, store, nil), store}, nil
}

func (f *fleet) load(ctx context.Context) (crq.State, error) {
	st, _, err := f.store.Load(ctx)
	if err != nil {
		return crq.State{}, fmt.Errorf("read v2 ownership: %w", err)
	}
	if st.Rev <= 0 {
		return crq.State{}, errors.New("missing v2 state revision")
	}
	return st, nil
}

// The system identifier is only a salted hash input. Never journal or log it.
// A copied journal on another machine can have an identical path and hostname.
func machineID() ([]byte, error) {
	var id string
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/etc/machine-id")
		if err != nil {
			return nil, err
		}
		id = strings.TrimSpace(string(data))
	case "darwin":
		data, err := exec.Command("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(data)) {
			if _, value, found := strings.Cut(line, `"IOPlatformUUID" = "`); found {
				id, _, _ = strings.Cut(value, `"`)
				break
			}
		}
	}
	b, err := hex.DecodeString(strings.ReplaceAll(id, "-", ""))
	if err != nil || len(b) != 16 || !slices.ContainsFunc(b, func(v byte) bool { return v != 0 }) {
		return nil, errors.New("active writer needs a stable system identifier")
	}
	return b, nil
}

func ownershipID(dir, nonce string) (string, string, error) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "", "", errors.New("an active writer needs a hostname")
	}
	host = strings.ToLower(host)
	path, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	if len(nonce) != 32 {
		return "", "", errors.New("missing handover nonce")
	}
	id, err := machineID()
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(append([]byte(host+"\x00"+path+"\x00"+nonce), id...))
	return fmt.Sprintf("v3-%x", sum[:16]), host, nil
}

func (f *fleet) check(st crq.State, m *v3.Import, repo string, now time.Time) error {
	if !m.Contains(repo) || st.Rev < m.Revision {
		return errors.New("outside live scope or stale v2 revision")
	}
	if err := crq.CheckV3Fence(st, repo, m.FenceID, now); err != nil {
		return err
	}
	if f.service.EnrollmentIn(st, repo).Source != "state" {
		return errors.New("repository is excluded by host policy")
	}
	if m.PrimaryEpoch > 0 && (st.V3PrimaryHandoff != 0 || !st.HasV3PrimaryGrant(m.FenceID, m.PrimaryEpoch, m.Repos, now) || st.ActivePrimary() != "") {
		return errors.New("lost or conflicting metered account grant")
	}
	cfg := f.service.ConfigIn(st, repo)
	_, registered := st.V3PrimaryShares[m.FenceID]
	if registered != m.SharedPrimary || m.SharedPrimary && (time.Duration(m.InflightTimeout) != cfg.InflightTimeout || st.V3PrimaryOwner != "" && st.V3PrimaryHandoff == 0) {
		return errors.New("shared account settings changed or an exclusive account grant is active")
	}
	return checkReviewers(cfg, m, repo)
}

// v2 allows the short spelling. v3 authenticates the full REST bot identity.
func botLogin(login string) string {
	return dialect.NormalizeBotName(strings.ToLower(login)) + "[bot]"
}

// Verify the effective result, including host-only settings absent from
// the export. A valid JSON policy can still omit a required reviewer.
func checkReviewers(cfg crq.Config, m *v3.Import, repo string) error {
	selected := map[string]v3.Selection{}
	for _, rule := range m.Policy.Rules {
		if rule.Scope.Repo == repo {
			maps.Copy(selected, rule.Reviewers)
		}
	}
	for _, r := range cfg.Reviewers {
		login := botLogin(r.Login)
		var name string
		for key, bot := range m.Policy.Reviewers {
			if strings.EqualFold(bot.Login, login) {
				name = key
				break
			}
		}
		selection := selected[name]
		once := slices.ContainsFunc(cfg.OnceBots, func(bot string) bool { return botLogin(bot) == login })
		if (selection.Mode == "required") != r.Required || r.Required && (selection.Once != once || !selection.MustAnswer) {
			return fmt.Errorf("%s needs a baseline matching v2 requirements for %s", repo, login)
		}
		bot := m.Policy.Reviewers[name]
		if selection.Mode == "required" || selection.Mode == "optional" {
			triggered := r.Trigger == engine.TriggerAlways || r.Trigger == engine.TriggerSelfHeal
			if r.Metered() != (name == m.Primary) || (triggered || bot.Command != "") && (bot.Command != r.Command || !dispatch.SupportsCommand(bot)) {
				return fmt.Errorf("%s needs a supported reviewer command matching v2 for %s", repo, login)
			}
		}
		if r.Metered() {
			if name != m.Primary || bot.Slots != 1 || time.Duration(bot.Interval) < cfg.MinInterval || m.PrimaryEpoch == 0 && !m.SharedPrimary {
				return fmt.Errorf("%s needs a metered grant and v2 pacing", repo)
			}
		}
		delete(selected, name)
	}
	for name, r := range selected {
		if r.Mode != "" && r.Mode != "off" {
			return fmt.Errorf("%s baseline enables unconfigured reviewer %s", repo, name)
		}
	}
	return nil
}

func (f *fleet) bind(ctx context.Context, m *v3.Import) (*authority, error) {
	st, err := f.load(ctx)
	if err != nil {
		return nil, err
	}
	for _, repo := range m.Repos {
		if err := f.check(st, m, repo, time.Now()); err != nil {
			return nil, err
		}
	}
	if err := f.client.CheckCommentGateway(ctx); err != nil {
		return nil, err
	}
	baseline := f.service.ConfigIn(st, "")
	transfer := crq.V3Transfer{ID: m.FenceID, Repos: m.Repos, CarryQueue: m.CarryQueue}
	check := func(st crq.State, t v3.Target) error {
		if _, held := st.HeldPR(t.Repo, t.PR); held && !transfer.OwnsQueueHold(&st, t.Repo, t.PR) && !migrate.SameHold(st, t.Key(), m.Jobs[t.Key()]) {
			return errors.New("a new v2 hold needs reconciliation")
		}
		cfg := f.service.ConfigIn(st, t.Repo)
		if !maps.Equal(cfg.SkipAuthors, baseline.SkipAuthors) || !maps.Equal(cfg.SkipLabels, baseline.SkipLabels) || cfg.SkipMarker != baseline.SkipMarker {
			return errors.New("fleet exclusions changed, restart the writer to recheck affected pull requests")
		}
		return f.check(st, m, t.Repo, time.Now())
	}
	fresh := func(ctx context.Context, t v3.Target) (crq.State, error) {
		st, err := f.load(ctx)
		if err != nil {
			return st, err
		}
		return st, check(st, t)
	}
	a := &authority{scope: m, client: f.client, skip: baseline.ReviewExclusion}
	if m.SharedPrimary {
		// Watch through the next revision in case the previous process's
		// final reservation is still reaching the remote ref.
		a.shared = &sharedAccount{fleet: f, grant: m, check: check, afterRev: st.Rev + 1, recheck: time.Now().Add(30 * time.Second)}
		a.shared.recover(st)
	}
	a.check = func(ctx context.Context, t v3.Target, autofix bool) error {
		st, err := fresh(ctx, t)
		if err != nil {
			return err
		}
		if autofix && (!st.AutofixEnabled(t.Repo) || slices.Contains(m.AutofixDisabled, t.Repo)) {
			return errors.New("autofix is disabled for this repository")
		}
		return nil
	}
	a.reviewer = func(ctx context.Context, cmd v3.Command) (crq.Reviewer, error) {
		st, err := fresh(ctx, cmd.Target)
		if err != nil {
			return crq.Reviewer{}, err
		}
		for _, r := range f.service.ConfigIn(st, cmd.Repo).Reviewers {
			if !strings.EqualFold(botLogin(r.Login), cmd.ReviewerConfig.Login) ||
				r.Command == "" || r.Command != cmd.ReviewerConfig.Command || r.Metered() != (cmd.Reviewer == m.Primary) {
				continue
			}
			if r.Metered() {
				if a.shared != nil {
					err = crq.CheckV3Borrow(st, a.shared.loan(cmd), time.Now())
				} else {
					err = crq.CheckV3Primary(st, cmd.Repo, m.FenceID, m.PrimaryEpoch, time.Now())
				}
				if err != nil {
					return crq.Reviewer{}, err
				}
				if until := st.Account.BlockedUntil; until != nil && time.Now().Before(*until) {
					return crq.Reviewer{}, errors.New("v2 observed a newer account cooldown")
				}
			}
			return r, nil
		}
		return crq.Reviewer{}, errors.New("reviewer is not enabled by the current fleet policy")
	}
	return a, nil
}
