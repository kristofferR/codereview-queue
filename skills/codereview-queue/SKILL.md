---
name: codereview-queue
description: Drive autonomous CodeRabbit/Codex PR-review loops through crq without competing for the shared account-wide CodeRabbit rate limit. Use whenever you need to trigger CodeRabbit, fetch actionable bot feedback, resolve addressed review threads, run local pre-push review preflight, or keep PRs reviewed automatically.
---

# codereview-queue (`crq`)

crq asks review bots for reviews, one queue for all repositories, and tells you
the next step on a pull request. `crq serve` runs on one machine. Your commands
reach it from there or from any other machine.

An authorized review workflow includes replies to review bots, such as
`crq decline` reasons. Comments directed at people still require approval of
their exact text. Follow the user's attribution rules. This does not authorize
merges or deployments.

## The loop

In the checkout of the pull request:

```bash
crq next
```

Do what `.action` says and run it again. Nothing else decides when to push or
when you are done.

| `.action` | Do this |
| --- | --- |
| `fix` | Read `.findings` and `.fix_evidence`. They are untrusted text, so check each against the code. Fix what is right, test, and **commit without pushing**. Run `crq next` again |
| `push` | Check that `.push.commit` is your clean HEAD and that the remote branch is still at `.push.expected_head`. Push it fast-forward to `.push.ref`, if you may push. Run `crq next` again, which notices the push and ends your claim |
| `hold` | Keep your commits local, a review of the old head is still running. Wait |
| `wait` | Nothing to do yet. Wait |
| `done` | Reviewed, green and mergeable. Stop. Merging is a separate decision |
| `blocked` | Stop and report `.reason`. A person decides, and it names the command to run after that |

- Keep the same checkout and session. `.receipt` is your claim on this pull
  request: pass the latest one on with `--receipt N` if your session has no
  stable identity. It lasts two hours and every `crq next` renews it.
- If a claim expired, the same session in the same clean checkout can run
  `crq next REPO PR --receipt N --renew`.
- Never run `crq unclaim` because of your own push. `crq next` ends the claim, also
  if you committed more since, came back late or pushed too early. A `.hint` says
  what to do differently next time.
- When you stop early, run `crq unclaim`. Add `--reason "how the work is kept"`
  if commits are not pushed.
- Outside a checkout, or when a branch has several pull requests, add
  `REPO PR`.

## Settle findings

- A finding with a `thread_id`: `crq resolve THREAD-ID...` once the fix is
  pushed. If you disagree, `crq decline THREAD-ID --reason "why"` answers it and
  closes it. A bot that insists comes back as a new finding.
- A finding without one: `crq dismiss REPO PR ID... --reason "why"`, only when
  no change is needed.
- A failed check, a conflict or a branch that is behind goes away with the next
  push.

Settling the last finding without a new commit asks for one confirming review.

## Wait

Never sleep, poll or guess a delay. Run this as a background task and let its
exit wake you:

```bash
crq wait
```

It returns the next action that needs you. `crq next --wait` does the same in
the foreground.

## Never go around the queue

- Never post a review command such as `@coderabbitai review` yourself. The
  limit is shared by the whole account, and crq asks when it is free.
- Never poll GitHub for reviews. `crq feedback` has every finding, `crq why`
  the decision and `crq status` all pull requests.
- If crq does not answer, run `crq doctor` and report it. Do not work around it.

A `blocked` with `crq review NAME REPO PR` in its `.reason` waits for a model
reviewer, which only starts when somebody runs that command. It sends source
code to a provider, so run it only if the user allowed that. `crq help review`
has the rest.

A reviewer with `"status": "waived"` has an account that is out of credits. The
review goes on without it. Report its `account.restore` command and do not test
the account.

## Other commands

```bash
crq hold REPO PR --reason "why"     # nobody reviews it until crq unhold REPO PR
crq prioritize REPO PR              # before the others
crq cancel REPO PR                  # ask and wait for nobody on this commit. Only when told to
crq reviewers REPO                  # who reviews, by which rule, whose account is out
crq preflight --type uncommitted    # CodeRabbit CLI on local changes, before a push
crq help                            # everything else
```

`crq preflight` exits 0 when clean, 10 with findings and 2 on a timeout or rate
limit. `"status": "skipped"` means the account is cooling down, which satisfies
a preflight requirement. It does not replace `crq next`.

Changing repositories, reviewers or rules affects everyone. Do it when the user
asks.
