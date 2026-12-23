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
let saving = false;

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
      saving = true;
      return { sent, say: await saveChanges(settings.revision, pending) };
    },
    onSuccess: ({ sent, say }) => {
      unsaved = unsaved.filter((edit) => !sent.includes(edit));
      say("Saved.");
    },
    onError: complain,
    onSettled: () => {
      saving = false;
      // What was changed meanwhile is compared with what is saved now.
      const now = client.getQueryData(queries.settings().queryKey) ?? settings;
      replace(unsaved.reduce<Edit[]>((all, edit) => add(now, all, edit), []));
    },
  });
  return {
    settings,
    draft,
    pending,
    saving: save.isPending,
    save: () => save.mutate(kept),
    edit: (edit: Edit) => replace(saving ? [...unsaved, edit] : add(settings, unsaved, edit)),
    discard: () => replace([]),
  };
}

/**
 * Written, and read again before it counts as done, so the page never shows the
 * old value in between. Gives back how to say so.
 */
async function saveChanges(revision: number, list: Change[]) {
  const settings = queries.settings().queryKey;
  try {
    const saved = await write<{ revision?: number }>(`settings?revision=${revision}`, {
      changes: list,
    });
    await client.invalidateQueries({ queryKey: settings });
    const seen = client.getQueryData(settings)?.revision ?? 0;
    return seen >= (saved.revision ?? 0)
      ? say
      : (text: string) =>
          complain(`${text} But the page still shows how it was before. Reload it.`);
  } catch (error) {
    await client.invalidateQueries({ queryKey: settings });
    throw error;
  }
}

/** For a change that is made at once, outside the unsaved ones. */
export function useWrite(done: string, after?: () => void) {
  const { data: settings } = useSuspenseQuery(queries.settings());
  return useMutation({
    mutationFn: (list: Change[]) => saveChanges(settings.revision, list),
    onSuccess: (say) => {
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
