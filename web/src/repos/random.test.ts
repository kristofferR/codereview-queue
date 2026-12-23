import { expect, it } from "vitest";
import type { Change, Mode, RepoRow, Settings } from "../api/types";
import {
  add,
  base,
  changes,
  compact,
  DEFAULTS,
  draftOf,
  type Edit,
  EVERYWHERE,
  type Flag,
  followAll,
  onlyDifferences,
  pickFlag,
  pickMode,
  pickOption,
  pickTime,
  result,
  selected,
  type Unsaved,
} from "./draft";

/** The same numbers every time. */
function dice(seed: number) {
  let n = seed;
  return <T>(from: readonly T[]): T => {
    n = (n * 48271) % 2147483647;
    return from[n % from.length];
  };
}

const PLACES = [EVERYWHERE, "o/*", "o/a", "o/b", "x/c"];
const NAMES = ["codex", "greptile"];

/** What the server makes of a list of changes, as docs/v3-dashboard-api.md says. */
function saved(from: Settings, list: Change[]): Settings {
  const next = structuredClone(from);
  const own = (at: string) =>
    [...next.repositories, ...next.owners].find((r) => r.repo === at)?.own as RepoRow["own"];
  for (const change of list) {
    if ("repo" in change) {
      const { repo, inherit = [], ...set } = change.repo;
      if (repo !== EVERYWHERE) own(repo).options ??= {};
      const options = (repo === EVERYWHERE ? next.everywhere : own(repo)).options ?? {};
      for (const name of inherit) delete options[name];
      Object.assign(options, set);
    } else if ("reviewers" in change) {
      const { repo, only = true, ...rest } = change.reviewers;
      const blank = !Object.keys(rest).length;
      const { options } = repo === EVERYWHERE ? next.everywhere : own(repo);
      const place = { ...(blank ? {} : { only, ...rest }), options };
      if (repo === EVERYWHERE) next.everywhere = place as Settings["everywhere"];
      else
        Object.assign(
          own(repo),
          { only: undefined, reviewers: undefined, deadline: undefined, on_timeout: undefined },
          place,
        );
    }
  }
  return next;
}

const row = (repo: string, own: RepoRow["own"]): RepoRow => ({
  repo,
  open: 0,
  waiting: 0,
  own,
  result: { reviewers: [], options: DEFAULTS },
  other_rules: [],
});

it("shows and saves what was picked last, whatever came before", () => {
  for (let seed = 1; seed <= 3000; seed++) {
    const pick = dice(seed * 7919);
    const must = { mode: "required", must_answer: true } as const;
    const settings: Settings = {
      now: "",
      revision: 1,
      everywhere: { only: true, reviewers: { codex: must }, options: { fix_model: "base" } },
      repositories: [
        row("o/a", {}),
        row("o/b", { only: true, reviewers: { greptile: { ...must, once: true, stage: 1 } } }),
        row("x/c", { deadline: "3h0m0s", on_timeout: "skip", options: { fix_model: "own" } }),
      ],
      owners: [{ repo: "o/*", own: {}, repositories: 2 }],
      removed: [],
      filters: { skip_authors: [], skip_labels: [] },
      rules: [],
      reviewers: [],
    };
    const from = base(settings);
    let unsaved: Unsaved = {};
    const draft = () => draftOf(from, unsaved);
    const see = (at: string, d = draft()) => {
      const { options, deadline, on_timeout } = result(d, at);
      const reviewers = at.endsWith("/*") ? [] : NAMES.map((name) => selected(d, at, name));
      return { model: options.fix_model, deadline, on_timeout, reviewers };
    };
    const clicks: string[] = [];
    for (let i = 0; i < 8; i++) {
      const at = pick(PLACES);
      const owner = at.endsWith("/*");
      const kind = pick(owner ? ["model"] : ["model", "mode", "mode", "flag", "time", "follow"]);
      const reviewer = pick(NAMES);
      const before = see(at);
      const others = () => PLACES.filter((p) => p !== at).map((p) => draft().places.get(p));
      const untouched = others();
      const about = () => `seed ${seed}: ${clicks.join(" ")}`;
      const click = (what: string, edit: Edit) => {
        clicks.push(`${at} ${what},`);
        unsaved = compact(from, add(unsaved, edit));
      };
      if (kind === "model") {
        const model = pick(["base", "one", "two"]);
        click(model, pickOption(draft(), at, "fix_model", model));
        expect(see(at), about()).toEqual({ ...before, model });
      } else if (kind === "mode") {
        const mode = pick<Mode>(["required", "optional", "off"]);
        click(`${reviewer} ${mode}`, pickMode(from, draft(), at, reviewer, mode));
        expect(selected(draft(), at, reviewer).mode, about()).toBe(mode);
      } else if (kind === "flag") {
        // The page only shows this for one that is not off.
        const was = selected(draft(), at, reviewer);
        if (was.mode === "off") continue;
        const flag = pick<Flag>(["once", "if_out"]);
        const on = pick([true, false]);
        click(`${reviewer} ${flag} ${on}`, pickFlag(draft(), at, reviewer, flag, on));
        const { [flag]: now, ...rest } = selected(draft(), at, reviewer);
        const { [flag]: _, ...kept } = was;
        expect([!!now, rest], about()).toEqual([on, kept]);
      } else if (kind === "time") {
        const time = pick([
          undefined,
          { deadline: "1h0m0s" },
          { deadline: "2h0m0s", late: "halt" as const },
        ]);
        click(`time ${time?.deadline}`, pickTime(at, time));
        if (time) {
          const want = { ...before, deadline: time.deadline, on_timeout: time.late };
          expect(see(at), about()).toEqual(want);
        }
      } else {
        if (at === EVERYWHERE) continue;
        if (pick([true, false])) {
          click("follow", followAll(draft(), at));
          const { list, options } = draft().places.get(at) ?? {};
          expect([list, options], about()).toEqual([{ reviewers: {} }, {}]);
        } else {
          click("differences", onlyDifferences(draft(), at));
          expect(see(at), about()).toEqual(before);
        }
      }
      // What another place has of its own never moves.
      expect(others(), about()).toEqual(untouched);
    }
    // Saving it gives every place what the page showed.
    const after = base(saved(settings, changes(from, draft())));
    for (const at of PLACES)
      expect(see(at, after), `seed ${seed}, saving ${at}: ${clicks.join(" ")}`).toEqual(see(at));
  }
});
