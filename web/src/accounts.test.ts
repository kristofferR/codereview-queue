import { describe, expect, it } from "vitest";
import {
  byHand,
  isAccountOf,
  markableOwners,
  outLine,
  reach,
  reachSentence,
  repoImpact,
} from "./accounts";
import type { AccountOut, RepoRow } from "./api";
import { span, stamp } from "./time";

const greptile: AccountOut = {
  login: "greptile-apps[bot]",
  name: "greptile",
  account: "kristofferr",
  since: "2026-12-16T15:00:22Z",
  reason: "out of review credits",
  evidence: "kristofferr/selfhq#1890",
  waived_on: ["kristofferR/chatpane", "kristofferR/selfhq", "kristofferR/ha-adjustable-bed"],
  blocked_on: [],
};

const repo = (name: string, over: Partial<RepoRow> = {}) =>
  ({
    repo: name,
    reviewed: true,
    reviewers: ["codex", "greptile"],
    required: ["codex", "greptile"],
    waived: [],
    block_when_out: [],
    ...over,
  }) as RepoRow;

describe("reviewer accounts", () => {
  it("joins a card by login with or without [bot], or by name", () => {
    expect(isAccountOf(greptile, { login: "Greptile-Apps", name: "x" })).toBe(true);
    expect(isAccountOf(greptile, { login: "other[bot]", name: "Greptile" })).toBe(true);
    expect(isAccountOf(greptile, { login: "chatgpt-codex-connector[bot]", name: "codex" })).toBe(
      false,
    );
  });

  it("says what is out, since when, and what it costs", () => {
    expect(stamp(greptile.since)).toBe("16 Dec 15:00 UTC");
    expect(span(greptile.since, Date.parse("2026-12-17T20:00:00Z"))).toBe("29h");
    expect(outLine(greptile)).toBe(
      "out of review credits under kristofferr since 16 Dec 15:00 UTC",
    );
    expect(outLine({ ...greptile, reason: "usage limit reached" })).toMatch(
      /^out \(usage limit reached\) under/,
    );
    expect(reach(greptile, "@greptile")).toBe("waived on 3 repositories, no @greptile posted");
    expect(reach(greptile, "@codex review for consequential defects")).toMatch(/no @codex posted$/);
    expect(reach({ ...greptile, blocked_on: ["kristofferR/x"] }, "@greptile")).toBe(
      "waived on 3 repositories, no @greptile posted · blocking 1",
    );
    expect(reachSentence({ ...greptile, blocked_on: ["kristofferR/x"] })).toBe(
      "Waived on 3 repositories; no trigger posted. x waits for it.",
    );
    const many = ["a", "b", "c", "d", "e", "f"].map((n) => `o/${n}`);
    expect(reachSentence({ ...greptile, blocked_on: many })).toMatch(
      /a, b, c, d and 2 more wait for it\.$/,
    );
  });

  it("keeps a person's reason instead of a notice's", () => {
    const manual = { ...greptile, manual: true, reason: "went quiet", evidence: undefined };
    expect(outLine(manual)).toBe("out of credits under kristofferr since 16 Dec 15:00 UTC");
    expect(byHand(manual)).toBe("marked out by hand: went quiet");
    expect(byHand(greptile)).toBeUndefined();
  });

  it("tells a repository whether it waits or continues, and who still gates it", () => {
    const waived = repo("kristofferR/chatpane", { waived: ["greptile"] });
    expect(repoImpact(greptile, waived)).toBe(
      "Waived here and on selfhq and ha-adjustable-bed. Codex still gates this repo.",
    );

    const blocks = repo("kristofferR/strict", { block_when_out: ["greptile"] });
    const blocked = { ...greptile, blocked_on: ["kristofferR/strict"] };
    expect(repoImpact(blocked, blocks)).toBe(
      "This repository waits for it (If out of credits: Block). Waived on chatpane, selfhq and ha-adjustable-bed.",
    );

    // Block chosen for a reviewer that is only optional here waits for nothing.
    expect(repoImpact({ ...greptile, waived_on: [] }, blocks)).toBe(
      "It is not required here, so nothing waits for it.",
    );

    const last = repo("kristofferR/solo", { required: ["greptile"] });
    expect(repoImpact({ ...greptile, waived_on: [], blocked_on: ["kristofferR/solo"] }, last)).toBe(
      "This repository waits for it: it is the last required reviewer here.",
    );
  });

  it("defaults the account to the one owner that is not out yet", () => {
    const repos = [
      repo("kristofferR/a"),
      repo("KristofferR/b"),
      repo("acme/c"),
      repo("seen/only", { reviewed: false }),
      repo("routed/app", { reviewed: false, v3: true }),
    ];
    const bot = { login: "greptile-apps[bot]", name: "greptile" };
    expect(markableOwners(bot, repos, [])).toEqual(["acme", "kristofferr", "routed"]);
    expect(markableOwners(bot, repos, [greptile])).toEqual(["acme", "routed"]);
  });
});
