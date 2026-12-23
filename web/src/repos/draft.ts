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

/** "once": one answer per pull request is enough. "if_out": wait also while its account cannot review. */
export type Flag = "once" | "if_out";

/** What a person set in one place. `null` has nothing of its own, so it follows. */
export type Patch = {
  options?: { [K in OptionName]?: Options[K] | null };
  reviewers?: Record<string, Selection | null>;
  /** The reviewers are the whole list, instead of what is different here. */
  only?: boolean;
  time?: { deadline: string; late?: "skip" | "halt" } | null;
};
/**
 * The unsaved work. It is what every place will have, never how it came to be,
 * so the order of clicks does not matter, and what somebody else saves in the
 * meantime stays unless it is the very same thing.
 */
export type Unsaved = Readonly<Record<Place, Patch>>;
export type Edit = { at: Place; patch: Patch };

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

/** Lays values over others. `null` takes one away. */
const over = <T extends object>(under: T, top: { [K in keyof T]?: T[K] | null } = {}): T =>
  Object.fromEntries(Object.entries({ ...under, ...top }).filter(([, v]) => v !== null)) as T;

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

/** Another mode, with everything else that was said about that reviewer. */
export function inMode(before: Selection | undefined, mode: Mode, wide = OFF): Selection {
  if (mode === before?.mode) return before;
  if (mode === "off") return OFF;
  const { must_answer: _, ...rest } = before ?? OFF;
  const must = mode === "required" && (wide.mode === "required" ? wide.must_answer : true);
  return { ...rest, mode, ...(must && { must_answer: true }) };
}

const listed = (draft: Draft, at: Place) =>
  (at === EVERYWHERE ? draft.everywhere.list : own(draft, at).list).reviewers ?? {};

/** A selection as it is kept in a place: nothing, where it only follows. */
function keep(draft: Draft, at: Place, reviewer: string, selection: Selection): Edit {
  const follows =
    at !== EVERYWHERE &&
    !isComplete(draft, at) &&
    same(selection, selected(draft, EVERYWHERE, reviewer));
  return { at, patch: { reviewers: { [reviewer]: follows ? null : selection } } };
}

/** Picks another mode in a place. */
export function pickMode(
  settings: Settings,
  draft: Draft,
  at: Place,
  reviewer: string,
  mode: Mode,
): Edit {
  const saved = base(settings);
  const wide = selected(draft, EVERYWHERE, reviewer);
  // Switched off, it stays listed as that where something is saved about it. So
  // the way back from off knows the rest, and a place that follows does not.
  if (mode === "off" && listed(saved, at)[reviewer])
    return { at, patch: { reviewers: { [reviewer]: OFF } } };
  const now = selected(draft, at, reviewer);
  const back = now.mode === "off" && (isComplete(draft, at) || listed(draft, at)[reviewer]);
  const before = back ? selected(saved, at, reviewer) : now;
  // Nothing of its own to keep, so it is the same as everywhere.
  const next = before.mode === "off" && mode === wide.mode ? wide : inMode(before, mode, wide);
  return keep(draft, at, reviewer, next);
}

export function pickFlag(draft: Draft, at: Place, reviewer: string, flag: Flag, on: boolean): Edit {
  const next: Selection = drop(selected(draft, at, reviewer), flag);
  if (on && flag === "once") next.once = true;
  if (on && flag === "if_out") next.if_out = "block";
  return keep(draft, at, reviewer, next);
}

export function pickOption<K extends OptionName>(
  draft: Draft,
  at: Place,
  option: K,
  value: Options[K],
): Edit {
  const follows = at !== EVERYWHERE && value === inherited(draft, at)[option];
  return { at, patch: { options: { [option]: follows ? null : value } } };
}

export const followOption = (at: Place, option: OptionName): Edit => ({
  at,
  patch: { options: { [option]: null } },
});

export const pickTime = (at: Place, time: NonNullable<Patch["time"]> | undefined): Edit => ({
  at,
  patch: { time: time ?? null },
});

const nothing = (keys: string[]) => Object.fromEntries(keys.map((key) => [key, null]));

/** Gives up everything a place has of its own. */
export function followAll(draft: Draft, at: Place): Edit {
  const { list, options } = own(draft, at);
  return {
    at,
    patch: {
      options: nothing(Object.keys(options)),
      reviewers: nothing(Object.keys(list.reviewers ?? {})),
      only: false,
      time: null,
    },
  };
}

/** The same reviewers as now, kept as what is different from everywhere. */
export function onlyDifferences(draft: Draft, at: Place): Edit {
  const now = result(draft, at).reviewers;
  const wide = draft.everywhere.list.reviewers ?? {};
  const reviewers = Object.fromEntries(
    Object.keys({ ...now, ...wide }).map((name) => {
      const selection = now[name] ?? OFF;
      return [name, same(selection, wide[name] ?? OFF) ? null : selection];
    }),
  );
  return { at, patch: { reviewers, only: false } };
}

/** The settings with the unsaved work on top. */
export function draftOf(settings: Settings, unsaved: Unsaved): Draft {
  const saved = base(settings);
  const lay = <T extends Own>(from: T, patch: Patch): T => ({
    ...from,
    options: over(from.options, patch.options),
    list: list({
      ...from.list,
      ...(patch.only !== undefined && { only: patch.only }),
      ...(patch.time !== undefined && {
        deadline: patch.time?.deadline,
        on_timeout: patch.time?.late,
      }),
      reviewers: over(from.list.reviewers ?? {}, patch.reviewers),
    }),
  });
  const places = new Map(saved.places);
  for (const [at, patch] of Object.entries(unsaved)) {
    const from = places.get(at);
    if (from) places.set(at, lay(from, patch));
  }
  const everywhere = unsaved[EVERYWHERE];
  return {
    everywhere: everywhere ? lay(saved.everywhere, everywhere) : saved.everywhere,
    places,
  };
}

/** Adds what was picked. The newest value of a field is the only one there is. */
export function add(unsaved: Unsaved, { at, patch }: Edit): Unsaved {
  const was = unsaved[at] ?? {};
  const next: Patch = { ...was, ...patch };
  if (was.options || patch.options) next.options = { ...was.options, ...patch.options };
  if (was.reviewers || patch.reviewers) next.reviewers = { ...was.reviewers, ...patch.reviewers };
  return { ...unsaved, [at]: next };
}

/** Leaves out every field for which `gone` says so, and places without any. */
function without(
  unsaved: Unsaved,
  gone: (at: Place, field: string, value: unknown, name?: string) => boolean,
): Unsaved {
  const out: Record<Place, Patch> = {};
  for (const [at, patch] of Object.entries(unsaved)) {
    const kept = Object.entries(patch).flatMap(([field, value]) => {
      if (field !== "options" && field !== "reviewers")
        return value === undefined || gone(at, field, value) ? [] : [[field, value]];
      const rest = Object.entries(value ?? {}).filter(([name, v]) => !gone(at, field, v, name));
      return rest.length ? [[field, Object.fromEntries(rest)]] : [];
    });
    if (kept.length) out[at] = Object.fromEntries(kept);
  }
  return out;
}

/**
 * Forgets what is the same as saved, so that it cannot come back when somebody
 * else changes that value.
 */
export function compact(settings: Settings, unsaved: Unsaved): Unsaved {
  const saved = base(settings);
  return without(unsaved, (at, field, value, name = "") => {
    const here = at === EVERYWHERE ? saved.everywhere : own(saved, at);
    if (field === "options")
      return stable(value) === stable(here.options[name as OptionName] ?? null);
    if (field === "only") return value === !!here.list.only;
    if (field === "time") {
      const { deadline, on_timeout: late } = here.list;
      return stable(value) === stable(deadline === undefined ? null : { deadline, late });
    }
    // Without a list that is the whole one, off is something else than nothing.
    const whole = at === EVERYWHERE || (unsaved[at]?.only ?? here.list.only);
    const nothingThere = whole ? OFF : null;
    return stable(value ?? nothingThere) === stable(here.list.reviewers?.[name] ?? nothingThere);
  });
}

/** What was picked after that was sent. */
export const since = (unsaved: Unsaved, sent: Unsaved): Unsaved =>
  without(unsaved, (at, field, value, name) => {
    const then = sent[at]?.[field as keyof Patch];
    const old = name === undefined ? then : (then as Record<string, unknown> | undefined)?.[name];
    return old !== undefined && stable(old) === stable(value);
  });

/** What has to be written so that the settings become the draft. */
export function changes(settings: Settings, draft: Draft): Change[] {
  const before = base(settings);
  const out: Change[] = [];
  // The wider ones first, so that a narrower one is judged by what it will follow.
  const wider = (at: Place) => (at.endsWith("/*") ? 0 : 1);
  const places = [...before.places.keys()].sort((a, b) => wider(a) - wider(b));
  for (const at of [EVERYWHERE, ...places]) {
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
