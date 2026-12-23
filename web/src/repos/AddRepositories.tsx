import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { queries } from "../api/client";
import { Dialog } from "../ui/Dialog";
import { Button, Input, Mute, split } from "../ui/parts";
import { many, since, useNow } from "../ui/time";
import { useEditing, useWrite } from "./edits";

const NAME = /^[\w.-]+\/[\w.-]+$/;

export function AddRepositories({ onClose }: { onClose: () => void }) {
  const { settings } = useEditing();
  const known = [
    ...new Set([...settings.owners, ...settings.repositories].map((r) => split(r.repo).owner)),
  ];
  const [owner, setOwner] = useState(known[0] ?? "");
  const [asked, setAsked] = useState(known[0] ?? "");
  const [words, setWords] = useState("");
  const [chosen, setChosen] = useState<string[]>([]);
  const now = useNow();
  const found = useQuery({ ...queries.discover(asked), enabled: asked !== "" });
  const add = useWrite(
    chosen.length === 1
      ? `${chosen[0]} is reviewed from now on.`
      : "They are reviewed from now on.",
    onClose,
  );
  const typed = words.trim();
  const list = (found.data?.repositories ?? []).filter(
    (r) => r.state !== "reviewed" && r.repo.toLowerCase().includes(typed.toLowerCase()),
  );
  const direct =
    NAME.test(typed) && !list.some((r) => r.repo.toLowerCase() === typed.toLowerCase());
  const followed = settings.owners.some((o) => o.repo === `${asked}/*`.toLowerCase());
  const pick = (repo: string) =>
    setChosen(chosen.includes(repo) ? chosen.filter((r) => r !== repo) : [...chosen, repo]);

  return (
    <Dialog title="Add repositories" onClose={onClose}>
      <form
        className="flex flex-wrap items-end gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          setAsked(owner.trim());
        }}
      >
        <label className="grid flex-1 gap-1">
          <b className="font-semibold">Owner</b>
          <Input value={owner} onChange={(event) => setOwner(event.target.value)} />
        </label>
        <Button type="submit">Show repositories</Button>
      </form>

      {asked && !followed && (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded bg-sunk p-3">
          <p className="min-w-0 flex-1 basis-64">
            <b className="font-semibold">Everything of {asked}.</b> Also the ones that come later,
            but not archived ones or ones you removed.
          </p>
          <Button
            disabled={add.isPending}
            onClick={() => add.mutate([{ repo: { repo: `${asked}/*` } }])}
          >
            Follow {asked}
          </Button>
        </div>
      )}

      <Input
        type="search"
        placeholder="Search, or type owner/name"
        aria-label="Search repositories"
        value={words}
        onChange={(event) => setWords(event.target.value)}
      />
      {found.isFetching && <Mute>Asking GitHub.</Mute>}
      {found.error && <p className="text-bad">{found.error.message}</p>}
      <ul className="max-h-[42dvh] overflow-y-auto">
        {direct && (
          <li>
            <Choice repo={typed} on={chosen.includes(typed)} onChange={() => pick(typed)} />
          </li>
        )}
        {list.map((r) => (
          <li key={r.repo}>
            <Choice repo={r.repo} on={chosen.includes(r.repo)} onChange={() => pick(r.repo)}>
              {[
                r.private && "private",
                r.archived && "archived",
                r.fork && "fork",
                r.state === "removed" && "removed earlier",
                r.open ? many(r.open, "open pull request") : "nothing open",
                r.pushed && `changed ${since(r.pushed, now)} ago`,
              ]
                .filter(Boolean)
                .join(", ")}
            </Choice>
          </li>
        ))}
        {found.data && !list.length && !direct && <Mute>Nothing more to add here.</Mute>}
      </ul>
      {found.data?.truncated && <Mute>There are more. Type the name of the one you miss.</Mute>}
      <Button
        look="primary"
        disabled={!chosen.length || add.isPending}
        onClick={() => add.mutate(chosen.map((repo) => ({ repo: { repo } })))}
      >
        {chosen.length > 1 ? `Add ${chosen.length} repositories` : "Add"}
      </Button>
    </Dialog>
  );
}

const Choice = ({
  repo,
  on,
  onChange,
  children,
}: {
  repo: string;
  on: boolean;
  onChange: () => void;
  children?: React.ReactNode;
}) => (
  <label className="flex cursor-pointer items-baseline gap-3 rounded px-2 py-2 hover:bg-sunk">
    <input type="checkbox" className="size-4 accent-accent" checked={on} onChange={onChange} />
    <span className="min-w-0">
      <b className="font-medium break-all">{repo}</b>{" "}
      <Mute className="text-[0.94em]">{children}</Mute>
    </span>
  </label>
);
