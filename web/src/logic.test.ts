import { describe, expect, it } from "vitest";
import { untilNext } from "./api/client";
import type { Pull, ReviewerSettings, Settings, Timeline } from "./api/types";
import { mainAction } from "./pull/actions";
import { whoMerges } from "./pull/PullPage";
import { details, plain } from "./pull/prose";
import { ruleName } from "./repos/Extra";
import { ruled, ruleWhere } from "./repos/words";
import { inLine, outage, reviewerChange } from "./reviewers/Reviewers";
import { stack } from "./reviewers/Timetable";
import { headline } from "./ui/parts";
import { duration, minutes } from "./ui/time";

const pull = (over: Partial<Pull>): Pull => ({
  key: "o/app#1",
  repo: "o/app",
  pr: 1,
  title: "x",
  author: "a",
  url: "",
  branch: "b",
  base: "main",
  head: "f".repeat(40),
  findings: 0,
  problems: [],
  reviewers: [],
  ...over,
});

describe("words", () => {
  it("reads and writes durations the way Go does", () => {
    expect(minutes("1h30m0s")).toBe(90);
    expect(minutes("soon")).toBeUndefined();
    expect(["0s", "30s", "1m30s", "30m0s", "3h0m0s", "24h0m0s"].map(duration)).toEqual([
      "no limit",
      "30 seconds",
      "2 minutes",
      "30 minutes",
      "3 hours",
      "1 day",
    ]);
  });

  it("drops the prefix of a title, and nothing else", () => {
    expect(headline("feat(app)!: add a page")).toBe("Add a page");
    expect(headline("core: replay the bed")).toBe("core: replay the bed");
    expect(headline("fix:")).toBe("fix:");
  });

  it("says why an account cannot review, once", () => {
    expect(outage("marked out by hand: out of credits")).toBe("Out of credits");
    expect(outage()).toBe("Cannot review");
  });

  it("shows a bot's text without markup, and never twice", () => {
    expect(plain("<b>Hi</b> <!-- x -->[there](https://x.y) ![b](c)")).toBe("Hi there");
    expect(details("Sleep ignores it", "**![P2](u)  Sleep ignores it**")).toEqual([]);
    expect(details("T", "Why.\n```go\nx := 1\n```\nThen.")).toEqual([
      { code: false, text: "Why." },
      { code: true, text: "x := 1" },
      { code: false, text: "Then." },
    ]);
  });

  it("names a rule after what it covers", () => {
    expect(ruleName({ repo: "o/app", prs: [12, 14] }, [])).toBe("app-12-14");
    expect(ruleName({ label: "Needs docs" }, ["needs-docs"])).toBe("needs-docs-2");
    expect(ruleWhere({ id: "x", scope: { repo: "o/app", label: "docs" } })).toBe(
      'app, label "docs"',
    );
  });
});

it("lets the last rule for a whole repository win", () => {
  const rule = (id: string, over: object) => ({
    rule: { id, scope: { repo: "o/app" }, ...over },
    gives: [],
    open: 0,
  });
  const settings = {
    now: "2026-12-23T00:04:00Z",
    rules: [
      rule("list", { only: true, reviewers: { a: { mode: "optional" } } }),
      rule("later", { reviewers: { b: { mode: "required" } } }),
      rule("over", { reviewers: { b: { mode: "off" } }, expires: "2026-12-22T00:00:00Z" }),
    ],
  } as unknown as Settings;
  const of = (name: string) => {
    const over = ruled(settings, "o/app", name);
    return over && [over.rule.id, over.selection.mode];
  };
  expect(of("a")).toEqual(["list", "optional"]);
  expect(of("b")).toEqual(["later", "required"]);
  expect(of("c")).toEqual(["list", "off"]);
  expect(ruled(settings, "o/other", "a")).toBeUndefined();
});

it("writes only what was changed about a reviewer", () => {
  const reviewer = {
    name: "a",
    slots: 1,
    interval: "1m30s",
    estimate_cents: 50,
  } as ReviewerSettings;
  const form = (fields: Record<string, string>) => {
    const data = new FormData();
    const shown = {
      slots: "1",
      interval: "1m30s",
      self_start: "0s",
      lease: "0s",
      cleanup: "keep",
      price: "0.5",
    };
    for (const [name, value] of Object.entries({ ...shown, ...fields })) data.set(name, value);
    return data;
  };
  expect(reviewerChange(reviewer, form({}))).toBeUndefined();
  expect(reviewerChange(reviewer, form({ slots: "0", price: "1.25", lease: "30m0s" }))).toEqual({
    slots: 0,
    cents: 125,
    lease: "30m0s",
  });
});

it("says who merges, and what is under way", () => {
  const says = (note?: string, over: Partial<Pull> = {}) => whoMerges(pull(over), note);
  expect(says()).toContain("A person");
  expect(says("not done: awaiting required reviews")).toBe(
    "crq merges it by itself when everything above is done.",
  );
  expect(says("squash on the next pass")).toContain("in a moment");
  expect(says("part of a stack")).toBe("crq has not merged it: part of a stack.");
  const merging = { reason_code: "merging", reason: "GitHub is merging it." };
  expect(says("GitHub is merging it", merging)).toBe("GitHub is merging it.");
});

describe("the queue", () => {
  it("offers one action, and only one that crq offers", () => {
    const actions = [
      { id: "pause" },
      { id: "fix" },
      { id: "merge" },
      { id: "without", reviewer: "a" },
    ];
    expect(mainAction(pull({ turn: "you", actions }))?.id).toBe("merge");
    expect(mainAction(pull({ turn: "nobody", actions }))?.id).toBe("fix");
    // Ready, and crq is reading it again: no way around a reviewer that has answered.
    const without = [{ id: "without", reviewer: "a" }];
    const ready = pull({ turn: "you", reason_code: "ready_to_merge", actions: without });
    expect(mainAction(ready)).toBeUndefined();
    expect(mainAction(pull({ turn: "nobody", actions: [] }))).toBeUndefined();
    const waiting = {
      name: "a",
      title: "A",
      mode: "required",
      state: "asked",
      findings: 0,
    } as const;
    expect(mainAction(pull({ turn: "reviewer", actions, reviewers: [waiting] }))).toBeUndefined();
    expect(
      mainAction(pull({ turn: "reviewer", actions, reviewers: [{ ...waiting, overdue: true }] }))
        ?.id,
    ).toBe("without");
  });

  it("puts agents that work at the same time on their own rows", () => {
    const rows = stack([
      { from: 5, to: 9 },
      { from: 0, to: 4 },
      { from: 2, to: 6 },
    ]);
    expect(rows.map((r) => [r.from, r.row])).toEqual([
      [0, 0],
      [2, 1],
      [5, 0],
    ]);
  });

  it("lists who waits for a reviewer in the order it is asked", () => {
    const wait = (pr: number, state: string, over = {}) =>
      pull({
        key: `o/app#${pr}`,
        pr,
        reviewers: [{ name: "a", title: "A", mode: "required", state, findings: 0, ...over }],
      });
    const timeline = {
      reviewers: [
        {
          name: "a",
          planned: [{ key: "o/app#3", start: "2026-12-23T00:19:00Z" }, { key: "o/app#2" }],
        },
      ],
    } as Timeline;
    const line = inLine(
      "a",
      [
        wait(1, "asked", { overdue: true }),
        wait(2, "limited"),
        wait(3, "limited"),
        wait(4, "running"),
        wait(5, "clean"),
      ],
      timeline,
    );
    expect(line.map((l) => l.pull.pr)).toEqual([4, 3, 2, 1]);
    // An optional one that never answered keeps nobody waiting.
    expect(inLine("a", [wait(6, "asked", { overdue: true, mode: "optional" })], timeline)).toEqual(
      [],
    );
    expect(line[1].time).toBe("2026-12-23T00:19:00Z");
  });

  it("is read again just after something is due, by the clock of the answer", () => {
    const at = (time: string) => pull({ next: { who: "a", what: "ask", at: time } });
    const now = "2026-12-23T00:04:00Z";
    expect(untilNext(now, [at("2026-12-23T00:05:00Z"), at("2026-12-23T00:04:10Z")])).toBe(12_000);
    expect(untilNext(now, [at("2026-12-23T00:03:00Z"), pull({})])).toBe(60_000);
  });
});
