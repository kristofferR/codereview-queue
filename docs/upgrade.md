# From 2.x to 3.0

3.0 is one program and one process. `crq serve` does what `crq serve`,
`crq autoreview` and `crq-v3` did, and keeps the queue in a journal on its own
machine. The git ref with the 2.x state, the calibration pull request and the
dashboard issue are no longer used.

The move takes over your repositories and who reviews them, holds, review
history, unanswered requests, cooldowns, reviewer accounts that are out and
open claims. It never changes the 2.x state, so you can go back.

The dashboard is new and sorts by who has to act next. Saved links to
`#/bots`, `#/setup` and `#/settings` lead to the new pages.

## Before you start

You need 2.2.0, because the migration only reads the state that version writes.
Choose the machine that will run `crq serve`. If you already use `crq-v3`, it
has to be the one with the journals.

On every machine, keep what belongs to 2.x. `cp` names the files you never had.

```sh
mkdir -p ~/crq-2.2.0
cp "$(command -v crq)" ~/crq-2.2.0/
cp -RL ~/.codex/skills/codereview-queue ~/crq-2.2.0/
cp ~/.config/crq/v3-routes.json ~/.local/bin/crq-v3 ~/crq-2.2.0/
# Linux
cp -R ~/.config/systemd/user/crq-*.service* ~/crq-2.2.0/
# macOS
cp ~/Library/LaunchAgents/no.kristofferr.crq-*.plist ~/crq-2.2.0/
```

If you have already installed 3.0 over it, take `crq` from the
[2.2.0 release](https://github.com/kristofferR/codereview-queue/releases/tag/v2.2.0).

## Move

1. Put 3.0 beside 2.x on the machine you chose, so that your agents can go on
   with 2.x until the move. Leave `crq serve` running too, the move reads GitHub
   with it.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/kristofferR/codereview-queue/main/install.sh |
     CRQ_BIN_DIR="$HOME/crq-3" CRQ_INSTALL_SKILL=0 bash
   ```

2. See what would move. This writes nothing.

   ```sh
   ~/crq-3/crq migrate
   ```

   If `crq-v3` fixed findings unattended, add `--allow-autofix` with the
   repositories it had there, here and in step 4. Fixing starts switched off
   in the others.

   How fixes were made goes along: the preferred model, the effort, the tries and
   from which severity on. 3.0 never fixes with another model instead, so the
   fixer's file in step 7 has to allow the ones it names.

   `blockers` have to be cleared first, and each says how. `notes` are the
   few things that will differ. `changes` has to be empty. It lists every
   pull request where 3.0 would decide something else.

3. On every machine, stop `crq autoreview` and `crq autofix`, which was called
   `drain` before, and the services you made for `crq-v3` if you use it. Then end
   the commands that still wait. Those of 2.x would move the old queue themselves
   now, and those of `crq-v3` would wait forever.

   ```sh
   # Linux
   for s in autoreview autofix drain; do systemctl --user disable --now crq-$s; done
   # macOS
   for s in autoreview autofix drain; do
     launchctl disable "gui/$(id -u)/no.kristofferr.crq-$s"
     launchctl bootout "gui/$(id -u)/no.kristofferr.crq-$s"
   done
   # both
   pkill -f 'crq (--direct )?(wait|loop|next)'
   pkill -x crq-v3
   ```

4. Move, and start 3.0, right after step 3. `--stopped` confirms that step, which
   crq cannot see for half an hour. Give `crq serve install` the `--addr` and
   `--allow-host` you use today.

   ```sh
   ~/crq-3/crq migrate --apply --stopped &&
     mv ~/crq-3/crq "$(command -v crq)" &&
     crq serve install
   ```

   If you used `crq-v3`, one process now reads what several did, so set
   `--poll-budget` for all of them together. It is the
   number of pull requests read per hour, 300 unless set, and each takes two or
   three of the 5,000 points an hour that GitHub's GraphQL API gives you.

   From here on 3.0 refuses commands of 2.x, and they end with a message that
   says so. Nothing is requested, and nothing is called done, before a pull
   request has been read again. That first round starts right away and takes
   about a second per open pull request.

5. Check it.

   ```sh
   crq doctor
   crq status
   crq repos
   ```

6. Run the normal installer on every machine. Here it brings the new skill for
   your agents, and on the others also 3.0. Those need `CRQ_SERVER_URL` and
   `CRQ_SERVER_TOKEN` in `~/.config/crq/env`, as before, and nothing else. Do
   not run `crq serve install` there. Then remove what 2.x left behind, after a
   look at the copies you made:

   ```sh
   rm -f ~/.config/crq/v3-routes.json ~/.local/bin/crq-v3
   # Linux
   rm -rf ~/.config/systemd/user/crq-{autoreview,autofix,drain}.service{,.d}
   # macOS
   rm -f ~/Library/LaunchAgents/no.kristofferr.crq-{autoreview,autofix,drain}.plist
   # both
   crq doctor
   ```

7. If 2.x fixed findings unattended, nothing does that yet. In 3.0 it is a service
   of its own, with a file that says what it may do on this machine. Write [that
   file](v3-fixer-fleet.md), then, only where `crq serve` runs:

   ```sh
   crq fixer --fleet ~/.config/crq/fixer-fleet.json --check
   crq fixer install --fleet ~/.config/crq/fixer-fleet.json
   ```

`to_verify` in the output of the move lists pull requests that stay on hold,
because 2.x may have asked for a review without writing it down. Look at the
pull request, then:

```sh
# what is not certain
crq reconcile-v2 REPO PR
# after you checked
crq reconcile-v2 REPO PR HEAD --reason "no comment there"
crq unhold REPO PR
```

Once everything works and you do not want to go back, you can delete
`~/crq-2.2.0`, the gate repository, the calibration pull request and every
`CRQ_` setting that is not in the [README](../README.md).

### A journal from `crq-v3 serve --own`

Such a journal needs no move:

1. Put 3.0 beside 2.x, as in step 1.
2. 3.0 has no `--allow-autofix` and fixes wherever `autofix` is on. While
   `crq-v3` still runs, look at `crq-v3 --dir DIR repos`, and turn it off where
   `crq-v3` was not allowed to: `crq-v3 --dir DIR repos add REPO --autofix=false`.
3. Stop everything as in step 3 and copy the journal, because `crq-v3` cannot
   read it any more once 3.0 has written to it: `cp -R DIR/. ~/crq-2.2.0/journal`.
   Then set `CRQ_DIR` in `~/.config/crq/env` to DIR.
4. `mv ~/crq-3/crq "$(command -v crq)" && crq serve install --journal DIR`

Go on with step 5.

## Go back

The 2.x state is as you left it, so 2.x continues from there. Stop 3.0 first.
Two queues would ask for everything twice.

```sh
# Linux
systemctl --user disable --now crq-serve crq-fixer
# macOS
for s in serve fixer; do launchctl bootout "gui/$(id -u)/no.kristofferr.crq-$s"; done
```

One of them is not there if you never installed it.

Then on every machine. `pkill` ends the commands that still wait for 3.0. Leave
out of the list each service that did not run on that machine.

```sh
pkill -x crq
install ~/crq-2.2.0/crq "$(command -v crq)"
cp -R ~/crq-2.2.0/codereview-queue/. ~/.codex/skills/codereview-queue/

# Linux
cp -R ~/crq-2.2.0/crq-*.service* ~/.config/systemd/user/
systemctl --user daemon-reload
for s in serve autoreview autofix drain; do systemctl --user enable --now crq-$s; done

# macOS
cp ~/crq-2.2.0/*.plist ~/Library/LaunchAgents/
for s in serve autoreview autofix drain; do
  launchctl enable "gui/$(id -u)/no.kristofferr.crq-$s"
  launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/no.kristofferr.crq-$s.plist
done
```

With `crq-v3`, also put back `v3-routes.json` and `crq-v3` where they were, and
the copy of a journal from `serve --own`, before you start its services. Move
the new journal away before you try another time.

2.x does not know what 3.0 did in the meantime. It may ask again for a review,
and what 3.0 merged, answered or deleted on GitHub stays that way. So go back
early or not at all.

## What replaces what

| 2.x | 3.0 |
| --- | --- |
| `crq loop` | `crq next`, and `crq wait` when it says `wait` |
| `crq autoreview`, `crq init` | `crq serve install`, then `crq repos add` |
| `crq watch`, `crq autofix install` | [`crq fixer install --fleet FILE`](v3-fixer-fleet.md) |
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
