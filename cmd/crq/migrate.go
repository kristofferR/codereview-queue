package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/crq"
	ghapi "github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3/upgrade"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

const migrateUsage = "usage: crq migrate [--apply [--stopped]] [--into DIR] [--allow-autofix REPOS] [--journal DIR]... [--state FILE]"

// migrate previews or performs the one-time move from 2.x to a journal that
// owns its settings. It reads the old state and journals and never writes
// to them. The old crq serve may keep running for it, else use crq --direct.
func migrate(ctx context.Context, cfg crq.Config, connect func() (*ghapi.GitHub, error), args []string) error {
	o := upgrade.Options{Env: cfg.Env(), Claim: writer.Claim}
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.BoolVar(&o.Apply, "apply", false, "write the new journal, otherwise only show what it would hold")
	fs.BoolVar(&o.Stopped, "stopped", false, "confirm that crq autoreview and crq autofix run on no machine any more")
	fs.StringVar(&o.Into, "into", journalDir(), "directory for the new journal")
	allowed := fs.String("allow-autofix", "", "what the crq-v3 writers had as --allow-autofix, to keep fixing there")
	export := fs.String("state", "", "saved 2.x state to preview in place of the one on GitHub")
	fs.Func("journal", "directory of a crq-v3 writer to include, default is every one this machine routes to", func(dir string) error {
		o.Journals = append(o.Journals, dir)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	for pair := range strings.SplitSeq(strings.ToLower(*allowed), ",") {
		if repo, _, _ := strings.Cut(strings.TrimSpace(pair), "@"); repo != "" {
			o.Autofix = append(o.Autofix, repo)
		}
	}
	if fs.NArg() != 0 || o.Into == "" || *export != "" && o.Apply {
		return errors.New(migrateUsage)
	}
	if len(o.Journals) == 0 {
		routes, err := readV3Routes()
		if err != nil {
			return err
		}
		dirs := map[string]bool{}
		for repo, route := range routes {
			if route == "gateway" {
				return fmt.Errorf("the journal for %s is on another machine, run crq migrate there", repo)
			}
			dirs[strings.TrimPrefix(route, "shared:")] = true
		}
		o.Journals = slices.Sorted(maps.Keys(dirs))
	}
	var err error
	if *export != "" {
		o.State, err = os.ReadFile(*export)
	} else {
		var client *ghapi.GitHub
		if client, err = connect(); err != nil {
			return err
		}
		var sha string
		sha, o.State, err = readV2State(ctx, cfg, client)
		o.Unchanged = func() error {
			if now, err := client.GetRef(ctx, cfg.GateRepo, cfg.StateRef); err != nil {
				return err
			} else if now != sha {
				return errors.New("the 2.x state changed while it was read. Stop crq on every machine, then run this again")
			}
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("read the 2.x state: %w", err)
	}
	plan, err := upgrade.Run(o, time.Now())
	if plan != nil {
		printJSON(plan)
	}
	return err
}

func journalDir() string {
	if dir := os.Getenv("CRQ_V3_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil && os.Getenv("XDG_STATE_HOME") == "" {
		return ""
	}
	return filepath.Join(cmp.Or(os.Getenv("XDG_STATE_HOME"), filepath.Join(home, ".local", "state")), "crq", "v3")
}

// readV2State returns the state 2.x keeps in a git ref, byte for byte, and
// the commit it is in.
func readV2State(ctx context.Context, cfg crq.Config, client *ghapi.GitHub) (sha string, data []byte, err error) {
	if err := cfg.RequireState(); err != nil {
		return "", nil, err
	}
	sha, err = client.GetRef(ctx, cfg.GateRepo, cfg.StateRef)
	if err != nil {
		return "", nil, err
	}
	commit, err := client.GetCommit(ctx, cfg.GateRepo, sha)
	if err != nil {
		return "", nil, err
	}
	tree, err := client.GetTree(ctx, cfg.GateRepo, commit.Tree.SHA)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range tree.Tree {
		if entry.Path == "state.json" {
			data, err = client.GetBlob(ctx, cfg.GateRepo, entry.SHA)
			return sha, data, err
		}
	}
	return "", nil, fmt.Errorf("%s has no state.json on %s", cfg.GateRepo, cfg.StateRef)
}
