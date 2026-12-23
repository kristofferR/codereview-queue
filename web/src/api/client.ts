import { QueryClient, queryOptions } from "@tanstack/react-query";
import type {
  Activity,
  Change,
  Dashboard,
  Discovered,
  FixLog,
  Preview,
  Pull,
  PullPage,
  Settings,
  System,
  Timeline,
} from "./types";

/** crq's own sentence about what went wrong, and a code when a page can act on it. */
export class ApiError extends Error {
  readonly code?: string;
  readonly command?: string;
  readonly prompt?: string;
  constructor(
    answer: { error?: string; code?: string; command?: string; prompt?: string },
    /** 0 when there was no answer at all. */
    readonly status = 0,
  ) {
    super(answer.error ?? "crq did not say why.");
    this.code = answer.code;
    this.command = answer.command;
    this.prompt = answer.prompt;
  }
}

async function answer<T>(response: Response): Promise<T> {
  const body = await response.json().catch(() => undefined);
  if (response.ok && body !== undefined) return body as T;
  throw new ApiError(
    body ?? { error: `crq answered ${response.status} without a reason.` },
    response.status,
  );
}

async function read<T>(path: string, signal: AbortSignal): Promise<T> {
  const response = await fetch(path, { signal, headers: { "X-CRQ-Dashboard": "1" } }).catch(
    (error) => {
      if (signal.aborted) throw error;
      throw new ApiError({ error: "crq does not answer." });
    },
  );
  return answer<T>(response);
}

export async function write<T = { accepted: boolean }>(path: string, body: unknown): Promise<T> {
  const response = await fetch(`/api/dashboard/${path}`, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-CRQ-Dashboard": "1" },
    body: JSON.stringify(body),
  }).catch(() => {
    throw new ApiError({ error: "crq did not answer. Look again before you repeat it." });
  });
  return answer<T>(response);
}

/** Read again now and then after a failure, or when the answer itself says so. */
const view = <T>(
  key: readonly unknown[],
  path: string,
  next: (data: T) => number | false = () => false,
) =>
  queryOptions({
    queryKey: key,
    queryFn: ({ signal }) => read<T>(path, signal),
    refetchInterval: ({ state: { data, error } }) =>
      error
        ? error instanceof ApiError && error.status === 404
          ? false
          : 10_000
        : data === undefined
          ? false
          : next(data as T),
  });

const LATER = 2000;
const MINUTE = 60_000;

/**
 * Some answers change with the clock alone, so they are read again just after
 * that, and otherwise every minute, because not everything makes an event. It
 * counts from the time of the answer, so a slow one is read at once.
 */
export function untilNext(now: string, pulls: Pull[]) {
  const wait = pulls
    .map((pull) => Date.parse(pull.next?.at ?? "") - Date.parse(now))
    .filter((ms) => ms > 0);
  return Math.min(...wait.map((ms) => ms + LATER), MINUTE);
}

export const queries = {
  dashboard: () =>
    view<Dashboard>(["dashboard"], "/api/dashboard", ({ now, pulls }) => untilNext(now, pulls)),
  pull: (repo: string, pr: number) =>
    view<PullPage>(["pull", repo, pr], `/api/pr/${repo}/${pr}`, ({ now, pull }) =>
      untilNext(now, [pull]),
    ),
  settings: () => view<Settings>(["settings"], "/api/settings"),
  preview: (revision: number, changes: Change[]) =>
    queryOptions({
      queryKey: ["preview", revision, changes],
      queryFn: () => write<Preview>(`settings/preview?revision=${revision}`, { changes }),
      staleTime: Number.POSITIVE_INFINITY,
      retry: false,
    }),
  timeline: () => view<Timeline>(["timeline"], "/api/timeline?minutes=60&ahead=45", () => MINUTE),
  // A fixer that starts makes no event.
  system: () => view<System>(["system"], "/api/system", () => MINUTE),
  log: (receipt: number) =>
    view<FixLog>(["log", receipt], `/api/log/${receipt}`, ({ live }) => (live ? 2000 : false)),
  discover: (owner: string) =>
    view<Discovered>(["discover", owner], `/api/discover?owner=${encodeURIComponent(owner)}`),
};

export const readActivity = (before: number | undefined, repo: string, signal: AbortSignal) => {
  const q = new URLSearchParams({ limit: "60" });
  if (before) q.set("before", String(before));
  if (repo) q.set("repo", repo);
  return read<Activity>(`/api/activity?${q}`, signal);
};

/** What changes with the queue, and so is read again after an event. */
export const LIVE = new Set<unknown>(["dashboard", "pull", "timeline", "activity", "system"]);

export const client = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 2000,
      retry: (count, error) => count < 2 && error instanceof ApiError && error.status === 0,
    },
  },
});
