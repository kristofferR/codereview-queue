import type {
  Change,
  Mode,
  OptionName,
  Options,
  RepoRow,
  ReviewerList,
  Selection,
  Settings,
} from "../api/types";

/** Where a setting is made: "*" for everywhere, "owner/*", or one repository. */
export type Place = string;
export const EVERYWHERE = "*";

/**
 * One thing a person changed. Unsaved work is the list of these, applied again
 * whenever the settings are read, so somebody else's change is never undone.
 * Each says the whole value that was picked, never a step from another one.
 */
/** "once": one answer per pull request is enough. "if_out": wait also while its account cannot review. */
export type Flag = "once" | "if_out";
export type Edit = { at: Place } & (
  | { reviewer: string; selection: Selection }
  | { time: { deadline: string; late?: "skip" | "halt" } | undefined }
  | { [K in OptionName]: { option: K; value: Options[K] | undefined } }[OptionName]
  | { follow: "all" | "differences" }
);

type Own = { list: ReviewerList; options: Partial<Options> };
export type Draft = {
  everywhere: { list: ReviewerList; options: Options };
  places: ReadonlyMap<Place, Own>;
};

/** What applies when nobody has said anything. */
export const DEFAULTS: Options = {
  autofix: false,
  merge: "",
  keep_requests: false,
  commands: false,
  auto_report: false,
  auto_cleanup: false,
  fix_model: "",
  fix_effort: "",
  fix_attempts: 5,
  fix_from: "minor",
};

const drop = <T extends object>(from: T, key: PropertyKey) =>
  Object.fromEntries(Object.entries(from).filter(([k]) => k !== key)) as T;

const put = <T extends object, K extends keyof T>(into: T, key: K, value: T[K] | undefined): T =>
  value === undefined ? drop(into, key) : { ...into, [key]: value };

const list = ({ reviewers = {}, only, deadline, on_timeout }: ReviewerList): ReviewerList => ({
  reviewers,
  ...(only && { only }),
  ...(deadline !== undefined && { deadline }),
  ...(on_timeout && { on_timeout }),
});

export const base = (settings: Settings): Draft => ({
  everywhere: {
    list: list(settings.everywhere),
    options: { ...DEFAULTS, ...settings.everywhere.options },
  },
  places: new Map(
    [...settings.repositories, ...settings.owners].map(
      ({ repo, own }: { repo: string; own: RepoRow["own"] }) => [
        repo,
        { list: list(own), options: own.options ?? {} },
      ],
    ),
  ),
});

const OFF: Selection = { mode: "off" };
const own = (draft: Draft, at: Place): Own =>
  draft.places.get(at) ?? { list: { reviewers: {} }, options: {} };
const ownerOf = (at: Place) => `${at.split("/")[0]}/*`;

/** What applies to a repository, from the widest setting to its own. */
export function result(draft: Draft, at: Place) {
  const wide = draft.everywhere;
  if (at === EVERYWHERE)
    return { ...wide.list, reviewers: wide.list.reviewers ?? {}, options: wide.options };
  const here = own(draft, at);
  const between = at.endsWith("/*") ? {} : own(draft, ownerOf(at)).options;
  return {
    reviewers: here.list.only
      ? (here.list.reviewers ?? {})
      : { ...wide.list.reviewers, ...here.list.reviewers },
    // What happens after the time belongs to whoever set the time.
    ...(here.list.deadline === undefined
      ? { deadline: wide.list.deadline, on_timeout: wide.list.on_timeout }
      : { deadline: here.list.deadline, on_timeout: here.list.on_timeout }),
    options: { ...wide.options, ...between, ...here.options },
  };
}

export const selected = (draft: Draft, at: Place, reviewer: string): Selection =>
  result(draft, at).reviewers[reviewer] ?? OFF;

/** What a repository would get without its own value of an option. */
export const inherited = (draft: Draft, at: Place) => ({
  ...draft.everywhere.options,
  ...(at.endsWith("/*") ? {} : own(draft, ownerOf(at)).options),
});

const stable = (value: unknown): string =>
  JSON.stringify(value, (_, v) =>
    v && typeof v === "object" && !Array.isArray(v)
      ? Object.fromEntries(Object.entries(v).sort(([a], [b]) => a.localeCompare(b)))
      : v,
  );

/** The same for everything a selection can say, and off is off. */
const same = (a: Selection, b: Selection) =>
  (a.mode === "off" && b.mode === "off") || stable(a) === stable(b);

/**
 * How a cell looks: "own" has another value than everywhere, "kept" is set for
 * the repository but the same, and "same" follows.
 */
export type Origin = "own" | "kept" | "same";
export function origin(
  draft: Draft,
  at: Place,
  what: { reviewer: string } | { option: OptionName },
): Origin {
  if (at === EVERYWHERE) return "same";
  const here = own(draft, at);
  if ("option" in what) {
    if (!(what.option in here.options)) return "same";
    return here.options[what.option] === inherited(draft, at)[what.option] ? "kept" : "own";
  }
  if (!here.list.only && !here.list.reviewers?.[what.reviewer]) return "same";
  return same(selected(draft, at, what.reviewer), selected(draft, EVERYWHERE, what.reviewer))
    ? "kept"
    : "own";
}

export const isComplete = (draft: Draft, at: Place) => !!own(draft, at).list.only;
export const hasOwn = (draft: Draft, at: Place) => {
  const here = own(draft, at);
  return !blank(here.list) || Object.keys(here.options).length > 0;
};
export const ownDeadline = (draft: Draft, at: Place) => own(draft, at).list.deadline;

const blank = (l: ReviewerList) =>
  !l.only && l.deadline === undefined && !l.on_timeout && !Object.keys(l.reviewers ?? {}).length;

function choose(draft: Draft, at: Place, name: string, next: Selection): ReviewerList {
  const from = at === EVERYWHERE ? draft.everywhere.list : own(draft, at).list;
  const reviewers = from.reviewers ?? {};
  const gone =
    at === EVERYWHERE
      ? next.mode === "off"
      : !from.only && same(next, selected(draft, EVERYWHERE, name));
  return { ...from, reviewers: gone ? drop(reviewers, name) : { ...reviewers, [name]: next } };
}

/** The same reviewers as now, written as what is different from everywhere. */
function differences(draft: Draft, at: Place): ReviewerList {
  const now = result(draft, at).reviewers;
  const wide = draft.everywhere.list.reviewers ?? {};
  const names = new Set([...Object.keys(now), ...Object.keys(wide)]);
  const reviewers = Object.fromEntries(
    [...names]
      .map((name) => [name, now[name] ?? OFF] as const)
      .filter(([name, selection]) => !same(selection, wide[name] ?? OFF)),
  );
  return { ...drop(own(draft, at).list, "only"), reviewers };
}

/** Another mode, with everything else that was said about that reviewer. */
export function inMode(before: Selection | undefined, mode: Mode, wide = OFF): Selection {
  if (mode === before?.mode) return before;
  if (mode === "off") return OFF;
  const { must_answer: _, ...rest } = before ?? OFF;
  const must = mode === "required" && (wide.mode === "required" ? wide.must_answer : true);
  return { ...rest, mode, ...(must && { must_answer: true }) };
}

/** Picks another mode in a place. One that was off gets back what is saved there. */
export function pickMode(
  settings: Settings,
  draft: Draft,
  at: Place,
  reviewer: string,
  mode: Mode,
): Edit {
  const now = selected(draft, at, reviewer);
  const before = now.mode === "off" ? selected(base(settings), at, reviewer) : now;
  const wide = selected(draft, EVERYWHERE, reviewer);
  // Nothing of its own to keep, so it follows.
  const follows = at !== EVERYWHERE && before.mode === "off" && mode === wide.mode;
  return { at, reviewer, selection: follows ? wide : inMode(before, mode, wide) };
}

export function pickFlag(draft: Draft, at: Place, reviewer: string, flag: Flag, on: boolean): Edit {
  const selection: Selection = drop(selected(draft, at, reviewer), flag);
  if (on && flag === "once") selection.once = true;
  if (on && flag === "if_out") selection.if_out = "block";
  return { at, reviewer, selection };
}

export function apply(draft: Draft, edit: Edit): Draft {
  const { at } = edit;
  const set = (change: Partial<Own>): Draft =>
    at === EVERYWHERE
      ? { ...draft, everywhere: { ...draft.everywhere, ...change } as Draft["everywhere"] }
      : { ...draft, places: new Map(draft.places).set(at, { ...own(draft, at), ...change }) };
  const from = at === EVERYWHERE ? draft.everywhere : own(draft, at);

  if ("follow" in edit)
    return edit.follow === "all"
      ? set({ list: { reviewers: {} }, options: {} })
      : set({ list: differences(draft, at) });
  if ("option" in edit) {
    // The same as without it, so it follows again.
    const value =
      at !== EVERYWHERE && edit.value === inherited(draft, at)[edit.option]
        ? undefined
        : edit.value;
    return set({ options: put(from.options, edit.option, value as never) });
  }
  if ("time" in edit) {
    const { deadline: _, on_timeout: __, ...rest } = from.list;
    return set({
      list: list({ ...rest, deadline: edit.time?.deadline, on_timeout: edit.time?.late }),
    });
  }

  return set({ list: choose(draft, at, edit.reviewer, edit.selection) });
}

/** What has to be written so that the settings become the draft. */
export function changes(settings: Settings, draft: Draft): Change[] {
  const before = base(settings);
  const out: Change[] = [];
  for (const at of [EVERYWHERE, ...before.places.keys()]) {
    const was = at === EVERYWHERE ? before.everywhere : own(before, at);
    const is = at === EVERYWHERE ? draft.everywhere : own(draft, at);
    const names = Object.keys({ ...was.options, ...is.options }) as OptionName[];
    const inherit = names.filter((name) => !(name in is.options));
    const set = names.filter(
      (name) => name in is.options && is.options[name] !== was.options[name],
    );
    // One entry either sets options or gives them up. Given up first, a new
    // model does not meet the effort that was meant for the old one.
    if (inherit.length) out.push({ repo: { repo: at, inherit } });
    if (set.length)
      out.push({
        repo: { repo: at, ...Object.fromEntries(set.map((name) => [name, is.options[name]])) },
      });
    if (stable(was.list) !== stable(is.list))
      out.push({
        reviewers:
          blank(is.list) && at !== EVERYWHERE
            ? { repo: at } // nothing of its own any more
            : // Without `only` the list is the whole one.
              { repo: at, only: at === EVERYWHERE, ...is.list },
      });
  }
  return out;
}

const field = (edit: Edit) =>
  "reviewer" in edit
    ? `reviewer ${edit.reviewer}`
    : "option" in edit
      ? edit.option
      : Object.keys(edit).find((key) => key !== "at");

/**
 * Adds an edit after everything it was chosen on top of, instead of an earlier
 * one of the same thing. An edit that changes nothing is forgotten, so that it
 * cannot come back when somebody else changes that value.
 */
export function add(settings: Settings, edits: Edit[], edit: Edit): Edit[] {
  // Following again builds on what is there, so it replaces nothing.
  const others = edits.filter(
    (e) => "follow" in edit || e.at !== edit.at || field(e) !== field(edit),
  );
  const draft = (list: Edit[]) => {
    const { everywhere, places } = list.reduce(apply, base(settings));
    return stable([everywhere, [...places]]);
  };
  const next = [...others, edit];
  return draft(others) === draft(next) ? others : next;
}
