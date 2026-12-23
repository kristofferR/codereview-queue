import { useMutation } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import { ApiError, client, LIVE, write } from "../api/client";
import type { Action, ActionId, MergeMethod, MergeResult, Pull } from "../api/types";
import { Dialog } from "../ui/Dialog";
import { Button, Command, CopyButton, Field, Input, type Look, Select } from "../ui/parts";
import { many } from "../ui/time";
import { complain, say } from "../ui/toast";

export const reread = () =>
  client.invalidateQueries({ predicate: (query) => LIVE.has(query.queryKey[0]) });

const target = (pull: Pull) => ({ repo: pull.repo, pr: pull.pr, head: pull.head });

export const reviewerTitle = (pull: Pull, name = "") =>
  pull.reviewers.find((r) => r.name === name)?.title ?? name;

export const find = (pull: Pull, id: ActionId) => pull.actions?.find((a) => a.id === id);

const LABEL: Partial<Record<ActionId, string>> = {
  pause: "Pause",
  resume: "Resume",
  prioritize: "Move to front",
  fix: "Start a fix",
  release: "Free it for another agent",
  refresh: "Read again",
};

export function actionLabel(pull: Pull, action: Action) {
  const who = reviewerTitle(pull, action.reviewer);
  if (action.id === "ask") return action.again ? `Ask ${who} again` : `Ask ${who} now`;
  if (action.id === "without") return `Go on without ${who}`;
  if (action.id === "with") return `Wait for ${who} after all`;
  return LABEL[action.id as ActionId] ?? action.id;
}

/** The one thing worth a button beside the pull request in a list. */
export function mainAction(pull: Pull): Action | undefined {
  const late = pull.reviewers.find((r) => r.overdue || r.state === "late" || r.state === "silent");
  switch (pull.turn) {
    case "nobody":
      return find(pull, "release") ?? find(pull, "fix");
    case "you":
      return (
        find(pull, "merge") ??
        find(pull, "resume") ??
        find(pull, "without") ??
        find(pull, "ask") ??
        find(pull, "fix")
      );
    case "reviewer":
      return late && pull.actions?.find((a) => a.id === "without" && a.reviewer === late.name);
  }
}

async function run(pull: Pull, action: Action, reason?: string): Promise<string> {
  const at = target(pull);
  const who = reviewerTitle(pull, action.reviewer);
  switch (action.id) {
    case "pause":
      await write("hold", { ...at, reason: reason || "paused in the dashboard" });
      return `Paused #${pull.pr}.`;
    case "resume":
      await write("hold", { repo: pull.repo, pr: pull.pr, release: true });
      return `#${pull.pr} is back in the queue.`;
    case "prioritize":
      await write("prioritize", at);
      return `#${pull.pr} goes first.`;
    case "ask":
      await write("ask", { ...at, reviewer: action.reviewer });
      return `${who} is asked as soon as it is its turn.`;
    case "without":
    case "with":
      await write("without", {
        repo: pull.repo,
        pr: pull.pr,
        reviewer: action.reviewer,
        undo: action.id === "with" || undefined,
      });
      return action.id === "with"
        ? `#${pull.pr} waits for ${who} again.`
        : `#${pull.pr} goes on without ${who}.`;
    case "fix":
      await write("fix", at);
      return `A fix has started on #${pull.pr}.`;
    case "release":
      await write("release", {
        repo: pull.repo,
        pr: pull.pr,
        receipt: action.receipt,
        reason: "its agent is gone",
      });
      return `#${pull.pr} is free for another agent.`;
    case "refresh":
      await write(`refresh?repo=${encodeURIComponent(pull.repo)}&pr=${pull.pr}`, {});
      return `Read #${pull.pr} again.`;
    default:
      throw new Error(`This page does not know "${action.id}".`);
  }
}

/** What to do instead when crq cannot do it from here. */
function Instead({
  title,
  action,
  onClose,
}: {
  title: string;
  action: Pick<Action, "unavailable" | "command" | "prompt">;
  onClose: () => void;
}) {
  return (
    <Dialog title={title} onClose={onClose}>
      <p>{action.unavailable}</p>
      {action.command && (
        <div className="grid gap-1.5">
          <b>Run this instead</b>
          <Command>{action.command}</Command>
        </div>
      )}
      {action.prompt && (
        <div className="grid gap-1.5">
          <span className="flex items-center justify-between">
            <b>Or give this to an agent</b>
            <CopyButton text={action.prompt} />
          </span>
          <p className="rounded bg-sunk px-3 py-2 whitespace-pre-wrap">{action.prompt}</p>
        </div>
      )}
    </Dialog>
  );
}

export function ActionButton({ pull, action, look }: { pull: Pull; action: Action; look?: Look }) {
  const [open, setOpen] = useState<"pause" | Pick<Action, "unavailable" | "command" | "prompt">>();
  const [reason, setReason] = useState("");
  const mutation = useMutation({
    mutationFn: (why?: string) => run(pull, action, why),
    onSuccess: (text) => {
      setOpen(undefined);
      say(text);
    },
    onError: (error) => {
      if (error instanceof ApiError && error.command)
        setOpen({ unavailable: error.message, command: error.command, prompt: error.prompt });
      else complain(error);
    },
    onSettled: reread,
  });
  if (action.id === "merge") return <MergeButton pulls={[pull]} look={look} />;
  const label = actionLabel(pull, action);
  const click = () => {
    if (action.unavailable) setOpen(action);
    else if (action.id === "pause") setOpen("pause");
    else mutation.mutate(undefined);
  };
  return (
    <>
      <Button look={look} disabled={mutation.isPending} onClick={click}>
        {label}
      </Button>
      {open === "pause" && (
        <Dialog title={`Pause #${pull.pr}`} onClose={() => setOpen(undefined)}>
          <form
            className="grid gap-4"
            onSubmit={(event) => {
              event.preventDefault();
              mutation.mutate(reason.trim());
            }}
          >
            <p>Nobody is asked to review or fix it until you resume it, also after a push.</p>
            <Field label="Why" hint="Optional. Agents see this too.">
              <Input value={reason} onChange={(e) => setReason(e.target.value)} />
            </Field>
            <Button type="submit" look="primary" disabled={mutation.isPending}>
              Pause
            </Button>
          </form>
        </Dialog>
      )}
      {typeof open === "object" && (
        <Instead title={label} action={open} onClose={() => setOpen(undefined)} />
      )}
    </>
  );
}

const METHODS: Record<MergeMethod, string> = {
  squash: "as one commit",
  merge: "with a merge commit",
  rebase: "rebased",
};
const REMEMBER = "crq.merge-method";

/** Merges after a second click. Every one is checked again by crq before it is merged. */
export function MergeButton({
  pulls,
  look,
  children = "Merge",
}: {
  pulls: Pull[];
  look?: Look;
  children?: ReactNode;
}) {
  const [asking, setAsking] = useState(false);
  const [method, setMethod] = useState(
    () => (localStorage.getItem(REMEMBER) as MergeMethod | null) ?? "squash",
  );
  const actions = pulls.map((pull) => find(pull, "merge"));
  const needsMethod = actions.some((a) => a && !a.method);
  const mutation = useMutation({
    mutationFn: () =>
      write<{ results: MergeResult[] }>("merge", {
        pulls: pulls.map(target),
        method: needsMethod ? method : undefined,
      }),
    onSuccess: ({ results }) => {
      setAsking(false);
      const problems = results.filter((r) => r.result !== "merged" && r.result !== "accepted");
      const done = results.length - problems.length;
      if (problems.length)
        complain(
          `${done ? `Merged ${done}. ` : ""}${problems.map((r) => `${r.key}: ${r.text}`).join(" ")}`,
        );
      else say(results.length === 1 ? results[0].text : `Merged ${many(done, "pull request")}.`);
    },
    onError: complain,
    onSettled: reread,
  });

  const only = actions.length === 1 ? actions[0] : undefined;
  const [instead, setInstead] = useState(false);
  if (only?.unavailable)
    return (
      <>
        <Button look={look} onClick={() => setInstead(true)}>
          How to merge
        </Button>
        {instead && (
          <Instead
            title={`Merge #${pulls[0].pr}`}
            action={only}
            onClose={() => setInstead(false)}
          />
        )}
      </>
    );
  if (!asking)
    return (
      <Button look={look} onClick={() => setAsking(true)}>
        {children}
      </Button>
    );
  return (
    <span className="inline-flex flex-wrap items-center justify-end gap-2 font-semibold">
      <span>
        {pulls.length > 1 ? `Merge all ${pulls.length}` : `Merge into ${pulls[0].base}`}
        {needsMethod ? "" : "?"}
      </span>
      {needsMethod && (
        <Select
          aria-label="How to merge"
          value={method}
          onChange={(event) => {
            const next = event.target.value as MergeMethod;
            localStorage.setItem(REMEMBER, next);
            setMethod(next);
          }}
        >
          {Object.entries(METHODS).map(([value, words]) => (
            <option key={value} value={value}>
              {words}
            </option>
          ))}
        </Select>
      )}
      <Button
        look="primary"
        autoFocus
        disabled={mutation.isPending}
        onClick={() => mutation.mutate()}
      >
        {mutation.isPending ? "Merging" : "Merge"}
      </Button>
      <Button look="quiet" disabled={mutation.isPending} onClick={() => setAsking(false)}>
        Cancel
      </Button>
      <MergeNotes pulls={pulls} />
    </span>
  );
}

/** Whose review it goes without. Said before the second click, never after. */
export function MergeNotes({ pulls }: { pulls: Pull[] }) {
  const notes = pulls.flatMap((pull) => {
    const merge = find(pull, "merge");
    const at = pulls.length > 1 ? `#${pull.pr}: ` : "";
    return [
      ...(merge?.went_without ?? []).map(
        (s) => `${at}without ${reviewerTitle(pull, s.reviewer)}, ${s.why}`,
      ),
      ...(merge?.still_running ?? []).map(
        (name) => `${at}${reviewerTitle(pull, name)} has not answered yet`,
      ),
    ];
  });
  if (!notes.length) return null;
  return (
    <span className="basis-full text-right text-[0.92em] font-normal text-mute">
      {notes.join(". ")}.
    </span>
  );
}
