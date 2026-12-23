package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

// entry is one command. more is what crq help NAME adds.
type entry struct{ name, usage, summary, more string }

var sections = []struct {
	title   string
	entries []entry
}{
	{"A PULL REQUEST", []entry{
		{"next", "[REPO PR] [--wait] [--receipt N [--renew]]", "what to do now, as JSON", `
Run it in the pull request's checkout, do what .action says and run it again:

  fix      address .findings, commit, then run crq next again
  push     push the commit in .push, which is checked and ready
  hold     keep your commits, a review is still running
  wait     nothing to do yet. crq wait returns when there is
  done     reviewed, green and mergeable
  blocked  a person has to decide, .reason says what

It never blocks unless you add --wait. Keep .receipt and pass it on.
`},
		{"wait", "[REPO PR]", "return when there is something to do", ""},
		{"why", "[REPO PR]", "explain the current decision", ""},
		{"feedback", "[REPO PR]", "every finding with its text", ""},
		{"resolve", "THREAD-ID...", "close review threads on GitHub", ""},
		{"decline", "THREAD-ID... --reason TEXT [--keep-open]", "answer threads with why, and close them", ""},
		{"dismiss", "REPO PR ID... --reason TEXT", "rule on findings that have no thread", ""},
		{"unclaim", "[REPO PR] [--receipt N] [--reason TEXT]", "give the pull request up", ""},
		{"preflight", "[--type all|committed|uncommitted] [--base BRANCH]", "review local changes with the CodeRabbit CLI", `
It is skipped while the account the CLI is signed in to is cooling down.
Exit 0 clean or skipped, 10 findings, 2 timeout or rate limit.
`},
	}},
	{"THE QUEUE", []entry{
		{"status", "[REPO PR] [--line | --json]", "every open pull request, or one", ""},
		{"summary", "REPO PR", "where it stands, as Markdown", ""},
		{"hold", "REPO PR [HEAD] --reason TEXT", "stop reviewing it until crq unhold", ""},
		{"unhold", "REPO PR [HEAD]", "go on reviewing it", ""},
		{"prioritize", "REPO PR", "review it before the others", ""},
		{"cancel", "REPO PR [HEAD] [--undo]", "ask and wait for nobody on this commit", `
A push starts a new round by itself, and --undo goes on with this one. It
approves nothing: a cancelled commit is never done and never merged by crq. A
request that was sent is not sent again, and an answer that still comes counts.`},
		{"refresh", "REPO PR", "read it from GitHub now", ""},
	}},
	{"SETTINGS", []entry{
		{"repos", "[add REPO|OWNER/*|* [options] | remove REPO --reason TEXT | inherit REPO|* [OPTIONS]]", "what is reviewed", `
  crq repos add REPO|OWNER/*       again to change an option
  crq repos add '*' [options]      set it everywhere. An owner's or a repository's own value wins
    --autofix                      a fixer may fix it unattended
    --merge squash|merge|rebase|off
                                   merge pull requests that are done
    --keep-requests                leave answered review requests on the pull request
    --commands                     people with write access may use /crq comments
    --auto-report                  keep one report comment on each pull request
    --auto-cleanup                 fold finished bot comments into that report
    --fix-model NAME|default       what an unattended fix runs with, out of what the fixer's
    --fix-effort LEVEL|default     own file allows
    --fix-attempts N               how often it tries one pull request, 5 unless set
    --fix-from minor|potential|major|critical
                                   the least serious finding it starts for

An option stays as it is unless you name it. Turn one off with --autofix=false.

  crq repos inherit REPO [merge,commands]
                                   give up its own value of these options. Without a list only
                                   the ones that say the same as the wider value
  crq repos inherit '*' [OPTIONS]  the same for every repository
`},
		{"reviewers", "[REPO | set|clear REPO|* | edit|lift|restore NAME]", "who reviews", `
  crq reviewers [REPO]             the result, the rules behind it, and whose account is out
  crq reviewers set REPO|* --must-answer A,B [--require C] [--optional D] [--once E]
                                   the complete list for a repository, or everywhere
                          [--block-when-out F]
                                   F is waited for, even while its account cannot review
  crq reviewers clear REPO|*       back to the wider rules
  crq reviewers edit NAME [--cents N] [--slots N] [--interval D] [--lease D] [--self-start D]
                          [--cleanup keep|minimize|delete] [--command TEXT]
                          [--login BOT | --model NAME --effort LEVEL]
  crq reviewers lift NAME [--account OWNER] [--reason TEXT]
                                   the account cannot review, go on without it
  crq reviewers restore NAME [--account OWNER]
`},
		{"rule", "set ID REPO|* [flags] | preview ID REPO|* [flags] | remove ID", "what differs for some pull requests", `
Which ones:  --prs 1,2  --author NAME  --branch NAME  --label NAME  --stack ID  --expires TIME
Who:         --must-answer A,B  --require C  --optional D  --skip E  --stage N
             --once F  --block-when-out G
Limits:      --deadline 3h [--on-timeout skip|halt] [--deadline-for NAME]
             --budget-cents N  --max-review-rounds N  --one-pass

The narrower rule wins. crq rule preview lists what would change.
`},
		{"filters", "[set --skip-authors A --skip-labels B --skip-marker TEXT]", "what is never reviewed", ""},
	}},
	{"RUNNING IT", []entry{
		{"serve", "[install] [--addr HOST:PORT] [--allow-host NAMES] [--journal DIR]", "the queue, the GitHub gateway and the dashboard", `
  --addr         127.0.0.1:7777 unless set
  --allow-host   other names it is reached by, such as an HTTPS proxy's
  --journal      where it keeps everything it knows. Other commands look in
                 CRQ_DIR of the settings file, so set that as well
  --take-over    start once with a journal that was moved here. The original
                 has to be gone

  crq serve install [the same options] [--dry-run] [--skip-auth-check]
                 keeps it running as a service on Linux and macOS

It needs a GitHub credential: gh auth login, or GH_TOKEN in the settings
file. For another machine, put an HTTPS proxy in front, set CRQ_SERVER_TOKEN
in the settings file here, and there CRQ_SERVER_URL and the same token.

Reading GitHub: --sweep 5m  --webhook-budget 240  --poll-budget 300
`},
		{"migrate", "[--apply [--stopped]] [--allow-autofix REPOS] [--direct] [--into DIR] [--state FILE]", "move from 2.x, once", `
Shows what the new journal would hold. --apply writes it, and only if nothing
that crq decides changes. The old state is never touched, so going back is
starting 2.x again.

  --stopped         crq autoreview and crq autofix were just stopped everywhere
  --allow-autofix   what crq-v3 had there, to keep fixing in those repositories
  --direct          read GitHub without a running crq serve
`},
		{"doctor", "", "check that crq works from here", ""},
		{"requests", "[--window 15m]", "what was asked of GitHub, and by whom", ""},
	}},
	{"FIXING AND MAINTENANCE, on the machine crq serve runs on", []entry{
		{"fixer", "[install] --fleet FILE | REPO ... | log RECEIPT [--follow]", "fix findings unattended", `
  crq fixer --fleet FILE                   fix where that is on, until it is stopped
  crq fixer --fleet FILE --once            one round
  crq fixer --fleet FILE --check           what it would do now
  crq fixer --fleet FILE --check-host      whether this machine has what it needs
  crq fixer install --fleet FILE [--dry-run] [--skip-auth-check]
                                           keep it running as a service of its own,
                                           on Linux and macOS
  crq fixer log RECEIPT [--follow]         what one fix did
  crq fixer REPO --provider P --model M    fix in one repository, without a file

The file says what a fix may do on this machine: docs/v3-fixer-fleet.md. Where
fixes are on, and with which model, is crq repos add REPO --autofix.
`},
		{"autofix", "REPO PR --head SHA --source PATH ... | --resume|--cancel|--ack|--cleanup|--abandon N", "one fix session", ""},
		{"validate", "REPO SOURCE SHA PROFILE", "run a repository's checks in isolation", ""},
		{"review", "--source PATH --base SHA --head SHA | NAME REPO PR ...", "review with your Codex subscription", `
A model reviewer of a pull request never starts by itself. Where crq serve runs:

  crq review NAME REPO PR --source PATH --head SHA --id KEY --check
                                   what it would send, and the digest of that
  crq review NAME REPO PR --source PATH --head SHA --id KEY --digest SHA256
                                   run it, and hand in the result

PATH is a complete clone. KEY is any name for this one review. The same key
again returns the same review, so use a new one to review a commit once more.
`},
		{"report", "REPO PR [--apply DIGEST | --confirm DIGEST]", "preview or publish crq's own comment", ""},
		{"describe", "REPO PR --source PATH --head SHA (--check | --model NAME [--effort LEVEL])", "have a model describe the change for the report", ""},
		{"propagate", "REPO PR [--confirm DIGEST | --dispose DIGEST --reason TEXT]", "settle a stack update", ""},
		{"work", "FILE", "claim, reconcile or acknowledge a fix", ""},
		{"event", "FILE", "record one review, ruling or priority by hand", ""},
		{"reconcile-v2", "REPO PR [HEAD [--ids ID,...] --reason TEXT]", "check a request 2.x may have sent", ""},
		{"replay", "TRACE [--at TIME] [--why REPO PR | --rule ID REPO ...]", "ask an old journal why", ""},
		{"catalog", "", "every reviewer crq knows", ""},
		{"contract", "", "the JSON contract for agents", ""},
	}},
}

// retired says what replaces the commands of 2.x.
var retired = map[string]string{
	"loop":        "Use crq next, and crq wait when it says wait",
	"auto":        "crq serve does this. Keep it running with crq serve install",
	"autoreview":  "crq serve does this. Keep it running with crq serve install",
	"watch":       "crq serve finds the work, and crq fixer --fleet fixes it",
	"init":        "Use crq serve install, then crq repos add OWNER/REPO",
	"fleet":       "Use crq reviewers set '*' and crq filters",
	"solver":      "Use crq repos add REPO --autofix, crq rule set and the crq fixer configuration",
	"threads":     "Use crq feedback, which lists every open thread",
	"cost":        "Set prices with crq reviewers edit NAME --cents N and limits with crq rule set --budget-cents",
	"tidy":        "crq deletes its own answered requests itself, see crq repos add --keep-requests",
	"fix-session": "Use crq autofix",
	"debug":       "Use crq why, crq status and crq replay",
}

func known(name string) bool {
	return slices.ContainsFunc(sections, func(s struct {
		title   string
		entries []entry
	}) bool {
		return slices.ContainsFunc(s.entries, func(e entry) bool { return e.name == name })
	})
}

func help(out io.Writer, args []string) error {
	if len(args) > 0 {
		for _, s := range sections {
			for _, e := range s.entries {
				if e.name == args[0] {
					_, err := fmt.Fprintf(out, "crq %s\n%s.\n%s", strings.TrimSpace(e.name+" "+e.usage), upper(e.summary), e.more)
					return err
				}
			}
		}
		if where, gone := retired[args[0]]; gone {
			_, err := fmt.Fprintf(out, "crq %s is gone in 3.0. %s.\n", args[0], where)
			return err
		}
		return fmt.Errorf("no command %q, see crq help", args[0])
	}
	var b strings.Builder
	b.WriteString("crq, the code review queue\n")
	for _, s := range sections {
		fmt.Fprintf(&b, "\n%s\n", s.title)
		for _, e := range s.entries {
			fmt.Fprintf(&b, "  %-14s %s\n", e.name, e.summary)
		}
	}
	b.WriteString(`
crq help NAME shows its options. Answers are JSON, except crq status. --json
also makes an error JSON, on stderr. Inside a checkout, REPO PR can be left out.

Settings of this machine: ~/.config/crq/env. Everything else is in the journal
of the crq serve that runs here, or at CRQ_SERVER_URL.
`)
	_, err := io.WriteString(out, b.String())
	return err
}

func upper(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
