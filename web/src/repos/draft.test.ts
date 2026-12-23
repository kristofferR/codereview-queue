import { describe, expect, it } from "vitest";
import type { Mode, OptionName, Options, RepoRow, Settings } from "../api/types";
import {
  add,
  base,
  changes,
  compact,
  DEFAULTS,
  draftOf,
  EVERYWHERE,
  type Flag,
  followAll,
  followOption,
  inMode,
  onlyDifferences,
  origin,
  pickFlag,
  pickMode,
  pickOption,
  pickTime,
  result,
  selected,
  type Unsaved,
} from "./draft";

const options: Options = { ...DEFAULTS, commands: true };
const row = (repo: string, own: RepoRow["own"]): RepoRow => ({
  repo,
  open: 0,
  waiting: 0,
  own,
  result: { reviewers: [], options },
  other_rules: [],
});
const must = { mode: "required", must_answer: true } as const;
const settings = (repositories: RepoRow[], owners: Settings["owners"] = []): Settings => ({
  now: "2026-12-23T00:04:00Z",
  revision: 1,
  everywhere: {
    reviewers: { codex: must, coderabbit: { mode: "optional" } },
    deadline: "12h0m0s",
    options,
  },
  repositories,
  owners,
  removed: [],
  filters: { skip_authors: [], skip_labels: [] },
  rules: [],
  reviewers: [],
});
type Click = { at: string } & (
  | { reviewer: string; mode: Mode }
  | { reviewer: string; flag: Flag; on: boolean }
  | { time: Parameters<typeof pickTime>[1] }
  | { option: OptionName; value: Options[OptionName] | undefined }
  | { follow: "all" | "differences" }
);
/** What the page makes of clicks, one after the other. */
const list = (from: Settings, ...clicks: Click[]) =>
  clicks.reduce<Unsaved>((unsaved, click) => {
    const { at } = click;
    const saved = base(from);
    const draft = draftOf(saved, unsaved);
    const edit = () => {
      if ("mode" in click) return pickMode(saved, draft, at, click.reviewer, click.mode);
      if ("flag" in click) return pickFlag(draft, at, click.reviewer, click.flag, click.on);
      if ("time" in click) return pickTime(at, click.time);
      if ("follow" in click)
        return click.follow === "all" ? followAll(draft, at) : onlyDifferences(draft, at);
      if (click.value === undefined) return followOption(at, click.option);
      return pickOption(draft, at, click.option, click.value);
    };
    return compact(saved, add(unsaved, edit()));
  }, {});
const edit = (from: Settings, ...clicks: Click[]) => draftOf(base(from), list(from, ...clicks));

const plain = settings([row("o/app", {})]);

describe("unsaved settings", () => {
  it("writes nothing until something is different", () => {
    expect(changes(base(plain), base(plain))).toEqual([]);
    const back = edit(
      plain,
      { at: "o/app", reviewer: "greptile", mode: "required" },
      { at: "o/app", reviewer: "greptile", mode: "off" },
      { at: "o/app", option: "merge", value: "squash" },
      { at: "o/app", option: "merge", value: "" },
    );
    expect(changes(base(plain), back)).toEqual([]);
  });

  it("writes only what a repository does differently", () => {
    const draft = edit(
      plain,
      { at: "o/app", reviewer: "coderabbit", mode: "required" },
      { at: "o/app", option: "auto_report", value: true },
      { at: "o/app", time: { deadline: "3h0m0s", late: "skip" } },
    );
    expect(changes(base(plain), draft)).toEqual([
      { repo: { repo: "o/app", auto_report: true } },
      {
        reviewers: {
          repo: "o/app",
          only: false,
          reviewers: { coderabbit: must },
          deadline: "3h0m0s",
          on_timeout: "skip",
        },
      },
    ]);
    expect(origin(draft, "o/app", { reviewer: "coderabbit" })).toBe("own");
    expect(origin(draft, "o/app", { reviewer: "codex" })).toBe("same");
  });

  it("lets a repository follow again", () => {
    const from = settings([
      row("o/app", {
        reviewers: { coderabbit: must },
        options: { merge: "squash", commands: false },
      }),
    ]);
    expect(changes(base(from), edit(from, { at: "o/app", follow: "all" }))).toEqual([
      { repo: { repo: "o/app", inherit: ["merge", "commands"] } },
      { reviewers: { repo: "o/app" } },
    ]);
  });

  it("reaches repositories that follow, and not a complete list of their own", () => {
    const from = settings([
      row("o/app", {}),
      row("o/own", { only: true, reviewers: { codex: must, coderabbit: { mode: "off" } } }),
    ]);
    const draft = edit(from, { at: EVERYWHERE, reviewer: "greptile", mode: "optional" });
    expect(selected(draft, "o/app", "greptile").mode).toBe("optional");
    expect(selected(draft, "o/own", "greptile").mode).toBe("off");
    expect(origin(draft, "o/own", { reviewer: "greptile" })).toBe("own");
    expect(origin(draft, "o/own", { reviewer: "codex" })).toBe("kept");
  });

  it("keeps the result when a complete list becomes differences", () => {
    const from = settings([
      row("o/own", {
        only: true,
        reviewers: { codex: must, coderabbit: { mode: "off" }, greptile: { ...must, once: true } },
      }),
    ]);
    const draft = edit(from, { at: "o/own", follow: "differences" });
    expect(changes(base(from), draft)).toEqual([
      {
        reviewers: {
          repo: "o/own",
          only: false,
          reviewers: { coderabbit: { mode: "off" }, greptile: { ...must, once: true } },
        },
      },
    ]);
    for (const name of ["codex", "coderabbit", "greptile"])
      expect(selected(draft, "o/own", name)).toEqual(selected(base(from), "o/own", name));
  });

  it("keeps once and the stage when only the mode changes", () => {
    const from = settings([
      row("o/app", { reviewers: { greptile: { ...must, once: true, stage: 1 } } }),
    ]);
    const draft = edit(from, { at: "o/app", reviewer: "greptile", mode: "optional" });
    expect(selected(draft, "o/app", "greptile")).toEqual({
      mode: "optional",
      once: true,
      stage: 1,
    });
  });

  it("puts an owner between everywhere and a repository", () => {
    const from = settings(
      [row("o/app", {}), row("x/app", {})],
      [{ repo: "o/*", own: { options: { merge: "rebase" } }, repositories: 1 }],
    );
    expect(result(base(from), "o/app").options.merge).toBe("rebase");
    expect(result(base(from), "x/app").options.merge).toBe("");
    // Its own value may be the one for everywhere again.
    const draft = edit(from, { at: "o/app", option: "merge", value: "" });
    expect(changes(base(from), draft)).toEqual([{ repo: { repo: "o/app", merge: "" } }]);
  });

  it("applies the same edits to settings that somebody else changed", () => {
    const mine = list(plain, { at: "o/app", reviewer: "greptile", mode: "optional" });
    const theirs = settings([row("o/app", { reviewers: { coderabbit: must } })]);
    expect(changes(base(theirs), draftOf(base(theirs), mine))).toEqual([
      {
        reviewers: {
          repo: "o/app",
          only: false,
          reviewers: { coderabbit: must, greptile: { mode: "optional" } },
        },
      },
    ]);
  });

  it("gives an option up and sets another in two entries", () => {
    const from = settings([row("o/app", { options: { merge: "squash" } })]);
    const draft = edit(
      from,
      { at: "o/app", option: "merge", value: undefined },
      { at: "o/app", option: "auto_report", value: true },
    );
    expect(changes(base(from), draft)).toEqual([
      { repo: { repo: "o/app", inherit: ["merge"] } },
      { repo: { repo: "o/app", auto_report: true } },
    ]);
  });

  it("forgets an edit that is back at the saved value", () => {
    const from = settings([row("o/app", { reviewers: { greptile: { ...must, once: true } } })]);
    const around = (["optional", "off", "required"] as const).map((mode) => ({
      at: "o/app",
      reviewer: "greptile",
      mode,
    }));
    // All the way round is where it began, with everything else it said.
    expect(list(from, ...around)).toEqual({});
    expect(list(from, ...around.slice(0, 2))).toEqual({
      "o/app": { reviewers: { greptile: { mode: "off" } } },
    });
  });

  it("does not lose when a reviewer runs, or that it blocks", () => {
    const later = { ...must, stage: 1 };
    const blocks = { mode: "optional", if_out: "block" } as const;
    const from = settings([
      row("o/own", { only: true, reviewers: { codex: later, coderabbit: blocks } }),
    ]);
    expect(changes(base(from), edit(from, { at: "o/own", follow: "differences" }))).toEqual([
      {
        reviewers: { repo: "o/own", only: false, reviewers: { codex: later, coderabbit: blocks } },
      },
    ]);
  });

  it("takes what happens after the time from whoever set the time", () => {
    const from = settings([row("o/app", {}), row("o/own", { deadline: "1h0m0s" })]);
    from.everywhere.on_timeout = "skip";
    expect(result(base(from), "o/app").on_timeout).toBe("skip");
    expect(result(base(from), "o/own").on_timeout).toBeUndefined();
    expect(
      changes(base(from), edit(from, { at: "o/app", time: { deadline: "3h0m0s", late: "skip" } })),
    ).toEqual([
      {
        reviewers: {
          repo: "o/app",
          only: false,
          reviewers: {},
          deadline: "3h0m0s",
          on_timeout: "skip",
        },
      },
    ]);
  });

  it("keeps once and the stage of a complete list, also in the mode for everywhere", () => {
    const from = settings([
      row("o/own", { only: true, reviewers: { coderabbit: { ...must, once: true, stage: 1 } } }),
    ]);
    const draft = edit(from, { at: "o/own", reviewer: "coderabbit", mode: "optional" });
    expect(selected(draft, "o/own", "coderabbit")).toEqual({
      mode: "optional",
      once: true,
      stage: 1,
    });
  });

  it("forgets a time that is set back", () => {
    const steps: Click[] = [
      { at: "o/app", time: { deadline: "3h0m0s" } },
      { at: "o/app", time: { deadline: "3h0m0s", late: "skip" } },
      { at: "o/app", time: undefined },
    ];
    expect(list(plain, ...steps)).toEqual({});
  });

  it("changes one thing about a reviewer at a time", () => {
    const from = settings([row("o/app", {})]);
    const draft = edit(
      from,
      { at: "o/app", reviewer: "codex", flag: "if_out", on: true },
      { at: "o/app", reviewer: "codex", flag: "once", on: true },
      { at: "o/app", reviewer: "codex", flag: "if_out", on: false },
    );
    expect(selected(draft, "o/app", "codex")).toEqual({ ...must, once: true });
    expect(list(from, { at: "o/app", reviewer: "codex", flag: "once", on: false })).toEqual({});
  });

  it("gives up a time that is all a repository has of its own", () => {
    const from = settings([row("o/app", { deadline: "3h0m0s", on_timeout: "skip" })]);
    expect(changes(base(from), edit(from, { at: "o/app", time: undefined }))).toEqual([
      { reviewers: { repo: "o/app" } },
    ]);
  });

  it("keeps when a reviewer runs in another mode", () => {
    const later = { mode: "optional", stage: 2, once: true, if_out: "block" } as const;
    expect(inMode(later, "required")).toEqual({ ...later, mode: "required", must_answer: true });
    expect(inMode({ ...must, stage: 2 }, "optional")).toEqual({ mode: "optional", stage: 2 });
    expect(inMode(undefined, "required")).toEqual(must);
    expect(inMode(later, "off")).toEqual({ mode: "off" });
  });

  it("saves what was picked last, also after a wider change in between", () => {
    const from = settings([row("o/app", {})], [{ repo: "o/*", own: {}, repositories: 1 }]);
    const model = (at: string, value: string): Click => ({ at, option: "fix_model", value });
    const picked = edit(from, model("o/app", "one"), model("o/*", "other"), model("o/app", ""));
    expect(result(picked, "o/app").options.fix_model).toBe("");

    const mode = (at: string, value: "optional" | "off"): Click => ({
      at,
      reviewer: "greptile",
      mode: value,
    });
    const off = edit(
      from,
      mode("o/app", "optional"),
      mode(EVERYWHERE, "optional"),
      mode("o/app", "off"),
    );
    expect(selected(off, "o/app", "greptile").mode).toBe("off");
  });

  it("does what a click did at that moment, also when a wider value moves later", () => {
    const from = settings(
      [row("o/app", { options: { fix_model: "mine" } })],
      [{ repo: "o/*", own: {}, repositories: 1 }],
    );
    const model = (at: string, value: string): Click => ({ at, option: "fix_model", value });
    // It followed its owner when it was picked, so it still does.
    const picked = edit(from, model("o/*", "one"), model("o/app", "one"), model("o/*", "two"));
    expect(changes(base(from), picked)).toEqual([
      { repo: { repo: "o/*", fix_model: "two" } },
      { repo: { repo: "o/app", inherit: ["fix_model"] } },
    ]);
  });

  it("gives back an inherited reviewer after a flag was set and cleared", () => {
    const from = settings([row("o/app", {})]);
    const flag = (on: boolean): Click => ({ at: "o/app", reviewer: "codex", flag: "once", on });
    expect(list(from, flag(true), flag(false))).toEqual({});
    const off = edit(from, flag(true), { at: "o/app", reviewer: "codex", mode: "off" });
    expect(selected(off, "o/app", "codex")).toEqual({ mode: "off" });
  });

  it("starts from nothing after following again", () => {
    const own = { greptile: { ...must, once: true, stage: 1 } };
    const from = settings([row("o/app", { reviewers: own })]);
    const again = edit(
      from,
      { at: "o/app", follow: "all" },
      { at: "o/app", reviewer: "greptile", mode: "optional" },
    );
    expect(selected(again, "o/app", "greptile")).toEqual({ mode: "optional" });
  });

  it("can switch the only reviewer off everywhere", () => {
    const from = settings([]);
    from.everywhere = { only: true, reviewers: { codex: must }, options };
    const off = edit(from, { at: EVERYWHERE, reviewer: "codex", mode: "off" });
    // A whole list without anybody would be refused.
    expect(changes(base(from), off)).toEqual([
      { reviewers: { repo: "*", only: true, reviewers: { codex: { mode: "off" } } } },
    ]);
  });
});
