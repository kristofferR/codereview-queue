import { useQuery, useSuspenseQuery } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import { queries } from "./api/client";
import type { System as System_ } from "./api/types";
import { setTheme, type Theme, useTheme } from "./theme";
import { Dialog } from "./ui/Dialog";
import {
  Button,
  Command,
  Count,
  Lamp,
  Mute,
  Page,
  Panel,
  PullLink,
  Ref,
  Select,
  Title,
} from "./ui/parts";
import { clock, duration, many, since, useNow } from "./ui/time";

const LAMPS = { ok: "ready", warn: "limited", bad: "out" } as const;
const megabytes = (n: number) => `${(n / 1048576).toFixed(1)} MB`;

export function System() {
  const { data } = useSuspenseQuery(queries.system());
  const [log, setLog] = useState<System_["sessions"][number]>();
  const now = useNow();
  const { github, journal, fixer } = data;
  const hour = github.allowances.reduce(
    (worst, a) => (a.remaining / a.limit < worst.remaining / worst.limit ? a : worst),
    github.allowances[0] ?? { name: "", limit: 1, remaining: 1 },
  );
  return (
    <Page>
      <header className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <Title>System</Title>
          <p className="mt-1 text-mute">
            crq {data.version} on {data.host}, running for {since(data.started, now)}.
          </p>
        </div>
        <Appearance />
      </header>

      <Part title="Is everything in place">
        <Rows>
          {data.checks.map((c) => (
            <Row key={c.id} name={c.label} lamp={LAMPS[c.state]}>
              {c.detail}
              <Fix commands={c.fix} />
            </Row>
          ))}
        </Rows>
      </Part>

      <Part title="GitHub">
        <Rows>
          <Row
            name="Allowance"
            lamp={
              github.paused_until ? "out" : hour.remaining < hour.limit / 10 ? "limited" : "ready"
            }
          >
            {github.paused_until && <b>Paused until {clock(github.paused_until, now)}. </b>}
            {github.allowances
              .map(
                (a) =>
                  `${a.name}: ${(a.limit - a.remaining).toLocaleString("en")} of ${a.limit.toLocaleString("en")} used${a.resets ? `, new at ${clock(a.resets, now)}` : ""}`,
              )
              .join(". ")}
          </Row>
          {github.reads && (
            <Row name="Reading" lamp={github.reads.failed.length ? "limited" : "ready"}>
              {github.reads.waiting
                ? `${many(github.reads.waiting, "pull request")} to read.`
                : "Everything is read."}
              {github.reads.next_sweep &&
                ` Looks for new ones at ${clock(github.reads.next_sweep, now)}.`}
              {github.reads.failed.map((f) => (
                <p key={f.key}>
                  <PullLink at={f.key} className="underline">
                    <Ref at={f.key} />
                  </PullLink>{" "}
                  <span className="text-bad">{f.reason}</span>
                </p>
              ))}
            </Row>
          )}
          {github.requests && (
            <Row name="Requests">
              <details>
                <summary>
                  {github.requests.total.toLocaleString("en")} in {duration(github.requests.window)}
                </summary>
                <div className="mt-2 grid gap-4 sm:grid-cols-2">
                  <Counts title="Who" rows={github.requests.by_caller} />
                  <Counts title="What" rows={github.requests.by_endpoint} />
                </div>
              </details>
            </Row>
          )}
        </Rows>
      </Part>

      <Part title="Machines">
        <Rows>
          {data.machines.map((m) => (
            <Row
              key={m.name}
              name={m.name}
              lamp={
                m.here || (m.seen && now - Date.parse(m.seen) < 86_400_000) ? "ready" : "unused"
              }
            >
              {m.roles.map((role) => ROLES[role] ?? role).join(", ")}
              {m.version && `, crq ${m.version}`}
              {!m.here && m.seen && `, last seen ${since(m.seen, now)} ago`}
            </Row>
          ))}
        </Rows>
      </Part>

      <Part title="Automatic fixes" count={data.sessions.length}>
        <p className="mb-2.5 text-mute">
          {fixer.running
            ? `The fixer is running for ${many(fixer.repositories.length, "repository", "repositories")}.`
            : "No fixer is running. Agents that you start yourself work without one."}
        </p>
        {data.sessions.length > 0 && (
          <Rows>
            {data.sessions.map((s) => (
              <Row
                key={s.receipt}
                name={
                  <PullLink at={s.key}>
                    <Ref at={s.key} />
                  </PullLink>
                }
              >
                <span className="flex flex-wrap items-center justify-between gap-2">
                  <span>
                    {s.runner} is {s.phase}
                    {s.machine && ` on ${s.machine}`}, started {since(s.since, now)} ago
                  </span>
                  {s.log && (
                    <Button look="quiet" onClick={() => setLog(s)}>
                      Read its log
                    </Button>
                  )}
                </span>
              </Row>
            ))}
          </Rows>
        )}
      </Part>

      <Part title="Programs">
        <Rows>
          {data.tools.map((t) => (
            <Row
              key={t.name}
              name={t.name}
              lamp={t.found ? "ready" : t.required ? "out" : "unused"}
            >
              {t.found ? t.version || "found" : t.required ? "missing" : "not installed, optional"}
              <Mute>, {t.purpose}</Mute>
              {!t.found && <Fix commands={t.fix} />}
            </Row>
          ))}
        </Rows>
      </Part>

      <Part title="History">
        <Rows>
          <Row name="Journal">
            {megabytes(journal.bytes)}
            {journal.limit_bytes && `, trimmed at ${megabytes(journal.limit_bytes)}`}
            <p className="font-mono text-[13px] break-all text-mute">{journal.path}</p>
          </Row>
        </Rows>
      </Part>
      {log && <Log session={log} onClose={() => setLog(undefined)} />}
    </Page>
  );
}

const ROLES: Record<string, string> = {
  serve: "runs crq",
  agents: "has agents",
  fixer: "runs the fixer",
  review: "runs local reviews",
};

const Part = ({
  title,
  count,
  children,
}: {
  title: string;
  count?: number;
  children: ReactNode;
}) => (
  <section className="mt-8">
    <h2 className="mb-2.5 text-lg font-semibold">
      {title} {count ? <Count>{count}</Count> : null}
    </h2>
    {children}
  </section>
);

const Rows = ({ children }: { children: ReactNode }) => (
  <Panel>
    <dl>{children}</dl>
  </Panel>
);

const Row = ({
  name,
  lamp,
  children,
}: {
  name: ReactNode;
  lamp?: Parameters<typeof Lamp>[0]["state"];
  children: ReactNode;
}) => (
  <div className="grid gap-x-4 border-line px-4 py-2.5 not-first:border-t sm:grid-cols-[200px_minmax(0,1fr)]">
    <dt className="font-semibold">
      {lamp && <Lamp state={lamp} />}
      {name}
    </dt>
    <dd className="min-w-0">{children}</dd>
  </div>
);

const Fix = ({ commands }: { commands?: string[] }) =>
  commands?.length ? (
    <span className="mt-1.5 grid gap-1.5">
      {commands.map((command) => (
        <Command key={command}>{command}</Command>
      ))}
    </span>
  ) : null;

const Counts = ({ title, rows }: { title: string; rows: { name: string; count: number }[] }) => (
  <table className="w-full">
    <caption className="text-left text-mute">{title}</caption>
    <tbody>
      {rows.map((r) => (
        <tr key={r.name}>
          <td className="py-0.5 pr-3 break-all">{r.name}</td>
          <td className="text-right align-top tabular-nums">{r.count.toLocaleString("en")}</td>
        </tr>
      ))}
    </tbody>
  </table>
);

function Log({ session, onClose }: { session: System_["sessions"][number]; onClose: () => void }) {
  const { data, error } = useQuery(queries.log(session.receipt));
  return (
    <Dialog title={`Log of ${session.key}`} onClose={onClose}>
      {error && <p className="text-bad">{error.message}</p>}
      {data?.truncated && <Mute>Only the end of {megabytes(data.bytes)}.</Mute>}
      {data && (
        <pre className="max-h-[60dvh] overflow-auto rounded bg-sunk p-3 font-mono text-[13px] whitespace-pre-wrap">
          {data.text || "It is empty."}
        </pre>
      )}
    </Dialog>
  );
}

function Appearance() {
  const theme = useTheme();
  return (
    <label className="flex items-center gap-2">
      <Mute>Appearance</Mute>
      <Select value={theme} onChange={(event) => setTheme(event.target.value as Theme)}>
        <option value="system">as the system</option>
        <option value="light">light</option>
        <option value="dark">dark</option>
      </Select>
    </label>
  );
}
