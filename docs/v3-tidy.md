# Delete answered review requests

A pull request that goes through a dozen rounds collects a dozen
`@codex review` comments. The writer deletes its own requests once they are
answered, so the conversation stays readable. This is on by default.

```sh
crq repos add example/app --keep-requests   # leave them, `=false` to go back
```

## Which comments go

Only a comment the writer posted itself. The journal has its ID, its author and
its exact text, including the hidden marker that names the commit and the
receipt. All of that has to match what is on GitHub, once when the writer reads
the pull request and again right before the deletion. A request
somebody typed, a bot's reply or a request edited into a note never matches,
and an edited one is left alone for good. GitHub cannot tie a deletion to the
text, so an edit in the instant between that last read and the deletion is lost.

Only once nothing needs it any more. The request has to be settled, which
includes the one retry to a silent Codex. No command on the pull request may
still be waiting for GitHub's answer, and the reviewer may not be working. Pull
requests that are closed or on hold are not touched.

## Why it is safe as a default

- **A deleted request still counts.** The command keeps its receipt and is
  marked as deleted. Before the next request, the writer adds deleted requests
  back to the comments it read from GitHub, so every check gives the same
  answer as if they were still there. A once-per-PR rule cannot ask again
  because the old request is gone.
- **No evidence is lost.** v3 never reads an answer from a request comment. A
  reaction on one only says that a silent reviewer noticed it, and that is
  checked before the request is settled.
- **A mistake costs little.** What disappears is a line crq wrote, and `status`
  still lists the command, its time and its comment ID.

## When something goes wrong

The deletion is recorded before it is sent, and sent once. If the answer is
lost, the writer reads the comments again after ten minutes. If the comment is
gone, the deletion is recorded as done. If it is still there, the writer tries
again later. Deleting the same comment twice has no further effect.
