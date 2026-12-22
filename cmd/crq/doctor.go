package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/config"
	"github.com/kristofferR/codereview-queue/internal/preflight"
)

type doctorReport struct {
	Version string       `json:"version"`
	Ready   bool         `json:"ready"`
	Config  string       `json:"config"`
	Journal string       `json:"journal,omitempty"` // when crq serve runs here
	Server  doctorServer `json:"server"`
	Repos   int          `json:"repositories"`
	// CodeRabbit is only needed for crq preflight.
	CodeRabbit    codeRabbitAuth `json:"coderabbit_cli"`
	OtherInstalls []otherInstall `json:"other_installs,omitempty"`
	Advice        []string       `json:"advice"`
}

type doctorServer struct {
	Where     string `json:"where"` // this machine, or an address
	Reachable bool   `json:"reachable"`
	Error     string `json:"error,omitempty"`
}

type otherInstall struct {
	Path    string `json:"path"`
	Version string `json:"version,omitempty"`
}

// doctor says whether crq works from here, and what to do if it does not. It
// fails until it does.
func doctor(ctx context.Context, out io.Writer) error {
	r := doctorReport{Version: version, Config: config.Path(), Advice: []string{}}
	advise := func(s string) { r.Advice = append(r.Advice, s) }

	link, dir, done := connect()
	defer done()
	if _, away := link.(unreachable); dir != "" && !away {
		r.Journal, r.Server.Where = dir, "this machine"
	} else if cfg, err := config.Load(); err == nil {
		// Whatever else the setting holds could be a secret.
		r.Server.Where = "CRQ_SERVER_URL, which is not a plain address"
		if u, err := url.Parse(cfg.ServerURL); err == nil && u.Host != "" {
			r.Server.Where = u.Scheme + "://" + u.Host
		}
	}
	var view struct {
		Repos []json.RawMessage `json:"repos"`
	}
	quick, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ask(quick, link, "/api/repos", &view); err != nil {
		r.Server.Error = err.Error()
		advise("crq serve does not answer. On the machine it should run on, use crq serve install and read its log")
	} else {
		r.Server.Reachable, r.Repos = true, len(view.Repos)
		if r.Repos == 0 {
			advise("no repository is reviewed yet, add one with crq repos add OWNER/REPO")
		}
	}
	r.Ready = r.Server.Reachable && r.Repos > 0

	if binary, err := preflight.CodeRabbitBinary(""); err != nil {
		r.CodeRabbit.Error = "not installed"
		advise("optional: install the CodeRabbit CLI for crq preflight")
	} else if r.CodeRabbit = codeRabbitLogin(ctx, binary); !r.CodeRabbit.Authenticated {
		advise("optional: sign the CodeRabbit CLI in with coderabbit auth login")
	}
	for _, other := range otherInstalls(ctx) {
		r.OtherInstalls = append(r.OtherInstalls, other)
		advise("another crq is at " + other.Path + ", replace or remove it")
	}
	if err := printJSON(out, r); err != nil || r.Ready {
		return err
	}
	return exitCode(1)
}

// otherInstalls finds a different crq that a shell or a service could run
// instead of this one.
func otherInstalls(ctx context.Context) []otherInstall {
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	digest := func(path string) []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(data)
		return sum[:]
	}
	mine, seen := digest(self), map[string]bool{}
	var out []otherInstall
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "go", "bin"), filepath.Join(home, ".local", "bin"))
	}
	for _, dir := range dirs {
		path, err := exec.LookPath(filepath.Join(dir, "crq"))
		if err == nil {
			path, err = filepath.EvalSymlinks(path)
		}
		if err != nil || seen[path] {
			continue
		}
		seen[path] = true
		if theirs := digest(path); theirs == nil || bytes.Equal(theirs, mine) {
			continue
		}
		quick, cancel := context.WithTimeout(ctx, 3*time.Second)
		v, _ := exec.CommandContext(quick, path, "version").Output()
		cancel()
		out = append(out, otherInstall{Path: path, Version: strings.TrimSpace(string(v))})
	}
	return out
}
