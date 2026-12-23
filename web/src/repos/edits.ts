import { useMutation, useQuery, useSuspenseQuery } from "@tanstack/react-query";
import { createContext, use, useEffect, useMemo, useState } from "react";
import { ApiError, client, queries, write } from "../api/client";
import type { Change, Settings } from "../api/types";
import { complain, say } from "../ui/toast";
import { add, apply, base, changes, type Draft, type Edit, EVERYWHERE } from "./draft";

export type Editing = {
  settings: Settings;
  draft: Draft;
  pending: Change[];
  saving: boolean;
  edit: (edit: Edit) => void;
  save: () => void;
  discard: () => void;
};
export const EditingContext = createContext<Editing | null>(null);
export function useEditing() {
  const value = use(EditingContext);
  if (!value) throw new Error("useEditing outside the settings");
  return value;
}

/** Unsaved work survives a look at another page, but not a reload. */
let unsaved: Edit[] = [];

export function useSettingsDraft(): Editing {
  const { data: settings } = useSuspenseQuery(queries.settings());
  const [edits, setEdits] = useState(unsaved);
  const replace = (next: Edit[]) => {
    unsaved = next;
    setEdits(next);
  };
  const { kept, gone } = useMemo(() => {
    const places = base(settings).places;
    const here = (edit: Edit) => edit.at === EVERYWHERE || places.has(edit.at);
    return { kept: edits.filter(here), gone: edits.filter((edit) => !here(edit)) };
  }, [settings, edits]);
  const draft = useMemo(() => kept.reduce(apply, base(settings)), [settings, kept]);
  const pending = useMemo(() => changes(settings, draft), [settings, draft]);

  useEffect(() => {
    if (!gone.length) return;
    unsaved = unsaved.filter((edit) => !gone.includes(edit));
    setEdits(unsaved);
    complain(`${gone[0].at} was removed meanwhile, so your change there is gone too.`);
  }, [gone]);
  useEffect(() => {
    if (!pending.length) return;
    const warn = (event: BeforeUnloadEvent) => event.preventDefault();
    addEventListener("beforeunload", warn);
    return () => removeEventListener("beforeunload", warn);
  }, [pending.length]);

  const save = useMutation({
    mutationFn: async (sent: Edit[]) => {
      await saveChanges(settings.revision, pending);
      return sent;
    },
    onSuccess: (sent) => {
      // What was changed while it was being saved is still unsaved.
      replace(unsaved.filter((edit) => !sent.includes(edit)));
      say("Saved.");
    },
    onError: complain,
  });
  return {
    settings,
    draft,
    pending,
    saving: save.isPending,
    save: () => save.mutate(kept),
    edit: (edit: Edit) => replace(add(settings, unsaved, edit)),
    discard: () => replace([]),
  };
}

/** Written, and read again before it counts as done, so the page never shows the old value in between. */
async function saveChanges(revision: number, list: Change[]) {
  try {
    await write(`settings?revision=${revision}`, { changes: list });
  } finally {
    await client.invalidateQueries({ queryKey: ["settings"] });
  }
}

/** For a change that is made at once, outside the unsaved ones. */
export function useWrite(done: string, after?: () => void) {
  const { data: settings } = useSuspenseQuery(queries.settings());
  return useMutation({
    mutationFn: (list: Change[]) => saveChanges(settings.revision, list),
    onSuccess: () => {
      say(done);
      after?.();
    },
    onError: complain,
  });
}

/** What saving would do, asked for once the person stops clicking. */
export function usePreview(revision: number, list: Change[]) {
  const [settled, setSettled] = useState(list);
  useEffect(() => {
    const timer = setTimeout(() => setSettled(list), 350);
    return () => clearTimeout(timer);
  }, [list]);
  const { data, error } = useQuery({
    ...queries.preview(revision, settled),
    enabled: settled.length > 0,
  });
  // Somebody else saved something. The edits are kept, and tried on that.
  const changed = error instanceof ApiError && error.code === "changed";
  useEffect(() => {
    if (changed) client.invalidateQueries({ queryKey: ["settings"] });
  }, [changed]);
  const refused = error instanceof ApiError && error.status === 400 ? error.message : undefined;
  const text = settled === list && !changed ? (refused ?? data?.text) : undefined;
  return { text: text ?? (error && !changed ? error.message : undefined), refused };
}
