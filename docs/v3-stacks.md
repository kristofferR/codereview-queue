# Carry a reviewed fix up a stack

A [fleet fixer](v3-fixer-fleet.md) can update one child branch after its
parent receives an automated fix. It builds a merge commit with the old
child first and the reviewed parent second. An ordinary fast-forward push
updates only the child. This never starts another model, rewrites a branch
or merges a PR. The next layer must wait for its own fresh review.

## Opt in

Leave propagation off for repositories that require linear history, signed
commits or approval before a deployment. Review both the writer permissions
and the PR list before enabling pushes.

1. On the active writer, include the repository in `--allow-autofix` and
   `--allow-propagation`. For example, add `--allow-autofix example/app@buildhost:codex`
   and `--allow-propagation example/app` to the existing writer arguments.
   Each flag takes a comma-separated list.
2. Set `CRQ_V3_GIT_NAME` and `CRQ_V3_GIT_EMAIL` on the fixer host. Use the
   operator's GitHub username and GitHub noreply address. The same host
   and runner that published the parent must handle the child.
3. In the [fleet configuration](v3-fixer-fleet.md), list the parent and
   child PRs explicitly. Use an isolated [validation profile](v3-validation.md)
   for the repository. The example also authorizes ordinary fixes on both PRs.

```json
{
  "repos": [{
    "repo": "example/app",
    "prs": [41, 42],
    "runner": "codex",
    "provider": "codex",
    "model": "replace-with-approved-model",
    "publish": true,
    "validate": "/srv/crq/checks/app.json",
    "propagate": true
  }]
}
```

Run these checks before starting the fixer. Both commands are read-only.

```sh
crq-v3 --dir "$pilot" fixer --fleet "$config" --check
crq-v3 --dir "$pilot" propagate example/app 42
```

The second command shows the most recent grant and any current plan.
Its `outcome` is `pending`, `confirmed` or `disposed`. A plan
with `enabled: false` lacks writer permission. If the pair is ineligible,
the command explains why, in `plan_error` when there is a prior outcome.
A plan does not guarantee that Git or the
validator will accept the update. If the writer withdraws propagation
permission, `--check` flags the mismatch. Ordinary fixes and confirmation
of earlier pushes can continue.

## When a child qualifies

GitHub can mark a child `CLEAN` after its parent branch advances. For an
open native stack child, the writer compares the base commit recorded on
the PR with the current parent branch tip. If they differ, `crq why` shows
`recorded_base` and, once the parent chain is verified, `restack_onto`.
Later layers wait for the first outdated layer. Movement of the stack's
integration branch alone does not trigger this check.

- Both PRs must belong to the same GitHub stack in the same administered
  repository. The child must be behind its unique open parent, with a
  verified base, passing checks, no open findings and no conflict. A held
  layer, pending review or outstanding publication can keep the stack busy.
- The parent must be at an acknowledged automatic fix or confirmed stack
  update, with passing merge gates. At least one required reviewer must
  answer on that exact head after the grant second. A check needs a
  recorded fresh start. Editing an old summary alone cannot qualify.
- The fix and the child's changes must start at the expected merge base.
  If GitHub reports a different recorded base, restack manually.
  Each side can have up to 128 commits and 512 changed files. The fixer
  accepts disjoint regular files, checks for case-insensitive collisions
  and rejects attribute and submodule changes. An incompatible history,
  overlapping changes or a failed check needs manual review.
- The coordinator fetches both tips in a private store and tests the exact
  candidate offline. It asks the writer for a single grant after validation.
  The writer refreshes the chain and rechecks policy and ownership. Git
  verifies the child tip at push time. The parent can move independently,
  so confirmation checks both tips again.

## Recover an interrupted update

A local attempt marker prevents repeated validation for the same child
head and parent receipt. A failed attempt before the grant requires manual
review. After the grant, both PRs remain reserved across a restart. Leave
the journal and marker intact. Inspect the remote branch tips and the
pending grant with `propagate`. Never repeat an uncertain push.

If the exact commit appears, the fixer can retry confirmation once on a
later scan. To ask the writer to verify it directly, use the printed digest.

```sh
crq-v3 --dir "$pilot" propagate example/app 42 --confirm "$digest"
```

If confirmation succeeded but the reply was lost, repeating this command
returns the same confirmed receipt while it is still the latest grant.

If the tips diverged or delivery failed, first establish the actual outcome
and verify that the coordinator and Git have stopped. After `publish_until`
(the six-minute lease), record what happened. This also works if a restart
invalidated the cached snapshots.

```sh
crq-v3 --dir "$pilot" propagate example/app 42 --dispose "$digest" --reason "$verified_outcome"
```

A disposition releases the reservation and leaves further propagation from
this receipt disabled. Neither recovery command pushes to Git.
