package writer

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kristofferR/codereview-queue/internal/v3"
)

// settingsCommand turns a settings command into one request to the writer.
func settingsCommand(cmd string, args []string) (method, path string, body []byte, err error) {
	path = "/api/" + cmd
	put := func(path string, value any) (string, string, []byte, error) {
		body, err := json.Marshal(value)
		return http.MethodPut, path, body, err
	}
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch {
	case sub == "":
		return http.MethodGet, path, nil, nil
	case cmd == "repos" && (sub == "add" || sub == "remove") && len(args) > 1:
		in := repoPatch{Repo: strings.ToLower(args[1]), Removed: sub == "remove"}
		fs := settingsFlags(cmd + " " + sub)
		if in.Removed {
			fs.StringVar(&in.Reason, "reason", "", "why")
		} else {
			onOff := func(name, usage string, set **bool) {
				fs.BoolFunc(name, usage, func(v string) error {
					on, err := strconv.ParseBool(v)
					*set = &on
					return err
				})
			}
			onOff("autofix", "let a permitted worker fix it unattended", &in.Autofix)
			onOff("keep-requests", "leave answered review requests on the pull request", &in.KeepRequests)
			onOff("commands", "let people with write access post /crq commands on pull requests", &in.Commands)
			onOff("auto-report", "keep one report comment per pull request up to date", &in.AutoReport)
			onOff("auto-cleanup", "fold finished bot comments into that report", &in.AutoCleanup)
			fs.Func("merge", "merge finished pull requests: squash, merge, rebase or off", func(v string) error {
				if v = strings.ToLower(v); v == "off" {
					v = ""
				}
				in.Merge = &v
				return nil
			})
			choice := func(name, usage string, set **string) {
				fs.Func(name, usage, func(v string) error {
					if v == "default" {
						v = ""
					}
					*set = &v
					return nil
				})
			}
			choice("fix-model", "the model of an unattended fix, or default", &in.FixModel)
			choice("fix-effort", "how hard it thinks, or default", &in.FixEffort)
			choice("fix-from", "the least serious finding it starts for", &in.FixFrom)
			fs.Func("fix-attempts", "how often it tries one pull request", func(v string) error {
				n, err := strconv.Atoi(v)
				in.FixAttempts = &n
				return err
			})
		}
		if err := parseSettings(fs, args[2:]); err != nil {
			return "", "", nil, err
		}
		return put(path, in)
	case cmd == "repos" && sub == "inherit" && (len(args) == 2 || len(args) == 3):
		in := repoPatch{Repo: strings.ToLower(args[1]), Inherit: []string{v3.SameOptions}}
		if len(args) == 3 {
			if in.Inherit = names(strings.ReplaceAll(args[2], "-", "_")); len(in.Inherit) == 0 {
				return "", "", nil, errors.New("name the options to give up, or none for those that say the same anyway")
			}
		}
		return put(path, in)
	case cmd == "reviewers" && (sub == "set" || sub == "clear") && len(args) > 1:
		repo := strings.ToLower(args[1])
		if repo == "*" {
			repo = ""
		} else if !v3.ValidRepo(repo) {
			return "", "", nil, errors.New("expected owner/repo or *")
		}
		id := v3.ReviewersRuleID(repo)
		if sub == "clear" {
			if len(args) != 2 {
				return "", "", nil, errors.New("usage: reviewers clear REPO|*")
			}
			return http.MethodDelete, path + "?repo=" + url.QueryEscape(repo), nil, nil
		}
		rule, err := parseRule(append([]string{id, args[1]}, args[2:]...))
		if err != nil {
			return "", "", nil, err
		}
		if want := (v3.Rule{ID: id, Scope: v3.Scope{Repo: repo}, Reviewers: rule.Reviewers}); !sameJSON(want, rule) {
			return "", "", nil, errors.New("reviewers set only lists reviewers, use rule set for deadlines, budgets or a narrower scope")
		}
		body, err := json.Marshal(reviewerList{Repo: repo, Reviewers: rule.Reviewers})
		return http.MethodPost, path, body, err
	case cmd == "reviewers" && sub == "edit" && len(args) > 1:
		in, err := parseReviewerPatch(args[1], args[2:])
		if err != nil {
			return "", "", nil, err
		}
		return put(path, in)
	case cmd == "reviewers" && (sub == "lift" || sub == "restore") && len(args) > 1:
		in := accountChange{Reviewer: strings.ToLower(args[1]), Out: sub == "lift"}
		fs := settingsFlags(cmd + " " + sub)
		fs.StringVar(&in.Owner, "account", "", "repository owner")
		if in.Out {
			fs.StringVar(&in.Reason, "reason", "", "why")
		}
		if err := parseSettings(fs, args[2:]); err != nil {
			return "", "", nil, err
		}
		in.Owner = strings.ToLower(in.Owner)
		return put("/api/accounts", in)
	case cmd == "reviewers" && len(args) == 1 && v3.ValidRepo(strings.ToLower(sub)):
		return http.MethodGet, path + "?repo=" + url.QueryEscape(strings.ToLower(sub)), nil, nil
	case cmd == "filters" && sub == "set":
		var in v3.Filters
		fs := settingsFlags(cmd + " " + sub)
		fs.Func("skip-authors", "GitHub logins", func(v string) error { in.SkipAuthors = names(v); return nil })
		fs.Func("skip-labels", "labels", func(v string) error { in.SkipLabels = names(v); return nil })
		fs.StringVar(&in.SkipMarker, "skip-marker", "", "text in a PR body")
		if err := parseSettings(fs, args[1:]); err != nil {
			return "", "", nil, err
		}
		return put(path, in)
	}
	return "", "", nil, fmt.Errorf("invalid %q command or arguments, see crq help", cmd)
}

func settingsFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func parseSettings(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return nil
}

func names(list string) []string {
	var out []string
	for _, name := range strings.Split(strings.ToLower(list), ",") {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func sameJSON(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && string(x) == string(y)
}

func parseReviewerPatch(name string, args []string) (reviewerPatch, error) {
	in := reviewerPatch{Name: name}
	fs := settingsFlags("reviewers edit")
	text := func(name string, dst **string) {
		fs.Func(name, name, func(v string) error { *dst = &v; return nil })
	}
	window := func(name string, dst **v3.Duration) {
		fs.Func(name, name, func(v string) error {
			d, err := time.ParseDuration(v)
			if err != nil || d < 0 {
				return errors.New("expected a non-negative duration")
			}
			out := v3.Duration(d)
			*dst = &out
			return nil
		})
	}
	text("login", &in.Login)
	text("model", &in.Model)
	text("effort", &in.Effort)
	text("command", &in.Command)
	text("cleanup", &in.Cleanup)
	cents := fs.Int64("cents", 0, "price of one review")
	slots := fs.Int("slots", 0, "requests at a time")
	window("interval", &in.Interval)
	window("lease", &in.Lease)
	window("self-start", &in.SelfStart)
	if err := parseSettings(fs, args); err != nil {
		return in, err
	}
	changed := false
	fs.Visit(func(f *flag.Flag) {
		changed = true
		switch f.Name {
		case "cents":
			in.Cents = cents
		case "slots":
			in.Slots = slots
		}
	})
	if !changed {
		return in, errors.New("reviewers edit needs at least one change")
	}
	return in, nil
}
