<h1 align="center">🐰 crq, the Code Review Queue</h1>

<p align="center"><b>Gets every pull request reviewed by your review bots, and tells your agents what to do next.</b></p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/queue-dark.png">
    <img src="docs/screenshots/queue.png" alt="The crq dashboard, sorted by who has to act next on each pull request" width="1100">
  </picture>
</p>

crq asks CodeRabbit, Codex, Cursor Bugbot, Macroscope, Greptile and other bots for reviews, one
queue for all your repositories. It knows who has answered on which commit, who is out of credits
and whose account can only take one review at a time, so parallel agents never spend the same
review twice or trip a shared limit.

- **One command for agents.** `crq next` answers with the single next step as JSON: `fix`, `push`,
  `hold`, `wait`, `done` or `blocked`. Findings from every bot have the same shape.
- **One program that runs.** `crq serve` finds the pull requests, asks for the reviews, talks to
  GitHub for everyone and shows the dashboard. Everything it knows is in one journal on that
  machine. There is no database and no service to sign up for.
- **Your rules.** Who reviews what, who has to answer, how long to wait and what it may cost, for
  everything, one repository or one pull request.
- **Fixes, if you want them.** A separate worker can fix findings in an isolated checkout, run your
  checks and push.

> **This page describes 3.0, which is not released yet.** The installer still gives you 2.2.0, and
> [its README](https://github.com/kristofferR/codereview-queue/blob/v2.2.0/README.md) is the one to
> follow until then.

## Quick start

On a machine that is always on, Linux or macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/kristofferR/codereview-queue/main/install.sh | bash
gh auth login
crq serve install
crq repos add you/project
crq reviewers set '*' --must-answer codex --optional coderabbit
```

`crq serve install` runs it as a service, with the dashboard on http://127.0.0.1:7777. `'you/*'` adds
all your repositories, and `GH_TOKEN` in `~/.config/crq/env` works instead of `gh auth login`.

Then, in the checkout of a pull request:

```sh
crq next --wait
```

`crq doctor` says what is missing if something does not work, and `crq status` shows every open
pull request.

> **Turn off CodeRabbit's automatic reviews.** crq decides when CodeRabbit is asked, because its
> review limit is shared by your whole account. Automatic reviews spend that limit behind crq's
> back. In CodeRabbit's organization settings, turn off **Review → Automatic Review**, or commit a
> `.coderabbit.yaml` with `reviews.auto_review.enabled: false`.

## The agent loop

Tell your agent to run `crq next` in the pull request's checkout, do what `action` says and run it
again. The [skill](skills/codereview-queue/SKILL.md) that the installer adds to Codex says the same.

| `action` | What to do |
| --- | --- |
| `fix` | Fix the `findings`, test, commit, and run `crq next` again |
| `push` | Push the commit in `push`. It covers the findings and nothing is still running |
| `hold` | Keep the commit local, a review is still running. `crq wait` returns when it is done |
| `wait` | Nothing to do yet. `crq wait` returns when there is |
| `done` | Reviewed, checks are green and GitHub can merge it |
| `blocked` | A person has to decide. `reason` says what |

`crq next` never blocks unless you add `--wait`, and it can be interrupted at any time. Close a
finding's thread with `crq resolve`, or answer it with `crq decline THREAD --reason "why"`. A
finding without a thread is settled with `crq dismiss`. The [agent guide](docs/v3-agent.md) has the
details, and `crq contract` prints them as JSON.

## Deciding who reviews

```sh
crq reviewers                                              # who is asked, and why
crq reviewers set you/project --must-answer codex,greptile # instead, in this repository
crq rule set docs '*' --label docs --skip coderabbit       # and where that is not enough
crq rule set slow '*' --deadline 3h --deadline-for coderabbit --on-timeout skip
crq hold you/project 12 --reason "waiting for the design"  # leave one alone
crq prioritize you/project 15                              # or put it first
```

Changes take effect at once. [Settings](docs/v3-settings.md) explains rules, deadlines, prices,
filters and accounts that run out of credits.

## The dashboard

`crq serve` shows it at <http://127.0.0.1:7777>. It starts with what needs a person: pull requests
to merge, problems that no agent is working on, and questions only you can answer. From there you
merge, pause, ask a reviewer again or go on without one.

<p align="center">
  <img src="docs/screenshots/repositories.png" alt="Every repository in one table, with the reviewers and options that are different there" width="49%">
  <img src="docs/screenshots/reviewers.png" alt="A timetable with the last hour of every reviewer and what comes next" width="49%">
</p>

Settings are one table. The first row is for every repository, and a filled cell is an exception.
Before you save, it says how many pull requests a change will affect.

## More machines

Only one machine runs `crq serve`. Put an HTTPS proxy in front of it, such as Tailscale Serve, name
it with `--allow-host`, and set the same token on both sides:

```sh
# ~/.config/crq/env where crq serve runs
CRQ_SERVER_TOKEN=a-long-random-secret

# ~/.config/crq/env on every other machine
CRQ_SERVER_URL=https://crq.example.ts.net
CRQ_SERVER_TOKEN=a-long-random-secret
```

Every command works from there, except those that repair the journal or run local fixes. Whoever has
the token can change all settings and write to GitHub as you, so keep it as safe as a password.

The dashboard has no login of its own. Everybody who can open that address sees your pull requests
and their reviews, so use a private network or a proxy that asks who it is.

## Coming from 2.x

3.0 has one program and one process, and keeps its queue in a journal in place of a git ref. The
move is one command that first shows what it would do. Read [the upgrade guide](docs/upgrade.md)
before you replace the binary.

## Reference

`crq help` lists every command and `crq help NAME` its options. Answers are JSON.

| Guide | About |
| --- | --- |
| [Agents](docs/v3-agent.md) | The loop, claims and receipts |
| [Settings](docs/v3-settings.md) | Repositories, reviewers, rules, filters, accounts |
| [How it decides](docs/v3.md) | Deadlines, confirmation, handoffs, webhooks, the journal |
| [Limited accounts](docs/v3-account.md) | Shared limits, summary-only plans, refused reviews |
| [Its own report](docs/v3-reports.md) | One comment per pull request with everything that is open |
| [Fixing unattended](docs/v3-fixer-fleet.md) | One worker for several repositories |
| [Validation](docs/v3-validation.md) | Running your checks in isolation before a push |
| [Stacks](docs/v3-stacks.md) | Carrying a fix up a stack of pull requests |
| [Codex locally](docs/v3-codex.md) | Fixes and [reviews](docs/v3-local-review.md) on your subscription |

| In `~/.config/crq/env` | |
| --- | --- |
| `GH_TOKEN` | GitHub credential for `crq serve`, if `gh` has none |
| `CRQ_SERVER_TOKEN` | Lets other machines in, and is sent to them |
| `CRQ_SERVER_URL` | Where `crq serve` runs, when it is not on this machine |
| `CRQ_V3_WEBHOOK_SECRET` | Accepts GitHub webhooks at `/webhook`, for faster updates |
| `CRQ_ON_BEHALF_OF` | Your name in the note above a text that a model wrote, such as "GPT-6.2 Luna responding on behalf of Alex". Without it the note only names the model |
| `CRQ_HOST` | This machine's name in `crq requests`, the hostname unless set |
| `CRQ_DIR` | Where the journal is and commands look for it, `~/.local/state/crq/journal` unless set |

Building it needs Go 1.26: `go build ./cmd/crq`. The tests are `go test ./...` and
`tests/test_cli.sh`.

## License

MIT © Kristoffer Risanger. See [LICENSE](LICENSE). Contributions welcome.
