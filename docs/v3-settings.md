# Settings

Everything crq decides by is in the journal of the `crq serve` that runs it.
The commands below change it from any machine, and take effect at once. What
is different per machine, such as tokens, is in `~/.config/crq/env`.

## Repositories

```sh
crq repos                               # what is reviewed, and what was removed
crq repos add example/app               # takes effect at once
crq repos add example/app --autofix     # and may be fixed unattended
crq repos remove example/app --reason "archived"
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
| `--fix-model NAME`, `--fix-effort LEVEL`, or `default` | what an [unattended fix](#automatic-fixes) runs with |
| `--fix-attempts N` | how often it tries one pull request before a person has to look, 1 to 20, 5 unless set |
| `--fix-from minor`, `potential`, `major` or `critical` | the least serious finding it starts for, `minor` unless set |

`*` sets an option for every repository, also for those you add later:

```sh
crq repos add '*' --auto-report                # everywhere
crq repos add 'example/*' --merge squash       # every repository of one owner
crq repos add example/app --merge off          # and one exception
crq repos inherit example/app merge            # no exception any more
```

The nearest value counts: the repository's own, then its owner's, then the one
for everywhere. `crq repos` shows what applies to each repository, and lists
under `own` what was set for that repository itself.

`crq repos inherit '*'` lets every repository drop its own values that say the
same as the wider ones. That changes nothing now, and from then on they follow.
Do it once if you used crq before a repository could inherit, because every
option then became the repository's own. `crq repos inherit '*' merge` drops
all exceptions for one option, also those that differ.

Removing a repository keeps its history and stops new requests. Adding it
again picks up where it left off. Its options do not: what was switched off
for it stays off, but fixes, merges, commands and reports need your word again.

`repos add 'example/*'` adds every repository of that owner that you
administer and that is not archived. New ones follow within ten minutes. A
repository you removed stays out, and `repos remove 'example/*'` only stops
new ones from being added. The others keep the options they had from it.

When GitHub reports a new name for a repository, its settings and rules move
to that name. If it went to another owner, it keeps the options it had. One you
removed stays removed under its new name, if you follow its owner. If you
already added the new name, its own settings win.

### Automatic fixes

`--autofix` says where a [fixer](v3-fixer-fleet.md) may start by itself. The
other options say how. What a fix may do on that machine, and which models can
be chosen at all, is only in the fixer's own file there: the dashboard has no
login, so it chooses among what the owner of the machine allowed. crq refuses a
model or an effort that the file does not name, and never uses another one
instead. The dashboard's page about crq itself lists what does not fit together.

- A fix starts when one open finding is at least as serious as `--fix-from`, and
  then gets all of them. A finding without a severity always counts, and so do a
  failed check and a merge conflict.
- `--fix-attempts` counts fixes in a row, on one commit or on the fixer's own last
  push. A commit by somebody else starts the count again.
- A change applies to the next fix. One that runs keeps what it began with.

## Reviewers

```sh
crq reviewers set '*' --must-answer codex               # everywhere
crq reviewers set example/app --must-answer codex,cubic # instead, here
crq reviewers clear example/app                         # back to everywhere
crq reviewers example/app                               # the result, and why
```

`reviewers set` is the complete list for that repository. Use rules for
anything narrower. They add to the list or change it.

```sh
crq rule set risky example/app --prs 12,14 --must-answer greptile
crq rule set docs '*' --label docs --skip coderabbit
crq rule set turns example/app --must-answer codex --stage 1
```

The last rule asks Codex once the reviewers at stage 0 have finished.

`--once codex` accepts one answer per pull request instead of one per commit.
`--block-when-out codex` waits for a reviewer whose account cannot review. crq
otherwise goes on without it.

Each reviewer has its own `--deadline`. With `--on-timeout skip` or `halt` it
limits the whole wait from the start of the reviewer's stage. The queue and any
allowance limit count: "skip CodeRabbit after 3 hours" means three hours.
Without it, the deadline is the reviewer's time to answer. It runs from the
request and stands still while the reviewer waits for its allowance or a free
slot. If it ran out while somebody had the pull request claimed, it starts over
when the claim ends. The round goes on until every required reviewer has answered or run out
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
crq reviewers lift greptile --reason "no credits"
crq reviewers restore greptile
```

## One pull request

```sh
crq hold example/app 12 --reason "waiting for the design"   # until unhold, across pushes
crq unhold example/app 12
crq prioritize example/app 12                               # before the others
```

Add the commit after the number to refuse the change if the pull request has
moved on.

`resolve` closes review threads on GitHub. `decline` answers them with a reason
first, and only in repositories you administer. Both take the `thread_id` of a
finding.

```sh
crq resolve "$thread"
crq decline "$thread" --reason "This path is unreachable"   # --keep-open to leave it open
```

## Filters

```sh
crq filters set --skip-authors 'dependabot[bot]' --skip-labels wip --skip-marker '<!-- skip-review -->'
```

This replaces all filters. Every pull request is read again before anything
more is requested.
