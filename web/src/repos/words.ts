import type { Mode, OptionName, Options, Rule, Selection, Settings } from "../api/types";
import { split } from "../ui/parts";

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

type OnOff = { [K in OptionName]: Options[K] extends boolean ? K : never }[OptionName];
type Toggle = {
  name: OnOff;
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

/** Which pull requests a rule is for. */
export function ruleWhere({ scope }: Rule) {
  const which = [
    scope.prs &&
      `${scope.prs.length === 1 ? "pull request" : "pull requests"} ${scope.prs.map((n) => `#${n}`).join(", ")}`,
    scope.label && `label "${scope.label}"`,
    scope.branch && `branch ${scope.branch}`,
    scope.author && `by ${scope.author}`,
    scope.stack && `stack ${scope.stack}`,
  ].filter(Boolean);
  return [scope.repo ? split(scope.repo).name : "Every repository", ...which].join(", ");
}

/** The ones a person made for something else than the table shows. */
export const otherRules = (settings: Settings) => settings.rules.filter((r) => !r.list);
export const onlyRepo = ({ scope }: Rule) =>
  !scope.prs && !scope.label && !scope.branch && !scope.author && !scope.stack;

/** The rule for a whole repository that wins over what the table sets there. The last one does. */
export const ruleOver = (settings: Settings, at: string, says: (rule: Rule) => unknown) =>
  otherRules(settings).findLast(
    ({ rule }) =>
      rule.scope.repo === at &&
      onlyRepo(rule) &&
      !(rule.expires && rule.expires <= settings.now) &&
      says(rule),
  )?.rule;

/** What such a rule says about a reviewer. One that is the whole list says it about everybody. */
export function ruled(settings: Settings, at: string, name: string) {
  const rule = ruleOver(settings, at, (r) => r.reviewers?.[name] ?? r.only);
  const selection: Selection = rule?.reviewers?.[name] ?? { mode: "off" };
  return rule && { rule, selection };
}
