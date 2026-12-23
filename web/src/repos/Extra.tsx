import { type ReactNode, useState } from "react";
import type { Mode, Rule, Scope, Selection, Settings } from "../api/types";
import { Dialog } from "../ui/Dialog";
import { Button, Count, Field, Input, Mute, Panel, Select, split } from "../ui/parts";
import { clock, duration, many } from "../ui/time";
import { inMode } from "./draft";
import { useEditing, useWrite } from "./edits";
import { DEADLINES, LATE, onlyRepo, otherRules, ruleWhere } from "./words";

const Heading = ({
  title,
  count,
  hint,
  action,
}: {
  title: string;
  count?: number;
  hint: string;
  action?: ReactNode;
}) => (
  <header className="mb-2.5 flex items-end justify-between gap-3">
    <div>
      <h2 className="text-lg font-semibold">
        {title} {count ? <Count>{count}</Count> : null}
      </h2>
      <p className="text-mute">{hint}</p>
    </div>
    {action}
  </header>
);

export function Rules() {
  const { settings } = useEditing();
  const rules = otherRules(settings);
  const [adding, setAdding] = useState(false);
  return (
    <section>
      <Heading
        title="Rules for some pull requests"
        count={rules.length}
        hint="They win over the table above. The narrower one wins."
        action={<Button onClick={() => setAdding(true)}>Add a rule</Button>}
      />
      {rules.length > 0 && (
        <Panel>
          <ul>
            {rules.map((item) => (
              <RuleItem key={item.rule.id} {...item} padded />
            ))}
          </ul>
        </Panel>
      )}
      {adding && <RuleDialog scope={{}} onClose={() => setAdding(false)} />}
    </section>
  );
}

export function RuleItem({
  rule,
  gives,
  open,
  padded,
}: Settings["rules"][number] & { padded?: boolean }) {
  const [editing, setEditing] = useState(false);
  const remove = useWrite("The rule is gone.");
  return (
    <li
      className={
        padded
          ? "flex flex-wrap items-center justify-between gap-2 border-line px-4 py-2.5 not-first:border-t"
          : "flex flex-wrap items-center justify-between gap-2"
      }
    >
      <div className="min-w-0 flex-1 basis-56">
        <b className="font-semibold">{ruleWhere(rule)}</b>
        <p className="text-mute">
          {gives.join(", ")}. {open ? many(open, "open pull request") : "Nothing open"}
          {rule.expires && `, until ${clock(rule.expires)}`}.
        </p>
      </div>
      <span>
        <Button look="quiet" onClick={() => setEditing(true)}>
          Change
        </Button>
        <Button
          look="quiet"
          disabled={remove.isPending}
          onClick={() => remove.mutate([{ remove_rule: rule.id }])}
        >
          Remove
        </Button>
      </span>
      {editing && <RuleDialog scope={rule.scope} rule={rule} onClose={() => setEditing(false)} />}
    </li>
  );
}

const numbers = (text: string) => [...new Set((text.match(/\d+/g) ?? []).map(Number))];
const text = (form: FormData, name: string) => String(form.get(name) ?? "").trim() || undefined;

/** A readable name that nobody has to invent. An existing rule keeps its own. */
export function ruleName(scope: Scope, taken: string[]) {
  const parts = [
    scope.repo && split(scope.repo).name,
    scope.prs?.join("-"),
    scope.label,
    scope.branch,
    scope.author,
  ];
  const stem =
    parts
      .filter(Boolean)
      .join("-")
      .toLowerCase()
      .replace(/[^a-z0-9.]+/g, "-")
      .replace(/^-|-$/g, "") || "rule";
  let name = stem;
  for (let i = 2; taken.includes(name); i++) name = `${stem}-${i}`;
  return name;
}

export function RuleDialog({
  scope,
  rule,
  onClose,
}: {
  scope: Scope;
  rule?: Rule;
  onClose: () => void;
}) {
  const { settings } = useEditing();
  const write = useWrite(rule ? "The rule is changed." : "The rule is added.", onClose);
  const [problem, setProblem] = useState("");
  // The fields show the rule as it was when this was opened.
  const [from] = useState(() => JSON.stringify(rule));
  const submit = (form: FormData) => {
    if (JSON.stringify(settings.rules.find((r) => r.rule.id === rule?.id)?.rule) !== from)
      return setProblem("Somebody changed this rule meanwhile. Close this and open it again.");
    const prs = numbers(text(form, "prs") ?? "");
    const next: Scope = {
      repo: text(form, "repo"),
      prs: prs.length ? prs : undefined,
      label: text(form, "label"),
      branch: text(form, "branch"),
      author: text(form, "author"),
      stack: scope.stack,
    };
    const reviewers: Record<string, Selection> = {};
    for (const { name } of settings.reviewers) {
      const mode = text(form, `mode-${name}`) as Mode | undefined;
      if (mode) reviewers[name] = inMode(rule?.reviewers?.[name], mode);
    }
    // Empty says nothing. Zero does: no limit on rounds, and no money at all.
    const rounds = text(form, "rounds");
    const dollars = text(form, "budget");
    const confirm = text(form, "confirm");
    const whole = onlyRepo({ id: "", scope: next }) && !(rule && onlyRepo(rule));
    if (whole && (Object.keys(reviewers).length || text(form, "deadline") || text(form, "late")))
      return setProblem(
        "Say which pull requests it is for. Reviewers and times of a whole repository are in the table.",
      );
    if (prs.length && !next.repo) return setProblem("Numbers need a repository.");
    const made: Rule = {
      ...rule,
      id:
        rule?.id ??
        ruleName(
          next,
          settings.rules.map((r) => r.rule.id),
        ),
      scope: next,
      reviewers,
      deadline: text(form, "deadline"),
      on_timeout: text(form, "late") as Rule["on_timeout"],
      max_review_rounds: rounds === undefined ? undefined : Number(rounds),
      budget_cents: dollars === undefined ? undefined : Math.round(Number(dollars) * 100),
      one_pass: confirm === undefined ? undefined : confirm === "no",
    };
    if (made.on_timeout && (!made.deadline || made.deadline === "0s"))
      return setProblem("Say how much time they get before that happens.");
    const effects = [
      made.deadline,
      made.on_timeout,
      made.max_review_rounds,
      made.budget_cents,
      made.one_pass,
    ];
    if (!Object.keys(reviewers).length && effects.every((e) => e === undefined))
      return setProblem("Say what is different for them.");
    setProblem("");
    write.mutate([{ rule: made }]);
  };
  return (
    <Dialog title={rule ? "Change the rule" : "Add a rule"} onClose={onClose}>
      <form
        className="grid gap-4"
        onSubmit={(event) => {
          event.preventDefault();
          submit(new FormData(event.currentTarget));
        }}
      >
        <Field label="Repository">
          <Select name="repo" defaultValue={scope.repo ?? ""}>
            <option value="">Every repository</option>
            {[
              ...new Set([
                ...(scope.repo ? [scope.repo] : []),
                ...settings.repositories.map((r) => r.repo),
              ]),
            ].map((repo) => (
              <option key={repo} value={repo}>
                {repo}
              </option>
            ))}
          </Select>
        </Field>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Pull requests" hint="Numbers, for example 12, 14">
            <Input name="prs" inputMode="numeric" defaultValue={scope.prs?.join(", ")} />
          </Field>
          <Field label="Label">
            <Input name="label" defaultValue={scope.label} />
          </Field>
          <Field label="Branch" hint="release/* works too">
            <Input name="branch" defaultValue={scope.branch} />
          </Field>
          <Field label="Author">
            <Input name="author" defaultValue={scope.author} />
          </Field>
        </div>
        <fieldset className="grid gap-1.5">
          <legend className="mb-1.5 font-semibold">Reviewers</legend>
          {settings.reviewers.map((r) => (
            <label key={r.name} className="flex items-center justify-between gap-3">
              {r.title}
              <Select name={`mode-${r.name}`} defaultValue={rule?.reviewers?.[r.name]?.mode ?? ""}>
                <option value="">no change</option>
                <option value="required">has to answer</option>
                <option value="optional">is asked</option>
                <option value="off">is not asked</option>
              </Select>
            </label>
          ))}
        </fieldset>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label="Time to answer">
            <Select name="deadline" defaultValue={rule?.deadline ?? ""}>
              <option value="">no change</option>
              {[...new Set([...DEADLINES, ...(rule?.deadline ? [rule.deadline] : [])])].map((d) => (
                <option key={d} value={d}>
                  {duration(d)}
                </option>
              ))}
            </Select>
          </Field>
          <Field label="After that">
            <Select name="late" defaultValue={rule?.on_timeout ?? ""}>
              <option value="">no change</option>
              {LATE.slice(1).map(([value, words]) => (
                <option key={value} value={value}>
                  {words}
                </option>
              ))}
            </Select>
          </Field>
          <Field label="Most rounds" hint="Then a person decides. 0 is no limit.">
            <Input name="rounds" type="number" min={0} defaultValue={rule?.max_review_rounds} />
          </Field>
          <Field label="Most dollars" hint="Needs a price on the reviewer. 0 stops paid ones.">
            <Input
              name="budget"
              type="number"
              min={0}
              step="0.01"
              defaultValue={rule?.budget_cents !== undefined ? rule.budget_cents / 100 : undefined}
            />
          </Field>
        </div>
        <Field
          label="Confirmation"
          hint="When every problem is closed without a new commit, crq asks the reviewers once more."
        >
          <Select
            name="confirm"
            defaultValue={rule?.one_pass === undefined ? "" : rule.one_pass ? "no" : "yes"}
          >
            <option value="">no change</option>
            <option value="yes">ask once more</option>
            <option value="no">do not ask again</option>
          </Select>
        </Field>
        {problem && (
          <p role="alert" className="text-bad">
            {problem}
          </p>
        )}
        <Button type="submit" look="primary" disabled={write.isPending}>
          {rule ? "Save the rule" : "Add the rule"}
        </Button>
      </form>
    </Dialog>
  );
}

const lines = (form: FormData, name: string) =>
  String(form.get(name) ?? "")
    .split(/[\n,]+/)
    .map((s) => s.trim())
    .filter(Boolean);

export function Filters() {
  const { settings } = useEditing();
  const { filters } = settings;
  const write = useWrite("Saved.");
  return (
    <section>
      <Heading title="Never reviewed" hint="In every repository. They are listed as parked." />
      <Panel className="p-4">
        <form
          // A new value from elsewhere replaces what is in the fields.
          key={JSON.stringify(filters)}
          className="grid gap-4"
          onSubmit={(event) => {
            event.preventDefault();
            const form = new FormData(event.currentTarget);
            write.mutate([
              {
                filters: {
                  skip_authors: lines(form, "authors"),
                  skip_labels: lines(form, "labels"),
                  skip_marker: text(form, "marker"),
                },
              },
            ]);
          }}
        >
          <Field label="Authors" hint="Separated by commas, for example dependabot[bot]">
            <Input name="authors" defaultValue={filters.skip_authors.join(", ")} />
          </Field>
          <Field label="Labels">
            <Input name="labels" defaultValue={filters.skip_labels.join(", ")} />
          </Field>
          <Field label="Text in the description">
            <Input
              name="marker"
              className="font-mono text-[13px]"
              defaultValue={filters.skip_marker}
            />
          </Field>
          <span>
            <Button type="submit" disabled={write.isPending}>
              Save filters
            </Button>
          </span>
        </form>
      </Panel>
    </section>
  );
}

export function Removed() {
  const { settings } = useEditing();
  const add = useWrite("It is reviewed again.");
  if (!settings.removed.length) return null;
  return (
    <section>
      <Heading title="Removed" count={settings.removed.length} hint="crq asks for nothing there." />
      <Panel>
        <ul>
          {settings.removed.map((r) => (
            <li
              key={r.repo}
              className="flex items-center justify-between gap-3 border-line px-4 py-2 not-first:border-t"
            >
              <span>
                <b className="font-medium">{r.repo}</b> <Mute>{r.reason}</Mute>
              </span>
              <Button
                look="quiet"
                disabled={add.isPending}
                onClick={() => add.mutate([{ repo: { repo: r.repo } }])}
              >
                Add again
              </Button>
            </li>
          ))}
        </ul>
      </Panel>
    </section>
  );
}
