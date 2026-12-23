import { expect, it } from "vitest";
import type { Change, Mode, Options, RepoRow, Settings } from "../api/types";
import {
  add,
  apply,
  base,
  changes,
  DEFAULTS,
  type Edit,
  EVERYWHERE,
  type Flag,
  pickFlag,
  pickMode,
  result,
  selected,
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
    let edits: Edit[] = [];
    const draft = () => edits.reduce(apply, base(settings));
    const see = (at: string, d = draft()) => {
      const { options, deadline, on_timeout } = result(d, at);
      const reviewers = at.endsWith("/*") ? [] : NAMES.map((name) => selected(d, at, name));
      return { model: options.fix_model, deadline, on_timeout, reviewers };
    };
    for (let i = 0; i < 7; i++) {
      const at = pick(PLACES);
      const owner = at.endsWith("/*");
      const kind = pick(owner ? ["model"] : ["model", "mode", "mode", "flag", "time", "follow"]);
      const reviewer = pick(NAMES);
      let edit: Edit;
      let mode: Mode | undefined;
      let flag: [Flag, boolean] | undefined;
      if (kind === "model") {
        const value = pick<Options["fix_model"]>(["base", "one", "two"]);
        edit = { at, option: "fix_model", value };
      } else if (kind === "mode") {
        mode = pick(["required", "optional", "off"] as const);
        edit = pickMode(settings, draft(), at, reviewer, mode);
      } else if (kind === "flag") {
        // The page only shows this for one that is not off.
        if (selected(draft(), at, reviewer).mode === "off") continue;
        flag = [pick(["once", "if_out"] as const), pick([true, false])];
        edit = pickFlag(draft(), at, reviewer, ...flag);
      } else if (kind === "time") {
        edit = {
          at,
          time: pick([
            undefined,
            { deadline: "1h0m0s" },
            { deadline: "2h0m0s", late: "halt" },
          ] as const),
        };
      } else {
        if (at === EVERYWHERE) continue;
        edit = { at, follow: pick(["all", "differences"] as const) };
      }
      const before = see(at);
      edits = add(settings, edits, edit);
      const now = see(at);
      const about = `seed ${seed}, step ${i}: ${JSON.stringify(edits)}`;
      if ("option" in edit) expect(now.model, about).toBe(edit.value);
      if (mode) expect(selected(draft(), at, reviewer).mode, about).toBe(mode);
      if (flag) {
        const { [flag[0]]: on, ...rest } = selected(draft(), at, reviewer);
        expect(!!on, about).toBe(flag[1]);
        // And nothing else about that reviewer moved.
        const { [flag[0]]: _, ...was } = before.reviewers[NAMES.indexOf(reviewer)];
        expect(rest, about).toEqual(was);
      }
      if ("time" in edit && edit.time) expect(now.deadline, about).toBe(edit.time.deadline);
      if ("follow" in edit && edit.follow === "differences")
        expect(now.reviewers, about).toEqual(before.reviewers);
    }
    // Saving it gives every place what the page showed.
    const after = base(saved(settings, changes(settings, draft())));
    for (const at of PLACES)
      expect(see(at, after), `seed ${seed}, ${at}: ${JSON.stringify(edits)}`).toEqual(see(at));
  }
});
