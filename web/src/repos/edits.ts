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
  onto,
  type Unsaved,
} from "./draft";

export type Editing = {
  settings: Settings;
  /** The newest one that is known, also when it is not read again yet. */
  revision: number;
  /** What is saved, also what the page has not read again yet. */
  saved: Draft;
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

/**
 * The work on the settings, in layers on top of what was read: what is written
 * but not read again yet, what is being written, and what is unsaved. It is
 * kept outside the page, so it survives a look at another one, but not a reload.
 */
type Store = {
  written: Unsaved;
  sending?: Unsaved;
  unsaved: Unsaved;
  /** The revision that has what is written. */
  revision: number;
};
let store: Store = { written: {}, unsaved: {}, revision: 0 };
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

export function useSettingsDraft(): Editing {
  const { data: settings } = useSuspenseQuery(queries.settings());
  const { written, sending, unsaved, revision } = useStore();
  const saved = useMemo(
    () => draftOf(base(settings), onto(written, sending ?? {})),
    [settings, written, sending],
  );
  const draft = useMemo(() => draftOf(saved, unsaved), [saved, unsaved]);
  const pending = useMemo(() => changes(saved, draft), [saved, draft]);
  const gone = useMemo(() => {
    const { places } = base(settings);
    return Object.keys(unsaved).find((at) => at !== EVERYWHERE && !places.has(at));
  }, [settings, unsaved]);

  useEffect(() => {
    if (!revision || settings.revision < revision) return;
    keep({
      written: {},
      revision: 0,
      // Somebody else may have changed it since.
      unsaved: compact(draftOf(base(settings), store.sending ?? {}), store.unsaved),
    });
  }, [settings, revision]);
  useEffect(() => {
    if (!gone) return;
    const { [gone]: _, ...rest } = store.unsaved;
    keep({ unsaved: rest });
    complain(`${gone} was removed meanwhile, so your change there is gone too.`);
  }, [gone]);
  const unsafe = Object.keys(unsaved).length > 0 || !!sending;
  useEffect(() => {
    if (!unsafe) return;
    const warn = (event: BeforeUnloadEvent) => event.preventDefault();
    addEventListener("beforeunload", warn);
    return () => removeEventListener("beforeunload", warn);
  }, [unsafe]);

  const newest = Math.max(settings.revision, revision);
  return {
    settings,
    revision: newest,
    saved,
    draft,
    pending,
    saving: !!sending,
    save: () => void save(newest, pending),
    edit: (edit) => keep({ unsaved: compact(saved, add(store.unsaved, edit)) }),
    discard: () => keep({ unsaved: {} }),
  };
}

async function save(from: number, list: Change[]) {
  const sending = store.unsaved;
  keep({ sending, unsaved: {} });
  try {
    const { revision, say } = await saveChanges(from, list);
    keep({ sending: undefined, written: onto(store.written, sending), revision });
    say("Saved.");
  } catch (error) {
    // Not written, so it is unsaved again, under what was picked meanwhile.
    const read = client.getQueryData(queries.settings().queryKey);
    const unsaved = onto(sending, store.unsaved);
    keep({
      sending: undefined,
      unsaved: read ? compact(draftOf(base(read), store.written), unsaved) : unsaved,
    });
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
      say: (text: string) => say(seen ? text : `${text} The page could not read it again yet.`),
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
    mutationFn: (list: Change[]) => saveChanges(Math.max(settings.revision, store.revision), list),
    // What this changed is only on the page once it is read. Until then the
    // server refuses what is written on the older revision, as it should: a
    // setting of a repository that was just removed would add it again.
    onSuccess: ({ say }) => {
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
