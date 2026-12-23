# Run one fixer across repositories

Run one fixer on the machine `crq serve` runs on, to share a limit across an
explicit list of repositories. Each of them has to allow it, with
`crq repos add example/app --autofix`. The fixer's configuration says how:

- `"runner": "codex"` makes a [bounded proposal](v3-codex.md). The model receives
  excerpts for located findings. Only crq edits the checkout.
- `t3`, the default, runs a full T3 session. Verify the provider's actual
  permissions first. A checkout path and a prompt cannot restrict what an agent
  does on the machine.

Copy [the example](../examples/v3/fixer-fleet.json) outside any worker
checkout. Replace the repository names, PR numbers, provider and model names.
The example keeps results local. Its second entry uses the Linux-only Codex
runner. Use an absolute path and keep the file writable only by its owner.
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
- List each `owner/repo` once under `repos`. Omit `prs` to include all eligible
  PRs there, or give a nonempty list of unique positive numbers. The command
  rejects unknown fields, duplicate fields and `null`.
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
- `"logs": false` keeps the text of a fix on this machine.
- To enable publishing in one entry, set both `"publish": true` and
  `"validate": "/absolute/path/to/profile.json"` there. Use a trusted JSON
  [validation profile](v3-validation.md) bound to that exact repository. The T3 runner also
  accepts a [trusted executable](#a-trusted-executable). Inspect the
  tests, worker permissions and deployment triggers before allowing pushes.
- To [carry reviewed fixes up a stack](v3-stacks.md), enable
  `"propagate": true` with an explicit PR list, a JSON validator and publishing.
  This is off by default.

## Start and recover

```sh
# Run one batch of up to the shared limit. This can spend provider quota.
crq fixer --fleet "$config" --once

# For continuous operation, omit --once.
crq fixer --fleet "$config"
```

The fixer reads the file at startup and locks all listed repositories in the
journal's directory before running. The single-repository `fixer`, an
explicit `autofix` launch and another fleet all take the same repository
locks. Existing receipt recovery remains available. Stop the fixer before changing its scope or settings.

Each scan fetches one overview and rotates through the list, giving each
repository a turn before returning to a busy one. The next scan continues the
rotation. A waiting question, provider recovery or lost heartbeat still
reserves capacity while the worker can resume. This includes existing
automated workers on the same host in a listed repository, even on PRs
outside the filter. The fixer only follows receipts matching the configured
runner, host, PR scope and local attempt record.

An interrupted claim, an interrupted Codex process or a policy change
after a publication grant requires operator recovery. The readiness check
identifies the receipt. A claim that expired before launch and a finished
worker keep their stacks reserved without occupying a worker slot.

Output is one JSON result per line. A failed claim or damaged attempt record
leaves other eligible PRs available. Use `crq status OWNER/REPO PR` to
inspect a receipt and [reconcile outstanding work](v3.md#opt-in-t3-fixes)
before changing runners. Keep attempt records and checkouts
after an interruption. A missing launch or push response can still mean the
operation succeeded.

A cancellation request alone cannot prove that T3 stopped.

## What a push needs

Only enable publishing after reviewing a real result, testing a known failure
and checking what a push triggers. The fixer verifies the receipt, branch,
base, current remote head and fast-forward ancestry, and never force-pushes. A
single-use publication grant lasts six minutes. A conflicting hold or
acknowledgement is refused while Git is publishing. An expired grant never
authorizes another push, so look at the remote branch after an interruption.
Only a later read from GitHub confirms the new head.

## A trusted executable

T3 fixes can also be checked by an absolute executable you trust, instead of
an isolated [profile](v3-validation.md). A private copy of the verified bytes
runs each time. It receives no arguments and runs in a disposable worktree at
the proposed commit with a temporary home, `PATH`, `CRQ_REPO`, `CRQ_PR`,
`CRQ_BASE` (the original PR head) and `CRQ_COMMIT`. It must finish successfully
within 30 minutes and leave a clean worktree. It runs as you: a temporary home
and a clean environment do not isolate the filesystem.
