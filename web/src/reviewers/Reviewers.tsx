import { useQuery, useSuspenseQueries } from "@tanstack/react-query";
import { useNavigate, useSearch } from "@tanstack/react-router";
import clsx from "clsx";
import { type ReactNode, useState } from "react";
import { queries } from "../api/client";
import type { Change, Pull, ReviewerNow, ReviewerSettings, Settings, Timeline } from "../api/types";
import { ActionButton, find } from "../pull/actions";
import { reviewerLine } from "../queue/Queue";
import { useWrite } from "../repos/edits";
import {
  Button,
  Command,
  Count,
  Facts,
  Field,
  headline,
  Input,
  Lamp,
  look,
  Mute,
  PullLink,
  Ref,
  Select,
} from "../ui/parts";
import { clock, day, duration, seconds, since, useNow } from "../ui/time";
import { say } from "../ui/toast";
import { Timetable } from "./Timetable";

const WORD: Record<string, string> = {
  ready: "Working",
  busy: "Reading",
  limited: "Waiting for its allowance",
  out: "Cannot review",
  unused: "Not in use",
};

export function Reviewers() {
  const [{ data: dashboard }, { data: settings }] = useSuspenseQueries({
    queries: [queries.dashboard(), queries.settings()],
  });
  // The rest of the page is of use without it.
  const { data: timeline } = useQuery(queries.timeline());
  const { name } = useSearch({ from: "/reviewers" });
  const navigate = useNavigate({ from: "/reviewers" });
  const used = (r: ReviewerSettings) => r.required_in + r.optional_in;
  const all = [...settings.reviewers].sort((a, b) => used(b) - used(a));
  const chosen = all.find((r) => r.name === name) ?? all[0];
  const now = useNow();
  return (
    <main>
      {timeline && (
        <Timetable timeline={timeline} reviewers={dashboard.reviewers} pulls={dashboard.pulls} />
      )}
      <div className="mx-auto grid max-w-[1400px] gap-x-8 gap-y-5 px-3.5 py-5 sm:px-6 md:grid-cols-[210px_minmax(0,1fr)]">
        <nav aria-label="Reviewers" className="flex gap-1 overflow-x-auto md:flex-col">
          {all.map((r) => (
            <button
              key={r.name}
              type="button"
              aria-current={r === chosen}
              onClick={() => navigate({ search: { name: r.name }, replace: true })}
              className={clsx(
                "rounded px-2.5 py-2 text-left whitespace-nowrap",
                r === chosen ? "bg-panel" : "hover:bg-sunk",
              )}
            >
              <Lamp state={r.state} />
              <b className="font-semibold">{r.title}</b>
              <Mute className="ml-[17px] hidden text-[0.92em] md:block">
                {look(WORD, r.state) ?? r.state}
              </Mute>
            </button>
          ))}
        </nav>
        {chosen && (
          <One
            key={chosen.name}
            reviewer={chosen}
            state={dashboard.reviewers.find((r) => r.name === chosen.name)}
            pulls={dashboard.pulls}
            timeline={timeline}
            settings={settings}
            now={now}
          />
        )}
      </div>
    </main>
  );
}

/** Who waits for a reviewer, in the order they are asked. */
export function inLine(name: string, pulls: Pull[], timeline?: Timeline) {
  const order = timeline?.reviewers.find((r) => r.name === name)?.planned ?? [];
  const waiting = new Set(["running", "asked", "limited", "queued", "late", "silent", "awaited"]);
  return pulls
    .flatMap((pull) => {
      const r = pull.reviewers.find((one) => one.name === name);
      if (!r || !waiting.has(r.state)) return [];
      const at = order.findIndex((p) => p.key === pull.key);
      const late = r.overdue || r.state === "late" || r.state === "silent";
      // It may never answer, and nothing waits for it.
      if (late && r.mode === "optional") return [];
      const busy = r.state === "running" || r.state === "asked";
      return [
        {
          pull,
          late,
          busy,
          time: order[at]?.start ?? r.asks_at,
          rank: late ? 2e6 : busy ? -1 : at < 0 ? 1e6 : at,
        },
      ];
    })
    .sort((a, b) => a.rank - b.rank);
}

const Number_ = ({ title, children, of }: { title: string; children: ReactNode; of?: string }) => (
  <div>
    <dt className="text-mute">{title}</dt>
    <dd className="text-[26px] leading-tight font-[650] tabular-nums">
      {children} {of && <span className="text-[15px] font-normal text-mute">{of}</span>}
    </dd>
  </div>
);

function One({
  reviewer: r,
  state,
  pulls,
  timeline,
  settings,
  now,
}: {
  reviewer: ReviewerSettings;
  state?: ReviewerNow;
  pulls: Pull[];
  timeline?: Timeline;
  settings: Settings;
  now: number;
}) {
  const line = inLine(r.name, pulls, timeline);
  const used = r.required_in + r.optional_in;
  return (
    <section>
      <h1 className="text-[28px] font-bold tracking-[-0.015em]">{r.title}</h1>
      <p className="text-[1.13em]">{state ? sentence(state, now) : r.about?.pitch}</p>
      <dl className="my-4.5 flex flex-wrap gap-x-11 gap-y-3.5">
        {r.usual && <Number_ title="Usual answer">{seconds(r.usual.median_seconds)}</Number_>}
        {r.usual?.slow_seconds !== undefined && (
          <Number_ title="Slow answer">{seconds(r.usual.slow_seconds)}</Number_>
        )}
        <Number_ title="Used in" of={`of ${settings.repositories.length}`}>
          {used}
        </Number_>
        {r.required_in > 0 && <Number_ title="Has to answer in">{r.required_in}</Number_>}
      </dl>

      <Accounts reviewer={r} now={now} />

      {(state || line.length > 0) && (
        <>
          <h2 className="mt-6 mb-1.5 text-lg font-semibold">
            In line <Count>{line.length}</Count>
          </h2>
          {line.length ? (
            <ol>
              {line.map(({ pull, late, busy, time }, i) => {
                const front = find(pull, "prioritize");
                return (
                  <li
                    key={pull.key}
                    className="grid min-h-11 grid-cols-[62px_minmax(0,1fr)] items-center gap-x-3 gap-y-0.5 border-t border-line py-2 sm:grid-cols-[62px_minmax(0,1fr)_200px_130px]"
                  >
                    <b className={clsx("font-semibold tabular-nums", late && "text-bad")}>
                      {late ? "late" : busy ? "now" : time ? clock(time, now) : "later"}
                    </b>
                    <PullLink at={pull.key}>{headline(pull.title)}</PullLink>
                    <Mute className="max-sm:col-start-2">
                      <Ref at={pull.key} />
                    </Mute>
                    <span className="max-sm:col-start-2">
                      {front && i > 0 && !late && !busy && (
                        <ActionButton pull={pull} action={front} look="quiet" />
                      )}
                    </span>
                  </li>
                );
              })}
            </ol>
          ) : (
            <Mute>Nobody is waiting.</Mute>
          )}
        </>
      )}

      <About reviewer={r} now={now} />
      <HowAsked reviewer={r} />
    </section>
  );
}

function sentence(r: ReviewerNow, now: number) {
  const line = reviewerLine({ ...r, waiting: 0 }, now);
  if (r.state === "out") return "Its account cannot review. Pull requests go on without it.";
  if (r.state === "limited")
    return r.until
      ? `Used up its allowance. Free again at ${clock(r.until, now)}.`
      : "Used up its allowance.";
  if (r.state === "busy") return "Reading as many as it can at a time.";
  return r.usual ? `Working. Usually ${line}.` : "Working.";
}

/** The reason itself, without how it got there. */
export function outage(reason = "") {
  const text = reason.replace(/^marked out by hand:\s*/i, "") || "cannot review";
  return text[0].toUpperCase() + text.slice(1);
}

function Accounts({ reviewer: r, now }: { reviewer: ReviewerSettings; now: number }) {
  const write = useWrite("Saved.");
  const used = r.required_in + r.optional_in > 0;
  if (!used && !r.accounts.some((a) => a.out)) return null;
  const several = r.accounts.length > 1;
  return (
    <ul className="grid gap-2">
      {r.accounts.map((a) => (
        <li key={a.owner} className="flex flex-wrap items-center gap-x-4 gap-y-1.5">
          {several && <b className="font-semibold">{a.owner}</b>}
          {a.out && (
            <span>
              {outage(a.reason)}
              {a.since && ` since ${day(a.since)}`}
              {a.by_hand && ", marked by hand"}.{" "}
              {a.evidence && (
                <PullLink at={a.evidence} className="underline">
                  Seen here
                </PullLink>
              )}
            </span>
          )}
          <Button
            disabled={write.isPending}
            onClick={() =>
              write.mutate([
                {
                  account: {
                    reviewer: r.name,
                    owner: a.owner,
                    out: !a.out,
                    reason: a.out ? undefined : "marked in the dashboard",
                  },
                },
              ])
            }
          >
            {a.out ? "It works again" : several ? `Mark as out for ${a.owner}` : "Mark as out"}
          </Button>
          {a.out && a.since && <Mute>{since(a.since, now)} ago</Mute>}
        </li>
      ))}
    </ul>
  );
}

function About({ reviewer: r, now }: { reviewer: ReviewerSettings; now: number }) {
  const about = r.about;
  const used = r.required_in + r.optional_in > 0;
  return (
    <details className="mt-7" open={!used}>
      <summary className="text-lg font-semibold">About {r.title}</summary>
      <div className="mt-3 grid max-w-[720px] gap-4">
        <Facts
          rows={[
            used && !!about?.pitch && ["What it is", about.pitch],
            !!about?.cost && ["Costs", about.cost],
            !!about?.suited_to && ["Good for", about.suited_to],
            !!r.login && ["On GitHub", r.login],
            !!r.last_answer && [
              "Last answer",
              <PullLink key="last" at={r.last_answer.key} className="underline">
                {since(r.last_answer.at, now)} ago in <Ref at={r.last_answer.key} />
              </PullLink>,
            ],
          ]}
        />
        {about?.setup && about.setup.length > 0 && (
          <div>
            <h3 className="mb-1.5 font-semibold">Set it up</h3>
            <ol className="grid list-decimal gap-1.5 pl-5">
              {about.setup.map((step) => (
                <li key={step}>{step}</li>
              ))}
            </ol>
          </div>
        )}
        <p className="flex flex-wrap gap-x-4 text-mute">
          {about?.site && (
            <a href={about.site} target="_blank" rel="noreferrer" className="underline">
              Website
            </a>
          )}
          {about?.docs && (
            <a href={about.docs} target="_blank" rel="noreferrer" className="underline">
              Documentation
            </a>
          )}
          {about?.checked && <span>Prices checked {day(about.checked)}.</span>}
        </p>
      </div>
    </details>
  );
}

const CLEANUP: [NonNullable<ReviewerSettings["cleanup"]>, string][] = [
  ["keep", "stay as they are"],
  ["minimize", "are folded on GitHub"],
  ["delete", "are deleted"],
];
const INTERVALS = ["0s", "30s", "1m0s", "1m30s", "3m0s", "5m0s"];
const STARTS = ["0s", "2m0s", "5m0s", "10m0s", "20m0s"];
const LEASES = ["0s", "15m0s", "30m0s", "2h0m0s"];

/** A few usual durations, and the one it has. */
const Pick = ({
  name,
  value = "0s",
  options,
  zero,
}: {
  name: string;
  value?: string;
  options: string[];
  zero: string;
}) => (
  <Select name={name} defaultValue={value}>
    {[...new Set([...options, value])].map((d) => (
      <option key={d} value={d}>
        {d === "0s" ? zero : duration(d)}
      </option>
    ))}
  </Select>
);

type ReviewerPatch = Omit<Extract<Change, { reviewer: unknown }>["reviewer"], "name">;

/** The fields that a person changed, and nothing else. */
export function reviewerChange(r: ReviewerSettings, form: FormData): ReviewerPatch | undefined {
  const text = (name: string) => String(form.get(name) ?? "").trim();
  const price = text("price");
  const next: ReviewerPatch = {
    slots: Number(text("slots")),
    cents: price ? Math.round(Number(price) * 100) : undefined,
    interval: text("interval"),
    self_start: text("self_start"),
    lease: text("lease"),
    cleanup: text("cleanup") as ReviewerSettings["cleanup"],
    command: text("command"),
    model: text("model"),
    effort: text("effort"),
  };
  const now: ReviewerPatch = {
    ...r,
    slots: r.slots ?? 0,
    cents: r.estimate_cents,
    interval: r.interval ?? "0s",
    self_start: r.self_start ?? "0s",
    lease: r.lease ?? "0s",
    cleanup: r.cleanup ?? "keep",
  };
  const names = Object.keys(next) as (keyof ReviewerPatch)[];
  // An empty field is one this form does not show, or nothing to say.
  const changed = names.filter(
    (name) => next[name] !== undefined && next[name] !== "" && next[name] !== now[name],
  );
  return changed.length ? Object.fromEntries(changed.map((name) => [name, next[name]])) : undefined;
}

function HowAsked({ reviewer: r }: { reviewer: ReviewerSettings }) {
  const write = useWrite("Saved.");
  const [open, setOpen] = useState(false);
  return (
    <details className="mt-5" open={open} onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary className="text-lg font-semibold">How crq asks it</summary>
      <form
        key={JSON.stringify([
          r.self_start,
          r.lease,
          r.slots,
          r.interval,
          r.command,
          r.cleanup,
          r.estimate_cents,
          r.model,
          r.effort,
        ])}
        className="mt-3 grid max-w-[720px] gap-4"
        onSubmit={(event) => {
          event.preventDefault();
          const change = reviewerChange(r, new FormData(event.currentTarget));
          if (change) write.mutate([{ reviewer: { name: r.name, ...change } }]);
          else say("Nothing has changed.");
        }}
      >
        {r.asked_by === "itself" && <p>It starts by itself, so crq only waits for it.</p>}
        {r.asked_by === "worker" && (
          <>
            <p>It is a model on your own subscription. A machine takes its reviews with</p>
            <Command>{`crq review --reviewer ${r.name}`}</Command>
          </>
        )}
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Pull requests at a time" hint="0 is no limit.">
            <Input name="slots" type="number" min={0} defaultValue={r.slots ?? 0} />
          </Field>
          <Field label="Time between requests">
            <Pick name="interval" value={r.interval} options={INTERVALS} zero="none" />
          </Field>
          <Field label="Time to begin by itself" hint="Then crq asks for the review.">
            <Pick name="self_start" value={r.self_start} options={STARTS} zero="none" />
          </Field>
          <Field label="Waits for an answer" hint="Then its place goes to the next one.">
            <Pick name="lease" value={r.lease} options={LEASES} zero="1 hour" />
          </Field>
          <Field label="Its finished comments" hint="Only where folding is on.">
            <Select name="cleanup" defaultValue={r.cleanup ?? "keep"}>
              {CLEANUP.map(([value, words]) => (
                <option key={value} value={value}>
                  {words}
                </option>
              ))}
            </Select>
          </Field>
          <Field label="Price of a review" hint="In dollars. Needed for a budget.">
            <Input
              name="price"
              type="number"
              min={0}
              step="0.01"
              defaultValue={r.estimate_cents !== undefined ? r.estimate_cents / 100 : undefined}
            />
          </Field>
          {r.asked_by === "worker" && (
            <>
              <Field label="Model">
                <Input name="model" defaultValue={r.model} />
              </Field>
              <Field label="Effort">
                <Input name="effort" defaultValue={r.effort} />
              </Field>
            </>
          )}
        </div>
        {r.asked_by === "comment" && (
          <Field label="Comment that asks for a review">
            <Input name="command" className="font-mono text-[13px]" defaultValue={r.command} />
          </Field>
        )}
        <span>
          <Button type="submit" disabled={write.isPending}>
            Save
          </Button>
        </span>
      </form>
    </details>
  );
}
