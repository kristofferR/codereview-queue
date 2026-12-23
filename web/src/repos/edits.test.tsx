import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { Suspense } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { client } from "../api/client";
import type { Options, Settings } from "../api/types";
import { Toasts } from "../ui/toast";
import { type Editing, useSettingsDraft } from "./edits";

const options: Options = {
  autofix: false,
  merge: "",
  keep_requests: false,
  commands: false,
  auto_report: false,
  auto_cleanup: false,
};
let saved: Settings;
let finish: () => void;
let reads = true;
const bodies: unknown[] = [];

beforeEach(() => {
  reads = true;
  bodies.length = 0;
  client.clear();
  saved = {
    now: "2026-12-23T00:04:00Z",
    revision: 1,
    everywhere: { reviewers: {}, options },
    repositories: [],
    owners: [],
    removed: [],
    filters: { skip_authors: [], skip_labels: [] },
    rules: [],
    reviewers: [],
  };
  vi.stubGlobal("fetch", async (_: string, init?: RequestInit) => {
    if (init?.method !== "POST")
      return reads ? Response.json(saved) : Response.json({ error: "away" }, { status: 503 });
    const { changes } = JSON.parse(String(init.body));
    bodies.push(changes);
    await new Promise<void>((done) => {
      finish = done;
    });
    const { repo: _place, ...set } = changes[0].repo;
    saved = {
      ...saved,
      revision: saved.revision + 1,
      everywhere: { ...saved.everywhere, options: { ...saved.everywhere.options, ...set } },
    };
    return Response.json({ accepted: true, revision: saved.revision });
  });
});
afterEach(() => {
  act(() => now.discard());
  cleanup();
  vi.unstubAllGlobals();
});

let now: Editing;
const Page = () => {
  now = useSettingsDraft();
  return <p>{now.pending.length} unsaved</p>;
};
const app = (
  <QueryClientProvider client={client}>
    <Suspense>
      <Page />
    </Suspense>
    <Toasts />
  </QueryClientProvider>
);
const open = async () => {
  const page = render(app);
  await screen.findByText("0 unsaved");
  return page;
};
const report = (value: boolean) => act(() => now.edit({ at: "*", option: "auto_report", value }));

it("keeps what is undone while it is being saved", async () => {
  await open();
  report(true);
  act(() => now.save());
  await waitFor(() => expect(bodies).toEqual([[{ repo: { repo: "*", auto_report: true } }]]));
  report(false);
  await act(async () => finish());
  await waitFor(() => expect(now.saving).toBe(false));
  expect(now.settings.revision).toBe(2);
  expect(now.pending).toEqual([{ repo: { repo: "*", auto_report: false } }]);
});

it("keeps an undo until the page has read what it saved", async () => {
  await open();
  report(true);
  act(() => now.save());
  await waitFor(() => expect(bodies).toHaveLength(1));
  report(false);
  reads = false;
  await act(async () => finish());
  await screen.findByText(/still has to read it/);
  report(true);
  report(false);
  expect(now.waiting).toBe(true);
  const leave = new Event("beforeunload", { cancelable: true });
  dispatchEvent(leave);
  expect(leave.defaultPrevented).toBe(true);
  reads = true;
  await act(() => client.invalidateQueries({ queryKey: ["settings"] }));
  await waitFor(() => expect(now.settings.revision).toBe(2));
  expect(now.pending).toEqual([{ repo: { repo: "*", auto_report: false } }]);
});

it("does not bring a saved edit back on a page that was opened again meanwhile", async () => {
  const { unmount } = await open();
  report(true);
  act(() => now.save());
  await waitFor(() => expect(bodies).toHaveLength(1));
  unmount();
  render(app);
  await screen.findByText("1 unsaved");
  expect(now.saving).toBe(true);
  await act(async () => finish());
  await screen.findByText("0 unsaved");
  saved = {
    ...saved,
    revision: 3,
    everywhere: { ...saved.everywhere, options },
  };
  await act(() => client.invalidateQueries({ queryKey: ["settings"] }));
  await waitFor(() => expect(now.settings.revision).toBe(3));
  expect(now.pending).toEqual([]);
});
