package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"strings"

	"github.com/kristofferR/codereview-queue/internal/config"
	"github.com/kristofferR/codereview-queue/internal/service"
	"github.com/kristofferR/codereview-queue/internal/writer"
)

// modelSettings are what a command needs that starts a model or commits what it
// wrote. They can be in the settings file, so a service finds them too.
var modelSettings = []string{"CRQ_V3_CODEX_HOME", "CRQ_V3_GIT_NAME", "CRQ_V3_GIT_EMAIL", "T3CODE_HOME"}

// installFixer keeps crq fixer running as a service of its own. It works on
// while crq serve is restarted.
func installFixer(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("fixer install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("fleet", "", "the fixer's file")
	o := service.Options{Name: "fixer"}
	fs.BoolVar(&o.DryRun, "dry-run", false, "only show what it would do")
	fs.BoolVar(&o.SkipAuthCheck, "skip-auth-check", false, "the service will find a GitHub credential that this shell cannot read")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *file == "" {
		return errors.New("usage: crq fixer install --fleet FILE [--dry-run] [--skip-auth-check]")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	o.DryRun = o.DryRun || cfg.DryRun
	path, err := filepath.Abs(*file)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(journalDir())
	if err != nil {
		return err
	}
	cfg.Export(modelSettings...)
	if o.Programs, err = writer.FixerPrograms(path, dir); err != nil {
		return err
	}
	o.Args = []string{"--fleet", path}
	o.Check = []string{"fixer", "--fleet", path, "--check-host"}
	// Written down as they are now, so nothing that the session has instead can
	// take their place later.
	o.Env = map[string]string{"CRQ_DIR": dir}
	for _, key := range modelSettings {
		if v := strings.TrimSpace(cfg.Env()[key]); v != "" {
			o.Env[key] = v
		}
	}
	plan, err := service.Install(ctx, o)
	return errors.Join(err, printJSON(out, plan))
}
