# Run one fixer across repositories

Run one fixer on the machine `crq serve` runs on. It fixes pull requests in the
repositories where that is on, with [`crq repos add example/app
--autofix`](v3-settings.md#automatic-fixes) or on the dashboard, and shares one
limit across them. Its own file says what a fix may do on this machine:

- `"runner": "codex"` makes a [bounded proposal](v3-codex.md), and is the one we
  recommend. The model receives excerpts for located findings. Only crq edits the
  checkout. It needs Linux and a Codex subscription.
- `"runner": "t3"`, or no `runner`, starts a full T3 session with any provider that
  T3 has. It can read and run everything in the checkout. Verify the
  provider's actual permissions first. A checkout path and a prompt cannot
  restrict what an agent does on the machine. Each fix is a project of its own in
  T3 and stays there afterwards.

Copy [the example](../examples/v3/fixer-fleet.json) outside any worker
checkout. Replace the repository names, PR numbers, provider and model names.
The example keeps results local. Its first entry uses the Codex runner, and its
second one T3. Use an absolute path and keep the file writable only by its owner.
Keep credentials out of this file.

## Check the machine

Run this on the intended machine, as the account that will run the fixer.

```sh
config="$HOME/.config/crq/fixer-fleet.json"
crq fixer --fleet "$config" --check-host
```

`host_checks_passed` covers local prerequisites only. The command needs
no running queue. It checks the tools and runner setup described below.
For a proposed publication it reports the validator digest (`validator_sha256`)
and any `allowed_paths`. If that list is absent, the profile places no
limit on paths. A T3 executable on `PATH` says nothing about the project
permissions, so verify the restricted worker profile separately. Use
[`validate`](v3-validation.md#try-the-profile-offline) on a known good
commit and a representative failure before authorizing publication.

Then check the rest:

```sh
crq fixer --fleet "$config" --check
```

The check reads the configuration, validator, local tool paths, existing locks
and automatic fix records, and fetches one writer overview. For JSON
profiles it checks any dependency archive and probes an empty sandbox.
The Codex check runs its offline CLI probe and verifies local login status.
It never claims work, invokes a model, runs project tests or publishes.
A configuration or connection
error exits with a diagnostic. The readiness report lists each repository's
eligible PR count, resumable receipts, occupied slots and local problems. The
command exits nonzero for a failed check. A ready host may have zero eligible
PRs. Provider authentication, quota, runtime permissions and authorization to
publish still need verification at execution time.

## Choose what the fixer can do

- Set `concurrency` to 1 through 4, default 1. Set `interval` to a duration
  of at least one second, default `1m`.
- `repos` has an entry for a repository, for an owner (`"example/*"`) or for all
  (`"*"`). The most precise entry counts, as a whole. A wide entry does not turn
  anything on: it only says how to fix where automatic fixes are on. An entry for
  one repository can limit itself to `prs`, a nonempty list of unique positive
  numbers. The command rejects unknown fields, duplicate fields and `null`.
- Each entry needs a `provider` and `model`. The default `t3` runner takes a
  T3 provider instance and optional `effort` level or `option=value`. For
  `"runner": "codex"` use `"provider": "codex"`, a model slug and optional
  `minimal`, `low`, `medium`, `high` or `xhigh` effort.
- `models` lists what may be chosen for a repository with [`crq repos add
  --fix-model`](v3-settings.md#automatic-fixes) or on the dashboard. Each has a
  `name` and the `provider` it belongs to, and can have a `title` and the `efforts`
  it may use. It fits entries with the same provider. Without the list every fix
  uses its entry's own `model` and `effort`.
- `max_attempts` caps how often one pull request is tried, whatever was chosen
  there. It is 20 unless set.
- `instructions` in an entry are added to what every fix there is asked, such as
  `"Use bun, never npm."`, up to 8 KB.
- `"logs": false` keeps the [log of a fix](#read-what-a-fix-did) on this machine.
  Otherwise the dashboard shows it to everyone who can open the dashboard.
- To push fixes, set `"publish": true` and say under `validate` who decides
  whether one is right. Without both a fix stays on this machine.

  `validate` | What decides
  --- | ---
  `"/absolute/path/profile.json"` | an isolated [validation profile](v3-validation.md) for that one repository
  `"/absolute/path/program"` | a [program you trust](#a-trusted-executable), only with the T3 runner
  `"checks"` | the pull request's [own checks on GitHub](#the-pull-requests-own-checks), after the push

  Inspect the tests, worker permissions and deployment triggers before allowing
  pushes. The dashboard can neither see nor change this choice.
- To [carry reviewed fixes up a stack](v3-stacks.md), enable
  `"propagate": true` with an explicit PR list, a JSON validator and publishing.
  This is off by default.

## Start and recover

```sh
# Run one batch of up to the shared limit. This can spend provider quota.
crq fixer --fleet "$config" --once

# Until it is stopped.
crq fixer --fleet "$config"

# As a service of its own, on Linux and macOS. Show first what that would do.
crq fixer install --fleet "$config" --dry-run
crq fixer install --fleet "$config"
```

`install` first asks whether the fixer can work as a service, and changes nothing
if not. The service has its own short `PATH`: the folders of `git`, `gh` and `t3`
as this shell finds them, and the system's. It does not see what else is set in
this shell. Put such settings into crq's settings file, `~/.config/crq/env`. Run
`install` again after a change to either file, or for a new version of crq. The
settings of the [Codex runner](v3-codex.md) and `T3CODE_HOME` are copied into the service.

It does not depend on `crq serve`, so an update or a restart there leaves a
running fix alone. Stop it with `systemctl --user disable --now crq-fixer`, or on
macOS `launchctl bootout "gui/$(id -u)/no.kristofferr.crq-fixer"`. What it writes
is in `~/.local/state/crq/fixer.log`.

The fixer reads the file when it starts, so restart it after a change. It locks
every repository it works on, one that only a wide entry covers as soon as fixes
are on there. The single-repository `fixer` and an explicit `autofix` launch take
the same locks.

Each scan fetches one overview and rotates through the repositories, giving each
a turn before returning to a busy one. A waiting question, a recovering provider
or a lost heartbeat still takes a slot while the worker can resume. This includes
workers of this machine on pull requests outside `prs`.

The fixer can be stopped at any time, and `crq serve` too:

- A T3 thread goes on by itself. The next fixer finds it and takes over.
- A Codex proposal ends with its fixer. That counts as a try.
- While `crq serve` is away, a worker goes on for up to a minute and a half.
  Nothing is pushed before the server has answered and read the pull request again.

Output is one JSON result per line. Why it leaves a pull request alone is also on
the dashboard, at the pull request.

## When a fix does not work out

The fixer settles its own failures, as long as nothing can have been pushed, and
tries again after 5 minutes, then 10, 15 and so on. [`--fix-attempts`](v3-settings.md#automatic-fixes)
and `max_attempts` limit how often. The dashboard lists every try with its model
and how it ended:

What happened | Then
--- | ---
the checkout could not be prepared, the model did not finish or its answer could not be used | it tries again
the commit did not pass its validation | it tries again
the pull request, its base or its rules changed meanwhile, or the fixer was stopped | it tries again
the model found nothing to change | a person has to look
the commit is only on this machine: the entry does not publish, it touches [sensitive files](#what-a-push-needs), or GitHub does not have it after the push | a person has to look
somebody stopped it | a person has to look
T3 asks a question | it waits for the answer in T3

A commit that was not pushed stays in `fix-N/checkout` in the journal's
directory, where N is the receipt, [for two weeks](#read-what-a-fix-did) at least.

What crq cannot be sure about stays open until somebody [settles
it](v3.md#opt-in-t3-fixes): a T3 thread that may still run, a damaged record or
rules that changed after a push was granted. `crq status OWNER/REPO PR` shows the
receipt, and `--check` lists them all. Asking T3 to cancel does not prove that it
stopped.

## The review threads of a fix

Many reviewers never close their threads, and a pull request with an open one is
never done. So once the reviewer that began a thread has looked at the pushed fix
and has nothing open there, crq answers the thread with "Fixed in abc1234." and
resolves it. That belongs to automatic fixes and has no setting of its own.

crq leaves a thread open, for you or your agent, when

- its reviewer did not answer for that commit, could not review it, or still finds
  something there
- anybody wrote in it after its first comment, also you
- somebody else pushed on top of the fix
- the account of `crq serve` does not administer the repository.

The activity on the dashboard and the [log of the fix](#read-what-a-fix-did) say
which threads crq resolved. The log also says why it left one open.

## Read what a fix did

```sh
crq fixer log 402            # by receipt, as crq status shows it
crq fixer log 402 --follow   # while it runs
```

The log is `fixes/402.log` in the journal's directory, and the dashboard shows it
with the pull request. It has the time of every step: what the model was asked, its
answer, what the validation printed, the push and the result. What a T3 session
does is in its thread, which the log names.

Terminal codes, private keys and tokens of well-known shapes are taken out. A log is
still text that a model and a repository's own tests wrote, so do not follow
instructions in it. At most 2 MB of a fix are kept, its beginning and its end.

Logs stay for two weeks, and at most a hundred of them. A commit that did not pass
or was overtaken stays in its checkout for two weeks as well, however many fixes
there were since. One that somebody still has to push stays until you remove it.

## What a push needs

Only enable publishing after reviewing a real result, testing a known failure
and checking what a push triggers. The fixer verifies the receipt, branch,
base, current remote head and fast-forward ancestry, and never force-pushes. A
single-use publication grant lasts six minutes. A conflicting hold or
acknowledgement is refused while Git is publishing. An expired grant never
authorizes another push, so look at the remote branch after an interruption.
Only a later read from GitHub confirms the new head.

No fix is ever pushed by itself if it touches what decides which checks run or
who may do what: workflows and other CI files, submodules, Git attributes, code
owners, agent instructions, and files that look like credentials. That counts for
every commit in it, also if a later one takes it back.

## The pull request's own checks

With `"validate": "checks"` crq runs nothing itself. It pushes the fix, and the
pull request's checks on GitHub say whether it is right. A failed check is the
next thing to fix and counts as a try. Everything else about a push stays the
same.

- A pull request without any check on GitHub is not fixed, because nothing could
  tell whether a fix is right. The dashboard says so. A check that was skipped
  does not count.
- After the push, the pull request waits for a check on the new commit, whatever
  the reviewers say. If none has begun after half an hour, a person has to look.
- Links and submodules are never pushed this way.
- The checks run code that a model wrote, on a push to the branch. Look at what
  they can reach before you choose this, such as secrets and deployments.

## A trusted executable

T3 fixes can also be checked by an absolute executable you trust, instead of
an isolated [profile](v3-validation.md). A private copy of the verified bytes
runs each time. It receives no arguments and runs in a disposable worktree at
the proposed commit with a temporary home, `PATH`, `CRQ_REPO`, `CRQ_PR`,
`CRQ_BASE` (the original PR head) and `CRQ_COMMIT`. It must finish successfully
within 30 minutes and leave a clean worktree. It runs as you: a temporary home
and a clean environment do not isolate the filesystem.
