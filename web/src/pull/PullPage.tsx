import { useMutation, useSuspenseQuery } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import clsx from "clsx";
import { type ReactNode, useState } from "react";
import { queries, write } from "../api/client";
import type { Finding, Fix, LogItem, PullPage as Page_, Pull, Reviewer } from "../api/types";
import { Dialog } from "../ui/Dialog";
import {
  Area,
  Button,
  buttonClass,
  Count,
  Dot,
  look,
  Mute,
  Page,
  PullLink,
  Ref,
  State,
  split,
} from "../ui/parts";
import { clock, many, since, span, useNow } from "../ui/time";
import { complain, say } from "../ui/toast";
import { ActionButton, find, mainAction, reread } from "./actions";
import { FixLogDialog } from "./FixLog";
import { details, Prose } from "./prose";

export function PullPage() {
  const { owner, name, pr } = useParams({ from: "/pr/$owner/$name/$pr" });
  const { data } = useSuspenseQuery(queries.pull(`${owner}/${name}`, pr));
  const now = useNow();
  const { pull, body } = data;
  const reviewing = pull.reviewers.some((r) =>
    ["running", "asked", "queued", "limited"].includes(r.state),
  );
  const failed = data.checks.filter((c) => c.state === "fail");
  const waiting = data.checks.filter((c) => c.state !== "fail" && c.state !== "pass");
  const ready = pull.reason_code === "ready_to_merge" || pull.turn === "github";

  return (
    <Page>
      <div className="mx-auto max-w-[760px]">
        <p className="-ml-2">
          <Link to="/" className={buttonClass("quiet")}>
            ← Queue
          </Link>
        </p>
        <header className="mt-2">
          <Mute>
            <Ref at={pull.key} /> by {pull.author}
          </Mute>
          <h1 className="mt-1 mb-2.5 text-[27px] font-bold tracking-[-0.015em] text-balance break-words">
            {pull.title}
          </h1>
          <Standing pull={pull} now={now} />
          {!pull.closed && <Actions pull={pull} />}
        </header>

        {data.summary && <Summary summary={data.summary} />}

        <ol className="mt-8">
          <Step title="Reviews" look={reviewing ? "now" : "done"}>
            <ul className="grid gap-1">
              {pull.reviewers.map((r) => (
                <ReviewerRow key={r.name} reviewer={r} now={now} />
              ))}
            </ul>
          </Step>
          <Step
            title="Problems"
            count={data.findings.length}
            look={data.findings.length ? "bad" : reviewing ? "later" : "done"}
          >
            <Findings pull={pull} findings={data.findings} />
          </Step>
          <Step
            title="Checks"
            look={failed.length ? "bad" : waiting.length ? "now" : "done"}
            count={failed.length || undefined}
          >
            <Checks checks={data.checks} failed={failed} waiting={waiting} />
          </Step>
          <Step
            title={pull.merged ? "Merged" : "Merge"}
            look={pull.merged ? "done" : ready ? "now" : "later"}
            last
          >
            <p>
              {pull.merged
                ? `It is in ${pull.base}.`
                : pull.closed
                  ? "It was closed without a merge."
                  : body.merge?.state === "fix" && body.merge.reason
                    ? `GitHub cannot merge it: ${body.merge.reason}.`
                    : whoMerges(pull, body.auto_merge)}
            </p>
            {body.stack && <Mute>It is part of a stack, so its layers are merged together.</Mute>}
          </Step>
        </ol>

        <div className="mt-2 grid gap-4">
          <Fixes fixes={data.fixes ?? []} now={now} />
          <Rounds data={data} now={now} />
          <Rules rules={data.rules} />
          <Dismissed items={data.dismissed} />
          <Log items={data.log ?? []} now={now} />
        </div>

        <p className="mt-6 text-mute">
          {pull.size && (
            <>
              +{pull.size.additions.toLocaleString("en")} −
              {pull.size.deletions.toLocaleString("en")} in {many(pull.size.files, "file")}
              {". "}
            </>
          )}
          <span className="break-all">{pull.branch}</span> into {pull.base}
          {pull.opened && `, opened ${since(pull.opened, now)} ago`}
          {body.labels.length > 0 && `. Labels: ${body.labels.join(", ")}`}.
        </p>
      </div>
    </Page>
  );
}

/** Who merges it. The note says why crq has not yet, and is left out where people merge. */
export function whoMerges({ reason_code, reason }: Pull, note?: string) {
  if ((reason_code === "merging" || reason_code === "auto_merge") && reason) return reason;
  if (!note) return "A person merges it when everything above is done.";
  if (note.startsWith("not done")) return "crq merges it by itself when everything above is done.";
  if (note.endsWith("on the next pass")) return "crq merges it by itself in a moment.";
  return `crq has not merged it: ${note}.`;
}

function Standing({ pull, now }: { pull: Pull; now: number }) {
  return (
    <p className="text-[1.13em]">
      {pull.turn && <Dot turn={pull.turn} />}
      {pull.reason ?? (pull.merged ? "Merged." : pull.closed ? "Closed." : "")}
      {pull.agent && ` Started ${since(pull.agent.since, now)} ago.`}
      {pull.reason_code === "round_cancelled" && pull.cancelled
        ? ` That was ${since(pull.cancelled, now)} ago.`
        : !pull.agent &&
          pull.turn === "you" &&
          pull.since &&
          ` It has waited for ${since(pull.since, now)}.`}
      {pull.next?.at && Date.parse(pull.next.at) > now && pull.turn === "reviewer" && (
        <Mute> About {clock(pull.next.at, now)}.</Mute>
      )}
      {pull.waits_for && (
        <>
          {" "}
          It waits for{" "}
          <PullLink at={pull.waits_for} className="underline">
            #{split(pull.waits_for).pr}
          </PullLink>
          .
        </>
      )}
      {pull.cancelled && pull.reason_code !== "round_cancelled" && (
        <Mute> The review round of this commit was cancelled.</Mute>
      )}
      {pull.reading && <Mute> crq is reading it again, this is what it last saw.</Mute>}
    </p>
  );
}

function Actions({ pull }: { pull: Pull }) {
  const main = mainAction(pull);
  const rest = (pull.actions ?? []).filter(
    (a) =>
      a !== main &&
      ["pause", "resume", "cancel", "restart", "prioritize", "fix", "release", "merge"].includes(
        a.id,
      ) &&
      // A merge that cannot be done, and nothing to do instead, is only in the way.
      !(a.id === "merge" && a.unavailable && !a.command),
  );
  const people = (pull.actions ?? []).filter(
    (a) => a !== main && ["ask", "without", "with"].includes(a.id),
  );
  const refresh = find(pull, "refresh");
  return (
    <div className="mt-4.5 flex flex-wrap items-center gap-2">
      {main && <ActionButton pull={pull} action={main} look="primary" />}
      {rest.map((action) => (
        <ActionButton key={action.id} pull={pull} action={action} />
      ))}
      {people.length > 0 && (
        <details className="group relative">
          <summary
            className={buttonClass("normal", "list-none [&::-webkit-details-marker]:hidden")}
          >
            Reviewers ▾
          </summary>
          <div className="absolute z-20 mt-1 grid min-w-64 gap-0.5 rounded border border-line bg-panel p-1.5 shadow-xl [&_button]:justify-start">
            {people.map((action) => (
              <ActionButton
                key={`${action.id}${action.reviewer}`}
                pull={pull}
                action={action}
                look="quiet"
              />
            ))}
          </div>
        </details>
      )}
      {refresh && <ActionButton pull={pull} action={refresh} look="quiet" />}
      <a href={pull.url} target="_blank" rel="noreferrer" className={buttonClass("quiet")}>
        GitHub
      </a>
    </div>
  );
}

function Summary({ summary }: { summary: NonNullable<Page_["summary"]> }) {
  return (
    <section className="mt-7 rounded bg-panel px-4 py-3.5" aria-label="What it changes">
      {summary.before && (
        <p>
          <b>Before:</b> {summary.before}
        </p>
      )}
      {summary.after && (
        <p className="mt-1">
          <b>After:</b> {summary.after}
        </p>
      )}
      {summary.points && summary.points.length > 0 && (
        <ul className="mt-2 list-disc pl-5">
          {summary.points.map((point) => (
            <li key={point}>{point}</li>
          ))}
        </ul>
      )}
      {summary.by && <p className="mt-2 text-[0.92em] text-mute">Written by {summary.by}.</p>}
    </section>
  );
}

const BULLET = {
  done: "bg-ok",
  now: "bg-accent",
  bad: "border-[3px] border-nobody",
  later: "border-2 border-parked",
};

function Step({
  title,
  look,
  count,
  last,
  children,
}: {
  title: string;
  look: keyof typeof BULLET;
  count?: number;
  last?: boolean;
  children: ReactNode;
}) {
  return (
    <li className="relative pb-6.5 pl-8 sm:pl-9.5">
      <i aria-hidden className={clsx("absolute top-1 left-1 size-4 rounded-full", BULLET[look])} />
      {!last && <i aria-hidden className="absolute top-6.5 bottom-0.5 left-[11px] w-0.5 bg-line" />}
      <h2 className="mb-1 text-[17px] font-semibold">
        {title} {count ? <Count>{count}</Count> : null}
      </h2>
      {children}
    </li>
  );
}

function ReviewerRow({ reviewer: r, now }: { reviewer: Reviewer; now: number }) {
  const when = r.expected && Date.parse(r.expected) > now ? r.expected : undefined;
  const busy = ["running", "asked", "limited", "queued"].includes(r.state);
  return (
    <li className="flex flex-wrap items-baseline gap-x-3.5">
      <b className="font-semibold">{r.title}</b>
      {r.url ? (
        <a href={r.url} target="_blank" rel="noreferrer" className="hover:underline">
          <State state={r.state} findings={r.findings} />
        </a>
      ) : (
        <State state={r.state} findings={r.findings} />
      )}
      <Mute>
        {[
          r.mode === "optional" && "optional",
          r.state === "limited" && r.asks_at && `can take it at ${clock(r.asks_at, now)}`,
          busy && r.state !== "limited" && r.since && `for ${since(r.since, now)}`,
          when && `answer about ${clock(when, now)}`,
          r.overdue && "should have answered by now",
          busy &&
            r.deadline &&
            `${r.late_action === "skip" ? "crq goes on without it" : r.late_action === "halt" ? "crq stops for you" : "time is up"} at ${clock(r.deadline, now)}`,
        ]
          .filter(Boolean)
          .join(", ")}
      </Mute>
    </li>
  );
}

const SEVERITY: Record<string, [square: string, word: string]> = {
  critical: ["bg-bad", "critical"],
  major: ["bg-bad", "serious"],
  potential: ["bg-nobody", "medium"],
  minor: ["bg-parked", "minor"],
};

export function Findings({ pull, findings }: { pull: Pull; findings: Finding[] }) {
  // What was on screen when it was opened is what gets closed.
  const [open, setOpen] = useState<{ finding: Finding; head: string }>();
  const live = findings.find((f) => f.id === open?.finding.id);
  if (!findings.length) return <Mute>None open.</Mute>;
  return (
    <>
      <ul>
        {findings.map((f) => (
          <FindingRow
            key={f.id}
            pull={pull}
            finding={f}
            onClose={() => setOpen({ finding: f, head: pull.head })}
          />
        ))}
      </ul>
      {open && live && (
        <CloseFinding
          key={offer(open.finding)}
          pull={pull}
          head={open.head}
          finding={open.finding}
          changed={open.head !== pull.head || offer(live) !== offer(open.finding)}
          onAgain={() => setOpen({ finding: live, head: pull.head })}
          onClose={() => setOpen(undefined)}
        />
      )}
    </>
  );
}

const who = (pull: Pull, name: string) =>
  pull.reviewers.find((r) => r.name === name)?.title ?? name;

function FindingRow({
  pull,
  finding: f,
  onClose,
}: {
  pull: Pull;
  finding: Finding;
  onClose: () => void;
}) {
  const [square, word] = look(SEVERITY, f.severity) ?? ["bg-parked", ""];
  const parts = details(f.title, f.text);
  const by = [f.reviewer, ...(f.also ?? []).map((a) => a.reviewer)].map((name) => who(pull, name));
  return (
    <li className="flex gap-3 border-line py-2.5 not-first:border-t">
      <i aria-hidden className={clsx("mt-1.5 size-2.5 flex-none rounded-[2px]", square)} />
      <div className="min-w-0 flex-1">
        <b className="font-semibold break-words">{f.title}</b>
        <p className="text-[0.94em] text-mute">
          {[[...new Set(by)].join(" and "), word, f.earlier && "on an earlier commit"]
            .filter(Boolean)
            .join(", ")}
          {f.path && (
            <>
              {", "}
              <span className="font-mono text-[0.92em] break-all">
                {f.path}
                {f.line ? `:${f.line}` : ""}
              </span>
            </>
          )}
          {f.url && (
            <>
              {", "}
              <a href={f.url} target="_blank" rel="noreferrer" className="underline">
                open on GitHub
              </a>
            </>
          )}
        </p>
        {parts.length > 0 && (
          <details>
            <summary className="mt-0.5 text-[0.94em] text-mute hover:text-ink">Read it</summary>
            <Prose parts={parts} />
          </details>
        )}
      </div>
      {f.actions && f.actions.length > 0 && (
        <Button look="quiet" onClick={onClose}>
          Close it
        </Button>
      )}
    </li>
  );
}

/** What closing it can do, and to what. */
const offer = (f: Finding) => JSON.stringify([f.id, f.actions, f.also?.map((a) => a.id)]);

const WAYS = [
  ["resolve", "It is fixed", "Resolves the thread on GitHub."],
  [
    "decline",
    "It is wrong",
    "Answers the reviewer on GitHub with your reason, and resolves the thread.",
  ],
  ["dismiss", "Ignore it here", "Only crq forgets it, for this commit. GitHub does not change."],
] as const;

/** The ways to close a finding differ in who gets to see it. */
function CloseFinding({
  pull,
  head,
  finding,
  changed,
  onAgain,
  onClose,
}: {
  pull: Pull;
  head: string;
  finding: Finding;
  changed: boolean;
  onAgain: () => void;
  onClose: () => void;
}) {
  const ways = WAYS.filter(([id]) => finding.actions?.some((a) => a.id === id));
  const [how, setHow] = useState<string | undefined>(ways[0]?.[0]);
  const [reason, setReason] = useState("");
  const at = { repo: pull.repo, pr: pull.pr };
  // Reported by several, it may be a thread on GitHub and something only crq knows.
  const ids = [finding, ...(finding.also ?? [])]
    .filter((f) => (how === "dismiss" ? !f.id.startsWith("thread:") : f.thread))
    .map((f) => f.id);
  const mutation = useMutation({
    mutationFn: () =>
      how === "dismiss"
        ? write("dismiss", { ...at, head, findings: ids, reason })
        : write("threads", {
            ...at,
            head,
            threads: ids,
            do: how,
            reason: how === "decline" ? reason : undefined,
          }),
    onSuccess: () => {
      say("Closed.");
      onClose();
    },
    onError: complain,
    onSettled: reread,
  });
  return (
    <Dialog title="Close this problem" onClose={onClose}>
      <p>{finding.title}</p>
      <form
        className="grid gap-4"
        onSubmit={(event) => {
          event.preventDefault();
          if (!changed) mutation.mutate();
        }}
      >
        <fieldset className="grid gap-2">
          <legend className="sr-only">How</legend>
          {ways.map(([id, label, hint]) => (
            <label key={id} className="flex cursor-pointer gap-3 rounded border border-line p-3">
              <input
                type="radio"
                name="how"
                className="mt-1 accent-accent"
                checked={how === id}
                onChange={() => setHow(id)}
              />
              <span>
                <b className="block font-semibold">{label}</b>
                <Mute>{hint}</Mute>
              </span>
            </label>
          ))}
        </fieldset>
        {how !== "resolve" && (
          <label className="grid gap-1">
            <b className="font-semibold">Why</b>
            <Area required value={reason} onChange={(event) => setReason(event.target.value)} />
          </label>
        )}
        {changed ? (
          <p role="alert" className="flex flex-wrap items-center gap-3">
            It changed while this was open.
            <Button onClick={onAgain}>Look again</Button>
          </p>
        ) : (
          <Button type="submit" look="primary" disabled={mutation.isPending || !how}>
            Close it
          </Button>
        )}
      </form>
    </Dialog>
  );
}

function Checks({
  checks,
  failed,
  waiting,
}: {
  checks: Page_["checks"];
  failed: Page_["checks"];
  waiting: Page_["checks"];
}) {
  if (!checks.length) return <Mute>There are none.</Mute>;
  const open = [...failed, ...waiting];
  const passed = checks.length - open.length;
  return (
    <ul className="grid gap-1">
      {open.map((c) => (
        <li key={`${c.app}/${c.name}`} className="flex flex-wrap gap-x-3.5">
          {c.url ? (
            <a
              href={c.url}
              target="_blank"
              rel="noreferrer"
              className="font-semibold hover:underline"
            >
              {c.name}
            </a>
          ) : (
            <b className="font-semibold">{c.name}</b>
          )}
          <span className={c.state === "fail" ? "text-bad" : "text-reviewer"}>
            {c.state === "fail" ? "failed" : c.state === "pending" ? "is running" : c.state}
          </span>
        </li>
      ))}
      {passed > 0 && (
        <li>
          {open.length
            ? `${passed} passed.`
            : passed === 1
              ? "It passed."
              : `All ${passed} passed.`}
        </li>
      )}
    </ul>
  );
}

const More = ({
  title,
  count,
  open,
  children,
}: {
  title: string;
  count?: number;
  open?: boolean;
  children: ReactNode;
}) => (
  <details open={open || undefined}>
    <summary className="font-semibold">
      {title} {count !== undefined && <Count>{count}</Count>}
    </summary>
    <div className="mt-2 pl-4">{children}</div>
  </details>
);

const RESULT: Record<string, [tone: string, words: string]> = {
  running: ["text-reviewer", "is at it"],
  pushed: ["text-ok", "pushed a fix"],
  nothing: ["text-mute", "changed nothing"],
  failed: ["text-bad", "failed"],
  asked: ["text-nobody", "had a question"],
  interrupted: ["text-bad", "was interrupted"],
};

/** What the fixer did here. An agent that a person started is in the log below. */
function Fixes({ fixes, now }: { fixes: Fix[]; now: number }) {
  const [reading, setReading] = useState<Fix>();
  if (!fixes.length) return null;
  return (
    <More title="Automatic fixes" count={fixes.length} open={fixes[0].result === "running"}>
      <ul className="grid gap-2.5">
        {fixes.map((fix) => {
          const [tone, words] = look(RESULT, fix.result) ?? ["text-mute", fix.result];
          return (
            <li key={fix.receipt} className="flex flex-wrap items-baseline justify-between gap-x-3">
              <div>
                <span>{fix.model || fix.runner}</span> <span className={tone}>{words}</span>{" "}
                <Mute>
                  {since(fix.started, now)} ago
                  {fix.ended && `, after ${span(Date.parse(fix.ended) - Date.parse(fix.started))}`}
                  {fix.effort && `, ${fix.effort} effort`}
                  {fix.thread && ", in a T3 thread"}
                </Mute>
                {fix.text && <p>{fix.text}</p>}
              </div>
              {fix.log && (
                <Button look="quiet" onClick={() => setReading(fix)}>
                  {fix.result === "running" ? "Follow it" : "Read its log"}
                </Button>
              )}
            </li>
          );
        })}
      </ul>
      {reading && <FixLogDialog receipt={reading.receipt} onClose={() => setReading(undefined)} />}
    </More>
  );
}

function Rounds({ data, now }: { data: Page_; now: number }) {
  if (!data.rounds.length) return null;
  return (
    <More title="Rounds" count={data.rounds.length}>
      <ul className="grid gap-2.5">
        {data.rounds.map((round) => (
          <li key={round.commit}>
            <p>
              <a
                href={`${data.pull.url}/commits/${round.commit}`}
                target="_blank"
                rel="noreferrer"
                className="font-mono text-[0.92em] hover:underline"
              >
                {round.commit.slice(0, 8)}
              </a>{" "}
              <Mute>
                {round.current ? "the current commit" : ""}
                {round.started && `${round.current ? ", " : ""}${since(round.started, now)} ago`}
                {round.cancelled && `, cancelled ${since(round.cancelled, now)} ago`}
              </Mute>
            </p>
            <ul>
              {round.reviews.map((r) => (
                <li key={r.reviewer} className="flex flex-wrap gap-x-3">
                  <span>{who(data.pull, r.reviewer)}</span>
                  <State state={r.state} findings={r.findings} />
                  {r.asked && r.answered && (
                    <Mute>after {span(Date.parse(r.answered) - Date.parse(r.asked))}</Mute>
                  )}
                </li>
              ))}
            </ul>
          </li>
        ))}
      </ul>
      {data.rounds_limit && (
        <p className="mt-2 text-mute">
          crq stops after {data.rounds_limit} rounds and asks a person.
        </p>
      )}
    </More>
  );
}

function Rules({ rules }: { rules: Page_["rules"] }) {
  if (!rules.length) return null;
  return (
    <More title="Rules that apply" count={rules.length}>
      <ol className="grid gap-2">
        {rules.map((rule) => (
          <li key={rule.id}>
            <b className="font-semibold">
              {rule.scope.prs
                ? "This pull request"
                : rule.scope.label || rule.scope.branch || rule.scope.author || rule.scope.stack
                  ? `Rule "${rule.id}"`
                  : rule.scope.repo
                    ? split(rule.scope.repo).name
                    : "Everywhere"}
            </b>
            : {rule.gives.join(". ")}.{rule.expires && ` Until ${clock(rule.expires)}.`}
          </li>
        ))}
      </ol>
      <p className="mt-2 text-mute">A later one wins.</p>
    </More>
  );
}

function Dismissed({ items }: { items: Page_["dismissed"] }) {
  if (!items.length) return null;
  return (
    <More title="Ignored problems" count={items.length}>
      <ul className="grid gap-1.5">
        {items.map((item) => (
          <li key={item.id}>
            {item.title ?? item.id} {item.reason && <Mute>{item.reason}</Mute>}
          </li>
        ))}
      </ul>
    </More>
  );
}

function Log({ items, now }: { items: LogItem[]; now: number }) {
  if (!items.length) return null;
  return (
    <More title="What crq did">
      <ul className="grid gap-1">
        {items.map((item) => (
          <li key={item.seq} className="grid grid-cols-[88px_minmax(0,1fr)] gap-3">
            <Mute className="tabular-nums">{clock(item.at, now)}</Mute>
            <span className={item.level === "bad" ? "text-bad" : undefined}>{item.text}</span>
          </li>
        ))}
      </ul>
    </More>
  );
}
