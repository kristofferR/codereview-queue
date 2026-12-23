# Merge finished pull requests automatically

The writer can merge a pull request as soon as its decision is `done`. This is
off until you turn it on for a repository. Set `merge` in that repository's
settings to `merge`, `squash` or `rebase`.

```sh
crq repos add example/app --merge squash   # and `off` to stop
```

Opting in is the whole permission. A merge into the default branch can start
a deployment, publish a release or close issues. crq does not look for that,
so only name repositories where all of it may happen unattended.

`crq why REPO PR` shows where a pull request stands in `auto_merge`, for
example `waiting for coderabbit to finish, until ...` or `part of a stack,
merge the whole stack with gh stack merge`.

## What has to be true

`done` is required but not enough. The writer also requires all of this:

- Every required reviewer answered. A reviewer that was skipped at its
  deadline, waived while its account is out, or only wrote a summary leaves
  the merge to a person, even though the decision is `done`.
- At least one required reviewer reviewed this exact commit. Once-per-PR
  answers to earlier commits are not enough on their own.
- No optional reviewer is still working. A running or requested review holds
  the merge for up to 30 minutes, also after the round's own deadline. One
  asked for by name with [`/crq re-review`](v3-pr-commands.md) holds it from
  the moment of the comment.
- The pull request goes into the default branch from a branch in the same
  repository. It is not a draft, held, excluded or part of a stack, and no
  other open pull request builds on its branch.
- Nobody holds a fix claim on it, and no review command or report is unsettled.
- GitHub calls it clean. A blocked or failing pull request is never merged,
  including where an administrator could override that.

The writer reads the pull request again before it reserves the merge. It
reads it once more right before sending. The request names the exact
reviewed commit, tells GitHub not to bypass any rule and is sent once. If
someone pushes in the meantime, GitHub cancels it.

## Merge from the dashboard

A person can press Merge on any pull request that is `done`, also in a
repository that did not opt in, and with another method. They see what is
missing: a reviewer crq went on without, or an optional one that is still at
it. One that no reviewer has reviewed at all has to be merged on GitHub.
Everything else in the list above holds for them too, and the merge goes the same
way: read again, reserved in the journal and sent once.

## Stacks

Stacks are left to people. GitHub's documentation is not consistent about
whether merging a stack is atomic, and the request can only pin the commit of
the top layer. Use `gh stack merge`.

## When something goes wrong

GitHub merges in the background, so the journal first records that it accepted
the request and later what came of it. If the answer is lost, the writer never
asks again. What it later sees on the pull request settles the matter: merged
at that commit, closed, or moved to another commit. While it stays open,
`auto_merge` says that GitHub has not answered. Merge it yourself or push a
commit to move on.

From the reservation until that answer, the commit belongs to the merge. Nobody
can claim it for a fix, the repository's rules cannot change, and `crq hold`
says that it can no longer stop it.

A refused merge is tried again after ten minutes, at most three times for the
same commit. After that `auto_merge` asks you to merge it yourself. The
writer's log has GitHub's own message.

Turning the setting off stops new merges. It is refused while a merge in that
repository is waiting for GitHub, because that one can still complete.
