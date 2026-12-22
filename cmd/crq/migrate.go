package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/config"
	"github.com/kristofferR/codereview-queue/internal/gh"
	"github.com/kristofferR/codereview-queue/internal/v3/upgrade"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

// migrate previews or performs the one-time move from 2.x to a journal that
// owns its settings. It reads the old state and journals and never writes to
// them.
func migrate(ctx context.Context, args []string, out io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	o := upgrade.Options{Env: cfg.Env(), Claim: writer.Claim}
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&o.Apply, "apply", false, "write the new journal, otherwise only show what it would hold")
	fs.BoolVar(&o.Stopped, "stopped", false, "confirm that crq autoreview and crq autofix run on no machine any more")
	fs.StringVar(&o.Into, "into", journalDir(), "directory for the new journal")
	allowed := fs.String("allow-autofix", "", "what the crq-v3 writers had as --allow-autofix, to keep fixing there")
	direct := fs.Bool("direct", false, "read GitHub with this machine's own credential, when no crq serve runs")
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
		return errors.New("usage: crq migrate [--apply [--stopped]] [--direct] [--into DIR] [--allow-autofix REPOS] [--journal DIR]... [--state FILE]")
	}
	if len(o.Journals) == 0 {
		if o.Journals, err = routedJournals(); err != nil {
			return err
		}
	}
	if *export != "" {
		o.State, err = os.ReadFile(*export)
	} else {
		var client *gh.GitHub
		if *direct {
			cfg.ExportToken()
			client, err = gh.NewGitHub(ctx)
		} else {
			client, err = gh.NewGitHubViaServer(cfg.ServerURL, cfg.ServerToken)
		}
		if err != nil {
			return err
		}
		var sha string
		sha, o.State, err = readV2State(ctx, cfg, client)
		o.Unchanged = func() error {
			if now, err := client.GetRef(ctx, stateRepo(cfg), stateRef(cfg)); err != nil {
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
		err = errors.Join(err, printJSON(out, plan))
	}
	return err
}

// routedJournals are the crq-v3 writers that 2.x handed repositories to.
func routedJournals() ([]string, error) {
	path := os.Getenv("CRQ_V3_ROUTES")
	if path == "" {
		root := os.Getenv("XDG_CONFIG_HOME")
		if root == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			root = filepath.Join(home, ".config")
		}
		path = filepath.Join(root, "crq", "v3-routes.json")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && os.Getenv("CRQ_V3_ROUTES") == "" {
		return nil, nil
	}
	routes := map[string]string{}
	if err == nil {
		err = json.Unmarshal(data, &routes)
	}
	if err != nil {
		return nil, fmt.Errorf("read the journals in use from %s: %w", path, err)
	}
	dirs := map[string]bool{}
	for repo, route := range routes {
		if route == "gateway" {
			return nil, fmt.Errorf("the journal for %s is on another machine, run crq migrate there", repo)
		}
		dirs[strings.TrimPrefix(route, "shared:")] = true
	}
	return slices.Sorted(maps.Keys(dirs)), nil
}

func stateRepo(cfg config.Config) string { return cfg.Env()["CRQ_REPO"] }

func stateRef(cfg config.Config) string { return cmp.Or(cfg.Env()["CRQ_STATE_REF"], "crq-state-v3") }

// readV2State returns the state 2.x keeps in a git ref, byte for byte, and
// the commit it is in.
func readV2State(ctx context.Context, cfg config.Config, client *gh.GitHub) (sha string, data []byte, err error) {
	repo := stateRepo(cfg)
	if repo == "" {
		return "", nil, errors.New("CRQ_REPO names the repository with the 2.x state, and it is not set")
	}
	sha, err = client.GetRef(ctx, repo, stateRef(cfg))
	if err != nil {
		return "", nil, err
	}
	commit, err := client.GetCommit(ctx, repo, sha)
	if err != nil {
		return "", nil, err
	}
	tree, err := client.GetTree(ctx, repo, commit.Tree.SHA)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range tree.Tree {
		if entry.Path == "state.json" {
			data, err = client.GetBlob(ctx, repo, entry.SHA)
			return sha, data, err
		}
	}
	return "", nil, fmt.Errorf("%s has no state.json on %s", repo, stateRef(cfg))
}
