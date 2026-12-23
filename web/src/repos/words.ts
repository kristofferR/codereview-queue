import type { Mode, OptionName, Options, Rule, Selection } from "../api/types";
import { split } from "../ui/parts";
import { duration, many } from "../ui/time";

export const MODES: [Mode, string][] = [
  ["required", "has to answer"],
  ["optional", "is asked"],
  ["off", "off"],
];
export const modeWord = (s: Selection) =>
  s.mode === "off" ? "off" : `${s.mode}${s.once ? ", once per pull request" : ""}`;

export const MERGES: [Options["merge"], string, string][] = [
  ["", "You", "by you"],
  ["squash", "Squash", "by crq, as one commit"],
  ["merge", "Merge", "by crq, with a merge commit"],
  ["rebase", "Rebase", "by crq, rebased"],
];

type Toggle = {
  name: Exclude<OptionName, "merge">;
  short: string;
  title: string;
  hint: string;
  /** The option says what is not done. */
  inverted?: boolean;
};
export const TOGGLES: Toggle[] = [
  {
    name: "auto_report",
    short: "Report",
    title: "Status report",
    hint: "Keeps one comment with the state of each pull request.",
  },
  {
    name: "commands",
    short: "Commands",
    title: "Commands in comments",
    hint: "People with write access can write /crq stop and similar.",
  },
  {
    name: "autofix",
    short: "Fixes",
    title: "Automatic fixes",
    hint: "A fixer may start on a pull request by itself.",
  },
  {
    name: "keep_requests",
    short: "Tidy",
    title: "Tidy up",
    hint: "Deletes crq's own requests once they are answered.",
    inverted: true,
  },
  {
    name: "auto_cleanup",
    short: "Fold",
    title: "Fold finished comments",
    hint: "Moves what the bots have finished into the report. Needs the report.",
  },
];

export const DEADLINES = ["30m0s", "1h0m0s", "3h0m0s", "12h0m0s", "24h0m0s", "0s"];
export const LATE: [string, string][] = [
  ["", "stop, and say so"],
  ["skip", "go on without it"],
  ["halt", "wait for you"],
];

/** A rule in one sentence: which pull requests, and what is different there. */
export function ruleWords(rule: Rule, title: (name: string) => string) {
  const { scope } = rule;
  const which = [
    scope.prs &&
      `${scope.prs.length === 1 ? "pull request" : "pull requests"} ${scope.prs.map((n) => `#${n}`).join(", ")}`,
    scope.label && `label "${scope.label}"`,
    scope.branch && `branch ${scope.branch}`,
    scope.author && `by ${scope.author}`,
    scope.stack && `stack ${scope.stack}`,
  ].filter(Boolean);
  const gives = [
    ...Object.entries(rule.reviewers ?? {}).map(([name, s]) =>
      s.mode === "off"
        ? `without ${title(name)}`
        : `${title(name)} ${s.mode === "required" ? "has to answer" : "is asked"}${s.once ? " once" : ""}${s.stage ? `, in round ${s.stage + 1}` : ""}`,
    ),
    rule.only && "nobody else",
    rule.deadline !== undefined &&
      `${rule.deadline_for ? `${title(rule.deadline_for)} gets ` : ""}${duration(rule.deadline)} to answer`,
    rule.on_timeout &&
      `then ${rule.on_timeout === "skip" ? "goes on without it" : "waits for you"}`,
    rule.max_review_rounds !== undefined && `at most ${many(rule.max_review_rounds, "round")}`,
    rule.budget_cents !== undefined && `at most $${(rule.budget_cents / 100).toFixed(2)}`,
    rule.one_pass && "one pass only",
  ].filter(Boolean);
  return {
    where: `${scope.repo ? split(scope.repo).name : "Every repository"}${which.length ? `, ${which.join(", ")}` : ""}`,
    what: gives.join(", ") || "nothing yet",
  };
}
