import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { type ChangeEvent, type ReactNode, useState } from "react";
import { queries } from "../api/client";
import type { Mode, OptionName, Options, ReviewerSettings } from "../api/types";
import { Dialog } from "../ui/Dialog";
import { Button, Input, Mute, Select, Switch, split } from "../ui/parts";
import { clock, duration, many } from "../ui/time";
import {
  type Edit,
  EVERYWHERE,
  hasOwn,
  isComplete,
  origin,
  ownDeadline,
  type Place,
  pickFlag,
  pickMode,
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
  const undo = (option: OptionName) => <Reset at={at} option={option} />;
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
          {TOGGLES.filter((t) => t.name !== "autofix").map((t) => {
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

      <Fixes at={at} />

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
        onChange={(event) =>
          edit(pickMode(settings, draft, at, r.name, event.target.value as Mode))
        }
      >
        {MODES.map(([value, words]) => (
          <option key={value} value={value}>
            {words}
          </option>
        ))}
      </Select>
      {s.mode !== "off" && (
        <div className="col-span-2 text-[0.94em] text-mute">
          <Tick on={!!s.once} onChange={(on) => edit(pickFlag(draft, at, r.name, "once", on))}>
            One answer per pull request is enough
          </Tick>
          {s.mode === "required" && (
            <Tick
              on={s.if_out === "block"}
              onChange={(on) => edit(pickFlag(draft, at, r.name, "if_out", on))}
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

/** For a value that was set here, to follow again. */
function Reset({ at, option }: { at: Place; option: OptionName }) {
  const { draft, edit } = useEditing();
  if (origin(draft, at, { option }) === "same") return null;
  return <Undo onClick={() => edit({ at, option, value: undefined } as Edit)} />;
}

const FROM: [Options["fix_from"], string][] = [
  ["minor", "every problem"],
  ["potential", "medium and worse"],
  ["major", "serious and worse"],
  ["critical", "critical only"],
];

/**
 * How a fixer works. A page may choose among the models that the owner of the
 * machine allows. What an agent may do there is only in the fixer's own file.
 */
function Fixes({ at }: { at: Place }) {
  const { settings, draft, edit } = useEditing();
  const { data: system } = useQuery(queries.system());
  const { options } = result(draft, at);
  const fixer = system?.fixer;
  // Which entry of the fixer's file covers it, and so what it may choose.
  const here = settings.repositories.find((r) => r.repo === at)?.fixer;
  const models = (fixer?.models ?? []).filter((m) => !here || here.models.includes(m.name));
  const title = (name: string) => models.find((m) => m.name === name)?.title ?? name;
  const model = models.find((m) => m.name === (options.fix_model || here?.model));
  const efforts = model
    ? (model.efforts ?? [])
    : [...new Set(models.flatMap((m) => m.efforts ?? []))];
  const cap = fixer?.max_attempts ?? 20;
  const known = (list: string[], value: string) =>
    value && !list.includes(value) ? [...list, value] : list;
  const set = (option: "fix_model" | "fix_effort") => (event: ChangeEvent<HTMLSelectElement>) =>
    edit({ at, option, value: event.target.value });
  const problems = (fixer?.problems ?? []).filter((p) => !p.repo || p.repo === at);
  return (
    <Group title="Automatic fixes">
      <div className="flex gap-3">
        <Switch
          on={options.autofix}
          aria-label="Automatic fixes"
          onChange={(value) => edit({ at, option: "autofix", value })}
        />
        <div>
          <b className="font-semibold">A fixer may start by itself</b>{" "}
          <Reset at={at} option="autofix" />
          <p className="text-[0.94em] text-mute">
            {fixer && !fixer.running
              ? "No fixer runs right now, so nothing starts yet."
              : "It works in a checkout of its own, runs the checks, and pushes."}
          </p>
        </div>
      </div>
      {problems.map((p) => (
        <p key={p.text} className="text-bad">
          {p.text}
        </p>
      ))}
      {options.autofix && (
        <>
          <Line label="Model" extra={<Reset at={at} option="fix_model" />}>
            <Select aria-label="Model" value={options.fix_model} onChange={set("fix_model")}>
              <option value="">
                the fixer's own choice{here?.model && `, ${title(here.model)}`}
              </option>
              {known(
                models.map((m) => m.name),
                options.fix_model,
              ).map((name) => (
                <option key={name} value={name}>
                  {title(name)}
                </option>
              ))}
            </Select>
          </Line>
          <Line label="Effort" extra={<Reset at={at} option="fix_effort" />}>
            <Select aria-label="Effort" value={options.fix_effort} onChange={set("fix_effort")}>
              <option value="">the fixer's own choice{here?.effort && `, ${here.effort}`}</option>
              {known(efforts, options.fix_effort).map((effort) => (
                <option key={effort} value={effort}>
                  {effort}
                </option>
              ))}
            </Select>
          </Line>
          <Line label="Tries for a pull request" extra={<Reset at={at} option="fix_attempts" />}>
            <Select
              aria-label="Tries for a pull request"
              value={options.fix_attempts}
              onChange={(event) =>
                edit({ at, option: "fix_attempts", value: Number(event.target.value) })
              }
            >
              {Array.from({ length: cap }, (_, i) => i + 1).map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
              {options.fix_attempts > cap && (
                <option value={options.fix_attempts} disabled>
                  {options.fix_attempts}, more than allowed
                </option>
              )}
            </Select>
          </Line>
          <Line label="It starts for" extra={<Reset at={at} option="fix_from" />}>
            <Select
              aria-label="It starts for"
              value={options.fix_from}
              onChange={(event) =>
                edit({
                  at,
                  option: "fix_from",
                  value: event.target.value as Options["fix_from"],
                })
              }
            >
              {FROM.map(([value, words]) => (
                <option key={value} value={value}>
                  {words}
                </option>
              ))}
            </Select>
          </Line>
          <p className="text-[0.94em] text-mute">
            After the last try, a person has to look. A running fix keeps what it began with.
          </p>
        </>
      )}
    </Group>
  );
}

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
