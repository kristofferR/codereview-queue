# Steer crq from a pull request comment

People with write access to a repository can post a command as a comment on
a pull request. It has to be the first line of a new comment.

| Command | What it does |
| --- | --- |
| `/crq review` | Moves this pull request to the front of the queue, so the reviewers that still owe an answer are asked first here |
| `/crq re-review [reviewer]` | Asks for one fresh pass on the same commit, from everyone or only from that reviewer |
| `/crq cancel` | Ends the review round of this commit. Nobody else is asked, and nobody is waited for. It approves nothing. A push starts a new round, and a later `/crq review` goes on with this one. Written before crq saw the current commit, it is refused, because it may be about the one before |
| `/crq explain` | Replies with the action, the reason and who has not answered |
| `/crq stop [reason]` | Holds the pull request, also across pushes. A review that is being requested or already running is not cancelled |
| `/crq resume` | Lifts the hold |

crq adds 👍 when the command ran and 😕 when it did not. It writes a comment
only for `explain`, or to say why something did not run.

## Turn it on

Commands are off by default. Turn them on for a repository, or for each one
that [`owner/*`](v3-settings.md#repositories) adds. It takes effect at once.

```sh
crq repos add example/app --commands     # `=false` to turn them off
crq repos add 'example/*' --commands
```

`crq repos add '*' --commands` turns them on for every repository that does not
say otherwise.

Commands come out of the read crq already does of every pull request.
They run right after a webhook delivery, or after the next `--sweep` without one.

## Who and what counts

- crq asks GitHub who wrote the comment and what that account may do in the
  repository, just before it acts. The account needs the write, maintain or
  admin role. Someone with a lower role gets 😕 and no reply. Comments from
  anyone else are ignored without an answer.
- Bots, crq's own comments, quotes, code blocks and mentions of a command
  further down in a comment are ignored.
- Each comment runs once, also after a restart. An edited comment never runs,
  so post a new one to correct a mistake.
- A comment more than an hour old no longer runs, so an old command does not
  act when the feature is first enabled or after a long outage. One from the
  last hour does.
- If crq cannot verify the author, the comment waits for the next read, and so
  do the later commands on that pull request.

## What a command cannot do

A command only triggers things crq already does. Budgets, quota,
pacing, required reviewers and the merge gate all still apply. Commands never
push code or run anything on the host.

- `re-review` follows the [same-head confirmation](v3.md#same-head-confirmation)
  rules: one fresh pass per commit, and not while findings are open or a fix
  is in progress. An optional reviewer asked by name does not become required,
  but it holds an [automatic merge](v3-merge.md) for up to 30 minutes.
  As with any request, the pull request waits while the comment that asks is
  being posted or looked up.
- A reviewer that only starts by itself cannot be asked again.
- `resume` lifts any ordinary hold, including one set with `crq hold`. It
  cannot lift a hold placed after the comment was written, or the one that
  waits for [`reconcile-v2`](v3-account.md). A finished pull request can then
  merge automatically where that is turned on.
- `stop` cannot stop an automatic merge that has already been sent to GitHub.
- The text after `stop` is never stored or passed on. The hold links to the
  comment, so agents that read hold reasons do not read it.
- `explain` leaves out the operator's hold reason and any problem on
  crq's own machine. Use `crq why` for the full answer.

The journal records the comment and its effect together, before crq answers.
The reaction and the reply are then sent once each. If a response is lost,
the answer can be missing, but it never appears twice. `explain` or
`crq why` shows whether the command took effect.
