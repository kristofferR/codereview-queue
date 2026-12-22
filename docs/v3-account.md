# Limited accounts

Some reviewers share one limit across your whole account. CodeRabbit is the
usual one: one review at a time, a pause between them and an hourly allowance.
crq asks such a reviewer for one pull request at a time, in the order of the
queue, and waits out the limits it reports. `crq reviewers edit NAME` changes
the `--slots`, `--interval` and `--lease` it uses.

An account that is out of credits, at its usage limit or unable to bill is
[taken out of the queue](v3.md#reviewer-accounts-that-run-out) until it works
again.

## Private repositories on a summary-only plan

On a private repository, CodeRabbit's Free plan only writes a summary. Its own
footer says so, and then leaves the review to the other required reviewers.
At least one must require an answer on every head. The effective primary
status becomes `summary_only` and its mode becomes optional for that
snapshot. It supplies no answer and spends no quota. The saved policy
stays intact. A missing footer restores the usual requirement. If a
required primary was cooling down at first observation, co-review
can start immediately. The primary retains its own response window
after cooldown, shown as a reviewer-specific `deadline` if it differs.

An existing request, active review or recorded finding still matters.
An automatic-review skip on its own never permits this exception.

## Reused review summaries

CodeRabbit can start and finish a review between two reads. When a clean summary reuses a
comment older than the request or confirmation, the writer can recover
the start from the comment's complete edit history. The previous revision
must introduce a new run for this exact commit in a later second than
the cutoff. Every revision must come from the same bot and the latest
text and edit time must match the PR read. The writer reads up to ten
pages of 25 revisions. Incomplete or ambiguous history leaves the old
comment unable to prove a fresh answer. If a confirmation started while
delivery was pending, a run that began before confirmation can only
settle the original request.

The journal records the recovered start with the answer. Restart and
repeated reads of that revision need no new history query. A cosmetic
edit cannot move the answer forward and removing the comment withdraws
the answer.

## Refused reviews

An account warning pauses the reviewer everywhere. A short quota
reply uses the reported delay plus one minute, or an hour if it gives no
delay. The window starts when the bot wrote or edited the reply. A later
reaction cannot restart it. A skipped incremental review or a reply that
there are no files to review leaves a notice. The help text common to
these replies cannot establish which commit the bot reviewed.

A generated refusal that includes a new run ID and the exact reviewed commit can
retire the matching command after GitHub confirms delivery. The run must
first appear in a later second than both reservation and delivery. For
a reused comment the writer checks GitHub's edit history back to creation.
Every revision must come from the same bot. Missing, redacted, ambiguous
or incomplete history leaves the receipt pending. Refusals and cancellations
use the same limit as clean reviews, up to ten pages of 25 revisions.
The latest revision must match the observed body and its
edit time. Other metadata may advance GitHub's update time independently.
Reusing a run ID across comments disqualifies that run.
The writer checks edit history only after confirming delivery. A countdown
edit still updates the account cooldown.
A refusal cannot settle a running
review, erase the charge or count as a review answer. After cooldown,
normal policy and the round deadline
decide whether another command is eligible. An undated warning or a
message with no matching run leaves the receipt pending.

Closing a PR alone never retires a posted command. If the bot replaces an
active review with a cancellation because the PR closed, the writer checks
the complete edit history of that comment. The immediately preceding
revision must introduce a new run on the same full commit after delivery.
If a walkthrough exists, its assessment must also name the closed head.
When cancellation precedes the first walkthrough, the generated footer
follows the failure directly and the preceding revision supplies the commit.
This retires the attempt and preserves its charge without creating an answer
or an account cooldown.

## Requests 2.x may have sent

A pull request that came from 2.x can have a request nobody is sure about, with
no reliable time or commit. The migration lists it under `to_verify` and keeps
it on hold.

```sh
crq reconcile-v2 "$repo" "$pr"
```

Compare each comment ID with the conversation on GitHub and make sure that the
request has finished or was canceled. A missing comment or an old one alone
does not show that. Then record how you checked, with the exact commit and
every listed ID:

```sh
crq reconcile-v2 "$repo" "$pr" "$head" --ids "$ids" --reason "$evidence"
crq unhold "$repo" "$pr"
```

Without a list of IDs, leave `--ids` out. If the output includes
`cancel_prior`, GitHub still shows a run on an earlier commit as active. Verify
that each one was canceled, then add `--cancel-prior "$digest"` with that exact
value.

This gives no review verdict. If a review is still active or a read fails, look
at the pull request again before retrying.
