import type { AccountOut, RepoRow } from "./api";
import { stamp } from "./time";

/*
 * Reviewer accounts that are out of credits, joined to the cards and rows that
 * show them. A bot's identity travels as data, so nothing here names a bot.
 */

type Reviewer = { login: string; name: string };

/** Logins arrive both with and without GitHub's "[bot]" suffix. */
export function botKey(login: string): string {
  return login
    .trim()
    .toLowerCase()
    .replace(/\[bot\]$/, "");
}

export function isAccountOf(a: AccountOut, bot: Reviewer): boolean {
  return botKey(a.login) === botKey(bot.login) || a.name.toLowerCase() === bot.name.toLowerCase();
}

/** A repository's owner, lowercased the way account keys are. */
export function ownerOf(repo: string): string {
  return (repo.split("/")[0] ?? "").toLowerCase();
}

export function repoName(repo: string): string {
  return repo.split("/").pop() ?? repo;
}

/** "greptile" → "Greptile", for a name that starts a sentence. */
export function displayName(name: string): string {
  return `${name.slice(0, 1).toUpperCase()}${name.slice(1)}`;
}

function count(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

function sameName(a: string, b: string): boolean {
  return a.toLowerCase() === b.toLowerCase();
}

// A fleet can have dozens of repositories; past a handful, a count reads better.
function andList(items: string[], max = 4): string {
  const shown =
    items.length > max + 1 ? [...items.slice(0, max), `${items.length - max} more`] : items;
  return shown.length <= 1
    ? (shown[0] ?? "")
    : `${shown.slice(0, -1).join(", ")} and ${shown[shown.length - 1]}`;
}

/**
 * "out of review credits under kristofferr since 16 Dec 15:00 UTC". A notice
 * that is not about credits keeps its own words: "out (usage limit reached)".
 */
export function outLine(a: AccountOut): string {
  const reason = a.manual ? "" : (a.reason?.trim() ?? "");
  const what = !reason
    ? "out of credits"
    : reason.startsWith("out of")
      ? reason
      : `out (${reason})`;
  return `${what} under ${a.account} since ${stamp(a.since)}`;
}

/** Why a person marked it out, when one did rather than a notice. */
export function byHand(a: AccountOut): string | undefined {
  if (!a.manual) return undefined;
  const reason = a.reason?.trim();
  return reason ? `marked out by hand: ${reason}` : "marked out by hand";
}

// A command can carry a long custom prompt; its @mention is what names it.
function noTrigger(command: string | undefined): string {
  const words = command?.trim().split(/\s+/) ?? [];
  const mention = words[0]?.startsWith("@") ? words[0] : words.join(" ");
  return `no ${mention || "trigger"} posted`;
}

/** The Overview row's detail: "waived on 4 repositories, no @greptile posted · blocking 1". */
export function reach(a: AccountOut, command?: string): string {
  const base = `waived on ${count(a.waived_on.length, "repository", "repositories")}, ${noTrigger(command)}`;
  return a.blocked_on.length > 0 ? `${base} · blocking ${a.blocked_on.length}` : base;
}

/** The Bots card's sentence: "Waived on 4 repositories; no @greptile posted." */
export function reachSentence(a: AccountOut, command?: string): string {
  const base = `Waived on ${count(a.waived_on.length, "repository", "repositories")}; ${noTrigger(command)}.`;
  if (a.blocked_on.length === 0) return base;
  const verb = a.blocked_on.length === 1 ? "waits" : "wait";
  return `${base} ${andList(a.blocked_on.map(repoName))} ${verb} for it.`;
}

/**
 * What an out account means for one repository: whether it waits or continues,
 * and who still gates it when it continues.
 */
export function repoImpact(a: AccountOut, repo: RepoRow): string {
  const here = repo.repo.toLowerCase();
  const others = a.waived_on.filter((r) => r.toLowerCase() !== here).map(repoName);
  const waived = repo.waived.some((n) => sameName(n, a.name));
  if (waived) {
    const gates = repo.required
      .filter((n) => !sameName(n, a.name) && !repo.waived.some((w) => sameName(w, n)))
      .map(displayName);
    const where = `Waived here${others.length > 0 ? ` and on ${andList(others)}` : ""}.`;
    if (gates.length === 0) return where;
    return `${where} ${andList(gates)} still ${gates.length === 1 ? "gates" : "gate"} this repo.`;
  }
  const elsewhere = others.length > 0 ? ` Waived on ${andList(others)}.` : "";
  if (!a.blocked_on.some((r) => r.toLowerCase() === here)) {
    return `It is not required here, so nothing waits for it.${elsewhere}`;
  }
  if (repo.block_when_out.some((n) => sameName(n, a.name))) {
    return `This repository waits for it (If out of credits: Block).${elsewhere}`;
  }
  return `This repository waits for it: it is the last required reviewer here.${elsewhere}`;
}

/**
 * The accounts a reviewer can still be marked out under: every owner with a
 * reviewed repository, less the ones already out. One left is the default.
 * Repositories crq has only seen do not count, since an account covers none of them.
 */
export function markableOwners(bot: Reviewer, repos: RepoRow[], accounts: AccountOut[]): string[] {
  const out = new Set(
    accounts.filter((a) => isAccountOf(a, bot)).map((a) => a.account.toLowerCase()),
  );
  return [...new Set(repos.filter((r) => r.reviewed || r.v3).map((r) => ownerOf(r.repo)))]
    .filter((owner) => owner !== "" && !out.has(owner))
    .sort();
}
