# The dashboard's API

This is the contract for the 3.0 dashboard. Its routes are being built, so one
that answers 404 does not exist yet.

`internal/writer/testdata/dashboard` has one whole answer per route.
`dashboard.json`, `pr.json`, `settings.json` and `settings-preview.json` are what
the code really answers for one made-up evening, and a test keeps them so. The others are examples until their routes
exist.

What the pages of `crq serve` read and what they may do. Every answer comes
from the journal under one lock, so one answer is one moment.

- Times are UTC in RFC 3339. Durations are Go durations such as `"45m0s"`.
- **A field that is not known, or would be a guess, is left out.** It is never
  `null`, and an empty time is never sent. Lists are always there, also empty.
- `key` is `owner/repo#123` and identifies a pull request everywhere.
- Text such as a title comes from GitHub or a person. Show it as text.
- Sentences never contain a clock time. That is always in a field of its own.
- New fields, codes and kinds may be added. Show the sentence for a code you do
  not know.
- An error is `{"error": "one sentence", "code": "…"}` with a status from 400.
  `code` is only there when a page can act on it, see [Errors](#errors).

## Whose turn it is

An open pull request waits for exactly one party.

`turn` | Meaning
--- | ---
`you` | A person has to decide something.
`nobody` | There is something to fix, and nobody is fixing it.
`agent` | An agent has claimed it.
`reviewer` | A review it needs has not come in.
`github` | GitHub or crq itself is about to do the next step.
`parked` | Nothing happens until it changes: a draft, one that is not reviewed, or a layer waiting for the one below it.

`reason_code` says why, and never changes its meaning.

`turn` | `reason_code`
--- | ---
`you` | `ready_to_merge`, `on_hold`, `round_cancelled`, `no_reviewer`, `reviewer_late` (missed its limit), `reviewer_silent` (did not react to two requests), `reviewer_unavailable` (account out, or cannot review this), `reviewer_refused` (crq cannot ask it), `reviewer_to_start` (a model reviewer, which starts by hand), `review_limit` (the round limit or a budget is reached), `disputed_findings`, `fix_gave_up` (crq's own fixer does not try again), `changes_requested`, `open_threads` (a person's), `check_needs_approval`, `merge_blocked` (approvals or branch rules), `agent_question`, `agent_stuck` (a process or thread it left behind)
`nobody` | `findings`, `conflict`, `check_failed`, `behind`, `agent_lost` (its claim ran out)
`agent` | `agent_fixing`, `agent_finishing` (pushed, not reported yet), `stack_fix` (the claim is on another layer)
`reviewer` | `reviewer_running`, `reviewer_asked`, `reviewer_limited` (no allowance left for now), `reviewer_queued` (its turn in the queue has not come), `reviewer_awaited` (crq cannot ask it, so it has to come by itself), `reviewer_optional` (crq merges once an optional review is in)
`github` | `checks_running`, `merge_check` (GitHub works out whether it can be merged), `reading` (crq has to read it first), `settling` (crq checks whether its last comment arrived), `merging`, `auto_merge` (crq merges it on its next pass)
`parked` | `draft`, `excluded` (author, label or marker), `stack_parent` (a layer below is held or behind), `stack_claim` (the claim on another layer has to be settled)

## `GET /api/dashboard`

```json
{
  "now": "2026-12-23T00:04:00Z",
  "revision": 41872,
  "settings_revision": 41020,
  "host": "studio",
  "counts": {"open": 52, "you": 20, "nobody": 14, "agent": 2, "reviewer": 9, "github": 3, "parked": 4},
  "pulls": [
    {
      "key": "example/app#1861",
      "repo": "example/app",
      "pr": 1861,
      "title": "Support a second remote",
      "author": "alex",
      "url": "https://github.com/example/app/pull/1861",
      "branch": "second-remote",
      "base": "main",
      "head": "4f0c2a9b7d1e4f0c2a9b7d1e4f0c2a9b7d1e4f0c",
      "size": {"additions": 812, "deletions": 96, "files": 14},
      "opened": "2026-12-22T19:40:11Z",
      "turn": "reviewer",
      "reason_code": "reviewer_limited",
      "reason": "CodeRabbit has no allowance left for now.",
      "since": "2026-12-22T23:52:40Z",
      "next": {"who": "coderabbit", "what": "ask", "at": "2026-12-23T00:19:00Z"},
      "findings": 0,
      "problems": ["check_failed"],
      "reviewers": [
        {"name": "codex", "title": "Codex", "mode": "required", "state": "clean",
         "since": "2026-12-22T23:52:40Z", "findings": 0},
        {"name": "coderabbit", "title": "CodeRabbit", "mode": "required", "state": "limited",
         "since": "2026-12-22T23:50:02Z", "asks_at": "2026-12-23T00:19:00Z", "expected": "2026-12-23T00:25:00Z",
         "deadline": "2026-12-23T02:50:02Z", "late_action": "skip", "findings": 0}
      ],
      "actions": [
        {"id": "pause"},
        {"id": "prioritize"},
        {"id": "ask", "reviewer": "codex"},
        {"id": "without", "reviewer": "coderabbit"},
        {"id": "refresh"}
      ]
    },
    {
      "key": "example/app#1858",
      "repo": "example/app",
      "pr": 1858,
      "title": "Reconnect after a dropped notification",
      "author": "alex",
      "url": "https://github.com/example/app/pull/1858",
      "branch": "reconnect",
      "base": "main",
      "head": "91b7d1e4f0c2a9b7d1e4f0c2a9b7d1e4f0c4f0c2",
      "turn": "agent",
      "reason_code": "agent_fixing",
      "reason": "Claude on studio is fixing 3 findings.",
      "since": "2026-12-22T23:52:00Z",
      "findings": 3,
      "problems": [],
      "agent": {"name": "Claude", "machine": "studio", "runner": "manual", "receipt": 398, "since": "2026-12-22T23:52:00Z",
                "seen": "2026-12-23T00:01:12Z", "until": "2026-12-23T02:01:12Z", "phase": "claimed"},
      "reviewers": [
        {"name": "codex", "title": "Codex", "mode": "required", "state": "findings",
         "since": "2026-12-22T23:42:19Z", "findings": 3}
      ],
      "actions": [{"id": "pause"}, {"id": "refresh"}]
    }
  ],
  "reviewers": [
    {"name": "coderabbit", "title": "CodeRabbit", "state": "limited", "until": "2026-12-23T00:19:00Z",
     "usual": {"median_seconds": 360, "slow_seconds": 720, "samples": 41},
     "slots": 1, "busy": 0, "waiting": 3, "accounts_out": []},
    {"name": "greptile", "title": "Greptile", "state": "out", "slots": 0, "busy": 0, "waiting": 0,
     "accounts_out": [{"owner": "example", "since": "2026-12-21T08:00:00Z", "reason": "out of credits",
                       "evidence": "example/site#41", "by_hand": false}]}
  ],
  "agents": [
    {"key": "example/app#1858", "title": "Reconnect after a dropped notification",
     "name": "Claude", "machine": "studio", "runner": "manual", "receipt": 398, "since": "2026-12-22T23:52:00Z",
     "seen": "2026-12-23T00:01:12Z", "until": "2026-12-23T02:01:12Z", "phase": "claimed"}
  ],
  "notices": [
    {"code": "github_paused", "level": "bad", "text": "GitHub is not read for now, the hourly allowance is used up.",
     "until": "2026-12-23T00:20:00Z"}
  ]
}
```

- `pulls` is sorted by turn in the order of the table above, then by priority,
  and then the longest wait first.
- `revision` moves with everything that is recorded, `settings_revision` only
  with settings.
- `problems` lists what else is wrong while it waits for something else:
  `findings`, `conflict`, `check_failed`, `behind`.
- `waits_for` is the `key` of another pull request, with `stack_fix`,
  `stack_parent` and `stack_claim`, and with `reviewer_to_start` when that model
  reviewer has another one to review first.
- `priority: true` says that somebody moved it to the front. `hold` holds the
  `reason` and `since` of one that is paused.
- `cancelled` is since when the review round of this commit is cancelled. With open
  findings the turn is `findings` all the same, so look at this field to say so.
- `reading: true` says that crq is reading it again, as it does with everything
  after a restart. Until then the row shows what was last seen.
- `findings` counts what each reviewer reported. The page of one pull request
  puts two reports of the same problem together.
- `next.who` is a reviewer, `github`, `crq` or `agent`. `next.what` is `ask`,
  `answer`, `deadline`, `merge` or `claim_ends`.
- `reviewers[].mode` is `required` or `optional`. `state` is `clean`,
  `findings`, `running`, `asked`, `limited`, `queued`, `late`, `silent`,
  `unavailable`, `out` (its account), `budget`, `refused`, `skipped` (its limit
  passed), `answered_before` (once per pull request), `summary_only` or `idle`
  (not asked, and nobody will for now), or `awaited` (crq cannot ask it).
- `expected` is when its answer usually comes: the median of its own answers,
  from at least five, after its place in the queue. It is left out once that has
  passed, and `overdue: true` is there instead.
- `late_action` says what happens at `deadline`: `skip` goes on without it,
  `halt` waits for a person, and without it the pull request stops and says so.
- `reviewers` has everyone some rule asks. The state of one as a whole is
  `ready`, `busy` (every slot is taken), `limited`, or `out` (on every account).
- `agent.runner` is `manual` for one that ran `crq next`, and `t3` or `codex` for
  crq's own fixer. `name` is `Claude` or `Codex` when it said so, and `machine`
  is left out for a claim from before 3.0. `thread` is there for a T3 thread.
- `notices` replaces the banner and the "needs attention" list. `level` is `bad`
  or `warn`. Codes: `github_paused`, `scan_failed`, `read_failed`,
  `account_out`, `reviewer_refused`, `no_fixer`. They carry
  `repo`, `key` or `reviewer` when they are about one.

### Actions

`actions` is everything that can be done with it now. Never offer another one.

`id` | Fields | Request
--- | --- | ---
`merge` | `method` when the repository has one, `still_running`, `went_without`, or `unavailable` and `command` | [merge](#merge)
`pause` | | [hold](#pause-and-resume)
`resume` | | [hold](#pause-and-resume)
`prioritize` | | [prioritize](#move-to-the-front)
`cancel` | | [cancel](#cancel-a-round), while a required review of this commit is under way or due
`restart` | | [cancel](#cancel-a-round) with `undo`
`ask` | `reviewer`, `again: true` when it has answered this commit | [ask](#ask-one-reviewer)
`without` | `reviewer` | [without](#go-on-without-a-reviewer)
`with` | `reviewer`, takes `without` back | [without](#go-on-without-a-reviewer)
`dismiss`, `resolve`, `decline` | on each finding of the page of one pull request | [dismiss](#dismiss-findings)
`fix` | `runner`, or `unavailable`, `command` and `prompt` | [fix](#start-a-fix)
`release` | `receipt`, for a claim that ran out | [release](#give-up-a-claim)
`refresh` | | [refresh](#read-it-again)

A closed pull request has none. An action with `unavailable` cannot be done from here. That is one sentence for
a person, and `command` is what to run instead, if there is something. `merge`
is there in one of these forms whenever the turn is `ready_to_merge`, and with
`unavailable` when it is `round_cancelled`:

```json
[
  {"id": "merge", "method": "squash", "still_running": ["coderabbit"],
   "went_without": [{"reviewer": "greptile", "why": "out of credits"}]},
  {"id": "merge", "unavailable": "It is part of a stack, which is merged as a whole.",
   "command": "gh stack merge 4 --squash"}
]
```

`still_running` are optional reviewers that were asked and have not answered.
The command for a stack is left out while another layer of it is not ready, and the
sentence names that one.

## `GET /api/pr/{owner}/{name}/{pr}`

Everything of the row above, and:

```json
{
  "now": "2026-12-23T00:04:00Z",
  "revision": 41872,
  "pull": {"key": "example/app#1858", "…": "the row of /api/dashboard"},
  "body": {"labels": ["bug"], "stack": "", "merge": {"state": "ready"}, "auto_merge": "squash on the next pass"},
  "summary": {"before": "…", "after": "…", "points": ["…"], "by": "GPT-6.2 Luna"},
  "findings": [
    {"id": "thread:PRRT_kwDOA1", "reviewer": "codex", "title": "Retry forever when the adapter is gone",
     "severity": "major", "path": "app/reconnect.go", "line": 214,
     "url": "https://github.com/example/app/pull/1858#discussion_r100", "earlier": false,
     "at": "2026-12-22T23:42:19Z", "text": "The loop has no upper bound …", "thread": true,
     "also": [{"id": "thread:PRRT_kwDOA2", "reviewer": "coderabbit", "title": "Unbounded retry", "url": "https://github.com/…#discussion_r101"}],
     "actions": [{"id": "dismiss"}, {"id": "resolve"}, {"id": "decline"}]}
  ],
  "dismissed": [{"id": "body-1", "commit": "77aa…", "reason": "covered by a test"}],
  "checks": [{"name": "build", "app": "github-actions", "state": "pass", "url": "https://github.com/…/runs/9"}],
  "rounds": [
    {"commit": "91b7d1e4…", "current": true, "number": 2, "started": "2026-12-22T23:40:02Z",
     "reviews": [{"reviewer": "codex", "asked": "2026-12-22T23:40:09Z", "started": "2026-12-22T23:40:15Z",
                  "answered": "2026-12-22T23:42:19Z", "state": "findings", "findings": 3,
                  "url": "https://github.com/…#pullrequestreview-8"}]},
    {"commit": "77aa…", "number": 1, "started": "2026-12-22T21:02:44Z", "reviews": []}
  ],
  "rounds_limit": 10,
  "rules": [
    {"id": "reviewers", "scope": {}, "gives": ["Codex is required", "CodeRabbit is optional", "12 hours to answer"]},
    {"id": "reviewers-example-app", "scope": {"repo": "example/app"},
     "gives": ["CodeRabbit is required", "3 hours to answer, then crq goes on without it"]}
  ],
  "fixes": [
    {"receipt": 402, "runner": "codex", "model": "gpt-6.2-sol", "effort": "high", "machine": "studio",
     "head": "77aa…", "started": "2026-12-22T21:20:00Z", "ended": "2026-12-22T21:26:10Z",
     "result": "pushed", "text": "Pushed a commit for 3 findings.", "commit": "91b7d1e4…", "log": true}
  ],
  "log": [
    {"seq": 41702, "at": "2026-12-22T23:52:00Z", "kind": "claimed", "text": "Claude on studio started a fix", "who": "Claude"}
  ]
}
```

- `severity` is `critical`, `major`, `potential`, `minor`, or left out.
- Findings two reviewers made about the same place are one, with `also`.
  `earlier` says that it was filed on a commit before the current one.
- `text` is what the bot wrote, as Markdown it does not control. It is left out
  when that text is about more than this finding.
- `thread` says that it is a review thread on GitHub. Only those can be resolved
  or declined. A finding from a local review has no `url`.
- `rounds` is newest first. `state` is as for a reviewer. One that was cancelled has
  `cancelled`, the time.
- `rules` is in the order they apply. A later one wins. One that ends by itself
  has `expires`.
- `fixes` are the fixes that crq's own fixer began here, newest first, at most 20
  and the one that runs. `result` is `running`, `pushed`, `nothing`, `failed`, `asked`
  (a T3 session has a question) or `interrupted`, and `text` says it in a sentence.
  `head` is the commit it began with, and `thread` is there for a T3 session. `log`
  says that there is [a log](#get-apilogreceipt), and is left out if there is none
  or the machine keeps it to itself. `pull.agent` has it too.
- A closed pull request has `closed` and perhaps `merged`, and no `turn`.
- `log` is the newest 50 entries of [the activity](#get-apiactivitylimit50beforeseqkeyrepo),
  without `key` and `title`. `/api/activity?key=…` has the rest.

`pr-fixes.json` has the whole answer for one with several fixes.

## `GET /api/log/{receipt}`

```json
{"receipt": 402, "text": "2026-12-23 UTC\n21:20:00 Fixing example/app#1858 at 91b7d1e4c0 with gpt-6.2-sol, high. This is try 1 of 5.\n…", "bytes": 48211, "truncated": false, "live": true}
```

- What one fix did. crq's own lines begin with the time on that machine, or say from
  which day on they are. What others wrote is indented. It is untrusted text, and can hold
  source. So it needs the header `X-CRQ-Dashboard: 1`, as `/api/discover` does.
- `live` says that it still grows. Read it again every few seconds until it is `false`.
- A log keeps its beginning and its end. `truncated` says that the middle is missing.
- 404 `unknown` when there is none: it is older than 14 days, or not among the last
  100, or the machine keeps its logs to itself.

## `GET /api/settings`

```json
{
  "now": "2026-12-23T00:04:00Z",
  "revision": 41020,
  "everywhere": {
    "reviewers": {"codex": {"mode": "required"}, "coderabbit": {"mode": "optional"}},
    "deadline": "12h0m0s",
    "options": {"autofix": false, "merge": "", "keep_requests": false, "commands": true,
                "auto_report": false, "auto_cleanup": false}
  },
  "repositories": [
    {
      "repo": "example/app",
      "open": 9,
      "waiting": 3,
      "own": {
        "reviewers": {"coderabbit": {"mode": "required"}, "greptile": {"mode": "required"}},
        "only": false,
        "deadline": "3h0m0s",
        "on_timeout": "skip",
        "options": {"merge": "squash"}
      },
      "result": {
        "reviewers": [
          {"name": "codex", "title": "Codex", "mode": "required", "rule": "reviewers"},
          {"name": "coderabbit", "title": "CodeRabbit", "mode": "required", "rule": "reviewers-example-app"}
        ],
        "deadline": "3h0m0s",
        "on_timeout": "skip",
        "options": {"autofix": false, "merge": "squash", "keep_requests": false, "commands": true,
                    "auto_report": false, "auto_cleanup": false, "fix_model": "", "fix_effort": "",
                    "fix_attempts": 5, "fix_from": "minor"}
      },
      "other_rules": ["docs-only"],
      "read": {"at": "2026-12-23T00:01:07Z", "archived": false},
      "suggestions": ["codzee"],
      "fixer": {"models": ["gpt-6.2-sol", "gpt-6.2-luna"], "model": "gpt-6.2-luna", "effort": "medium"}
    }
  ],
  "owners": [{"repo": "example/*", "own": {"options": {}}, "repositories": 34,
              "fixer": {"models": ["gpt-6.2-sol"], "model": "gpt-6.2-sol"}}],
  "removed": [{"repo": "example/old", "reason": "archived"}],
  "filters": {"skip_authors": ["dependabot[bot]"], "skip_labels": [], "skip_marker": "<!-- crq:skip-autoreview -->"},
  "rules": [
    {"rule": {"id": "docs-only", "scope": {"repo": "example/app", "label": "docs"},
              "reviewers": {"coderabbit": {"mode": "off"}}}, "open": 1}
  ],
  "reviewers": [
    {
      "name": "coderabbit",
      "title": "CodeRabbit",
      "login": "coderabbitai[bot]",
      "asked_by": "comment",
      "command": "@coderabbitai review",
      "slots": 1,
      "interval": "1m30s",
      "cleanup": "keep",
      "state": "limited",
      "until": "2026-12-23T00:19:00Z",
      "usual": {"median_seconds": 360, "slow_seconds": 720, "samples": 41},
      "required_in": 6,
      "optional_in": 24,
      "last_answer": {"at": "2026-12-22T23:31:00Z", "key": "example/site#44"},
      "accounts": [{"owner": "example", "out": false}],
      "about": {"pitch": "…", "cost": "Free for public repositories …", "suited_to": "…", "checked": "2026-12-01",
                "site": "https://coderabbit.ai", "docs": "https://docs.coderabbit.ai", "setup": ["Install the GitHub app …"]}
    }
  ]
}
```

- `own` holds only what was set for that place itself. `own.options` has the
  options it sets, and the others come from the owner, then from everywhere.
- `own.reviewers` changes the list for everywhere, reviewer by reviewer. With
  `only: true` it is the whole list instead.
- `result` is what applies now to a pull request that no narrower rule covers.
  `other_rules` names the rules in this repository that say anything else.
- `fixer` is what the fixer's file allows for this repository or owner: the `models` to
  choose from, and the `model` and `effort` it takes if nobody chooses. It is left out if
  no entry there covers it, or no fixer ever ran on that machine. A repository can have a
  more precise entry than its owner, and then other models fit it.
- `deadline` is how long a reviewer has, and `"0s"` is no limit. In `result` it is
  always there, 30 minutes if nobody set one.
- `waiting` counts pull requests that wait for a reviewer.
- `merge` is `""` (people merge), `merge`, `squash` or `rebase`.
- `fix_model` and `fix_effort` are what an automatic fix runs with, and `""` is the
  fixer's own choice. Offer only what `fixer.models` in
  [`/api/system`](#get-apisystem) lists, and up to `fixer.max_attempts` for
  `fix_attempts`. crq refuses the rest. `fix_from` is the least serious finding a
  fix starts for: `minor` (every one), `potential`, `major` or `critical`.
- `asked_by` is `comment`, `itself` (it cannot be asked), or `worker` (a local
  model through `crq review`).
- `required_in` and `optional_in` count repositories, `open` pull requests.
- A reviewer's `state` is as on the dashboard, or `unused`. `about` is there for
  the ones crq knows something about, and `checked` is when its prices were read.
- `rules` has every rule, with what it `gives` in words. `list: true` marks one that
  only holds what `own` already shows for its place.
- `estimate_cents` is there when somebody set a price for it.

## `GET /api/timeline?minutes=60&ahead=45`

```json
{
  "now": "2026-12-23T00:04:00Z",
  "from": "2026-12-22T23:04:00Z",
  "to": "2026-12-23T00:49:00Z",
  "reviewers": [
    {
      "name": "coderabbit",
      "title": "CodeRabbit",
      "slots": 1,
      "requests": [
        {"key": "example/site#44", "title": "Keep panes on reload", "commit": "77aa…",
         "start": "2026-12-22T23:25:00Z", "end": "2026-12-22T23:31:00Z", "state": "clean"},
        {"key": "example/tool#201", "title": "Probe HLS variants", "commit": "0c4f…",
         "start": "2026-12-23T00:02:00Z", "state": "running", "expected": "2026-12-23T00:08:00Z"}
      ],
      "blocked": [{"from": "2026-12-22T23:31:00Z", "to": "2026-12-23T00:02:00Z"}],
      "planned": [
        {"key": "example/app#1861", "title": "Support a second remote",
         "start": "2026-12-23T00:19:00Z", "end": "2026-12-23T00:25:00Z"}
      ]
    }
  ],
  "agents": [
    {"key": "example/app#1858", "title": "Reconnect after a dropped notification",
     "name": "Claude", "machine": "studio", "runner": "manual", "start": "2026-12-22T23:52:00Z"}
  ]
}
```

- `minutes` is 1 to 1440 and `ahead` 0 to 720. A span that began before `from`
  keeps its real start.
- `reviewers` has everyone some rule asks. A request has the `state` of a review in
  `rounds`, or `unanswered`: its time ran out, or the pull request moved on. It
  starts when it ends if nobody saw it begin. Of one that was asked again on the
  same commit only the last request is there.
- `blocked` is when crq could not ask it: its allowance, its pacing, or every
  slot taken. One that is not over yet ends when that is expected.
- `planned` is in the order they are asked. It assumes that everything takes the
  median. One without `end` is for a reviewer that has none, and one without
  `start` waits for something nobody can predict.
- `agents` has the latest claim of each pull request. One without `end` still
  goes on.

## `GET /api/activity?limit=50&before=SEQ&key=…&repo=…`

```json
{
  "items": [
    {"seq": 41870, "at": "2026-12-23T00:03:11Z", "kind": "asked", "key": "example/queue#127",
     "title": "Read a new pull request at once", "who": "codex", "text": "Asked Codex"},
    {"seq": 41866, "at": "2026-12-23T00:01:59Z", "kind": "answered", "level": "ok",
     "key": "example/queue#135", "title": "Manage the queue from another machine",
     "who": "codex", "text": "Codex found nothing"}
  ],
  "next": 41790
}
```

- Newest first. Pass `next` as `before` for the page after it. Without `next`
  there is no more. crq keeps the last 5000, some days for most queues.
- `limit` is 1 to 200. What happened at once stays on one page, so a page can have a
  few more.
- `settings` has `repo` instead of `key` when it is about one place: a repository,
  `owner/*` or `*`. `repo=…` finds both kinds.
- `title` is left out for a pull request that was merged long ago.
- `who` is a reviewer, an agent or a GitHub name, and left out if nobody knows.
- `kind`: `opened`, `pushed`, `asked`, `ask_failed`, `answered`, `limited`,
  `account_out`, `account_back`, `claimed`, `fixed`, `claim_ended`, `paused`,
  `resumed`, `prioritized`, `cancelled`, `restarted`, `dismissed`, `thread_resolved`,
  `merged`, `merge_failed`, `closed`,
  `settings`.
- `level` is `ok`, `warn` or `bad`, and left out when it is neither good nor bad.

## `GET /api/system`

```json
{
  "now": "2026-12-23T00:04:00Z",
  "version": "3.0.0",
  "host": "studio",
  "started": "2026-12-22T20:04:00Z",
  "checks": [
    {"id": "github_login", "label": "GitHub", "state": "ok", "detail": "signed in as alex"},
    {"id": "github_reads", "label": "Reading pull requests", "state": "ok", "detail": "up to date"},
    {"id": "fixer", "label": "Fixer", "state": "warn", "detail": "no fixer runs on this machine",
     "fix": ["crq fixer --fleet ~/.config/crq/fixer-fleet.json"]}
  ],
  "github": {
    "allowances": [{"name": "core", "limit": 5000, "remaining": 3871, "resets": "2026-12-23T00:41:00Z"}],
    "paused_until": "2026-12-23T00:20:00Z",
    "requests": {"window": "1h0m0s", "total": 902,
                 "by_caller": [{"name": "crq@studio", "count": 791}],
                 "by_endpoint": [{"name": "/graphql", "count": 651}]},
    "reads": {"next_sweep": "2026-12-23T00:06:00Z", "waiting": 2,
              "failed": [{"key": "example/site#44", "reason": "read timed out"}],
              "unlisted": [{"repo": "example/gone", "reason": "missing or inaccessible"}]}
  },
  "journal": {"path": "/home/me/.local/state/crq/journal", "bytes": 6487190, "limit_bytes": 8388608, "revision": 41872},
  "machines": [
    {"name": "studio", "roles": ["serve", "agents"], "here": true, "seen": "2026-12-23T00:04:00Z", "version": "3.0.0"},
    {"name": "laptop", "roles": ["commands"], "here": false, "seen": "2026-12-22T23:55:00Z"}
  ],
  "tools": [
    {"name": "gh", "purpose": "signs crq in to GitHub", "required": true, "found": true, "path": "/usr/bin/gh", "version": "2.94.0"}
  ],
  "fixer": {
    "running": true, "machine": "studio", "since": "2026-12-22T20:04:10Z",
    "repositories": ["example/app", "example/site"],
    "models": [{"name": "gpt-6.2-sol", "title": "GPT-6.2 Sol", "provider": "codex", "efforts": ["low", "medium", "high"]}],
    "max_attempts": 10,
    "problems": [{"repo": "example/site", "text": "Automatic fixes are on, but no entry in /home/me/.config/crq/fixer-fleet.json covers it. Add one there for example/site, or for *."}]
  },
  "sessions": [
    {"key": "example/app#104", "title": "Retry a dropped connection", "receipt": 402, "machine": "studio", "runner": "t3",
     "phase": "running", "since": "2026-12-22T23:33:00Z", "seen": "2026-12-23T00:03:10Z", "thread": "0d1c…"}
  ]
}
```

- `checks[].state` is `ok`, `warn` or `bad`. `fix` has commands for a terminal. The
  answer never waits for GitHub: right after a start the sign-in is `warn` with "not
  checked yet", and so is the reading until every open pull request was read once.
- `github.requests` counts what drew on the allowance, at most ten of each kind.
  `failed` are pull requests that could not be read, and `unlisted` repositories.
  crq tries both again by itself.
- The journal starts over from a snapshot at `limit_bytes`.
- `machines` has every machine crq was used on lately. `roles` are `serve`, `fixer`,
  `agents` (they claimed something from there) and `commands`. `seen` is from the last
  hour of requests, and up to a week back for agents.
- `tools` only has what the service itself runs. It cannot see anybody's PATH, so
  the rest is in `crq doctor`.
- `fixer.repositories` are the ones that may be fixed unattended. `models` and
  `max_attempts` come from the fixer's own file on that machine, also while it does
  not run. If none ever ran there, `models` is empty and `max_attempts` is left out.
  A model fits the repositories that this file fixes with the same `provider`.
- `fixer.problems` is what does not fit together in a repository, for a person.
- `sessions` are the claims of crq's own fixer that are not settled. `log` is as in
  `fixes`.

## `GET /api/discover?owner=NAME`

Repositories on GitHub that crq could review, for adding one.

```json
{"owners": ["example"],
 "repositories": [{"repo": "example/new", "private": false, "archived": false, "fork": false,
                   "open": 2, "pushed": "2026-12-22T18:00:00Z", "language": "Go", "state": "new"}],
 "truncated": false}
```

- `state` is `new`, `reviewed` or `removed`.
- `owners` has everyone whose repositories are reviewed. Without `owner` it lists the
  first of them.
- `open` counts issues and pull requests together, because GitHub does.
- It is the only read that needs the header `X-CRQ-Dashboard: 1`, because it spends
  GitHub's allowance and another site must not be able to ask for it.
- crq keeps a list for ten minutes. `fresh=1` asks GitHub again, at most every half
  minute. If that takes more than ten seconds the answer is 503, and the list is
  there for the next try. After a failure crq waits half a minute as well.
- `truncated` says that there are more than the thousand it lists.

## `GET /api/events`

A stream of server-sent events. One comes when it is opened, and one after every
change:

```text
event: change
data: {"revision": 41873, "settings_revision": 41020}
```

It says that something changed and not what. Read the page's own route again,
at most once a second. When it reconnects, compare `revision`. Close it while the
page is hidden, because a browser allows only six connections without HTTP/2. Some
answers also change with the clock alone, so read again when the time in a `next` has
come. What only the machine knows makes no event, such as whether a fixer runs or what
was asked of GitHub. Read those pages again every minute as well.

## Writes

Every write is sent to `/api/dashboard/…` with

```text
Origin: <the scheme and host of this page, which a browser adds itself>
Content-Type: application/json
X-CRQ-Dashboard: 1
```

All three are required, and the host has to be one this server is known by.
There is no token. The rest of the path is a route of the
[commands](v3.md), so a page and a command do the same thing.

A write about one pull request takes `repo`, `pr` and `head`. With `head`, it is
refused when there is a newer commit than the one on the screen.

### Pause and resume

```http
POST /api/dashboard/hold
{"repo": "example/site", "pr": 44, "head": "77aa…", "reason": "waiting for the design"}
{"repo": "example/site", "pr": 44, "release": true}

200 {"accepted": true}
```

### Move to the front

```http
POST /api/dashboard/prioritize
{"repo": "example/site", "pr": 44, "head": "77aa…"}

200 {"accepted": true}
```

### Cancel a round

```http
POST /api/dashboard/cancel
{"repo": "example/site", "pr": 44, "head": "77aa…"}
{"repo": "example/site", "pr": 44, "head": "77aa…", "undo": true}

200 {"accepted": true}
```

It is for this one commit. Nobody else is asked about it, nobody is waited for, and
the slots it held are free at once. A push starts a new round by itself. It approves
nothing, so the pull request is not ready before `undo`, the action `restart`, or a
push. A request that was sent stays `asked` and is not sent again. If its answer
comes, it counts, also what it found. After `restart` everybody who still owes an
answer has the whole time for it again.

### Ask one reviewer

```http
POST /api/dashboard/ask
{"repo": "example/site", "pr": 44, "head": "77aa…", "reviewer": "codex"}

200 {"accepted": true}
```

It is asked when its turn comes, usually within seconds. With `again`, what it
said about this commit so far no longer counts, and a request it left unanswered
is given up. The other reviewers' answers stay, and nobody else is asked because
of it. That is offered for one that has answered, missed its limit or was
skipped, and for one that was asked more than 15 minutes ago and has not answered.
If it answers the old request before its turn comes, that counts and it is not
asked again.

### Go on without a reviewer

```http
POST /api/dashboard/without
{"repo": "example/site", "pr": 44, "head": "77aa…", "reviewer": "coderabbit"}
{"repo": "example/site", "pr": 44, "head": "77aa…", "reviewer": "coderabbit", "undo": true}

200 {"accepted": true, "rule": "without-example-site-44"}
```

This is a rule for this one pull request. It also applies to its later commits.
The last required reviewer cannot be left out this way. `with` in the actions
stands for `undo`.

### Dismiss findings

```http
POST /api/dashboard/dismiss
{"repo": "example/site", "pr": 44, "head": "77aa…", "findings": ["body-1"], "reason": "covered by a test"}

POST /api/dashboard/threads
{"repo": "example/site", "pr": 44, "head": "77aa…", "threads": ["thread:PRRT_kwDOA1"], "do": "resolve"}
{"repo": "example/site", "pr": 44, "head": "77aa…", "threads": ["thread:PRRT_kwDOA1"], "do": "decline", "reason": "…", "keep_open": false}

200 {"accepted": true}
```

Both take the IDs of findings, also those in `also`. `dismiss` only tells crq,
and is for a finding that is not a review thread. `threads` is for the others. It
writes on GitHub, and `decline` posts the reason there. A thread that has that very
reply from you already does not get it again, so it is safe to repeat a `decline`
whose answer was lost.

### Merge

```http
POST /api/dashboard/merge
{"pulls": [{"repo": "example/site", "pr": 44, "head": "77aa…"}], "method": "squash"}

200 {"results": [{"key": "example/site#44", "result": "merged", "text": "Merged with squash."}]}
```

They are merged one after the other. Each needs the `head` that was on the
screen, is read from GitHub and checked again first, and a refusal does not stop
the next one. Without `method` each repository's
own is used, and one that has none is refused. If GitHub is still working out
whether the next one can be merged, crq waits for that a few seconds, so the
answer for several can take a while. `result` is `merged`, `accepted`
(GitHub is merging it), `refused`, or `unknown` (sent, but no answer came. crq
finds out and does not send it again).

### Start a fix

```http
POST /api/dashboard/fix
{"repo": "example/site", "pr": 44, "head": "77aa…"}

200 {"accepted": true, "receipt": 412}
409 {"error": "No fixer runs on studio, so an agent has to do it.", "code": "no_runner",
     "command": "crq next example/site 44", "prompt": "Take over https://github.com/example/site/pull/44. …"}
```

Nothing can start one from here yet, so the action always has `unavailable`. When
a fixer runs and may fix that pull request, the sentence says that it will take it
by itself, and there is no `command`.

### Give up a claim

```http
POST /api/dashboard/release
{"repo": "example/site", "pr": 44, "receipt": 398, "reason": "that session is gone"}

200 {"accepted": true}
```

Only for a claim that ran out. What the agent left in its checkout stays there.
For an unattended fix the action has `unavailable` and the `command` for the
machine it ran on, because only that one can tell whether it has stopped.

### Read it again

```http
POST /api/dashboard/refresh?repo=example/site&pr=44
{}

200 {"…": "the decision, as from crq why"}
```

### Settings

A page saves a list of changes. They are recorded together or not at all. What
the fixer's file allows is checked by what the whole list leads to, for every place: a
wider change is refused if a repository or an owner with fixes on would no longer fit.
The sentence names that place and what does not fit there: the model and the effort, or
the tries. What did not fit before stops nothing else.

```http
POST /api/dashboard/settings?revision=41020
{"changes": [
  {"repo": {"repo": "*", "auto_report": true}},
  {"repo": {"repo": "example/site", "merge": "squash"}},
  {"repo": {"repo": "example/site", "inherit": ["autofix"]}},
  {"repo": {"repo": "example/old", "removed": true, "reason": "archived"}},
  {"reviewers": {"repo": "*", "reviewers": {"codex": {"mode": "required"}}, "deadline": "12h0m0s"}},
  {"reviewers": {"repo": "example/site", "reviewers": {"greptile": {"mode": "off"}}, "only": false}},
  {"reviewers": {"repo": "example/panel"}},
  {"rule": {"id": "docs-only", "scope": {"label": "docs"}, "reviewers": {"coderabbit": {"mode": "off"}}}},
  {"remove_rule": "old-rule"},
  {"reviewer": {"name": "coderabbit", "slots": 2}},
  {"filters": {"skip_authors": ["dependabot[bot]"], "skip_labels": [], "skip_marker": "<!-- skip -->"}},
  {"account": {"reviewer": "greptile", "owner": "example", "out": true, "reason": "no credits"}}
]}

200 {"accepted": true, "revision": 41901}
```

- `revision` is the one from `GET /api/settings`. If settings changed since, the
  answer is 409 with the code `changed`, and nothing is recorded. Every write to
  settings takes it, also the ones of the commands. Without it nothing is
  compared. The answer has the revision this change led to.
- In `repo`, `*` is everywhere, `owner/*` covers every repository of an owner,
  and a name that is not known yet adds that repository. Only the options that
  are named change. One that was removed comes back with what was held back for it,
  and without what made crq act.
- `inherit` gives up a place's own value of these options, and cannot be mixed with
  options. `["same"]` stands for all that say the same as the wider value. With
  `*` every repository and owner gives up its own.
- `reviewers` replaces everything `own` says about reviewers and the deadline of
  that place, so send all of it. Without a `deadline` it comes from the wider
  rules, and with nothing at all the place has no own list any more. The list is
  the whole one unless `only` is `false`. A `deadline` without `on_timeout` stops
  the pull request when it passes.
- `rule` replaces the rule with that ID as a whole.
- `reviewer` changes only the fields it names. `"slots": 0` is no limit.
- One item of the list has exactly one key.

### What a change would do

```http
POST /api/dashboard/settings/preview?revision=41020
{"changes": ["…"]}

200 {
  "repositories": ["example/site"],
  "pulls": 4,
  "asked": [{"reviewer": "greptile", "title": "Greptile", "pulls": 4}],
  "stop_waiting": 2,
  "start_waiting": 0,
  "deadlines": 0,
  "text": "1 repository changes. Greptile will be asked about 4 open pull requests. 2 pull requests stop waiting for a reviewer."
}
```

It records nothing. A change that makes no sense is refused here with the same
sentence. `asked` counts pull requests that reviewer would newly be asked about,
as soon as its turn comes, and `deadlines` those where a reviewer that is still
waited for gets more or less time. A new `skip_marker` cannot be tried, because crq does
not keep the text it would have to be in.

## Errors

Status | `code` | What to do
--- | --- | ---
400 | | The request or the change makes no sense. Show the sentence.
403 | `not_allowed` | The headers above are missing, or the host is not known.
404 | `unknown` | crq does not know that pull request or repository.
409 | `changed` | Settings changed meanwhile. Read them again.
409 | `moved` | There is a newer commit. Read the pull request again.
409 | `sending` | A request is on its way right now. Try again in a moment.
409 | `not_now` | The action is no longer possible. The sentence says why.
409 | `no_runner` | See [Start a fix](#start-a-fix).
503 | `github` | GitHub did not answer. Nothing was done, unless the sentence says otherwise.
503 | `partly` | Some of it was done, and the sentence says what is left. Read the pull request again.
