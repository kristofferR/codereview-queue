import { useMutation, useQuery, useSuspenseQuery } from "@tanstack/react-query";
import { createContext, use, useEffect, useMemo, useState, useSyncExternalStore } from "react";
import { ApiError, client, queries, write } from "../api/client";
import type { Change, Settings } from "../api/types";
import { complain, say } from "../ui/toast";
import { add, apply, base, changes, type Draft, type Edit, EVERYWHERE } from "./draft";

export type Editing = {
  settings: Settings;
  draft: Draft;
  pending: Change[];
  saving: boolean;
  /** There is an edit that cannot be shown before the page has read what was saved. */
  waiting: boolean;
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

/**
 * The unsaved edits. They are kept outside the page, so they survive a look at
 * another one, but not a reload.
 */
type Unsaved = { edits: Edit[]; saving: boolean; saved: number };
let unsaved: Unsaved = { edits: [], saving: false, saved: 0 };
const listeners = new Set<() => void>();
const keep = (next: Partial<Unsaved>) => {
  unsaved = { ...unsaved, ...next };
  for (const tell of listeners) tell();
};
const useUnsaved = () =>
  useSyncExternalStore(
    (tell) => {
      listeners.add(tell);
      return () => listeners.delete(tell);
    },
    () => unsaved,
  );

const compact = (settings: Settings, edits: Edit[]) =>
  edits.reduce<Edit[]>((all, edit) => add(settings, all, edit), []);

/** Until the page has read what it saved, an edit cannot be compared with that. */
const behind = (settings: Settings) => unsaved.saving || settings.revision < unsaved.saved;

export function useSettingsDraft(): Editing {
  const { data: settings } = useSuspenseQuery(queries.settings());
  const { edits, saving, saved } = useUnsaved();
  const { kept, gone } = useMemo(() => {
    const places = base(settings).places;
    const here = (edit: Edit) => edit.at === EVERYWHERE || places.has(edit.at);
    return { kept: edits.filter(here), gone: edits.filter((edit) => !here(edit)) };
  }, [settings, edits]);
  const draft = useMemo(() => kept.reduce(apply, base(settings)), [settings, kept]);
  const pending = useMemo(() => changes(settings, draft), [settings, draft]);

  useEffect(() => {
    if (saving || !saved || settings.revision < saved) return;
    keep({ saved: 0, edits: compact(settings, unsaved.edits) });
  }, [settings, saving, saved]);
  useEffect(() => {
    if (!gone.length) return;
    keep({ edits: unsaved.edits.filter((edit) => !gone.includes(edit)) });
    complain(`${gone[0].at} was removed meanwhile, so your change there is gone too.`);
  }, [gone]);
  const unsafe = edits.length > 0;
  useEffect(() => {
    if (!unsafe) return;
    const warn = (event: BeforeUnloadEvent) => event.preventDefault();
    addEventListener("beforeunload", warn);
    return () => removeEventListener("beforeunload", warn);
  }, [unsafe]);

  return {
    settings,
    draft,
    pending,
    saving,
    waiting: unsafe && settings.revision < saved,
    save: () => void save(settings.revision, pending, kept),
    edit: (edit) =>
      keep({
        edits: behind(settings) ? [...unsaved.edits, edit] : add(settings, unsaved.edits, edit),
      }),
    discard: () => keep({ edits: [] }),
  };
}

async function save(revision: number, list: Change[], sent: Edit[]) {
  keep({ saving: true });
  try {
    const saved = await saveChanges(revision, list);
    // What was changed while it was being saved is still unsaved.
    keep({
      saving: false,
      saved: saved.revision,
      edits: unsaved.edits.filter((edit) => !sent.includes(edit)),
    });
    saved.say("Saved.");
  } catch (error) {
    keep({ saving: false });
    complain(error);
  }
}

/**
 * Written, and read again before it counts as done, so the page never shows the
 * old value in between. Gives back how to say so.
 */
async function saveChanges(from: number, list: Change[]) {
  const settings = queries.settings().queryKey;
  try {
    const { revision = 0 } = await write<{ revision?: number }>(`settings?revision=${from}`, {
      changes: list,
    });
    await client.invalidateQueries({ queryKey: settings });
    const seen = (client.getQueryData(settings)?.revision ?? 0) >= revision;
    return {
      revision,
      say: (text: string) =>
        say(
          seen ? text : `${text} The page still has to read it, until then it shows the old one.`,
        ),
    };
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
    onSuccess: (saved) => {
      saved.say(done);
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
