import { useMutation, useQuery, useSuspenseQuery } from "@tanstack/react-query";
import { createContext, use, useEffect, useMemo, useState, useSyncExternalStore } from "react";
import { ApiError, client, queries, write } from "../api/client";
import type { Change, Settings } from "../api/types";
import { complain, say } from "../ui/toast";
import {
  add,
  base,
  changes,
  compact,
  type Draft,
  draftOf,
  type Edit,
  EVERYWHERE,
  since,
  type Unsaved,
} from "./draft";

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
 * The unsaved work. It is kept outside the page, so it survives a look at
 * another one, but not a reload.
 */
type Store = { unsaved: Unsaved; saving: boolean; saved: number };
let store: Store = { unsaved: {}, saving: false, saved: 0 };
const listeners = new Set<() => void>();
const keep = (next: Partial<Store>) => {
  store = { ...store, ...next };
  for (const tell of listeners) tell();
};
const useStore = () =>
  useSyncExternalStore(
    (tell) => {
      listeners.add(tell);
      return () => listeners.delete(tell);
    },
    () => store,
  );

/** Until the page has read what it saved, an edit cannot be compared with that. */
const behind = (settings: Settings) => store.saving || settings.revision < store.saved;

export function useSettingsDraft(): Editing {
  const { data: settings } = useSuspenseQuery(queries.settings());
  const { unsaved, saving, saved } = useStore();
  const draft = useMemo(() => draftOf(settings, unsaved), [settings, unsaved]);
  const pending = useMemo(() => changes(settings, draft), [settings, draft]);
  const gone = useMemo(() => {
    const { places } = base(settings);
    return Object.keys(unsaved).find((at) => at !== EVERYWHERE && !places.has(at));
  }, [settings, unsaved]);

  useEffect(() => {
    if (saving || !saved || settings.revision < saved) return;
    keep({ saved: 0, unsaved: compact(settings, store.unsaved) });
  }, [settings, saving, saved]);
  useEffect(() => {
    if (!gone) return;
    const { [gone]: _, ...rest } = store.unsaved;
    keep({ unsaved: rest });
    complain(`${gone} was removed meanwhile, so your change there is gone too.`);
  }, [gone]);
  const unsafe = Object.keys(unsaved).length > 0;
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
    save: () => void save(settings.revision, pending, unsaved),
    edit: (edit) => {
      const next = add(store.unsaved, edit);
      keep({ unsaved: behind(settings) ? next : compact(settings, next) });
    },
    discard: () => keep({ unsaved: {} }),
  };
}

async function save(revision: number, list: Change[], sent: Unsaved) {
  keep({ saving: true });
  try {
    const saved = await saveChanges(revision, list);
    // What was changed while it was being saved is still unsaved.
    keep({ saving: false, saved: saved.revision, unsaved: since(store.unsaved, sent) });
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
