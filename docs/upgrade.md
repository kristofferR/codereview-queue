# From 2.x to 3.0

3.0 is one program and one process. `crq serve` does what `crq serve`,
`crq autoreview` and `crq-v3` did, and keeps the queue in a journal on its own
machine. The git ref with the 2.x state, the calibration pull request and the
dashboard issue are no longer used.

The move takes over your repositories and who reviews them, holds, review
history, unanswered requests, cooldowns, reviewer accounts that are out and
open claims. It never changes the 2.x state, so you can go back.

## Before you start

You need 2.2.0, because the migration only reads the state that version writes.
Choose the machine that will run `crq serve`. If you already use `crq-v3`, it
has to be the one with the journals.

A journal that was started with `crq-v3 serve --own` needs no move:

1. 3.0 has no `--allow-autofix` and fixes wherever `autofix` is on. While
   `crq-v3` still runs, look at `crq-v3 --dir DIR repos`, and turn it off where
   `crq-v3` was not allowed to: `crq-v3 --dir DIR repos add REPO --autofix=false`.
2. Stop `crq-v3` and set `CRQ_DIR` in `~/.config/crq/env` to that directory.
3. `crq serve install --journal DIR`

Keep the old binary, and the service file if you changed it:

```sh
cp "$(command -v crq)" ~/crq-2.2.0
cp ~/.config/systemd/user/crq-serve.service ~/crq-serve.service.2x              # Linux
cp ~/Library/LaunchAgents/no.kristofferr.crq-serve.plist ~/crq-serve.plist.2x   # macOS
```

## Move

1. Install 3.0 on that machine. Leave `crq serve` of 2.x running for now, it is
   only used to read GitHub.

2. See what would move. This writes nothing.

   ```sh
   crq migrate
   ```

   If `crq-v3` fixed findings unattended, add `--allow-autofix` with the
   repositories it had there, here and in step 4. Fixing starts switched off
   in the others.

   `blockers` have to be cleared first, and each says how. `notes` are the
   few things that will differ. `changes` has to be empty. It lists every
   pull request where 3.0 would decide something else.

3. Stop `crq autoreview` and `crq autofix` on every machine, and `crq-v3` if you
   use it.

   ```sh
   systemctl --user disable --now crq-autoreview crq-autofix          # Linux
   for s in autoreview autofix; do                                    # macOS
     launchctl disable "gui/$(id -u)/no.kristofferr.crq-$s"
     launchctl bootout "gui/$(id -u)/no.kristofferr.crq-$s"
   done
   ```

4. Move, and start 3.0. `--stopped` confirms step 3, which crq cannot see for
   half an hour.

   ```sh
   crq migrate --apply --stopped
   crq serve install       # add the --addr and --allow-host you use today
   ```

   If you used `crq-v3`, one process now reads what several did, so set
   `--poll-budget` for all of them together. It is the
   number of pull requests read per hour, 300 unless set, and each takes two or
   three of the 5,000 points an hour that GitHub's GraphQL API gives you.

   Nothing is requested, and nothing is called done, before a pull request has
   been read again. That first round starts right away and takes about a second
   per open pull request.

5. Check it.

   ```sh
   crq doctor
   crq status
   crq repos
   ```

6. Install 3.0 on the other machines. They need `CRQ_SERVER_URL` and
   `CRQ_SERVER_TOKEN` in `~/.config/crq/env`, as before, and nothing else. Do
   not run `crq serve install` there. Remove what 2.x left behind, after a look
   at step 3 for that machine:

   ```sh
   rm -f ~/.config/crq/v3-routes.json ~/.local/bin/crq-v3
   rm -f ~/Library/LaunchAgents/no.kristofferr.crq-{autoreview,autofix,drain}.plist   # macOS
   rm -rf ~/.config/systemd/user/crq-{autoreview,autofix,drain}.service{,.d}          # Linux
   crq doctor
   ```

`to_verify` in the output of the move lists pull requests that stay on hold,
because 2.x may have asked for a review without writing it down. Look at the
pull request, then:

```sh
crq reconcile-v2 REPO PR                                  # what is not certain
crq reconcile-v2 REPO PR HEAD --reason "no comment there" # after you checked
crq unhold REPO PR
```

Once everything works you can delete the gate repository, the calibration pull
request and every `CRQ_` setting that is not in the [README](../README.md).

## Go back

The 2.x state is as you left it, so 2.x continues from there. Stop 3.0 first.
Two queues would ask for everything twice.

```sh
systemctl --user disable --now crq-serve      # macOS: launchctl bootout "gui/$(id -u)/no.kristofferr.crq-serve"
install ~/crq-2.2.0 "$(command -v crq)"
launchctl enable "gui/$(id -u)/no.kristofferr.crq-autoreview"   # macOS, and the same for autofix
crq serve install && crq autoreview install    # or put the saved service file back
```

Start again what else you had stopped, on the machine it ran on: `crq autofix
install` where 2.x fixed findings, and the services of `crq-v3`. Move the new
journal away before you try another time.

2.x does not know what 3.0 did in the meantime. It may ask again for a review,
and what 3.0 merged, answered or deleted on GitHub stays that way. So go back
early or not at all.

## What replaces what

| 2.x | 3.0 |
| --- | --- |
| `crq loop` | `crq next`, and `crq wait` when it says `wait` |
| `crq autoreview`, `crq init` | `crq serve install`, then `crq repos add` |
| `crq watch`, `crq autofix install` | `crq fixer --fleet FILE` |
| `crq autofix on\|off REPO` | `crq repos add REPO --autofix`, or `--autofix=false` |
| `crq-v3 serve --allow-…` | the options of `crq repos add`, and the fixer's configuration file |
| `crq fleet`, `CRQ_REQUIRED_BOTS`, `CRQ_COBOTS` | `crq reviewers set '*'` |
| `crq-v3 --dir DIR`, `v3-routes.json` | `crq`. There is one journal |
| `CRQ_REPOS`, `CRQ_SCOPE`, `CRQ_EXCLUDE` | `crq repos add`, also `OWNER/*`, and `crq repos remove` |
| `CRQ_AUTOREVIEW_SKIP_…` | `crq filters set` |
| `CRQ_REVIEW_ONCE` | `--once` on `crq reviewers set` |
| `CRQ_COBOT_…_TRIGGER`, `_CMD`, `_GRACE` | `crq reviewers edit NAME --command`, `--self-start` |
| `crq solver` | `crq rule set`, and the fixer's configuration file |
| `crq cancel` | `crq hold` |
| `crq threads` | `crq feedback` |
| `crq cost` | `crq reviewers edit NAME --cents`, `crq rule set --budget-cents` |
| `crq tidy`, `CRQ_TIDY` | happens by itself, unless `crq repos add REPO --keep-requests`. The move keeps what you had |
| `crq debug` | `crq why`, `crq replay` |

`crq next`, `wait` and `feedback` keep the fields of 2.x that an agent acts on:
`action`, `reason`, `status`, `head`, `findings`, `pending`, `reviewed_by`,
`dismissed`, `converged`, `local_work` and `recheck_after`. `crq why` explains
the decision without a checkout: `action`, `reason`, `head`, `merge`, `pending`,
`reviewers`, `open_findings`, the counts of checks, and `recheck_at`. What
was particular to one reviewer (`waived`, `co_reviewers`, `coderabbit_deferred…`,
`primary_review_unavailable…`) is now in `reviewers`, the same for all of them.
`preflight` no longer has `quota`, because it does not write the CLI's own rate
limit into the queue. `crq doctor` fails while something needed is missing.

Drafts are never reviewed. 2.x could be told to with `CRQ_AUTOREVIEW_DRAFTS`.
