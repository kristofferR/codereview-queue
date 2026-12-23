import { Link } from "@tanstack/react-router";
import clsx from "clsx";
import { type ButtonHTMLAttributes, type ComponentProps, type ReactNode, useState } from "react";
import type { LaneState, ReviewState, Turn } from "../api/types";

const LOOK = {
  primary: "border-transparent bg-accent text-on hover:brightness-110",
  normal: "border-line bg-panel hover:border-mute",
  quiet: "border-transparent px-2 font-medium text-mute hover:bg-sunk hover:text-ink",
};
export type Look = keyof typeof LOOK;

export const buttonClass = (look: Look = "normal", className?: string) =>
  clsx(
    "inline-flex min-h-10 items-center justify-center rounded border px-3.5 text-[0.95em] font-semibold whitespace-nowrap disabled:opacity-50 sm:min-h-[34px]",
    LOOK[look],
    className,
  );

export function Button({
  look,
  className,
  ...rest
}: ButtonHTMLAttributes<HTMLButtonElement> & { look?: Look }) {
  return <button type="button" className={buttonClass(look, className)} {...rest} />;
}

const DOT: Record<Turn, string> = {
  you: "bg-accent",
  nobody: "border-2 border-nobody",
  agent: "bg-agent",
  reviewer: "bg-reviewer",
  github: "bg-reviewer",
  parked: "bg-parked",
};

/** Whose turn it is. The words beside it always say the same. */
export const Dot = ({ turn }: { turn: Turn }) => (
  <i
    aria-hidden
    className={clsx("mr-2.5 inline-block size-[9px] flex-none rounded-full", DOT[turn])}
  />
);

const LAMP: Record<string, string> = {
  ready: "bg-ok",
  busy: "bg-ok",
  limited: "bg-wait",
  out: "bg-bad",
};
export const Lamp = ({ state }: { state: LaneState }) => (
  <i
    aria-hidden
    className={clsx(
      "mr-2 inline-block size-[9px] flex-none rounded-[2px]",
      look(LAMP, state) ?? "border-2 border-parked",
    )}
  />
);

export const Count = ({ children }: { children: ReactNode }) => (
  <span className="font-normal text-mute tabular-nums">{children}</span>
);

export const Mute = ({ children, className }: { children: ReactNode; className?: string }) => (
  <span className={clsx("text-mute", className)}>{children}</span>
);

/** What we say for a code, or nothing for one that came later. */
export const look = <T,>(table: Record<string, T>, code = ""): T | undefined =>
  Object.hasOwn(table, code) ? table[code] : undefined;

const PREFIX = /^(?:feat|fix|docs|chore|refactor|perf|test|build|ci|style)(?:\([^)]*\))?!?:\s*/i;

/** A title without "feat(app):", for lists where the words matter. */
export function headline(title: string) {
  const rest = title.replace(PREFIX, "");
  return rest && rest !== title ? rest[0].toUpperCase() + rest.slice(1) : title;
}

/** owner/name#12, or a repository. The page is about one person's repositories, so the owner is only a title. */
export function split(key: string) {
  const [repo, pr] = key.split("#");
  const [owner, name] = repo.split("/");
  return { repo, owner, name: name ?? owner, pr: pr ? Number(pr) : undefined };
}

export const Ref = ({ at }: { at: string }) => {
  const { name, pr } = split(at);
  return (
    <span title={at} className="break-words">
      {name} {pr && <span className="tabular-nums">#{pr}</span>}
    </span>
  );
};

export function PullLink({
  at,
  children,
  className,
}: {
  at: string;
  children: ReactNode;
  className?: string;
}) {
  const { owner, name, pr = 0 } = split(at);
  return (
    <Link
      to="/pr/$owner/$name/$pr"
      params={{ owner, name, pr }}
      className={clsx("hover:underline", className)}
    >
      {children}
    </Link>
  );
}

const WORDS: Record<string, [tone: string, words: string]> = {
  clean: ["text-ok", "found nothing"],
  findings: ["text-bad", "found problems"],
  running: ["text-reviewer", "is reading it"],
  asked: ["text-reviewer", "was asked"],
  limited: ["text-reviewer", "waits for its allowance"],
  queued: ["text-reviewer", "is next in line"],
  late: ["text-bad", "missed its time limit"],
  silent: ["text-bad", "did not react"],
  unavailable: ["text-bad", "cannot review this"],
  out: ["text-mute", "account cannot review"],
  budget: ["text-mute", "budget is used up"],
  refused: ["text-bad", "cannot be asked"],
  skipped: ["text-mute", "skipped, it took too long"],
  answered_before: ["text-ok", "answered on an earlier commit"],
  summary_only: ["text-mute", "wrote only a summary"],
  idle: ["text-mute", "not asked"],
  awaited: ["text-reviewer", "starts by itself"],
};

export const stateWords = (state: ReviewState) => look(WORDS, state) ?? ["text-mute", state];

export const State = ({ state, findings }: { state: ReviewState; findings?: number }) => {
  const [tone, words] = stateWords(state);
  return (
    <span className={tone}>
      {state === "findings" && findings
        ? `found ${findings} ${findings === 1 ? "problem" : "problems"}`
        : words}
    </span>
  );
};

export function Switch({
  on,
  onChange,
  ...rest
}: { on: boolean; onChange: (on: boolean) => void } & Omit<
  ButtonHTMLAttributes<HTMLButtonElement>,
  "onChange"
>) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={on}
      onClick={() => onChange(!on)}
      className={clsx(
        "relative h-[25px] w-[42px] flex-none rounded-full border",
        on ? "border-accent bg-accent" : "border-mute bg-sunk",
      )}
      {...rest}
    >
      <i
        className={clsx(
          "absolute top-[3px] left-[3px] size-[17px] rounded-full transition-transform motion-reduce:transition-none",
          on ? "translate-x-[17px] bg-on" : "bg-mute",
        )}
      />
    </button>
  );
}

const FIELD =
  "min-h-10 rounded border border-line bg-panel px-3 placeholder:text-mute sm:min-h-[36px] max-w-full";

export const Input = ({ className, ...rest }: ComponentProps<"input">) => (
  <input className={clsx(FIELD, className)} {...rest} />
);
export const Area = ({ className, ...rest }: ComponentProps<"textarea">) => (
  <textarea className={clsx(FIELD, "field-sizing-content py-2", className)} {...rest} />
);
export const Select = ({ className, ...rest }: ComponentProps<"select">) => (
  <select className={clsx(FIELD, "px-2", className)} {...rest} />
);

export function Field({
  label,
  hint,
  children,
}: {
  label: string;
  hint?: string;
  children: ReactNode;
}) {
  return (
    // biome-ignore lint/a11y/noLabelWithoutControl: the control is a child
    <label className="grid gap-1">
      <span className="font-semibold">{label}</span>
      {children}
      {hint && <span className="text-[0.92em] text-mute">{hint}</span>}
    </label>
  );
}

export const Facts = ({ rows }: { rows: (readonly [string, ReactNode] | false | undefined)[] }) => (
  <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5">
    {rows.map(
      (row) =>
        row && (
          <div key={row[0]} className="contents">
            <dt className="text-mute">{row[0]}</dt>
            <dd className="break-words">{row[1]}</dd>
          </div>
        ),
    )}
  </dl>
);

export const Command = ({ children }: { children: string }) => (
  <span className="flex items-center gap-2 rounded bg-sunk py-1.5 pr-1.5 pl-3">
    <code className="min-w-0 flex-1 overflow-x-auto font-mono text-[13px] whitespace-nowrap">
      {children}
    </code>
    <CopyButton text={children} />
  </span>
);

export function CopyButton({ text, label = "Copy" }: { text: string; label?: string }) {
  const [done, setDone] = useState("");
  return (
    <Button
      look="quiet"
      className="min-h-8 sm:min-h-7"
      onBlur={() => setDone("")}
      onClick={() =>
        navigator.clipboard.writeText(text).then(
          () => setDone("Copied"),
          () => setDone("Could not copy"),
        )
      }
    >
      <span aria-live="polite">{done || label}</span>
    </Button>
  );
}

export const Page = ({ children, wide }: { children: ReactNode; wide?: boolean }) => (
  <main
    className={clsx(
      "mx-auto px-3.5 pt-5 pb-16 sm:px-6 sm:pt-8",
      wide ? "max-w-[1400px]" : "max-w-[980px]",
    )}
  >
    {children}
  </main>
);

export const Title = ({ children }: { children: ReactNode }) => (
  <h1 className="text-[27px] font-bold tracking-[-0.015em] text-balance">{children}</h1>
);

export const Panel = ({ children, className }: { children: ReactNode; className?: string }) => (
  <div className={clsx("rounded bg-panel", className)}>{children}</div>
);
