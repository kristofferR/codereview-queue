import { Link } from "@tanstack/react-router";
import clsx from "clsx";
import type { ReactNode } from "react";
import type { Pull, ReviewerNow, Timeline } from "../api/types";
import { reviewerLine } from "../queue/Queue";
import { split, stateWords } from "../ui/parts";
import { clock, day, many, span, useNow } from "../ui/time";

const QUARTER = 15 * 60_000;
const ROWS = 4;
const top = (row: number) => 7 + row * 29;

type Span = { from: number; to: number };

/** Puts spans that overlap on rows of their own. */
export function stack<T extends Span>(spans: T[]): (T & { row: number })[] {
  const ends: number[] = [];
  return [...spans]
    .sort((a, b) => a.from - b.from)
    .map((s) => {
      const free = ends.findIndex((end) => end <= s.from);
      const row = free < 0 ? ends.length : free;
      ends[row] = s.to;
      return { ...s, row };
    });
}

/** The last hour and what comes next, one line for each reviewer. */
export function Timetable({
  timeline,
  reviewers,
  pulls,
}: {
  timeline: Timeline;
  reviewers: ReviewerNow[];
  pulls: Pull[];
}) {
  const now = useNow();
  const from = Date.parse(timeline.from);
  const to = Date.parse(timeline.to);
  const x = (time: number) => ((Math.min(Math.max(time, from), to) - from) / (to - from)) * 100;
  const place = (s: Span) => ({
    left: `${x(s.from)}%`,
    width: `${Math.max(0.35, x(s.to) - x(s.from))}%`,
  });
  const ticks: number[] = [];
  for (let t = Math.ceil(from / QUARTER) * QUARTER; t <= to; t += QUARTER)
    // Not under the clock of now.
    if (Math.abs(t - now) > 6 * 60_000) ticks.push(t);
  const agents = stack(
    timeline.agents.map((a) => ({
      ...a,
      from: Date.parse(a.start),
      to: a.end ? Date.parse(a.end) : now,
    })),
  );
  const claimed = new Map(pulls.flatMap((p) => (p.agent ? [[p.key, p.agent] as const] : [])));

  return (
    <section
      className="board px-3.5 py-4 sm:px-6"
      aria-label="The last hour and the next three quarters"
    >
      <div className="relative">
        <Lane header={null} axis>
          {ticks.map((t, i) => (
            <span
              key={t}
              style={{ left: `${x(t)}%` }}
              className={clsx(
                "absolute -translate-x-1/2 whitespace-nowrap",
                i % 2 && "max-sm:hidden",
              )}
            >
              {clock(t, now)}
            </span>
          ))}
          <span
            style={{ left: `${x(now)}%` }}
            className="absolute z-10 -translate-x-1/2 rounded-[3px] bg-[#93abff] px-1.5 font-bold whitespace-nowrap text-[#10201e]"
          >
            {clock(now, now)}
          </span>
        </Lane>
        {timeline.reviewers.map((lane) => {
          const r = reviewers.find((one) => one.name === lane.name);
          const out = r?.state === "out";
          const outage = r?.accounts_out[0];
          // Several at a time go below each other, as far as it stays readable.
          const requests = stack(
            lane.requests.map((q) => {
              const start = Date.parse(q.start);
              const end = q.end
                ? Date.parse(q.end)
                : Math.max(now, Date.parse(q.expected ?? q.start));
              return { ...q, from: start, to: end };
            }),
          ).map((q) => ({ ...q, row: Math.min(q.row, ROWS - 1) }));
          return (
            <Lane
              key={lane.name}
              rows={Math.max(1, ...requests.map((q) => q.row + 1))}
              header={
                <LaneName to={lane.name} title={lane.title} line={r ? reviewerLine(r, now) : ""} />
              }
            >
              {out && (
                <Shut style={{ left: 0, width: "100%" }}>
                  cannot review{outage?.since && ` since ${day(outage.since)}`}
                </Shut>
              )}
              {!out &&
                lane.blocked.map((b) => (
                  <Shut
                    key={b.from}
                    style={place({ from: Date.parse(b.from), to: Date.parse(b.to) })}
                  >
                    {Date.parse(b.to) - Date.parse(b.from) > QUARTER && "cannot be asked"}
                  </Shut>
                ))}
              {requests.map((q) => (
                <Bar
                  key={`${q.key}${q.start}`}
                  at={q.key}
                  style={{ ...place(q), top: top(q.row) }}
                  look={q.end ? "done" : "running"}
                  title={`${q.key} ${q.title}: ${stateWords(q.state)[1]}${q.end ? ` after ${span(q.to - q.from)}` : ""}`}
                  wide={x(q.to) - x(q.from) > 3.6}
                />
              ))}
              {lane.planned.map((p) => {
                if (!p.start) return null;
                const start = Date.parse(p.start);
                const end = p.end ? Date.parse(p.end) : start + 2 * 60_000;
                if (start > to) return null;
                return (
                  <Bar
                    key={`plan${p.key}`}
                    at={p.key}
                    style={place({ from: start, to: end })}
                    look="planned"
                    title={`${p.key} ${p.title}: about ${clock(start, now)}`}
                    wide={x(end) - x(start) > 3.6}
                  />
                );
              })}
            </Lane>
          );
        })}
        <Lane
          rows={Math.max(1, ...agents.map((a) => a.row + 1))}
          header={
            <span className="block py-1 pr-2.5 leading-tight">
              <b className="text-[1.1em] sm:block">Agents</b>{" "}
              <span className="text-[13px] text-[#a9b8b6]">
                {claimed.size ? `${claimed.size} working` : "none working"}
              </span>
            </span>
          }
        >
          {agents.map((a) => (
            <Bar
              key={`${a.key}${a.start}`}
              at={a.key}
              style={{ ...place(a), top: top(a.row) }}
              look={a.end ? "done" : "agent"}
              title={`${a.key} ${a.title}: ${a.name ?? "an agent"}${a.machine ? ` on ${a.machine}` : ""}, ${many(Math.max(1, Math.round((a.to - a.from) / 60_000)), "minute")}`}
              wide={x(a.to) - x(a.from) > 5}
              text={a.name}
            />
          ))}
        </Lane>
        <i
          aria-hidden
          className="pointer-events-none absolute top-5 bottom-0 w-0.5 bg-[#93abff]"
          style={{ left: `calc(var(--label) + (100% - var(--label)) * ${x(now) / 100})` }}
        />
      </div>
    </section>
  );
}

function Lane({
  header,
  axis,
  rows = 1,
  children,
}: {
  header: ReactNode;
  axis?: boolean;
  rows?: number;
  children: ReactNode;
}) {
  return (
    <div className="sm:grid sm:grid-cols-[var(--label)_minmax(0,1fr)]">
      <div className={axis ? "max-sm:hidden" : undefined}>{header}</div>
      <div
        className={clsx(
          "relative",
          axis ? "h-6.5 text-[13px] text-[#a9b8b6] tabular-nums" : "border-t border-[#33413f]",
        )}
        style={axis ? undefined : { minHeight: 11 + rows * 29 }}
      >
        {children}
      </div>
    </div>
  );
}

const LaneName = ({ to, title, line }: { to: string; title: string; line: string }) => (
  <Link to="/reviewers" search={{ name: to }} className="group block py-1 pr-2.5 leading-tight">
    <b className="text-[1.1em] group-hover:underline sm:block">{title}</b>{" "}
    <span className="text-[13px] text-[#a9b8b6]">{line}</span>
  </Link>
);

const Shut = ({ style, children }: { style: React.CSSProperties; children: ReactNode }) => (
  <span
    style={style}
    className="shut absolute top-[7px] h-[26px] overflow-hidden rounded-[3px] px-2 py-[3px] text-[13px] whitespace-nowrap text-[#d5dfdd]"
  >
    {children}
  </span>
);

const BAR = {
  done: "bg-[#5f7371] text-white",
  running: "bg-[#8fd6c8] text-[#10201e]",
  planned: "text-[#eef2f1] shadow-[inset_0_0_0_1.5px_#a9c4c0]",
  agent: "bg-[#7fc8d0] text-[#10201e]",
};

function Bar({
  at,
  look,
  title,
  wide,
  text,
  style,
}: {
  at: string;
  look: keyof typeof BAR;
  title: string;
  wide: boolean;
  text?: string;
  style: React.CSSProperties;
}) {
  const { owner, name, pr = 0 } = split(at);
  return (
    <Link
      to="/pr/$owner/$name/$pr"
      params={{ owner, name, pr }}
      title={title}
      aria-label={title}
      style={style}
      className={clsx(
        "absolute top-[7px] h-[26px] overflow-hidden rounded-[3px] px-1 py-[3px] text-[13px] font-semibold whitespace-nowrap hover:brightness-125",
        BAR[look],
      )}
    >
      {wide && `${text ? `${text} ` : ""}#${pr}`}
    </Link>
  );
}
