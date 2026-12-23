import { useSyncExternalStore } from "react";
import { client, LIVE, queries } from "./client";

export type Live = "connecting" | "live" | "lost";

let state: Live = "connecting";
const listeners = new Set<() => void>();
const set = (next: Live) => {
  if (next === state) return;
  state = next;
  for (const tell of listeners) tell();
};

let revision = -1;
let settings = -1;
let pending: ReturnType<typeof setTimeout> | undefined;
let last = 0;

// Everything on screen is read again, at most once a second.
function refresh(withSettings: boolean) {
  if (withSettings) client.invalidateQueries({ queryKey: ["settings"] });
  if (pending) return;
  pending = setTimeout(
    () => {
      pending = undefined;
      last = Date.now();
      client.invalidateQueries({ predicate: (q) => LIVE.has(q.queryKey[0]) });
    },
    Math.max(0, last + 1000 - Date.now()),
  );
}

export function connect(): () => void {
  const events = new EventSource("/api/events");
  events.addEventListener("change", (event) => {
    const now = JSON.parse((event as MessageEvent<string>).data) as {
      revision: number;
      settings_revision: number;
    };
    set("live");
    // The first event says nothing new when the page has just read the same.
    const seen =
      revision < 0 ? client.getQueryData(queries.dashboard().queryKey)?.revision : revision;
    if (now.revision !== seen) refresh(now.settings_revision !== settings);
    revision = now.revision;
    settings = now.settings_revision;
  });
  events.onerror = () => set("lost");
  return () => {
    events.close();
    clearTimeout(pending);
    pending = undefined;
    state = "connecting";
  };
}

export const useLive = () =>
  useSyncExternalStore(
    (tell) => {
      listeners.add(tell);
      return () => listeners.delete(tell);
    },
    () => state,
  );
