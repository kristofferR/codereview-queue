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
 */
export type Edit = { at: Place } & (
  | { reviewer: string; mode: Mode }
  | { reviewer: string; once: boolean }
  | { deadline: string | undefined }
  | { late: "skip" | "halt" | undefined }
  | { [K in OptionName]: { option: K; value: Options[K] | undefined } }[OptionName]
  | { follow: "all" | "differences" }
);

type Own = { list: ReviewerList; options: Partial<Options> };
export type Draft = {
  everywhere: { list: ReviewerList; options: Options };
  places: ReadonlyMap<Place, Own>;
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
  everywhere: { list: list(settings.everywhere), options: settings.everywhere.options },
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
    deadline: here.list.deadline ?? wide.list.deadline,
    on_timeout: here.list.on_timeout ?? wide.list.on_timeout,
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

const same = (a: Selection, b: Selection) =>
  a.mode === b.mode &&
  (a.mode === "off" || (!!a.once === !!b.once && !!a.must_answer === !!b.must_answer));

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
export const ownLate = (draft: Draft, at: Place) => own(draft, at).list.on_timeout;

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
  if ("deadline" in edit) return set({ list: put(from.list, "deadline", edit.deadline) });
  if ("late" in edit) return set({ list: put(from.list, "on_timeout", edit.late) });

  const before = selected(draft, at, edit.reviewer);
  if ("once" in edit) {
    const next = put(before, "once", edit.once || undefined);
    return set({ list: choose(draft, at, edit.reviewer, next) });
  }
  const { must_answer: _, ...rest } = before;
  const next: Selection =
    edit.mode === "off"
      ? OFF
      : edit.mode === before.mode
        ? before
        : { ...rest, mode: edit.mode, ...(edit.mode === "required" && { must_answer: true }) };
  return set({ list: choose(draft, at, edit.reviewer, next) });
}

const stable = (value: unknown): string =>
  JSON.stringify(value, (_, v) =>
    v && typeof v === "object" && !Array.isArray(v)
      ? Object.fromEntries(Object.entries(v).sort(([a], [b]) => a.localeCompare(b)))
      : v,
  );

/** What has to be written so that the settings become the draft. */
export function changes(settings: Settings, draft: Draft): Change[] {
  const before = base(settings);
  const out: Change[] = [];
  const places = [EVERYWHERE, ...draft.places.keys()];
  for (const at of places) {
    const was = at === EVERYWHERE ? before.everywhere : own(before, at);
    const is = at === EVERYWHERE ? draft.everywhere : own(draft, at);
    if (stable(was.options) !== stable(is.options)) {
      const names = Object.keys({ ...was.options, ...is.options }) as OptionName[];
      const inherit = names.filter((name) => !(name in is.options));
      out.push({
        repo: {
          repo: at,
          ...Object.fromEntries(
            names
              .filter((name) => name in is.options && is.options[name] !== was.options[name])
              .map((name) => [name, is.options[name]]),
          ),
          ...(inherit.length && { inherit }),
        },
      });
    }
    if (stable(was.list) !== stable(is.list))
      out.push(
        at === EVERYWHERE
          ? { reviewers: is.list }
          : blank(is.list)
            ? { clear_reviewers: at }
            : { reviewers: { repo: at, ...is.list } },
      );
  }
  return out;
}
