# Settings in the journal

A writer started with `--own` keeps its settings in its own journal. It
needs no v2 state. A writer transferred from v2 keeps following that
transfer and refuses these commands until it is migrated.

```sh
crq-v3 --dir "$dir" serve --own --listen 127.0.0.1:7788
```

The first start ties the journal to this machine and directory. A copy
elsewhere cannot act on GitHub. If you move the journal and the original is
gone, start it once with `--take-over`.

## From another machine

`crq serve --journal "$dir"` runs the writer and the gateway in one process.
On another machine, set `CRQ_SERVER_URL` to its HTTPS address and
`CRQ_SERVER_TOKEN` to its token. `--server` then sends a command there:

```sh
crq-v3 --server repos
crq-v3 --server hold example/app 12 --reason "waiting for the design"
crq-v3 --server next example/app 12
```

Whoever has the token can change every repository's settings. Raw events, local
fixes, reports and journal repair only work on the machine crq runs on.

## Repositories

```sh
crq-v3 repos                               # what is reviewed, and what was removed
crq-v3 repos add example/app               # takes effect at once
crq-v3 repos add example/app --autofix     # and may be fixed unattended
crq-v3 repos remove example/app --reason "archived"
```

`repos add` on a repository that is already there changes only what you name.

| Option | Meaning |
| --- | --- |
| `--autofix`, `--autofix=false` | let a permitted worker fix it unattended |
| `--merge squash`, `merge`, `rebase` or `off` | [merge finished pull requests](v3-merge.md) by themselves |
| `--keep-requests`, `--keep-requests=false` | leave [answered review requests](v3-tidy.md) instead of deleting them |
| `--commands`, `--commands=false` | let people with write access post [`/crq` commands](v3-pr-commands.md) |
| `--auto-report`, `--auto-report=false` | keep one [report comment](v3-reports.md#keep-it-up-to-date) on each pull request up to date |
| `--auto-cleanup`, `--auto-cleanup=false` | [fold finished bot comments](v3-reports.md#fold-away-finished-bot-comments) into that report |

Removing a repository keeps its history and stops new requests. Adding it
again picks up where it left off.

`repos add 'example/*'` adds every repository of that owner that you
administer and that is not archived. New ones follow within ten minutes. A
repository you removed stays out, and `repos remove 'example/*'` only stops
new ones from being added. The options apply to each one it adds.

When GitHub reports a new name for a repository, its settings and rules move
to that name. One you removed stays removed under its new name, if you follow
its owner. If you already added the new name, its own settings win.

## Reviewers

```sh
crq-v3 reviewers set '*' --must-answer codex               # everywhere
crq-v3 reviewers set example/app --must-answer codex,cubic # instead, here
crq-v3 reviewers clear example/app                         # back to everywhere
crq-v3 reviewers example/app                               # the result, and why
```

`reviewers set` is the complete list for that repository. Use rules for
anything narrower. They add to the list or change it.

```sh
crq-v3 rule set risky example/app --prs 12,14 --must-answer greptile
crq-v3 rule set docs '*' --label docs --skip coderabbit
crq-v3 rule set turns example/app --must-answer codex --stage 1
```

The last rule asks Codex once the reviewers at stage 0 have finished.

Each reviewer has its own `--deadline`. With `--on-timeout skip` or `halt` it
limits the whole wait from the start of the reviewer's stage. The queue and any
allowance limit count: "skip CodeRabbit after 3 hours" means three hours.
Without it, the deadline is the reviewer's time to answer. It runs from the
request and stands still while the reviewer waits for its allowance or a free
slot. The round goes on until every required reviewer has answered or run out
of time, and a stage that times out ends it for the later ones.

When rules disagree, the narrower one wins, no matter which came last:

1. the named pull requests
2. an author, branch, label or stack in one repository
3. the same in every repository
4. one repository
5. everywhere

Of two rules in the same group, the one that names fewer pull requests or more
of the other conditions wins.

An edit only affects the repositories its rule covers. It waits there for an
unattended fix, a report being published or a request being sent. Someone
fixing a pull request by hand keeps their claim and asks `next` again before
pushing.

`reviewers edit` changes how a reviewer is asked. Who it is stays fixed.

| Option | Meaning |
| --- | --- |
| `--cents` | price of one review, needed before a `--budget-cents` rule |
| `--slots`, `--interval` | requests at a time, and the time between them |
| `--lease` | how long an unanswered request keeps its slot, an hour unless set |
| `--self-start` | time to let the bot begin by itself before asking it. An optional one is then only asked where it has already taken part |
| `--command` | the comment that asks for a review |
| `--cleanup` | what [`--auto-cleanup`](v3-reports.md#fold-away-finished-bot-comments) does with its finished comments: `keep`, `minimize` or `delete` |
| `--model`, `--effort` | a [local reviewer](v3-local-review.md) that runs on your subscription |

## Accounts

A notice that a reviewer cannot review marks its account out for every
repository of that owner. Any later answer brings it back.

```sh
crq-v3 reviewers lift greptile --reason "no credits"
crq-v3 reviewers restore greptile
```

## One pull request

```sh
crq-v3 hold example/app 12 --reason "waiting for the design"   # until unhold, across pushes
crq-v3 unhold example/app 12
crq-v3 prioritize example/app 12                               # before the others
```

Add the commit after the number to refuse the change if the pull request has
moved on.

`resolve` closes review threads on GitHub. `decline` answers them with a reason
first, and only in repositories you administer. Both take the `thread_id` of a
finding.

```sh
crq-v3 resolve "$thread"
crq-v3 decline "$thread" --reason "This path is unreachable"   # --keep-open to leave it open
```

## Filters

```sh
crq-v3 filters set --skip-authors 'dependabot[bot]' --skip-labels wip --skip-marker '<!-- skip-review -->'
```

This replaces all filters. Every pull request is read again before anything
more is requested.
