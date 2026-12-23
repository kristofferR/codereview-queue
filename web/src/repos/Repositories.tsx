import { useNavigate, useSearch } from "@tanstack/react-router";
import clsx from "clsx";
import { type ReactNode, useDeferredValue, useState } from "react";
import type { Mode, OptionName, Settings } from "../api/types";
import { Button, Input, Mute, Page, Select, split, Title } from "../ui/parts";
import { AddRepositories } from "./AddRepositories";
import {
  type Draft,
  EVERYWHERE,
  hasOwn,
  isComplete,
  type Origin,
  onlyDifferences,
  origin,
  type Place,
  pickMode,
  pickOption,
  result,
  selected,
} from "./draft";
import { Filters, Removed, Rules } from "./Extra";
import { EditingContext, useEditing, useSettingsDraft } from "./edits";
import { RepoPanel } from "./RepoPanel";
import { SaveBar } from "./SaveBar";
import { MERGES, modeWord, ruled, TOGGLES } from "./words";

const ALWAYS = TOGGLES.slice(0, 4);

export function Repositories() {
  const editing = useSettingsDraft();
  const { settings, draft } = editing;
  const search = useSearch({ from: "/repos" });
  const navigate = useNavigate({ from: "/repos" });
  const [words, setWords] = useState("");
  const [different, setDifferent] = useState(false);
  const [extra, setExtra] = useState<string[]>([]);
  const filter = useDeferredValue(words.trim().toLowerCase());

  const shown = settings.repositories.filter(
    (r) => r.repo.includes(filter) && (!different || hasOwn(draft, r.repo)),
  );
  const columns = settings.reviewers.filter(
    (r) => extra.includes(r.name) || inUse(draft, settings, r.name),
  );
  const others = settings.reviewers.filter((r) => !columns.includes(r));
  const open = (repo?: string) => navigate({ search: { repo }, replace: true });

  return (
    <EditingContext value={editing}>
      <Page wide>
        <header className="mb-4 flex flex-wrap items-end justify-between gap-x-6 gap-y-3">
          <div>
            <Title>Repositories</Title>
            <p className="mt-1 max-w-[640px] text-mute">
              Click a cell to change it. Filled cells differ from the first row, and the others are
              the same.
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-3">
            <Input
              type="search"
              placeholder="Search"
              aria-label="Search repositories"
              value={words}
              onChange={(event) => setWords(event.target.value)}
            />
            <label className="flex cursor-pointer items-center gap-2">
              <input
                type="checkbox"
                className="size-4 accent-accent"
                checked={different}
                onChange={(event) => setDifferent(event.target.checked)}
              />
              Only different
            </label>
            <Button look="primary" onClick={() => navigate({ search: { add: true } })}>
              Add repositories
            </Button>
          </div>
        </header>

        <div className="overflow-x-auto rounded bg-panel">
          <table className="w-full border-collapse text-center [&_td]:border-t [&_td]:border-line [&_td]:px-1 [&_td]:py-[3px] [&_tbody_th]:border-t [&_tbody_th]:border-line">
            <thead>
              <tr className="text-[0.92em] text-mute [&>th]:px-1.5 [&>th]:py-2.5 [&>th]:font-medium [&>th]:whitespace-nowrap">
                <th scope="col" className="sticky left-0 z-10 bg-panel pl-4! text-left">
                  Repository
                </th>
                {columns.map((r) => (
                  <th key={r.name} scope="col">
                    {r.title}
                  </th>
                ))}
                <th scope="col">Merge</th>
                {ALWAYS.map((t) => (
                  <th key={t.name} scope="col">
                    {t.short}
                  </th>
                ))}
                <th scope="col">Open</th>
              </tr>
            </thead>
            <tbody>
              <Row
                at={EVERYWHERE}
                onOpen={() => open(EVERYWHERE)}
                columns={columns.map((r) => r.name)}
              >
                {settings.repositories.reduce((sum, r) => sum + r.open, 0)}
              </Row>
              {settings.owners.map((owner) => (
                <Row
                  key={owner.repo}
                  at={owner.repo}
                  onOpen={() => open(owner.repo)}
                  columns={columns.map((r) => r.name)}
                />
              ))}
              {shown.map((row) => (
                <Row
                  key={row.repo}
                  at={row.repo}
                  onOpen={() => open(row.repo)}
                  columns={columns.map((r) => r.name)}
                >
                  {row.open || ""}
                </Row>
              ))}
            </tbody>
          </table>
        </div>
        {!shown.length && (
          <p className="mt-4 text-mute">
            {settings.repositories.length ? "No repository matches." : "No repositories yet."}
          </p>
        )}
        <Legend />
        <Complete />
        {others.length > 0 && (
          <label className="mt-3 inline-flex flex-wrap items-center gap-2">
            <Mute>Another reviewer</Mute>
            <Select value="" onChange={(event) => setExtra([...extra, event.target.value])}>
              <option value="">choose one</option>
              {others.map((r) => (
                <option key={r.name} value={r.name}>
                  {r.title}
                </option>
              ))}
            </Select>
          </label>
        )}

        <div className="mt-10 grid gap-10 lg:grid-cols-2">
          <Rules />
          <div className="grid content-start gap-10">
            <Filters />
            <Removed />
          </div>
        </div>

        {search.repo && <RepoPanel key={search.repo} at={search.repo} onClose={() => open()} />}
        {search.add && <AddRepositories onClose={() => navigate({ search: {}, replace: true })} />}
        <SaveBar className="sticky bottom-3 z-30 mt-5 shadow-xl" />
      </Page>
    </EditingContext>
  );
}

const inUse = (draft: Draft, settings: Settings, name: string) =>
  selected(draft, EVERYWHERE, name).mode !== "off" ||
  settings.repositories.some(
    ({ repo, result: { reviewers } }) =>
      selected(draft, repo, name).mode !== "off" || reviewers.some((r) => r.name === name),
  );

const next = <T,>(all: readonly T[], now: T) => all[(all.indexOf(now) + 1) % all.length];
const MODE_ORDER: Mode[] = ["required", "optional", "off"];

function Row({
  at,
  columns,
  onOpen,
  children,
}: {
  at: Place;
  columns: string[];
  onOpen: () => void;
  children?: ReactNode;
}) {
  const { draft, edit, settings } = useEditing();
  const { options } = result(draft, at);
  const wide = at === EVERYWHERE;
  const owner = at.endsWith("/*");
  const name = wide ? "Everywhere" : owner ? `All of ${split(at).owner}` : split(at).name;
  const cell = (what: { reviewer: string } | { option: OptionName }) => ({
    origin: origin(draft, at, what),
    strong: wide,
  });
  return (
    <tr className={clsx("group/row hover:bg-sunk", wide && "bg-sunk")}>
      <th
        scope="row"
        className={clsx(
          "sticky left-0 z-10 min-w-[190px] px-1.5 py-1 pl-4 text-left font-medium group-hover/row:bg-sunk",
          wide ? "bg-sunk font-semibold" : "bg-panel",
        )}
      >
        <button
          type="button"
          className="text-left break-all hover:underline"
          title={at}
          onClick={onOpen}
        >
          {name}
        </button>
      </th>
      {columns.map((reviewer) => {
        // Who reviews is chosen everywhere or per repository, not per owner.
        if (owner) return <td key={reviewer} />;
        // A rule for the whole repository wins over its row here.
        const over = ruled(settings, at, reviewer);
        const s = over?.selection ?? selected(draft, at, reviewer);
        const title = settings.reviewers.find((r) => r.name === reviewer)?.title ?? reviewer;
        return (
          <Cell
            key={reviewer}
            {...cell({ reviewer })}
            {...(over && { origin: "own" as const })}
            label={`${name}: ${title} ${modeWord(s)}${over ? `, by the rule "${over.rule.id}"` : ""}`}
            onClick={() =>
              over
                ? onOpen()
                : edit(pickMode(settings, draft, at, reviewer, next(MODE_ORDER, s.mode)))
            }
          >
            {s.mode === "required" ? "●" : s.mode === "optional" ? "○" : "–"}
            {s.once && s.mode !== "off" && <sup className="ml-0.5 text-[10px]">1</sup>}
          </Cell>
        );
      })}
      <Cell
        {...cell({ option: "merge" })}
        label={`${name}: merged ${MERGES.find(([v]) => v === options.merge)?.[2]}`}
        onClick={() =>
          edit(
            pickOption(
              draft,
              at,
              "merge",
              next(
                MERGES.map(([v]) => v),
                options.merge,
              ),
            ),
          )
        }
      >
        {MERGES.find(([v]) => v === options.merge)?.[1]}
      </Cell>
      {ALWAYS.map((t) => {
        const on = options[t.name] !== !!t.inverted;
        return (
          <Cell
            key={t.name}
            {...cell({ option: t.name })}
            label={`${name}: ${t.title} ${on ? "on" : "off"}`}
            onClick={() => edit(pickOption(draft, at, t.name, !options[t.name]))}
          >
            {on ? "✓" : "–"}
          </Cell>
        );
      })}
      <td className="text-mute tabular-nums">{children}</td>
    </tr>
  );
}

function Cell({
  origin: from,
  strong,
  label,
  onClick,
  children,
}: {
  origin: Origin;
  strong: boolean;
  label: string;
  onClick: () => void;
  children: ReactNode;
}) {
  const where = from === "own" ? ", set here" : from === "kept" ? ", set here, as everywhere" : "";
  return (
    <td>
      <button
        type="button"
        title={`${label}${where}`}
        aria-label={`${label}${where}`}
        onClick={onClick}
        className={clsx(
          "min-h-10 min-w-11 rounded border px-2 sm:min-h-8",
          from === "own"
            ? "border-transparent bg-accent font-semibold text-on hover:brightness-110"
            : clsx("hover:border-mute", strong ? "text-ink" : "text-mute"),
          from === "kept" ? "border-line" : from === "same" && "border-transparent",
        )}
      >
        {children}
      </button>
    </td>
  );
}

/** Complete lists come from older versions. They hide a change to the first row. */
function Complete() {
  const { settings, draft, edit } = useEditing();
  const places = settings.repositories.filter((r) => isComplete(draft, r.repo));
  if (places.length < 2) return null;
  return (
    <p className="mt-3 flex flex-wrap items-center gap-x-3 gap-y-1.5">
      <span>
        {places.length} repositories have a complete list of reviewers, so a new reviewer in the
        first row does not reach them.
      </span>
      <Button
        onClick={() => {
          for (const { repo } of places) edit(onlyDifferences(draft, repo));
        }}
      >
        Only keep what is different
      </Button>
    </p>
  );
}

const Legend = () => (
  <p className="mt-3 flex flex-wrap gap-x-5 gap-y-1 text-[0.94em] text-mute">
    <span>● has to answer</span>
    <span>○ is asked, nothing waits for it</span>
    <span>– off</span>
    <span>
      <sup>1</sup> once per pull request
    </span>
    <span>
      <i className="mr-1.5 inline-block size-3.5 rounded-[3px] bg-accent align-[-2px]" />
      different here
    </span>
    <span>
      <i className="mr-1.5 inline-block size-3.5 rounded-[3px] border border-mute align-[-2px]" />
      set here, but the same
    </span>
  </p>
);
