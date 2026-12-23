import { QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { Suspense } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { client } from "../api/client";
import type { Options, Settings } from "../api/types";
import { Toasts } from "../ui/toast";
import { DEFAULTS, pickOption } from "./draft";
import { type Editing, useSettingsDraft } from "./edits";

const options: Options = DEFAULTS;
let saved: Settings;
let finish: () => void;
let reads = true;
let refuse = false;
const bodies: unknown[] = [];

beforeEach(() => {
  reads = true;
  refuse = false;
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
    if (refuse) return Response.json({ error: "no" }, { status: 409 });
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
const report = (value: boolean) =>
  act(() => now.edit(pickOption(now.draft, "*", "auto_report", value)));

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

it("goes on from what is saved, also before the page has read it again", async () => {
  await open();
  report(true);
  act(() => now.save());
  await waitFor(() => expect(bodies).toHaveLength(1));
  report(false);
  reads = false;
  await act(async () => finish());
  await screen.findByText(/could not read it again/);
  const undo = [{ repo: { repo: "*", auto_report: false } }];
  expect(now.settings.revision).toBe(1);
  expect(now.saved.everywhere.options.auto_report).toBe(true);
  expect(now.pending).toEqual(undo);
  report(true);
  expect(now.pending).toEqual([]);
  report(false);
  const leave = new Event("beforeunload", { cancelable: true });
  dispatchEvent(leave);
  expect(leave.defaultPrevented).toBe(true);
  reads = true;
  await act(() => client.invalidateQueries({ queryKey: ["settings"] }));
  await waitFor(() => expect(now.settings.revision).toBe(2));
  expect(now.pending).toEqual(undo);
});

it("judges a click by what is written, not by what was read before", async () => {
  saved.owners = [{ repo: "o/*", own: { options: {} }, repositories: 1 }];
  saved.repositories = [
    {
      repo: "o/app",
      open: 0,
      waiting: 0,
      own: { options: { merge: "rebase" } },
      result: { reviewers: [], options },
      other_rules: [],
    },
  ];
  await open();
  act(() => now.edit(pickOption(now.draft, "*", "merge", "squash")));
  act(() => now.save());
  await waitFor(() => expect(bodies).toHaveLength(1));
  reads = false;
  await act(async () => finish());
  await waitFor(() => expect(now.saving).toBe(false));
  // Everywhere is squash by now, so "by you" is this repository's own choice.
  act(() => now.edit(pickOption(now.draft, "o/app", "merge", "")));
  expect(now.pending).toEqual([{ repo: { repo: "o/app", merge: "" } }]);
  reads = true;
  await act(() => client.invalidateQueries({ queryKey: ["settings"] }));
  await waitFor(() => expect(now.settings.revision).toBe(2));
  expect(now.pending).toEqual([{ repo: { repo: "o/app", merge: "" } }]);
});

it("puts the work back when it could not be saved", async () => {
  await open();
  report(true);
  refuse = true;
  act(() => now.save());
  await waitFor(() => expect(bodies).toHaveLength(1));
  act(() => now.edit(pickOption(now.draft, "*", "merge", "squash")));
  await act(async () => finish());
  await waitFor(() => expect(now.saving).toBe(false));
  await screen.findByText("no");
  expect(now.pending).toEqual([{ repo: { repo: "*", merge: "squash", auto_report: true } }]);
});

it("does not bring a saved edit back on a page that was opened again meanwhile", async () => {
  const { unmount } = await open();
  report(true);
  act(() => now.save());
  await waitFor(() => expect(bodies).toHaveLength(1));
  unmount();
  render(app);
  await waitFor(() => expect(now.saving).toBe(true));
  expect(now.draft.everywhere.options.auto_report).toBe(true);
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
