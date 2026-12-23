import { Link } from "@tanstack/react-router";
import { type ReactNode, useState } from "react";
import type { Mode, OptionName, ReviewerSettings } from "../api/types";
import { Dialog } from "../ui/Dialog";
import { Button, Input, Mute, Select, Switch, split } from "../ui/parts";
import { clock, duration, many } from "../ui/time";
import {
  EVERYWHERE,
  hasOwn,
  isComplete,
  origin,
  ownDeadline,
  type Place,
  result,
  selected,
} from "./draft";
import { RuleDialog, RuleItem } from "./Extra";
import { useEditing, useWrite } from "./edits";
import { SaveBar } from "./SaveBar";
import { DEADLINES, LATE, MERGES, MODES, otherRules, ruled, ruleOver, TOGGLES } from "./words";

/** Everything about one place, also what has no room in the table. */
export function RepoPanel({ at, onClose }: { at: Place; onClose: () => void }) {
  const { settings, draft, edit } = useEditing();
  const [adding, setAdding] = useState(false);
  const wide = at === EVERYWHERE;
  const owner = at.endsWith("/*");
  const row = settings.repositories.find((r) => r.repo === at);
  const now = result(draft, at);
  const timeRule = ruleOver(
    settings,
    at,
    (rule) => rule.deadline !== undefined && !rule.deadline_for,
  );
  const rules = otherRules(settings).filter(({ rule }) => rule.scope.repo === at);
  // Which list one is in stays the same while the panel is open.
  const [used] = useState(() =>
    settings.reviewers.filter((r) => selected(draft, at, r.name).mode !== "off").map((r) => r.name),
  );
  const chosen = settings.reviewers.filter((r) => used.includes(r.name));
  const others = settings.reviewers.filter((r) => !used.includes(r.name));
  const title = (name: string) => settings.reviewers.find((r) => r.name === name)?.title ?? name;
  const undo = (option: OptionName) =>
    !wide &&
    origin(draft, at, { option }) !== "same" && (
      <Undo onClick={() => edit({ at, option, value: undefined } as Parameters<typeof edit>[0])} />
    );
  const deadline = wide ? now.deadline : ownDeadline(draft, at);

  if (!wide && !row && !settings.owners.some((o) => o.repo === at)) return null;
  return (
    <Dialog
      side
      title={wide ? "Everywhere" : owner ? `All of ${split(at).owner}` : split(at).name}
      onClose={onClose}
    >
      {row && (
        <Mute>
          {at}, {row.open ? many(row.open, "open pull request") : "nothing open"}
          {row.waiting > 0 && `, ${row.waiting} waiting for a reviewer`}.
          {row.read?.at && ` Read at ${clock(row.read.at)}.`}
          {row.read?.error && <span className="text-bad"> {row.read.error}</span>}
        </Mute>
      )}
      {owner && (
        <Mute>These apply to every repository of this owner that has no value of its own.</Mute>
      )}

      {!owner && (
        <Group title="Reviewers">
          {isComplete(draft, at) && !wide && (
            <div className="grid gap-2 rounded bg-sunk p-3">
              <p>
                This repository has a complete list of its own. A reviewer you add everywhere is not
                added here.
              </p>
              <span>
                <Button onClick={() => edit({ at, follow: "differences" })}>
                  Only keep what is different
                </Button>
              </span>
            </div>
          )}
          <ul className="grid gap-1.5">
            {chosen.map((r) => (
              <Choice key={r.name} at={at} reviewer={r} />
            ))}
          </ul>
          {others.length > 0 && (
            <details>
              <summary className="text-mute hover:text-ink">
                {chosen.length ? "Other reviewers" : "Choose reviewers"}
              </summary>
              <ul className="mt-2 grid gap-1.5">
                {others.map((r) => (
                  <Choice key={r.name} at={at} reviewer={r} />
                ))}
              </ul>
            </details>
          )}
          {row?.suggestions?.map((name) => (
            <p key={name} className="text-mute">
              {title(name)} would review this for free.{" "}
              <Link to="/reviewers" search={{ name }} className="underline">
                See how
              </Link>
            </p>
          ))}
        </Group>
      )}

      {!owner && (
        <Group title="Time to answer">
          <Line label="Each reviewer gets">
            <Select
              aria-label="Time to answer"
              value={deadline ?? ""}
              onChange={(event) => {
                const deadline = event.target.value;
                // Without a limit nothing happens after it.
                const late = deadline === "0s" ? undefined : now.on_timeout;
                edit({ at, time: deadline ? { deadline, late } : undefined });
              }}
            >
              <option value="">
                {wide
                  ? "30 minutes"
                  : `as everywhere, ${duration(result(draft, EVERYWHERE).deadline ?? "30m0s")}`}
              </option>
              {[...new Set([...DEADLINES, ...(deadline ? [deadline] : [])])].map((value) => (
                <option key={value} value={value}>
                  {duration(value)}
                </option>
              ))}
            </Select>
          </Line>
          {now.deadline !== "0s" && (
            <Line label="After that, crq will">
              <Select
                aria-label="When the time is up"
                value={now.on_timeout ?? ""}
                onChange={(event) =>
                  edit({
                    at,
                    time: {
                      deadline: now.deadline ?? "30m0s",
                      late: (event.target.value || undefined) as "skip" | "halt" | undefined,
                    },
                  })
                }
              >
                {LATE.map(([value, words]) => (
                  <option key={value} value={value}>
                    {words}
                  </option>
                ))}
              </Select>
            </Line>
          )}
          {timeRule && (
            <p>The rule "{timeRule.id}" below sets another time here, and it wins over this one.</p>
          )}
          <p className="text-[0.94em] text-mute">
            {now.deadline === "0s"
              ? "A pull request waits as long as it takes."
              : now.on_timeout
                ? "The time runs from the start, and waiting in the queue counts."
                : "The time runs from the request. Waiting for an allowance does not count."}
          </p>
        </Group>
      )}

      <Group title="Finished pull requests">
        <Line label="Merged" extra={undo("merge")}>
          <Select
            aria-label="Merged"
            value={now.options.merge}
            onChange={(event) =>
              edit({
                at,
                option: "merge",
                value: event.target.value as (typeof MERGES)[number][0],
              })
            }
          >
            {MERGES.map(([value, , words]) => (
              <option key={value} value={value}>
                {words}
              </option>
            ))}
          </Select>
        </Line>
      </Group>

      <Group title="Extras">
        <ul className="grid gap-3">
          {TOGGLES.map((t) => {
            const on = now.options[t.name] !== !!t.inverted;
            return (
              <li key={t.name} className="flex gap-3">
                <Switch
                  on={on}
                  aria-label={t.title}
                  onChange={(value) => edit({ at, option: t.name, value: value !== !!t.inverted })}
                />
                <div>
                  <b className="font-semibold">{t.title}</b> {undo(t.name)}
                  <p className="text-[0.94em] text-mute">{t.hint}</p>
                </div>
              </li>
            );
          })}
        </ul>
      </Group>

      {!wide && !owner && (
        <Group title="Rules for some pull requests here">
          {rules.length ? (
            <ul className="grid gap-2">
              {rules.map((item) => (
                <RuleItem key={item.rule.id} {...item} />
              ))}
            </ul>
          ) : (
            <Mute>None.</Mute>
          )}
          <span>
            <Button onClick={() => setAdding(true)}>Add a rule</Button>
          </span>
          {adding && <RuleDialog scope={{ repo: at }} onClose={() => setAdding(false)} />}
        </Group>
      )}

      {!wide && hasOwn(draft, at) && (
        <span>
          <Button onClick={() => edit({ at, follow: "all" })}>Follow everywhere again</Button>
        </span>
      )}
      {!wide && <Remove at={at} onDone={onClose} />}
      <SaveBar className="sticky bottom-3 shadow-xl" />
    </Dialog>
  );
}

function Choice({ at, reviewer: r }: { at: Place; reviewer: ReviewerSettings }) {
  const { settings, draft, edit } = useEditing();
  const over = ruled(settings, at, r.name);
  const s = selected(draft, at, r.name);
  if (over)
    return (
      <li className="flex items-center justify-between gap-x-3">
        {r.title}
        <Mute>
          {MODES.find(([value]) => value === over.selection.mode)?.[1]}, by the rule "{over.rule.id}
          " below
        </Mute>
      </li>
    );
  return (
    <li className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3">
      <Link to="/reviewers" search={{ name: r.name }} className="hover:underline">
        {r.title}
      </Link>
      <Select
        aria-label={r.title}
        value={s.mode}
        onChange={(event) => edit({ at, reviewer: r.name, mode: event.target.value as Mode })}
      >
        {MODES.map(([value, words]) => (
          <option key={value} value={value}>
            {words}
          </option>
        ))}
      </Select>
      {s.mode !== "off" && (
        <div className="col-span-2 text-[0.94em] text-mute">
          <Tick on={!!s.once} onChange={(on) => edit({ at, reviewer: r.name, flag: "once", on })}>
            One answer per pull request is enough
          </Tick>
          {s.mode === "required" && (
            <Tick
              on={s.if_out === "block"}
              onChange={(on) => edit({ at, reviewer: r.name, flag: "if_out", on })}
            >
              Wait for it also while its account cannot review
            </Tick>
          )}
        </div>
      )}
    </li>
  );
}

const Tick = ({
  on,
  onChange,
  children,
}: {
  on: boolean;
  onChange: (on: boolean) => void;
  children: ReactNode;
}) => (
  <label className="flex cursor-pointer items-center gap-2">
    <input
      type="checkbox"
      className="accent-accent"
      checked={on}
      onChange={(event) => onChange(event.target.checked)}
    />
    {children}
  </label>
);

const Group = ({ title, children }: { title: string; children: ReactNode }) => (
  <section className="grid gap-2.5 border-t border-line pt-4">
    <h3 className="text-base font-semibold">{title}</h3>
    {children}
  </section>
);

const Line = ({
  label,
  extra,
  children,
}: {
  label: string;
  extra?: ReactNode;
  children: ReactNode;
}) => (
  <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
    <span>
      {label} {extra}
    </span>
    {children}
  </div>
);

const Undo = ({ onClick }: { onClick: () => void }) => (
  <button
    type="button"
    className="rounded bg-sunk px-2 text-[0.87em] leading-relaxed text-accent hover:underline"
    onClick={onClick}
  >
    set here, undo
  </button>
);

function Remove({ at, onDone }: { at: Place; onDone: () => void }) {
  const [open, setOpen] = useState(false);
  const [reason, setReason] = useState("");
  const remove = useWrite(`${split(at).name} is not reviewed any more.`, onDone);
  const owner = at.endsWith("/*");
  if (!open)
    return (
      <span>
        <Button look="quiet" onClick={() => setOpen(true)}>
          {owner ? "Stop adding new ones" : "Remove from crq"}
        </Button>
      </span>
    );
  return (
    <form
      className="grid gap-2 rounded border border-line p-3"
      onSubmit={(event) => {
        event.preventDefault();
        remove.mutate([{ repo: { repo: at, removed: true, reason: reason.trim() } }]);
      }}
    >
      <p>
        {owner
          ? "New repositories of this owner are not added any more. The ones that are here stay."
          : "crq asks for nothing more here. Its history is kept, and you can add it again."}
      </p>
      <Input
        required
        placeholder="Why, for example: archived"
        aria-label="Why"
        value={reason}
        onChange={(event) => setReason(event.target.value)}
      />
      <span className="flex gap-2">
        <Button type="submit" look="primary" disabled={remove.isPending}>
          Remove
        </Button>
        <Button look="quiet" onClick={() => setOpen(false)}>
          Cancel
        </Button>
      </span>
    </form>
  );
}
