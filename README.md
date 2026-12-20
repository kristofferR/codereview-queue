<h1 align="center">🐰 crq — Code Review Queue</h1>

<p align="center"><b>Reviews every PR, fixes what the reviews find, and never trips the shared CodeRabbit rate limit.</b></p>

<p align="center">
crq turns review bots — CodeRabbit, Codex, Cursor Bugbot, Macroscope, Greptile — into a pipeline that runs
itself: every open PR gets reviewed, every finding lands as normalized JSON, one command tells your
agent the single next action, and an unattended autofix daemon dispatches AI fix sessions until each
PR converges. Underneath sits the part that makes this safe at scale: <b>one account-wide queue</b>,
so a fleet of parallel agents never stampedes CodeRabbit's shared review limit.
</p>

<p align="center">
  <a href="docs/screenshots/dashboard/overview-busy.png">
    <img src="docs/screenshots/dashboard/overview-busy.png" alt="Code Review Queue dashboard overview" width="1200">
  </a>
</p>

---

The [v3 queue](docs/v3.md) has a separate binary and journal.
Try the offline traces or compare live observations in shadow mode.
Check [what the pilot needs to prove](docs/v3-readiness.md) before
[moving a repository](docs/v3-rollout.md), especially if v2 pushes fixes for it.

## Two jobs, one tool

### 1 · Review loops that drive themselves

You stop being the glue between the review bot and the fix. crq owns the whole round — trigger,
wait, normalize, resolve, converge — at whatever level of autonomy you want:

- 🔁 **`crq next` — the agent loop as one command.** It answers with the single next action as JSON:
  `fix` (findings attached), `hold`, `push`, `wait`, `done`, or `blocked`. An agent driving it never
  invents a delay, never decides on its own when to push, and never hand-polls the GitHub API.
  Non-blocking and idempotent: kill it mid-loop and the next call resumes from persisted state.
- 🤖 **`crq autoreview` — every open PR reviewed automatically.** A daemon enqueues each PR's new
  head and fires reviews FIFO, rate-coordinated, until everything is reviewed — re-reviewing on
  each push.
- 🛠️ **`crq autofix` — the loop with no human in it.** It watches every PR, and when one needs
  fixing it launches an AI fix session (claude, codex, …) in an isolated worktree with the findings
  handed over as JSON. The session fixes, resolves the threads, pushes; the push re-enters the
  review queue; repeat until converged. Per-repo model rankings, severity filters, attempt budgets,
  and an optional fix-and-merge campaign mode.
- 📊 **A live dashboard.** `crq serve` hosts a web dashboard (mirrored to a GitHub issue): the
  queue, what's in flight, every PR's findings, per-review cost estimates, and fleet health.

Findings from all four bots come out in **one JSON shape**, with the bookkeeping to actually close
the loop: `crq resolve` / `crq decline` / `crq dismiss`, rebuttal detection when a bot contests a
decline, and a convergence answer that accounts for every required reviewer on the current head.

### 2 · Every CodeRabbit review your plan allows — none wasted

Here's the catch crq was born from: **CodeRabbit's review limit is per *account/organization*, not
per PR.** On the Pro plan, once you've been reviewing a lot, the refill rate drops — at the slowest
tier it's effectively one review at a time, hours apart, shared across *all* your PRs. Parallel
agents that each post `@coderabbitai review` collide: they spam while blocked, stampede the moment
a slot opens, and none of them can see the real account-wide state.

crq puts **one queue in front of your whole account**:

- 🧠 **Knows the real limit** — it *asks CodeRabbit directly* (`@coderabbitai rate limit`, which
  doesn't cost a review) instead of guessing from a stale comment.
- 🚦 **Serializes everything** — compare-and-swap on a single git ref means reviews fire **one at a
  time, in FIFO order, only when the account is actually unblocked.** No stampede, no spam, and
  never two reviews spent on the same commit.
- 🌍 **Works across machines** — agents on your laptop, a server, and a CI box share one queue and
  send GitHub API work through one persistent `crq serve` control plane with a shared cache, so the
  GitHub REST quota is spent once for everyone.
- 🆓 **Spends nothing on the co-reviewers** — Codex, Bugbot, Macroscope and Greptile rounds never take the
  fire slot, and while CodeRabbit is blocked crq degrades to co-reviewer-only rounds instead of
  idling the window out.

One agent changes one line — `gh pr comment ... @coderabbitai review` becomes `crq next <repo> <pr>` —
and the chaos is gone.

> ## ⚠️ Required: turn OFF CodeRabbit auto-review
>
> crq can only control *when* reviews happen if CodeRabbit isn't reviewing on its own.
> **If auto-review is enabled, CodeRabbit reviews every push automatically — bypassing crq's
> queue entirely and spending your shared rate limit outside it.** That defeats the whole point.
>
> So crq's model is **pull, not push** — reviews fire *only* when crq (or you) explicitly post
> `@coderabbitai review`. Disable auto-review before relying on crq:
>
> - **Account / org-wide (recommended):** CodeRabbit dashboard → your organization →
>   **Settings → Review → Automatic Review** → turn it **off** (also disable incremental/auto
>   reviews). This is the setting that matters most.
> - **Or per repository:** commit a `.coderabbit.yaml` with:
>
>   ```yaml
>   reviews:
>     auto_review:
>       enabled: false
>   ```
>
> To have reviews happen automatically across your PRs, use **`crq autoreview`** instead — it does
> the same job, rate-coordinated. See [Review all your PRs automatically](#review-all-your-prs-automatically).

## How it works

```text
   agent A ─┐
   agent B ─┼─► crq next <repo> <pr> ─► crq serve
   agent C ─┘                              │
                           ┌───────────────┴───────────────┐
                           ▼                               ▼
               typed state in a git ref          PR comments + reviews
               compare-and-swap + FIFO    ◄────► GitHub API ◄────► CodeRabbit
```

Durable queue state lives in one small **gate repo** (private is fine), with one
`crq serve` process acting as the control plane:

| Piece | What it is |
|-------|-----------|
| 🔒 **State ref** | The typed queue state is JSON stored in a git ref (`CRQ_STATE_REF`, default `crq-state-v3`), updated with optimistic **compare-and-swap** — a new commit is written only if the ref hasn't moved, so concurrent callers across machines never corrupt the queue. No database or service account. |
| 🌐 **Control plane** | `crq serve` owns the GitHub credential, REST/GraphQL retries, backoff, and the shared ETag cache. CLI commands fail closed through it instead of each process spending GitHub quota independently. |
| 📊 **Dashboard issue** | A tracking **issue** renders the live state: status, the queue, in-flight review, recently requested review commands, and the current quota — every PR linked. The issue **title** is a one-glance status (`🐰 crq — 2 queued`). |
| 🐰 **Calibration PR** | A throwaway draft PR where crq asks `@coderabbitai rate limit` to read your real quota *without spending a review*. crq prunes its own probe comments so the PR never hits GitHub's 2500-comment cap. |

---

## Quick start

**1. Install.** The machine running `crq serve` needs [`gh`](https://cli.github.com/) logged in, or
`GITHUB_TOKEN`/`GH_TOKEN` set:

```bash
curl -fsSL https://raw.githubusercontent.com/kristofferR/codereview-queue/main/install.sh | bash
```

The installer drops a prebuilt binary into `~/.local/bin` when a release asset exists, otherwise
builds from source (needs [Go](https://go.dev/dl/)), and installs the Codex skill into
`${CODEX_HOME:-$HOME/.codex}/skills/codereview-queue`. Set `CRQ_INSTALL_SKILL=0` to skip the skill,
or `CRQ_SKILL_DIR=/custom/path/codereview-queue` to install it elsewhere.

<details>
<summary>Manual install (build from source)</summary>

```bash
git clone https://github.com/kristofferR/codereview-queue.git
cd codereview-queue
go test ./...
# Build to a temp file and rename — never `go build -o` straight onto an existing
# crq: overwriting an already-executed binary in place (same inode) leaves macOS's
# cached code-signature stale, and every later run dies with "Killed: 9".
go build -trimpath -ldflags "-s -w" -o ~/.local/bin/crq.new ./cmd/crq   # ensure ~/.local/bin is on $PATH
mv -f ~/.local/bin/crq.new ~/.local/bin/crq
mkdir -p "${CODEX_HOME:-$HOME/.codex}/skills"
rm -rf "${CODEX_HOME:-$HOME/.codex}/skills/codereview-queue"
cp -R "skills/codereview-queue" "${CODEX_HOME:-$HOME/.codex}/skills/codereview-queue"
crq version
```

The top-level `./crq` is a dev launcher that runs `go run ./cmd/crq`.
</details>

**2. Create your queue** (one private repo holds the state ref + dashboard + calibration PR):

```bash
gh repo create YOURUSER/crq-state --private --add-readme
export CRQ_REPO=YOURUSER/crq-state
crq init
```

`crq init` opens the calibration PR and dashboard issue and prints the `export CRQ_*` lines to save.
Drop them into `~/.config/crq/env` — crq sources that file automatically, so every machine just needs
the same handful of lines:

```bash
mkdir -p ~/.config/crq
cat > ~/.config/crq/env <<'EOF'
export CRQ_REPO=YOURUSER/crq-state
export CRQ_ISSUE=2
export CRQ_CAL_PR=1
export CRQ_SCOPE=YOURUSER
export CRQ_STATE_REF=crq-state-v3
EOF
```

> **One-time:** make sure CodeRabbit is installed on the gate repo (so it can answer
> `@coderabbitai rate limit` on the calibration PR). If your CodeRabbit covers "all repositories"
> you're already done; otherwise add `crq-state` in the CodeRabbit dashboard.
>
> crq posts calibration comments *as you*, which re-subscribes you to the gate repo. Set it to
> **Watch ▾ → Ignore** on GitHub so the machine-only calibration PR never emails you.

**3. Start the control plane:**

```bash
crq serve install
crq doctor
```

By default every command uses `http://127.0.0.1:7777`. A fleet runs ONE control plane on its
always-on host; every other machine is a worker that points at it and runs no `serve` of its own.
The control plane holds nothing durable — coordination (`FireSlot`, dispatch claims, host reports)
lives in the state ref on GitHub — so a second `serve` per host is safe, but it duplicates the
polling, ETag cache and backoff against the one account-wide REST quota that `serve` exists to share.

Worker setup, with Tailscale supplying the certificate:

```bash
# on the control-plane host: TLS in front of the loopback listener,
# with CRQ_SERVER_TOKEN set in ~/.config/crq/env
tailscale serve --bg 7777
crq serve install --allow-host <host>.<tailnet>.ts.net
# on each worker, in ~/.config/crq/env (the service does not inherit your shell)
CRQ_SERVER_URL=https://<host>.<tailnet>.ts.net
CRQ_SERVER_TOKEN=<same value>
# then
crq autofix install
```

`--allow-host` is needed for the gateway too, not only for dashboard actions: a request must be
addressed to a name the server recognises as its own. Without a Tailnet, bind directly with
`crq serve install --addr 0.0.0.0:7777 --allow-host <name>` behind an HTTPS reverse proxy that
authenticates its users — dashboard actions carry no authentication of their own, so TLS alone only
protects the gateway. Every non-loopback endpoint must use HTTPS; plain HTTP is accepted only for
`localhost` and loopback IP addresses. The token is optional only on loopback.

Every GitHub-backed command fails closed when the server is unavailable. `crq autofix install` and
`crq autoreview install` probe the gateway and refuse to install a service that cannot reach it; a
running daemon that loses its control plane exits non-zero rather than retrying silently, so the
service manager's restart policy is the retry and the failure is visible from outside its log. That
covers a proxy that outlives its backend: `serve` stamps every gateway reply, so a 502 invented by
the proxy in front of a stopped server is told apart from one GitHub actually returned. A 5xx that
GitHub did return is not a reason to exit: the daemon logs it and retries on its next pass.
`crq --direct <command>` is the explicit recovery path for an operator; agents and daemons should
never use it, and nothing falls back to it automatically — that would recreate one poller per host.

**4. Use it.** In any review loop, replace this:

```bash
gh pr comment "$PR" --repo "$REPO" --body "@coderabbitai review"   # ❌ competes with other agents
```

with this:

```bash
crq next "$REPO" "$PR"   # ✅ tells you the one thing to do next
```

`crq next` gets the PR in line, fires the review exactly once when CodeRabbit has capacity, and
answers with a single instruction: `fix` (findings are attached), `hold` (a required reviewer is
still pending — don't move the head), `push`, `wait` until a time crq computed, `done`, or `blocked`.
Call it, do what it says, call it again. It is non-blocking and idempotent, so there is no per-PR
process to babysit. It also takes a two-hour renewable work claim on the PR before reading feedback.
The unattended autofix daemon checks that claim in the same atomic update that starts a fix session,
so it cannot duplicate work an interactive agent has already taken. `done` and `blocked` release the
claim; use `crq unclaim` when abandoning a loop early.

`crq loop` is still there as the blocking one-shot form for humans and scripts.

---

## Review all your PRs automatically

`crq autoreview` reviews all your open PRs automatically, rate-coordinated. Run it as a background
watcher:

```bash
crq autoreview                  # auto-review every open PR + re-review on each push (FIFO, rate-aware)
crq autoreview --no-incremental # auto-review each PR ONCE only — no re-review on later pushes
crq autoreview --once           # a single pass (e.g. from cron or a timer)
```

By default `autoreview` covers every open PR in `CRQ_SCOPE`. To limit it to specific repos, set an
allowlist (`CRQ_REPOS=owner/a,owner/b`) — or exclude a few with a denylist (`CRQ_EXCLUDE=owner/c`).
Dependabot PRs are skipped out of the box; tune that with `CRQ_AUTOREVIEW_SKIP_AUTHORS`.
For an intentionally low-risk PR that has already had enough local review, include the hidden
`<!-- crq:skip-autoreview -->` marker in its body before creating it. The fleet daemon skips marked
PRs without spending quota; an explicit `crq loop` still reviews one. Like CodeRabbit's own
auto-review, the daemon also skips draft PRs (`CRQ_AUTOREVIEW_DRAFTS=1` reviews them) and PRs
carrying a label listed in `CRQ_AUTOREVIEW_SKIP_LABELS`.

Each pass enqueues any open PR in scope whose latest commit CodeRabbit hasn't reviewed yet (a new PR →
its first review; new commits → an incremental review), then fires them FIFO until **every** PR is
reviewed. The two flags mirror CodeRabbit's own toggles: default = *Automatic + Incremental*;
`--no-incremental` = *Automatic* only. (The gate repo itself is never auto-reviewed.) crq records the
commit it requested a review for, so the same commit is never reviewed twice. One process is the
leader at a time (a lease in the shared state), so running the daemon on several machines is safe.

With `CRQ_TIDY=1`, the daemon also **deletes crq's own spent trigger comments** as reviewers finish — the
`@coderabbitai review` / `@codex review` one-liners it posted, which otherwise bury the conversation a
human came to read. It removes a comment only when crq wrote it (never one it adopted from a person,
never a bot's own comment, and never one edited into something else), and only after the bot answered
it. A current round can release one reviewer's command when that reviewer has finished the head, even
while another reviewer waits. Otherwise the command must be too old to adopt again (older than the head
commit or a later force-push); a command superseded by crq's own retry is spent regardless of its
timestamp. A per-PR ownership record survives future round archive evictions; requests whose ownership
was already forgotten need historical state proof before deletion. Automatic tidying is opt-in so older
binaries sharing the state ref never mis-pair a delayed reply after a newer daemon deletes its command.
You can also run a pass by hand with `crq tidy <repo> <pr>` (`--dry-run` reports what it would remove).

<details>
<summary>Run it persistently (macOS launchd / Linux systemd)</summary>

**macOS — a LaunchAgent** at `~/Library/LaunchAgents/<label>.crq-autoreview.plist`:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.example.crq-autoreview</string>
  <key>ProgramArguments</key>
  <array><string>/Users/YOU/.local/bin/crq</string><string>autoreview</string></array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key><string>/Users/YOU</string>
    <key>PATH</key><string>/opt/homebrew/bin:/usr/bin:/bin:/Users/YOU/.local/bin</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>StandardOutPath</key><string>/Users/YOU/Library/Logs/crq-autoreview.log</string>
  <key>StandardErrorPath</key><string>/Users/YOU/Library/Logs/crq-autoreview.log</string>
</dict>
</plist>
```

```bash
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.example.crq-autoreview.plist
launchctl print "gui/$(id -u)/com.example.crq-autoreview" | grep -E 'state|pid'   # check it's running
# stop with: launchctl bootout "gui/$(id -u)/com.example.crq-autoreview"
```

The `PATH` must include where `gh` and `crq` live; `crq` reads its config from `~/.config/crq/env`
and `gh`'s auth from your login keychain.

**Linux — a systemd user service** (`~/.config/systemd/user/crq-autoreview.service`):

```ini
[Unit]
Description=crq autoreview (Code Review Queue)
[Service]
ExecStart=%h/.local/bin/crq autoreview
Restart=always
Environment=PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin
[Install]
WantedBy=default.target
```

```bash
systemctl --user enable --now crq-autoreview
journalctl --user -u crq-autoreview -f
```

Or, if you don't want a long-running process, run `crq autoreview --once` from cron / a timer.
</details>

---

## ⭐ The recommended PR-review loop

This is the autonomous review loop crq was built for, and it is one command:

```bash
crq next "$REPO" "$PR"
```

Read `.action`, do exactly that, call it again.

| `.action` | what to do |
|---|---|
| `fix` | fix `.findings[]`, validate, then `crq resolve` (or `crq decline`) each thread; `crq dismiss` one with no thread |
| `hold` | **do not commit or push** — a required reviewer hasn't answered for this head; call again at `.recheck_after` |
| `push` | the head is released — commit and push your fixes once |
| `wait` | nothing to do until `.recheck_after` |
| `done` | converged and mergeable: reviewers answered, CI green, GitHub reports it mergeable |
| `blocked` | needs a human; `.reason` says why (e.g. a person requested changes) |

`done` is a merge gate, not just a review verdict. A running CI check is `wait`, a failed one is a
`fix` finding (`source: "ci_check"`) to fix or re-run, a conflict or a branch behind a strict base
is a finding too, and a person's requested changes or unresolved thread is `blocked`. None of that
changes when reviews are requested: a red check never holds a review back.

Every rule this used to spell out is now a value crq computes. Fix-before-review is `fix` coming
before everything else. Hold-the-head is the `hold` action, including the exception where a
CodeRabbit rate-limit degrade releases the head because the queued review will fire on whatever head
exists when the window opens. The wait is `.recheck_after`, derived from the account-quota window,
the round's retry cooldown and the poll interval — never a delay you invent. And because `crq next`
returns immediately and is idempotent, an interrupted run loses nothing: call it again.

Thread-less review-body summaries from an older commit are informational after a fix is pushed:
they cannot be resolved on GitHub, so they do not block a current-head review. That review either
re-reports a still-valid finding or supersedes the stale summary.

crq *is* the review-round primitive — it enqueues, fires when unblocked, tracks both bots on the
current head, and emits normalized JSON — so you never hand-poll the GitHub API (which would burn the
shared REST quota). Run it on as many PRs and machines as you like; they all share the queue without
competing.

If the fleet `crq autoreview` daemon is already running, leave it running and do not create another
watcher. A manual `crq next` and autoreview coordinate through the same idempotent queue entry. After
a push, whichever path sees the new head first enqueues it; the other re-attaches without spending a
second review or posting another CodeRabbit trigger.

```bash
#!/usr/bin/env bash
# review-loop.sh — autonomously address CodeRabbit + Codex feedback until a PR converges.
#   REPO=owner/name PR=123 ./review-loop.sh
#
# The whole loop is: ask crq what to do, do it, ask again. No exit codes to
# interpret, no sleep to guess, no rule about when the head may move.
set -uo pipefail
REPO="${REPO:?set REPO=owner/name}"; PR="${PR:?set PR=<number>}"

# Keep the report OUT of the checkout: crq decides push-vs-done by asking whether
# the working tree holds changes the PR head lacks, so a report written next to
# your code is itself uncommitted work and the loop can never reach "done".
OUT="$(mktemp -t crq-next.XXXXXX.json)"; trap 'rm -f "$OUT"' EXIT

while :; do
  crq next "$REPO" "$PR" > "$OUT" || exit 1
  action=$(jq -r .action "$OUT")

  case "$action" in
    done)    echo "✅ $REPO#$PR converged."; break ;;
    blocked) echo "⛔ $(jq -r .reason "$OUT")"; exit 1 ;;

    fix)
      # Read findings, fix the real ones, run your tests/linters.
      jq -r '.findings[] | "\(.severity) \(.path // "-"):\(.line // 0) — \(.title)"' "$OUT"
      #   ... apply fixes and validate ...

      # Resolve the threads you addressed; record why for any you decline.
      threads=$(jq -r '.findings[] | select(.thread_id != null) | .thread_id' "$OUT")
      # shellcheck disable=SC2086 -- thread ids are opaque tokens with no spaces
      [ -n "$threads" ] && crq resolve $threads
      # crq decline <id> --reason "why this one is declined"
      ;;

    push)    git add -A && git commit -m "address review feedback" && git push ;;

    hold|wait)
      # Don't compute a delay — hand the wait over. crq wait blocks until there
      # is something to do and exits, so there is no timestamp to parse and no
      # sleep to guess. (Parsing .recheck_after yourself needs GNU date; this
      # doesn't.)
      echo "$action: $(jq -r .reason "$OUT")"
      crq wait "$REPO" "$PR" > "$OUT" || exit 1
      ;;
  esac
done
```

[`examples/review-loop.sh`](examples/review-loop.sh) is a minimal **one-shot wrapper** around the
same contract — it runs `crq next` once and prints what to do for the action it returns. It is the
building block, not the full autonomous loop above: drop it inside your own `while` cycle (or let
your agent drive the loop).

> 💡 **Watching the line:** run `crq status` any time to see the queue, what's in flight, and the
> next slot. Or open the gate **issue** on GitHub — it **is** the live dashboard.

**Agent progress etiquette:** long `crq loop` waits can last many minutes. Agents should not relay
every stderr progress line or send repeated "still waiting" messages. Tell the user once when a long
wait begins, then update only on a real state change (review fired, feedback wait, findings,
convergence, timeout, rate-limit/window change, network outage/recovery), on request, or after at
least 10 minutes of silence.

---

## 🛠️ Fix findings unattended: `crq autofix`

Reviews nobody acts on are just noise. `crq autofix` closes the loop with no human in it:

```bash
crq autofix install        # prompt + wrapper + service, started; --dry-run previews
```

The service runs `crq watch`, which drives every open PR in scope through the same `crq next`
oracle. When a PR's answer is `fix`, crq waits outside the model for any active required reviewers,
then claims it — a compare-and-swap in shared state, so two hosts never fix the same PR, and never
one an interactive agent has already claimed — and starts a fix session: your agent CLI in a
crq-made worktree checked out at the PR head, with the normalized findings handed over as a JSON
file. The session fixes, validates, resolves the threads, and pushes; the push re-enters the review
queue; the cycle repeats until the PR converges. An expired or explicitly deferred primary review
does not strand a completed fix, and an unexpected `hold` ends the agent instead of paying it to
poll.

Built to be left running:

- **Bounded.** Fix attempts per head are capped (`CRQ_DISPATCH_MAX_ATTEMPTS`, default 5), and an
  exhausted attempt cycle backs off with an increasing cooldown instead of retrying forever.
- **Model failover.** `crq solver set <repo> --models opus,sonnet,haiku` is an ordered ranking: a
  provider outage parks that model until its reported reset and moves to the next, without spending
  the attempt budget. After Codex token exhaustion, autofix retries every 15 minutes so an early
  reset, a banked reset you use, or added credits can resume work automatically. A sooner reported
  reset shortens that wait, with a minute of margin for its rounded local timestamp. Retries run
  on the watcher's next pass after the wait.
- **Tunable per repository.** `crq solver` controls the model ranking, effort, which severities are
  handed to the unattended agent, how readily it stops to ask a human instead of guessing
  (`--ask`), and a standing extra prompt ("This project uses bun, never npm.").
- **Scoped.** `crq autofix off <repo> --reason "…"` stops fixing one repository while reviewing and
  watching continue there. A PR from a fork is reviewed but never dispatched — running an agent
  with a write token over a stranger's code takes an explicit `CRQ_DISPATCH_FORKS=1`.
- **Observable.** Session logs land under `$CRQ_WORKSPACE/logs/…`, and three consecutive failed
  session starts surface as `dispatch failing` on the dashboard.

To let autofix merge on its own, `crq solver set <repo> --merge squash` merges a PR the moment
`crq next` says `done`, guarded by the exact head SHA that decision was about. Forks, held PRs and
repositories with autofix off are never merged, and a PR an agent or fix session is still working on
waits for it. It is off by default.

For a bulk campaign, `crq solver set <repo> --one-pass on --merge squash` caps each PR at one
review round, dispatches one fixer/finalizer even when that review was clean, and merges exactly
the head that session released once GitHub reports it conflict-free. Restore ordinary incremental
behavior afterwards with `crq solver set <repo> --inherit one-pass,merge`.

Ordinary incremental review loops have a separate PR-wide circuit breaker. By default, after ten
distinct heads have received reviews, crq holds the PR before posting another reviewer trigger.
It posts one comment mentioning the queue repository's owner (`@kristofferR - ` for
`CRQ_REPO=kristofferR/crq-state`), with the count, limit, and resume command. Posting failures
leave the hold intact and return a warning. Inspect whether the work still serves the PR's
stated goal, then `crq unhold <repo> <pr>`
to grant another ten-round cycle. Set a repository or fleet default with `--rounds <n>`;
`--rounds 0` explicitly disables the cap.

---

## Commands

```bash
crq next <repo> <pr>      # ⭐ the agent loop: emit the single next action as JSON (--wait blocks)
crq unclaim [<repo> <pr>] # abandon an interactive loop early and let autofix take over
crq loop <repo> <pr>      # blocking one-shot round: fire + wait + emit JSON findings
crq feedback <repo> <pr>  # current normalized findings as JSON, WITHOUT triggering a review
crq threads <repo> <pr>                                     # every unresolved thread, outdated included
crq resolve <thread-id> [<thread-id>...]                    # resolve addressed review threads
crq decline <thread-id> [...] --reason "<why>" [--resolve]  # record why a finding is declined
crq autofix install       # ⭐ unattended: watch every PR and fix what needs fixing
crq watch                 #    what autofix runs: drive open PRs through crq next, one JSON
                          #    line each. Fixing is ON by default (--no-dispatch observes only)
crq autofix               # which repositories crq may fix
crq autofix off <repo> --reason "<why>"   # stop fixing there; watching and reviewing continue
crq autofix on <repo> | crq autofix default <repo>
crq hold <repo> <pr> --reason "<why>"                       # persistently stop reviews for a PR
crq unhold <repo> <pr>                                      # resume reviews for a held PR
crq hold                                                    # list held PRs

crq tidy <repo> <pr>      # delete crq's own spent review-trigger comments (--dry-run previews)

crq serve                 # ⭐ GitHub control plane + live web dashboard
crq serve install         #    enable the reboot-persistent service

crq cost <repo> <pr>      # what one more review round there would cost, before firing it
                          # (CRQ_WEEKLY_LIMIT sets the fair-use threshold the dashboard forecasts)

crq fleet                 # the defaults every repository inherits (env → fleet record → repo override)
crq fleet adopt           # ⭐ record THIS host's settings for the fleet (--dry-run shows the plan)
crq fleet env <KEY> [<value>|--clear]   # any single setting, by its environment-variable name
crq fleet set [--bots <a,b>] [--required <a,b>] [--min-interval <dur>] [--weekly-limit <n>]
              [--autofix-default on|off] [--dry-run]   # --dry-run reports the impact, writes nothing

crq solver <repo>         # models, scope, clarification policy, attempts, forks and prompt
crq solver set <repo> [--models <first,next,...>] [--severities minor,potential] [--ask uncertain]
crq solver set <repo> [--effort <e>] [--attempts <n>] [--rounds <n>] [--forks on|off] [--prompt <text>]
crq solver set <repo> [--one-pass on|off] [--merge off|merge|squash|rebase]
crq solver set <repo> --inherit models,effort,severities,ask,rounds,forks,skip-authors,one-pass,merge
crq solver set --fleet [...]                          # the default every repository inherits
crq solver clear <repo> | crq solver clear --fleet

crq repos                 # which projects crq reviews, and where each answer comes from
crq repos add <repo> | crq repos remove <repo> --reason "<why>" | crq repos default <repo>
                          #    a renamed repository is followed to its new name on its own, and
                          #    one that is gone is skipped at once and forgotten a week later

crq reviewers <repo>      # which bots review this project, and what each costs
crq reviewers set <repo> [--bots <a,b>] [--required <a,b>] # choose them (either flag alone)
crq reviewers set <repo> --once <a,b>                      # these review each PR once, not every push
crq reviewers set <repo> --no-primary | --primary           # CodeRabbit off/on for this project
crq reviewers clear <repo>                                 # back to the fleet default
crq reviewers set <repo> --block-when-out <a,b>            # wait for these while their account is out
crq reviewers lift|restore <reviewer> [--account <owner>]  # mark an account out of credits, or back

crq dismiss <repo> <pr> <finding-id> [...] --reason "<why>"  # account for a finding with no thread
crq autoreview            # ⭐ review ALL open PRs automatically, rate-coordinated
                          #    (--no-incremental = first review only; --once = single pass for cron)
crq status                # show the dashboard: queue, in-flight, quota, next slot — and what
                          #    crq serve asked of GitHub over the last hour
crq requests [--window 15m] # that request accounting in full, as JSON, by caller and endpoint
crq doctor                # JSON readiness report (gh/auth/config/CLI) — never writes to GitHub
crq preflight [...]       # run the local CodeRabbit CLI pre-push and normalize its JSON
crq cancel <repo> <pr>    # abandon the current round; autoreview may enqueue it again
crq init                  # first-time setup of the gate repo
crq debug <enqueue|forget-host|merge-ready|pump|refresh|retire-merged|state>
                                        # diagnosis only — review loops should use crq next
crq version               # print the version
crq help [command]        # help, optionally for one command
```

`crq preflight` avoids a doomed local review when shared state already records a live CodeRabbit
account block. It exits 0 with `status: "skipped"`, `.skip_reason`, and `.blocked_until`. If shared
state cannot be read, it falls back to running the local CLI normally. Set
`CRQ_PREFLIGHT_SKIP_BLOCKED=0` to force the CLI request instead.

For a temporary bulk campaign, `--one-pass on` caps each PR at the first review recorded anywhere
on the PR, including reviews recorded before one-pass was enabled, and then dispatches one
fixer/finalizer even when that review was clean. `--merge squash` (or `merge` /
`rebase`) makes the autofix watcher merge only the exact head that session released, as soon as
GitHub reports no merge conflict. Review and check status are deliberately ignored: the fixer push
makes the one allowed review stale, and waiting for a new one would turn this mode back into a
review loop. A later push, a failed fixer, a draft, or a conflict is never
silently merged and never starts a second fixer. Keep this repository-scoped and restore ordinary
incremental behavior afterwards with `crq solver set <repo> --inherit one-pass,merge`, which
preserves unrelated repository solver overrides. `crq solver clear <repo>` instead discards every
solver override for that repository.

`<repo>` is `owner/name`; `<pr>` is the number. **`crq next` always exits 0** — read `.action`, not
the exit code. **`crq loop` exit codes:** `0` converged, no
actionable findings, or the PR is held (`.status` says which), `10` actionable findings returned in
`.findings[]`, `2` timed out waiting for feedback. A hold is never `2`: that code means the wait
elapsed and is worth retrying. A hold ends when somebody lifts it or GitHub reports the pull request
as merged. crq keys resolution off GitHub's own thread state, so a finding keeps reappearing in
`feedback`/`loop` until its thread is resolved (or declined-and-resolved) on GitHub.

Use `crq hold` for an administrative pause: the hold survives autoreview passes, posts the reason on
the pull request, and prevents both primary and co-reviewer triggers until `crq unhold`. Merging the
pull request removes the hold automatically. `crq cancel` only abandons the current round, so fleet
autoreview may discover the still-open PR and enqueue it again. Creating a hold requires a live
autoreview daemon that advertises hold support; this keeps an older standby from acquiring the fleet
lease while the active daemon maintains it.

Interactive `next`, `wait`, and `loop` calls also take a short-lived PR work claim. Autofix dispatch
checks it in the same compare-and-swap update that grants its own session claim, so whichever path
starts first owns the fix. Plain `crq next` returns a conflict or wait action to the losing caller;
commands that explicitly wait block until the claim is available. Interactive claims renew on each
call, expire after two hours if the caller disappears, and release automatically at `done` or `blocked`. Run `crq
unclaim [<repo> <pr>]` when intentionally abandoning the loop sooner. Claim creation fails closed if
a recently active autofix host is too old to honour this guarantee; upgrade that daemon first.

<details>
<summary>Feedback JSON shape</summary>

```json
{
  "status": "feedback",
  "repo": "owner/repo",
  "pr": 123,
  "head": "abcdef123",
  "converged": false,
  "reviewed_by": { "coderabbitai[bot]": true, "chatgpt-codex-connector[bot]": false },
  "findings": [
    {
      "id": "…",
      "bot": "coderabbitai[bot]",
      "severity": "major",
      "path": "src/file.ts",
      "line": 42,
      "title": "Short finding title",
      "body": "Full normalized finding text",
      "thread_id": "PRRT_…",
      "source": "review_thread",
      "url": "https://github.com/owner/repo/pull/123#discussion_r…"
    }
  ],
  "checked_at": "2026-06-29T00:00:00Z"
}
```

`findings` is always an array. It includes inline comments, GraphQL review-thread IDs, collapsed
"Outside diff range" / `<details>` review-body findings, prompt blocks, and Codex issue comments — and
surfaces still-open findings from earlier commits, so nothing is silently dropped between passes. A
finding without `thread_id` came from a review body or comment GitHub can't expose as a resolvable
thread; CodeRabbit clears those on its next review.

`source: "review_reply"` is special: when you `crq decline --resolve` a finding and the bot replies
**contesting** the decline ("I'm retaining the finding: …") rather than conceding ("I'm withdrawing
this finding"), crq re-surfaces that rebuttal as a finding so the loop won't converge over a rebuttal
you haven't answered. Fix it, or `crq decline` again with a stronger reason; a bot that then withdraws
clears it. Ambiguous replies surface too — crq never buries a possible rebuttal on a false concession.
</details>

## Configuration

Set these in `~/.config/crq/env` (sourced automatically) or as environment variables:

| Variable | Default | What it does |
|----------|---------|--------------|
| `CRQ_SERVER_URL` | `http://127.0.0.1:7777` | `crq serve` endpoint that owns every GitHub API request; non-loopback endpoints require HTTPS, and GitHub-backed commands fail closed when it is unavailable |
| `CRQ_SERVER_TOKEN` | _(none)_ | shared bearer token required for non-loopback clients; configure the same value on the server and clients |
| `CRQ_REPO` | *(required)* | the gate repo (`owner/name`) holding the state ref, dashboard, calibration PR |
| `CRQ_ISSUE` | from `init` | dashboard issue number |
| `CRQ_CAL_PR` | from `init` | calibration PR number |
| `CRQ_SCOPE` | owner of `CRQ_REPO` | which owners/orgs share this quota (comma-separated) |
| `CRQ_STATE_REF` | `crq-state-v3` | git ref that stores the typed CAS state. The name is fixed; the schema inside it is v7, and a binary that predates a schema **refuses** the payload rather than erasing it — so upgrade every host together. Existing v5/v6 rounds migrate in place |
| `CRQ_STATE_GIT_AUTHOR_NAME` | `kristofferR` | optional author name for commits made by the Git state fallback |
| `CRQ_STATE_GIT_AUTHOR_EMAIL` | public GitHub noreply address | optional author email for commits made by the Git state fallback; use a non-private address |
| `CRQ_REPOS` | _(all in scope)_ | `autoreview` allowlist — only these `owner/name` repos (comma-separated) |
| `CRQ_EXCLUDE` | _(none)_ | denylist — crq never reviews, watches or fixes these `owner/name` repos (comma-separated) |
| `CRQ_AUTOREVIEW_SKIP_AUTHORS` | `dependabot[bot]` | PR authors `autoreview` never enqueues, and the autofix watcher never touches (comma-separated; case and `[bot]` suffix don't matter) — set to empty to auto-review bot PRs too; manual `crq review` is unaffected |
| `CRQ_AUTOREVIEW_SKIP_MARKER` | `<!-- crq:skip-autoreview -->` | exact PR-body marker that suppresses fleet auto-review; set empty to disable; manual `crq loop` is unaffected |
| `CRQ_AUTOREVIEW_SKIP_LABELS` | (empty) | PR labels that suppress fleet auto-review and autofix (comma-separated, case-insensitive), like CodeRabbit's `auto_review.labels: ["!name"]`; setting it adds labels to the repository listing, which costs more GraphQL points per pass; manual `crq loop` is unaffected |
| `CRQ_AUTOREVIEW_DRAFTS` | `0` | let fleet auto-review and autofix act on draft PRs; off matches CodeRabbit's `auto_review.drafts` default, and a draft marked ready is picked up on the next pass |
| `CRQ_TIDY` | `0` | set to `1` to delete crq's own spent review-trigger comments as reviewers finish (`crq tidy` by hand is unaffected) |
| `CRQ_REQUIRED_BOTS` | `coderabbitai[bot]` | bots that must review the head for convergence (crq waits for all of them) |
| `CRQ_REVIEW_ONCE` | `greptile` | reviewers (names or logins, the primary included) that review each PR once instead of every push; set empty for every push everywhere. Per repo: `crq reviewers set <repo> --once` |
| `CRQ_COBOTS` | `codex,bugbot,macroscope,greptile` | co-reviewers crq waits for when they take part and (optionally) triggers; set empty to disable all. Their findings surface whether enabled or not (see `CRQ_FEEDBACK_BOTS`) |
| `CRQ_COBOT_<NAME>_REQUIRED` | `0` | make that co-reviewer gate convergence (folds it into `CRQ_REQUIRED_BOTS`); `<NAME>` ∈ `CODEX`, `BUGBOT`, `MACROSCOPE`, `GREPTILE` |
| `CRQ_COBOT_<NAME>_TRIGGER` | codex: `always` iff required, else `never`; greptile: `always` iff required, else `selfheal`; bugbot/macroscope: `selfheal` | when crq posts that bot's command — `never`, `selfheal` (only nudge an active bot that missed the head past its grace), or `always` (post in the fire step) |
| `CRQ_COBOT_<NAME>_CMD` | focused `@codex review …` / `bugbot run` / `@macroscope-app review` / `@greptile` | that bot's trigger comment; empty forces `never` |
| `CRQ_MAX_REVIEW_ROUNDS` | `10` | distinct reviewed heads per PR before an automatic state hold; `0` disables |
| `CRQ_COBOT_<NAME>_GRACE` | `10m` | how long a `selfheal` trigger waits for the bot to show up on its own before nudging |
| `CRQ_RL_CO_DEGRADE` | on | while CodeRabbit is rate-limited, run co-reviewer-only rounds instead of waiting the window out; set `0` to disable (legacy alias: `CRQ_RL_CODEX_DEGRADE`) |
| `CRQ_PREFLIGHT_SKIP_BLOCKED` | on | skip local CodeRabbit preflight successfully while shared quota state is blocked; set `0` to force the CLI request |
| `CRQ_FEEDBACK_BOTS` | required bots + every known co-reviewer | bots whose findings are surfaced — a superset of required bots, so co-reviewer findings show up without gating convergence on repos where those bots aren't installed. By default this includes co-reviewers a repository leaves out, since an installed bot reviews unasked; their review-body findings count only on the head they name. Setting it surfaces the required bots plus exactly the bots it names |
| `CRQ_TZ` | `UTC` | dashboard display timezone (IANA name, e.g. `Europe/Oslo`) |
| `CRQ_MIN_INTERVAL` | `90s` | minimum time between fired reviews |
| `CRQ_POLL` | `15s` | how often `crq loop` checks its place in line |
| `CRQ_WAIT_TIMEOUT` | `0` | give up waiting for a slot after this long (`0` = never) |
| `CRQ_FEEDBACK_WAIT_TIMEOUT` | `20m` | durable feedback deadline for both interactive and unattended review rounds |
| `CRQ_SETTLE` | `90s` | after convergence the loop keeps polling this long before exiting 0, so a trailing review wave (e.g. a Codex auto-review of the pushed head) is caught by crq, not by a human re-checking the PR |
| `CRQ_CALIBRATE_TTL` | `2m` | how long to trust a quota reading before re-asking CodeRabbit |
| `CRQ_AUTOREVIEW_POLL` | `1m` | how often the `autoreview` daemon scans for PRs to enqueue |
| `CRQ_INFLIGHT_TIMEOUT` | `15m` | backstop to release a stuck in-flight review |
| `CRQ_LEADER_TTL` | `3m` | when a crashed `autoreview` leader is considered gone |
| `CRQ_GITHUB_MAX_WAIT` / `CRQ_GITHUB_RETRIES` | `120s` / `6` | server-owned GitHub rate-limit / 5xx backoff budget per request |
| `CRQ_NETWORK_MAX_WAIT` | `0` (no cap) | server-side cap on riding out an internet/GitHub outage (retrying ~every 30s); `0` = keep trying until connectivity returns |
| `CRQ_WORK_OWNER` | session ID, then checkout | optional stable identity for an interactive work claim; normally inferred automatically |

The pre-co-reviewer Codex variables are still read as legacy aliases, so existing configs keep
working: `CRQ_CODEX_CMD` is an alias of `CRQ_COBOT_CODEX_CMD` (the per-bot key wins when both are
set) and `CRQ_RL_CODEX_DEGRADE` an alias of `CRQ_RL_CO_DEGRADE`. Prefer the `CRQ_COBOT_*` names in
new configuration.

**Other review bots:** crq isn't CodeRabbit-specific. Point `CRQ_BOT`, `CRQ_REVIEW_CMD`,
`CRQ_RATELIMIT_CMD`, and `CRQ_RL_MARKER` at any bot with a similar command surface.

Codex clean reviews are posted as top-level issue comments with `Didn't find any major issues. Keep
them coming!`. crq recognizes that text as a successful, non-actionable review. If Codex is listed in
`CRQ_REQUIRED_BOTS`, the current-head wait must be active and the comment must be newer than that wait
before it satisfies the Codex gate; otherwise the clean summary is simply ignored rather than emitted
as a false finding.

Adding a fourth co-reviewer is a contained change: one entry in `dialect.KnownCoReviewers()`, one
corpus file per message shape under `internal/dialect/testdata/`, and one golden row pinning how it
classifies. The engine and the orchestration are bot-agnostic — they key on the login and never on
any bot's wording.

**Co-reviewers (Codex, Cursor Bugbot, Macroscope, Greptile):** a co-reviewer is a review bot that isn't the
configured primary and spends no CodeRabbit quota — so its rounds never take the fire slot. All four
are enabled by default (`CRQ_COBOTS`), which means crq waits for a bot that is demonstrably
participating; it does not make them required. Add one to `CRQ_REQUIRED_BOTS`
(or set `CRQ_COBOT_<NAME>_REQUIRED=1`) to gate convergence on it unconditionally. By default crq
*surfaces their findings* whether or not they are enabled — globally or by `crq reviewers set` — because a bot
installed on a repository reviews it unasked.

Whether crq ever *posts* a bot's trigger is the separate `CRQ_COBOT_<NAME>_TRIGGER` knob. Codex keeps
its historical behavior — `always` when it is required, so the `@codex review` command goes out in
the same fire step as the CodeRabbit one. Bugbot and Macroscope default to `selfheal`, because they
already auto-review every push: crq stays silent unless a bot it has seen working misses the current
head for longer than `CRQ_COBOT_<NAME>_GRACE`. Greptile defaults to `selfheal` too. In every mode crq suppresses the trigger when the bot
auto-reviews, has already reviewed the head, has a check run in flight, or has a live command on the
PR — so no bot is ever double-asked. A mode you set explicitly wins over requiredness, per-repo
requiredness included: `crq reviewers set` gives a required bot the trigger its registry default
would have had, but never overrides a `never` you configured yourself.

**Every push or once per PR.** Each reviewer, CodeRabbit included, either reviews every push or
reviews each pull request once. `CRQ_REVIEW_ONCE` names the once reviewers fleet-wide (per host in
`~/.config/crq/env`, or for every host with `crq fleet env CRQ_REVIEW_ONCE <a,b>`), and
`crq reviewers set <repo> --once <a,b>` overrides it for one repository; an empty list means every
push. After a once reviewer's first review anywhere on a PR, crq neither asks it again nor waits for
it on later heads — for CodeRabbit that means no further fires and no further quota — though its
unresolved findings still block convergence. Resolving them does not queue a same-head confirmation
pass either, since that reviewer will not take one. Findings with no thread (review-body,
outside-diff, issue-comment) stay tied to the head they were reported on, as for every reviewer:
a once reviewer will not report them again after a push, so fix or dismiss them first. Greptile is once by default: it reviews a PR when it
opens unless its `greptile.json` sets `triggerOnUpdates`, and every `@greptile` spends a prepaid
credit. Set it to every push and crq nudges it for each head it missed.

A co-reviewer that joins a round on its own (an actionable comment, a review, a check run) gates that
round dynamically: convergence waits for it even though it isn't required. An exhaustion notice — for
Codex, its usage-limit message — releases that dynamic gate so a bot that cannot finish can't stall a
round it volunteered for. An explicitly required bot is bounded only by the normal feedback deadline,
unless its whole account is out.

**Accounts that run out.** When a co-reviewer says its account cannot review at all — Greptile's
"run out of review credits" (posted once, then it ignores triggers), Codex's usage limit,
Macroscope's billing issue — crq marks that account out for every repository under the same owner.
While it is out, crq posts no trigger to it, and a required reviewer is *waived* instead of
blocking. The exceptions are a repository that chose `--block-when-out` and the last required
reviewer, which still block. An answer anywhere under that owner, or `crq reviewers restore`,
brings it back, and an open pull request that finished without it is queued to ask it once more.
crq never spends a credit to find out. `crq reviewers lift` marks an account out by
hand for a vendor that goes quiet without saying why. The dashboard shows each out account with a
"Credits are back" button.
A failure notice is different: when Codex answers crq's command with "Something went wrong. Try again
later", crq posts the command again two minutes later, at most twice per round.

**Check runs.** Bugbot, Macroscope and Greptile publish verdicts as commit check runs, not just
comments, and a clean Bugbot round posts *nothing* on the timeline — its `Cursor Bugbot` check run is
the only evidence it ran. A clean Greptile review submits no review either: its `Greptile Review`
check run and its summary comment, which names the commit it reviewed, are the evidence. crq therefore reads check runs for the head (one extra ETag'd REST call, so repeat
polls are free 304s) and counts a completed one as that bot's review. `crq feedback --json` reports
this per bot under `co_reviewers`:

```json
"co_reviewers": {
  "cursor": { "reviewed": true, "check_state": "clean" },
  "macroscopeapp": { "reviewed": true, "check_state": "issues", "verdict": "needs_human_review" }
}
```

`check_state` is `clean`, `issues`, `in_progress`, `failed` (the run crashed — crq re-triggers the
bot), `unable` (the bot reported it cannot review this commit at all, e.g. Macroscope's billing-issue
skip — crq stops waiting for it and does **not** re-trigger, since no trigger can fix billing; Greptile's
"run out of review credits" comment releases its dynamic gate the same way) or
`unknown`. Neither `failed` nor `unable` ever counts as a review. Macroscope's approvability
`verdict` is **informational only** — it never gates convergence and never changes an exit code.

**Skipped reviews.** CodeRabbit sometimes refuses a head outright — too many files for the plan's
limit, no usage credits, an unsupported diff — with a `Review skipped` callout. That notice ships
with CodeRabbit's *rate-limit marker embedded*, so a naive reading files it as a rate limit: crq
would invent a retry window that never clears, re-fire the same PR forever, and park the
**account-wide** quota so every other PR in the fleet stalls behind one oversized diff. crq
classifies it as its own state instead — no account block, no retry loop. The round resolves on the
co-reviewers, and the skip is surfaced as a `major` finding (`source: "review_skipped"` — the one
finding with no thread to resolve, since only changing the PR addresses it) so the PR actually gets
narrowed. The refusal binds to the SHA the notice names, so splitting the PR yields a head crq fires
normally again.

Both cases set `primary_review_unavailable` in `crq feedback --json`, with a
`primary_review_unavailable_reason` naming which. That flag is load-bearing for agents: without it
they see a pending reviewer, reason about the account-quota window, and "hold the head until
CodeRabbit lands" — on a repo where it never lands, so the PR never pushes and never converges. crq
also stops consulting the account block for such a round: no deadline extension, no poll slowdown to
the block window, and no log line about a limit that cannot apply to it. If the repository enables no
co-reviewer at all, nothing can review the head, so `next` answers `blocked` (`feedback`/`loop`:
`held`) with that reason instead of claiming every required reviewer answered. Open findings come
first: `next` returns `fix`, and `loop` exits 10 with the findings. After dismissing a skip notice,
`next` allows local changes to be pushed so the reworked head can be reviewed.

**Bot-specific quirks crq handles for you.** Macroscope never resolves a thread; it *edits* its own
comment to append `✅ Resolved in <sha>` (or `No longer relevant as of <sha>`), so crq treats that
edit as the resolution and drops the finding. Bugbot re-reports the same bug in a fresh thread after
each push, so crq dedupes on its stable `BUGBOT_BUG_ID` instead of the thread id — one finding, not
one per push. Greptile edits one summary comment in place on every review and lists its unresolved
findings there as well as in their threads, so crq reads the summary only as review evidence and
surfaces each finding once, from its thread, with its P0–P2 badge as the severity.

**Summary-only plans (CodeRabbit Free on private repos):** a Free plan reviews public repos in full
but only *summarizes* private ones — CodeRabbit posts its walkthrough, tags it `🎁 Summarized by
CodeRabbit Free`, and never submits a review, however often it is asked. crq reads that notice and
runs the co-reviewers alone on those PRs: it posts no `@coderabbitai review`, takes no fire slot,
spends no account quota or pacing interval, and converges the round on whichever enabled
co-reviewers actually respond — the completion gate keys on login, not on Codex. Every enabled co-reviewer gates such a round — they are its
only reviewers — while a configured-but-absent bot still can't wedge it. There is nothing to
configure and nothing to reset: upgrade to Pro and crq starts firing CodeRabbit again on the next
observation.

**Multiple orgs:** CodeRabbit's quota is per-org, so PRs in different orgs draw from *different*
buckets. Run a separate gate (its own `CRQ_REPO`) per org rather than mixing them — otherwise you'd
serialize reviews that don't actually compete.

---

## 🤖 For AI agents (LLM-friendly cheat sheet)

If you're an autonomous agent running a PR-review loop, here's everything you need:

- **The loop is one command.** Call `crq next "<owner/repo>" "<pr>"`, do exactly what `.action`
  says, call it again. Don't design a loop of your own, and don't read the exit code — `next`
  always exits 0 on success and the answer is `.action`:
  `fix` · `hold` · `push` · `wait` · `done` · `blocked`.
- **Never post `@coderabbitai review` yourself.** crq is the only trigger, because the review limit
  is account-wide and direct posts stampede it.
- **On `wait` or `hold`, hand the wait over.** Run `crq wait "<owner/repo>" "<pr>"` as your
  harness's background task and end your turn: it blocks until there is something to do and its
  **exit is your wake event**. It holds no round, so killing it costs only the process. Never
  invent a delay, never poll in-chat, and never loop `gh api .../pulls/N/reviews|comments` — that
  drains the shared REST quota the daemon and every other agent are also spending.
- **Never choose when to push.** `hold` vs `push` is crq's answer, and it already accounts for the
  rate-limit degrade and the quiet period after a review lands.
- **Clearing findings is not reviewer confirmation.** If findings from the latest review are
  resolved or dismissed without changing the commit, `next`, `wait`, `loop` and autofix request
  one fresh confirmation pass through the normal queue and quota gates. CodeRabbit gets
  `full review`, since its ordinary command checks only new changes. Old same-head evidence
  cannot finish this pass. If its findings are dismissed again, `next` returns `blocked`
  (`feedback`/`loop`: `held`) for human review or a code change. A new commit resets the
  allowance. A reviewer's explicit withdrawal needs no extra pass; one-pass campaigns remain
  one-pass. `feedback` alone never requests the confirmation.
- **Resolve / decline:** after fixing a finding, `crq resolve <thread-id>...` (pass them all at
  once). If you're declining one, `crq decline <thread-id> --reason "…"` — that resolves it too,
  because a thread left open keeps its finding actionable; `--keep-open` overrides.
- **Dismiss what has no thread:** a finding with no `thread_id` cannot be resolved or declined, and
  blocks every future round until it is accounted for: `crq dismiss <repo> <pr> <finding-id>
  --reason "…"`. It covers the current head only, and posts one PR comment naming the
  findings and the reason (pass every ID in one call; a replay posts nothing, and a failed post
  is reported in `warning` without undoing the dismissal). A `source: "review_comment"`
  finding is refused: it lost its thread ID to crq's REST fallback and still has
  an open thread, so it needs `resolve`/`decline` once crq can read threads again. For a skipped review, narrowing the PR fixes the
  cause; dismissing only records that you chose to proceed.
- **Don't narrate the wait.** Report real state changes — findings, a push, convergence, a block —
  not elapsed time.
- **Setup check:** run `crq doctor`; if config is missing, do the Quick Start (install + `crq init`).

The installer puts the **[Codex skill](skills/codereview-queue/SKILL.md)** on the local skill path
by default, and a compact machine contract lives in [`llms.txt`](llms.txt).

---

## Troubleshooting

| Symptom | Fix |
|---------|-----|
| `crq doctor` not ready | Finish `crq init`, start `crq serve`, and inspect its health error. The server host needs `GITHUB_TOKEN`/`GH_TOKEN` or `gh auth login`. |
| `crq serve unreachable` | Start or repair the configured `CRQ_SERVER_URL`; ordinary commands deliberately do not fall back to GitHub, and a daemon exits with this error so its service manager restarts it once the server is back. Use `crq --direct doctor` only for operator recovery. |
| A PR is stuck "in flight" forever | `crq cancel <repo> <pr>`; unacknowledged fires retry after `CRQ_INFLIGHT_TIMEOUT`, while acknowledged reviews retire after `CRQ_FEEDBACK_WAIT_TIMEOUT`. |
| Reviews fire slower than expected | That's the point — you're rate-limited. `crq status` shows the real countdown from CodeRabbit. |
| A repository was renamed or deleted | Nothing to do. Each pass asks GitHub about every repository crq knows in one batched query. A renamed one has its enrollment, settings and per-PR records moved to the new name once no fix session or interactive loop is still working under the old one, and commands that keep using the old name are led to the new. A missing one is skipped and marked (`crq repos` shows `.missing_since`) and forgotten once it has been confirmed missing on seven separate days. Only a stale name in a host's own `CRQ_REPOS` or `CRQ_EXCLUDE` needs editing, and the daemon log says which. |
| The GitHub quota keeps running out | `crq requests` says who asked for what: every request goes through `crq serve`, which counts them by caller and endpoint, separating the ones that cost quota from 304s and from answers it gave without asking GitHub. A `422` on `PATCH …/git/refs/heads/*` is a state write that lost its compare-and-swap. |
| `GitHub … rate limit hit … resets …` | The account's GitHub quota is spent. `crq serve` answers every caller at once with the reset time and stops asking GitHub until then, apart from one probe every 30s; each command or daemon waits the reset out itself and carries on. Short pauses GitHub asks for between bursts are absorbed by the server. |
| Internet drops for a while | `crq serve` rides it out, retrying about every 30s with **no timeout by default** and recording recovery in its log. Set `CRQ_NETWORK_MAX_WAIT` to cap it. |
| Calibration PR rejects comments | crq prunes its own probe comments to stay under GitHub's 2500-comment cap and self-heals if it ever hits it. |

## How concurrency works (for the curious)

Every queue change is a **compare-and-swap** on the state ref: crq reads the current commit + tree,
applies the mutation in memory, writes a new tree and commit, and moves the ref **only if it still
points where it did** — GitHub rejects a stale update, and crq retries after a short random pause.
That gives a real cross-machine guarantee with no separate lock to wedge or break. A revision is
fetched from GitHub once: commits, trees and blobs are addressed by hash, so `crq serve` keeps the
recent ones and every other read of that revision costs only the check that the ref has not moved. FIFO order uses a monotonic sequence
counter (not timestamps), so it's immune to clock differences between machines, and the `autoreview`
daemon coordinates via a short-lived leader lease stored in the same state.

## License

MIT © Kristoffer Risanger. See [LICENSE](LICENSE). Contributions welcome.
