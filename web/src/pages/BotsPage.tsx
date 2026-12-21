import { Link } from "@tanstack/react-router";
import { useState } from "react";
import {
  byHand,
  displayName,
  isAccountOf,
  markableOwners,
  outLine,
  reachSentence,
} from "../accounts";
import { act } from "../actions";
import type { AccountOut, BotCard, RepoRow, Snapshot } from "../api";
import { Confirm } from "../Confirm";
import { ago, span, useNow } from "../time";
import { BotIcon, Pill, PRLink } from "../ui";
import { useOperation } from "../useOperation";

/* ------------------------------------------------------------------- Bots */

const STATUS: Record<
  string,
  { tone: "ok" | "warn" | "bad" | "mut" | "acc"; label: string; note: string }
> = {
  working: { tone: "ok", label: "Working", note: "crq saw it answer here in the last week" },
  quiet: { tone: "warn", label: "Quiet", note: "crq saw it answer once, but not lately" },
  silent: {
    tone: "bad",
    label: "Never answered",
    note:
      "crq has asked it and never seen an answer — most likely it is not set up on this account, " +
      "and every trigger crq posts for it is a comment nobody reads",
  },
  unverified: {
    tone: "mut",
    label: "Not verified",
    note:
      "enabled, but crq has no evidence either way yet — it records a bot's answers only as it " +
      "observes rounds, so this is normal for a while after an upgrade",
  },
  off: { tone: "mut", label: "Not enabled", note: "crq does not ask for its review on this fleet" },
};

/**
 * The review-bot guide.
 *
 * Deliberately NOT a control surface. Which bots run is a property of a
 * repository (its Reviewers card) or of the fleet default (Settings), and
 * offering the same switch a third time here would mean three places to look
 * for one answer. This page exists for the question those pages cannot answer:
 * what IS this bot, what does it cost, and is it actually set up.
 *
 * "Set up" is the honest part. crq cannot ask any vendor whether you have an
 * account — it can only report what it has seen the bot do here. A bot enabled
 * by a default nobody chose, on an account nobody has, is precisely the case
 * that looks configured and reviews nothing, so it gets its own status rather
 * than being folded into "enabled".
 *
 * The one control here is a reviewer's account. Credits belong to the vendor
 * account, not to any repository, so marking one out or back is a fleet fact
 * that every repository under that owner follows.
 */
export function BotsPage({
  bots,
  accounts,
  repos,
  onSnapshot,
}: {
  bots: BotCard[];
  accounts: AccountOut[];
  repos: RepoRow[];
  onSnapshot?: (s: Snapshot) => void;
}) {
  const now = useNow(5000);
  const [marking, setMarking] = useState<BotCard | null>(null);
  const [warning, setWarning] = useState<string | null>(null);
  const { run, running: busy, error, clearError } = useOperation();

  const setOut = (reviewer: string, account: string, out: boolean, reason = "") => {
    setWarning(null);
    run(act("account", { reviewer, account, out, reason: reason || undefined }), {
      onSuccess: ({ snapshot, warning: nextWarning }) => {
        onSnapshot?.(snapshot);
        setWarning(nextWarning ?? null);
        setMarking(null);
      },
    });
  };

  return (
    <main className="mx-auto max-w-[1120px] px-6 pt-5 pb-16">
      <h1 className="text-xl font-[650] tracking-tight">Review bots</h1>
      <p className="mt-1 max-w-[760px] text-[13.5px] text-mut">
        Every reviewer crq knows how to drive. Status is what crq itself recorded — a trigger it
        posted, a claim it observed — never a status read from the vendor, which none of them
        offers. To change which bots run, use a repository's <b>Reviewers</b> card, or the fleet
        default under <b>Settings</b>.
      </p>
      {error && !marking && (
        <div
          role="alert"
          className="mt-3 rounded-[10px] border border-bad-edge bg-bad-bg px-4 py-2.5 text-[13px] text-bad"
        >
          {error}
        </div>
      )}
      {warning && (
        <div
          role="status"
          className="mt-3 rounded-[10px] border border-warn-edge bg-warn-bg px-4 py-2.5 text-[13px] text-warn"
        >
          {warning}
        </div>
      )}

      <div className="mt-4 grid grid-cols-2 gap-4 max-[940px]:grid-cols-1">
        {bots.map((b) => {
          const st = STATUS[b.status] ?? STATUS.off;
          // An account that is out says more than the bot's usual status, and
          // it is the one thing on this page you can act on.
          const out = accounts.filter((a) => isAccountOf(a, b));
          const markable =
            b.enabled &&
            !b.primary &&
            b.configurable &&
            markableOwners(b, repos, accounts).length > 0;
          return (
            <section
              key={b.login}
              className={`flex flex-col rounded-[10px] border bg-card shadow-card ${
                b.enabled ? "border-edge" : "border-dashed border-edge"
              }`}
            >
              <header className="flex items-start gap-3 px-5 pt-4">
                <BotIcon login={b.login} name={b.name} size={38} />
                <div className="min-w-0">
                  <h2 className="text-base font-[650]">{b.name}</h2>
                  <div className="text-xs text-faint">
                    {b.primary ? "primary reviewer" : "co-reviewer"} ·{" "}
                    {b.metered ? "spends the shared quota" : "free, no crq quota"}
                  </div>
                </div>
                {out.length > 0 ? (
                  <span
                    className="ml-auto shrink-0"
                    title={`Out under ${out.map((a) => a.account).join(", ")}. crq continues without it, except where a repository blocks or has no other required reviewer.`}
                  >
                    <Pill tone="bad">Out of credits</Pill>
                  </span>
                ) : (
                  <span className="ml-auto shrink-0" title={st.note}>
                    <Pill tone={st.tone}>{st.label}</Pill>
                  </span>
                )}
              </header>

              <div className="flex-1 px-5 pt-3 text-[13px] text-mut">
                {out.map((a) => (
                  <OutNote key={a.account} account={a} command={b.command} now={now} />
                ))}
                {b.pitch && <p>{b.pitch}</p>}
                {b.cost && (
                  <p className="mt-2">
                    <span className="text-faint">Cost — </span>
                    {b.cost}
                    {b.prices_checked_at && (
                      <span className="text-faint"> (checked {b.prices_checked_at})</span>
                    )}
                  </p>
                )}
                {b.suggested && b.because && (
                  <p className="mt-2 rounded-lg border border-ok-edge bg-ok-bg px-2.5 py-1.5 text-[12.5px] text-ok">
                    <b>Suggested here</b> — {b.because}.
                  </p>
                )}
                {b.suited_to && (
                  <p className="mt-2 rounded-lg border border-acc-edge bg-acc-bg px-2.5 py-1.5 text-[12.5px] text-acc">
                    Worth it for {b.suited_to}.
                  </p>
                )}

                <p className="mt-2.5 text-[12.5px] text-faint">
                  {st.note}
                  {b.last_seen &&
                    b.seen_on &&
                    (() => {
                      const [repo = "", number = ""] = b.seen_on.split("#");
                      const pr = Number(number);
                      if (!repo || !Number.isInteger(pr) || pr <= 0) return null;
                      return (
                        <>
                          {" — last on "}
                          <PRLink repo={repo} pr={pr} /> {ago(b.last_seen, now)}
                        </>
                      );
                    })()}
                  {b.repo_count > 0 && ` · ${b.repo_count} repo override(s) name it`}
                </p>

                {b.status === "silent" && b.last_asked && (
                  <p className="mt-2 rounded-lg border border-bad-edge bg-bad-bg px-2.5 py-1.5 text-[12.5px] text-bad">
                    Last asked {ago(b.last_asked, now)} and it has never answered. Turn it off on
                    the repositories that use it, or finish setting it up — until then crq posts a
                    trigger comment on every round and waits out the grace period for nothing.
                  </p>
                )}

                {b.status !== "working" && (b.setup?.length ?? 0) > 0 && (
                  <details className="mt-2.5 rounded-lg border border-edge bg-[#FBFBFC] px-2.5 py-1.5">
                    <summary className="cursor-pointer text-[12.5px] font-[550]">
                      Setting it up
                    </summary>
                    <ol className="mt-1.5 list-decimal pl-4 text-[12.5px]">
                      {b.setup?.map((step) => (
                        <li key={step} className="py-0.5">
                          {step}
                        </li>
                      ))}
                    </ol>
                  </details>
                )}
              </div>

              <footer className="mt-3 flex flex-wrap items-center gap-3 border-t border-[#EEF0F3] px-5 py-2.5 text-[12.5px]">
                {out.map((a) => (
                  <button
                    key={a.account}
                    type="button"
                    disabled={busy}
                    onClick={() => setOut(a.name, a.account, false)}
                    title={`${displayName(a.name)} is required again on every repository under ${a.account}`}
                    className="rounded-lg bg-ink px-2.5 py-1 text-[12px] font-semibold text-white hover:bg-[#2E3C4E] disabled:opacity-45"
                  >
                    {out.length > 1 ? `Credits are back under ${a.account}` : "Credits are back"}
                  </button>
                ))}
                {out.length > 0 && b.site && (
                  <a
                    href={b.site}
                    target="_blank"
                    rel="noreferrer"
                    className="text-acc hover:underline"
                  >
                    Add credits ↗
                  </a>
                )}
                {out.length === 0 && b.site && (
                  <a
                    href={b.site}
                    target="_blank"
                    rel="noreferrer"
                    className="text-acc hover:underline"
                  >
                    {b.status === "off" || b.status === "unverified" ? "Sign up ↗" : "Vendor ↗"}
                  </a>
                )}
                {out.length === 0 && b.docs && (
                  <a
                    href={b.docs}
                    target="_blank"
                    rel="noreferrer"
                    className="text-acc hover:underline"
                  >
                    Docs ↗
                  </a>
                )}
                {markable && (
                  <button
                    type="button"
                    onClick={() => {
                      clearError();
                      setMarking(b);
                    }}
                    title="for a reviewer that went quiet without saying why"
                    className="text-mut hover:text-ink hover:underline"
                  >
                    Mark out of credits
                  </button>
                )}
                <Link to="/repos" className="ml-auto text-mut hover:underline">
                  {out.length > 0
                    ? "Where it runs →"
                    : b.enabled
                      ? "Choose where it runs →"
                      : "Turn it on →"}
                </Link>
              </footer>
            </section>
          );
        })}
      </div>

      <p className="mt-4 max-w-[760px] text-[12px] text-faint">
        Links go straight to each vendor. There are no referral links here: if any are added they
        will say so on the link itself, and suggestions will stay based on what fits your setup
        rather than on what pays.
      </p>

      {marking && (
        <MarkOut
          bot={marking}
          owners={markableOwners(marking, repos, accounts)}
          busy={busy}
          error={error}
          onConfirm={(account, reason) => setOut(marking.name, account, true, reason)}
          onCancel={() => {
            setMarking(null);
            clearError();
          }}
        />
      )}
    </main>
  );
}

/** One out account on a bot's card: since when, where it said so, and where crq goes on without it. */
function OutNote({
  account: a,
  command,
  now,
}: {
  account: AccountOut;
  command?: string;
  now: number;
}) {
  const [repo = "", number = ""] = (a.evidence ?? "").split("#");
  const pr = Number(number);
  const line = outLine(a);
  const manual = byHand(a);
  return (
    <>
      <p className="rounded-lg border border-bad-edge bg-bad-bg px-2.5 py-1.5 text-[12.5px] text-bad">
        {line.slice(0, 1).toUpperCase()}
        {line.slice(1)} ({span(a.since, now)}){manual && `, ${manual}`}.
        {repo && Number.isInteger(pr) && pr > 0 && (
          <>
            {" "}
            Notice on <PRLink repo={repo} pr={pr} />.
          </>
        )}{" "}
        {reachSentence(a, command)}
      </p>
      <p className="mt-1.5 mb-2.5 text-[12.5px] text-mut">
        Comes back by itself the next time {displayName(a.name)} answers anywhere under {a.account},
        for example its own review when a pull request opens.
      </p>
    </>
  );
}

/**
 * Marks a reviewer's account out by hand, for one that went quiet without a
 * notice. One account is the default; several mean you say which.
 */
function MarkOut({
  bot,
  owners,
  busy,
  error,
  onConfirm,
  onCancel,
}: {
  bot: BotCard;
  owners: string[];
  busy: boolean;
  error: string | null;
  onConfirm: (account: string, reason: string) => void;
  onCancel: () => void;
}) {
  const [picked, setAccount] = useState("");
  // The list can change while the dialog is open: keep a pick only while
  // it is still eligible, and take the only owner left.
  const account = owners.includes(picked) ? picked : owners.length === 1 ? (owners[0] ?? "") : "";
  return (
    <Confirm
      title={`Mark ${bot.name} out of credits?`}
      body={
        <>
          crq stops asking {displayName(bot.name)} under <b>{account || "the account you pick"}</b>{" "}
          and continues without it until it answers again or you restore it. A repository that
          blocks while it is out, or has no other required reviewer, waits for it instead.
        </>
      }
      fields={
        owners.length > 1 && (
          <label className="mt-3 block">
            <span className="text-[12.5px] font-medium">Account</span>
            <select
              value={account}
              onChange={(e) => setAccount(e.target.value)}
              className="mt-1 w-full rounded-lg border border-edge bg-[#FBFBFC] px-2.5 py-1.5 text-[13px]"
            >
              <option value="" disabled>
                Choose an owner…
              </option>
              {owners.map((owner) => (
                <option key={owner} value={owner}>
                  {owner}
                </option>
              ))}
            </select>
          </label>
        )
      }
      optionalReason
      reasonLabel="Reason (optional)"
      confirmLabel="Mark out of credits"
      confirmDisabled={account === ""}
      busy={busy}
      error={error}
      onConfirm={(reason) => onConfirm(account, reason)}
      onCancel={onCancel}
    />
  );
}
