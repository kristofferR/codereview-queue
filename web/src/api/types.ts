// The answers of docs/v3-dashboard-api.md. A field that crq does not know is
// left out, so everything that can be missing is optional here. New codes may
// come, so codes are open: `Known<...>` completes them without closing them.
type Known<T extends string> = T | (string & {});

export type Turn = "you" | "nobody" | "agent" | "reviewer" | "github" | "parked";
export type Problem = Known<"findings" | "conflict" | "check_failed" | "behind">;
export type ReviewState = Known<
  | "clean"
  | "findings"
  | "running"
  | "asked"
  | "limited"
  | "queued"
  | "late"
  | "silent"
  | "unavailable"
  | "out"
  | "budget"
  | "refused"
  | "skipped"
  | "answered_before"
  | "summary_only"
  | "idle"
  | "awaited"
>;

export type Skipped = { reviewer: string; why: string };
export type MergeMethod = "squash" | "merge" | "rebase";
export type ActionId =
  | "merge"
  | "pause"
  | "resume"
  | "prioritize"
  | "ask"
  | "without"
  | "with"
  | "fix"
  | "release"
  | "cancel"
  | "restart"
  | "refresh"
  | "dismiss"
  | "resolve"
  | "decline";

export type Action = {
  id: Known<ActionId>;
  reviewer?: string;
  again?: boolean;
  method?: MergeMethod;
  still_running?: string[];
  went_without?: Skipped[];
  runner?: string;
  receipt?: number;
  unavailable?: string;
  command?: string;
  prompt?: string;
};

export type Reviewer = {
  name: string;
  title: string;
  mode: "required" | "optional";
  state: ReviewState;
  since?: string;
  asks_at?: string;
  expected?: string;
  overdue?: boolean;
  deadline?: string;
  late_action?: "skip" | "halt";
  findings: number;
  url?: string;
};

export type Agent = {
  name?: string;
  machine?: string;
  runner: Known<"manual" | "t3" | "codex">;
  receipt: number;
  phase: string;
  since: string;
  seen?: string;
  until?: string;
  thread?: string;
  /** `/api/log/{receipt}` has what it does. */
  log?: boolean;
};

export type Pull = {
  key: string;
  repo: string;
  pr: number;
  title: string;
  author: string;
  url: string;
  branch: string;
  base: string;
  head: string;
  size?: { additions: number; deletions: number; files: number };
  opened?: string;
  closed?: boolean;
  merged?: boolean;
  /** Left out for a closed one. */
  turn?: Turn;
  reason_code?: string;
  reason?: string;
  since?: string;
  next?: { who: string; what: string; at?: string };
  waits_for?: string;
  priority?: boolean;
  reading?: boolean;
  hold?: { reason?: string; since?: string };
  /** When a person cancelled the round of this commit. */
  cancelled?: string;
  findings: number;
  problems: Problem[];
  agent?: Agent;
  reviewers: Reviewer[];
  actions?: Action[];
};

export type Usual = { median_seconds: number; slow_seconds?: number; samples: number };
export type Outage = {
  owner: string;
  since?: string;
  reason?: string;
  evidence?: string;
  by_hand?: boolean;
};
export type LaneState = Known<"ready" | "busy" | "limited" | "out" | "unused">;

export type ReviewerNow = {
  name: string;
  title: string;
  state: LaneState;
  until?: string;
  usual?: Usual;
  slots: number;
  busy: number;
  waiting: number;
  accounts_out: Outage[];
};

export type Notice = {
  code: string;
  level: "bad" | "warn";
  text: string;
  until?: string;
  repo?: string;
  key?: string;
  reviewer?: string;
};

export type Dashboard = {
  now: string;
  revision: number;
  settings_revision: number;
  host: string;
  counts: Record<"open" | Turn, number>;
  pulls: Pull[];
  reviewers: ReviewerNow[];
  agents: (Agent & { key: string; title: string })[];
  notices: Notice[];
};

export type Finding = {
  id: string;
  reviewer: string;
  title: string;
  severity?: Known<"critical" | "major" | "potential" | "minor">;
  path?: string;
  line?: number;
  url?: string;
  earlier?: boolean;
  at?: string;
  text?: string;
  /** crq can close it on GitHub. */
  thread?: boolean;
  also?: { id: string; reviewer: string; title: string; url?: string; thread?: boolean }[];
  actions?: Action[];
};

export type LogItem = {
  seq: number;
  at: string;
  kind: string;
  level?: "ok" | "warn" | "bad";
  key?: string;
  repo?: string;
  title?: string;
  who?: string;
  text: string;
  url?: string;
};

export type Review = {
  reviewer: string;
  asked?: string;
  started?: string;
  answered?: string;
  state: ReviewState;
  findings?: number;
  url?: string;
};

export type PullPage = {
  now: string;
  revision: number;
  pull: Pull;
  body: {
    labels: string[];
    stack?: string;
    merge?: { state: string; reason?: string };
    auto_merge?: string;
  };
  summary?: { before?: string; after?: string; points?: string[]; by?: string };
  findings: Finding[];
  dismissed: { id: string; title?: string; commit?: string; reason?: string }[];
  checks: { name: string; app?: string; state: string; url?: string }[];
  rounds: {
    commit: string;
    number: number;
    current?: boolean;
    started?: string;
    cancelled?: string;
    reviews: Review[];
  }[];
  rounds_limit?: number;
  rules: { id: string; scope: Scope; gives: string[]; expires?: string }[];
  log?: LogItem[];
  /** What a fixer did here, newest first. */
  fixes?: Fix[];
};

export type Fix = {
  receipt: number;
  runner: string;
  model?: string;
  effort?: string;
  machine?: string;
  started: string;
  ended?: string;
  result: Known<"running" | "pushed" | "nothing" | "failed" | "asked" | "interrupted">;
  text?: string;
  commit?: string;
  log?: boolean;
  thread?: string;
};

export type FixLog = {
  receipt: number;
  text: string;
  bytes: number;
  truncated?: boolean;
  /** It is still being written. */
  live?: boolean;
};

export type Mode = "required" | "optional" | "off";
export type Selection = {
  mode: Mode;
  stage?: number;
  must_answer?: boolean;
  once?: boolean;
  if_out?: "block";
};
export type Selections = Record<string, Selection>;

export type Scope = {
  repo?: string;
  prs?: number[];
  stack?: string;
  label?: string;
  branch?: string;
  author?: string;
};

export type Options = {
  autofix: boolean;
  merge: "" | MergeMethod;
  keep_requests: boolean;
  commands: boolean;
  auto_report: boolean;
  auto_cleanup: boolean;
  /** How a fixer works here. Empty is what its own file says. */
  fix_model: string;
  fix_effort: string;
  fix_attempts: number;
  /** The least serious finding it starts for. */
  fix_from: "minor" | "potential" | "major" | "critical";
};
export type OptionName = keyof Options;

export type ReviewerList = {
  reviewers?: Selections;
  only?: boolean;
  deadline?: string;
  on_timeout?: "skip" | "halt";
};

export type Rule = ReviewerList & {
  id: string;
  scope: Scope;
  expires?: string;
  deadline_for?: string;
  budget_cents?: number;
  max_review_rounds?: number;
  one_pass?: boolean;
};

export type RepoRow = {
  repo: string;
  open: number;
  waiting: number;
  own: ReviewerList & { options?: Partial<Options> };
  result: {
    reviewers: { name: string; title: string; mode: Mode; rule?: string }[];
    deadline?: string;
    on_timeout?: "skip" | "halt";
    options: Options;
  };
  other_rules: string[];
  /** What the fixer's file allows here, and takes when nothing is chosen. */
  fixer?: { models: string[]; model?: string; effort?: string };
  read?: { at?: string; archived?: boolean; error?: string };
  suggestions?: string[];
};

export type ReviewerSettings = {
  name: string;
  title: string;
  login?: string;
  asked_by: "comment" | "itself" | "worker";
  command?: string;
  slots?: number;
  interval?: string;
  lease?: string;
  self_start?: string;
  cleanup?: "keep" | "minimize" | "delete";
  model?: string;
  effort?: string;
  estimate_cents?: number;
  state: LaneState;
  until?: string;
  usual?: Usual;
  required_in: number;
  optional_in: number;
  last_answer?: { at: string; key: string };
  accounts: (Outage & { out: boolean })[];
  about?: {
    pitch?: string;
    cost?: string;
    suited_to?: string;
    checked?: string;
    site?: string;
    docs?: string;
    setup?: string[];
  };
};

export type Filters = { skip_authors: string[]; skip_labels: string[]; skip_marker?: string };

export type Settings = {
  now: string;
  revision: number;
  everywhere: ReviewerList & { options: Partial<Options> };
  repositories: RepoRow[];
  owners: {
    repo: string;
    own: { options?: Partial<Options> };
    repositories: number;
    fixer?: RepoRow["fixer"];
  }[];
  removed: { repo: string; reason?: string }[];
  filters: Filters;
  /** `list` is one that only holds the reviewers and the time of a place. */
  rules: { rule: Rule; gives: string[]; open: number; list?: boolean }[];
  reviewers: ReviewerSettings[];
};

/** One entry of a settings write. The list is recorded together or not at all. */
export type Change =
  | {
      repo: Partial<Options> & {
        repo: string;
        removed?: boolean;
        reason?: string;
        inherit?: OptionName[];
      };
    }
  | { reviewers: ReviewerList & { repo: string } }
  | { rule: Rule }
  | { remove_rule: string }
  | {
      reviewer: { name: string } & Partial<
        Pick<
          ReviewerSettings,
          "slots" | "interval" | "lease" | "self_start" | "cleanup" | "command" | "model" | "effort"
        >
      > & { cents?: number };
    }
  | { filters: Filters }
  | { account: { reviewer: string; owner?: string; out: boolean; reason?: string } };

export type Preview = {
  repositories: string[];
  pulls: number;
  asked: { reviewer: string; title: string; pulls: number }[];
  stop_waiting: number;
  start_waiting: number;
  /** Pull requests where somebody gets more or less time. */
  deadlines?: number;
  text: string;
};

type Bar = { key: string; title: string };
export type Timeline = {
  now: string;
  from: string;
  to: string;
  reviewers: {
    name: string;
    title: string;
    slots: number;
    requests: (Bar & {
      commit: string;
      start: string;
      end?: string;
      expected?: string;
      state: ReviewState;
    })[];
    blocked: { from: string; to: string }[];
    planned: (Bar & { start?: string; end?: string })[];
  }[];
  agents: (Bar & {
    name?: string;
    machine?: string;
    runner: string;
    start: string;
    end?: string;
  })[];
};

export type Activity = { items: LogItem[]; next?: number };

export type System = {
  now: string;
  version: string;
  host: string;
  started: string;
  checks: {
    id: string;
    label: string;
    state: "ok" | "warn" | "bad";
    detail?: string;
    fix?: string[];
  }[];
  github: {
    allowances: { name: string; limit: number; remaining: number; resets?: string }[];
    paused_until?: string;
    requests?: {
      window: string;
      total: number;
      by_caller: { name: string; count: number }[];
      by_endpoint: { name: string; count: number }[];
    };
    reads?: { next_sweep?: string; waiting: number; failed: { key: string; reason: string }[] };
  };
  journal: { path: string; bytes: number; revision: number; limit_bytes?: number };
  machines: { name: string; roles: string[]; here: boolean; seen?: string; version?: string }[];
  tools: {
    name: string;
    purpose: string;
    required: boolean;
    found: boolean;
    path?: string;
    version?: string;
    fix?: string[];
  }[];
  fixer: {
    running: boolean;
    machine?: string;
    since?: string;
    repositories: string[];
    /** The ones that the owner of that machine lets a page choose from. */
    models?: { name: string; title?: string; efforts?: string[] }[];
    /** The most tries that the owner of that machine allows. */
    max_attempts?: number;
    problems?: { repo?: string; text: string }[];
  };
  sessions: {
    key: string;
    receipt: number;
    machine?: string;
    runner: string;
    phase: string;
    since: string;
    thread?: string;
    log?: boolean;
  }[];
};

export type Discovered = {
  repositories: {
    repo: string;
    private: boolean;
    archived: boolean;
    fork: boolean;
    open?: number;
    pushed?: string;
    language?: string;
    state: "new" | "reviewed" | "removed";
  }[];
  truncated: boolean;
};

export type MergeResult = {
  key: string;
  result: Known<"merged" | "accepted" | "refused" | "unknown">;
  text: string;
};
