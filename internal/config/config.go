// Package config reads this machine's settings: ~/.config/crq/env, with the
// process environment on top. What crq reviews and how is in its journal.
package config

import (
	"bufio"
	"cmp"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DefaultServer is where crq serve listens unless told otherwise.
const DefaultServer = "http://127.0.0.1:7777"

type Config struct {
	// Host names this machine in receipts and in the request accounting.
	Host string
	// ServerURL and ServerToken reach the crq serve that has the GitHub
	// credential, on this machine or another one.
	ServerURL, ServerToken string
	DryRun                 bool
	env                    map[string]string
	fileToken              bool
}

// Path is the settings file. It is absolute, because a service starts in
// another directory than the shell that installed it.
func Path() string {
	if path := strings.TrimSpace(os.Getenv("CRQ_CONFIG")); path != "" {
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "crq", "env")
}

func Load() (Config, error) {
	file := map[string]string{}
	if path := Path(); path != "" {
		var err error
		if file, err = read(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Config{}, err
		}
	}
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if k, v, ok := strings.Cut(entry, "="); ok {
			env[k] = v
		}
	}
	c := New(file, env)
	c.fileToken = strings.TrimSpace(file["GITHUB_TOKEN"]+file["GH_TOKEN"]) != ""
	return c, nil
}

// FileToken reports a GitHub token in the settings file, which every process
// of this machine finds.
func (c Config) FileToken() bool { return c.fileToken }

// New puts env on top of file.
func New(file, env map[string]string) Config {
	all := maps.Clone(file)
	if all == nil {
		all = map[string]string{}
	}
	maps.Copy(all, env)
	if _, explicit := env["CRQ_SERVER_URL"]; explicit {
		// The file's token belongs to the server in the file.
		all["CRQ_SERVER_TOKEN"] = env["CRQ_SERVER_TOKEN"]
	}
	host, _ := os.Hostname()
	return Config{
		Host:        cmp.Or(all["CRQ_HOST"], host),
		ServerURL:   cmp.Or(strings.TrimSpace(all["CRQ_SERVER_URL"]), DefaultServer),
		ServerToken: strings.TrimSpace(all["CRQ_SERVER_TOKEN"]),
		DryRun:      all["CRQ_DRY_RUN"] == "1",
		env:         all,
	}
}

// Env is a copy of every setting.
func (c Config) Env() map[string]string { return maps.Clone(c.env) }

// ExportToken lets the GitHub client and git find a token that is only in the
// settings file. Only the processes that talk to GitHub may do this. A token
// in the environment, under either name, stays the one in use.
func (c Config) ExportToken() {
	if os.Getenv("GITHUB_TOKEN") != "" || os.Getenv("GH_TOKEN") != "" {
		return
	}
	for _, key := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if v := strings.TrimSpace(c.env[key]); v != "" {
			os.Setenv(key, v)
		}
	}
}

// Export puts settings into the environment for code that looks only there. What
// the environment already has stays.
func (c Config) Export(keys ...string) {
	for _, key := range keys {
		if v := strings.TrimSpace(c.env[key]); v != "" && os.Getenv(key) == "" {
			os.Setenv(key, v)
		}
	}
}

func read(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		line := strings.TrimPrefix(strings.TrimSpace(scan.Text()), "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 {
			if unquoted, err := strconv.Unquote(v); err == nil {
				v = unquoted
			} else if v[0] == '\'' && v[len(v)-1] == '\'' {
				v = v[1 : len(v)-1]
			}
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, scan.Err()
}
