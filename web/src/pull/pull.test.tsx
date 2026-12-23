import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { client } from "../api/client";
import type { Finding, Pull } from "../api/types";
import { MergeButton } from "./actions";
import { Findings } from "./PullPage";

const pull = (head: string, over: Partial<Pull> = {}): Pull => ({
  key: "o/app#7",
  repo: "o/app",
  pr: 7,
  title: "x",
  author: "a",
  url: "",
  branch: "b",
  base: "main",
  head,
  findings: 0,
  problems: [],
  reviewers: [],
  actions: [{ id: "merge", method: "squash" }],
  ...over,
});

const sent: { path: string; body: unknown }[] = [];
beforeEach(() => {
  sent.length = 0;
  // Node has one of its own in the way, without a file to keep it in.
  vi.stubGlobal("localStorage", { getItem: () => null });
  vi.stubGlobal("fetch", async (path: string, init?: RequestInit) => {
    if (init?.method === "POST") sent.push({ path, body: JSON.parse(String(init.body)) });
    return Response.json({
      accepted: true,
      results: [{ key: "o/app#7", result: "merged", text: "Merged." }],
    });
  });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const inside = (node: ReactNode) => (
  <QueryClientProvider client={client}>{node}</QueryClientProvider>
);
const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));

it("merges what was there at the first click", async () => {
  render(inside(<MergeButton pulls={[pull("aaa")]} />));
  click("Merge");
  expect(sent).toEqual([]);
  click("Merge");
  await waitFor(() => expect(sent).toHaveLength(1));
  expect(sent[0]).toEqual({
    path: "/api/dashboard/merge",
    body: { pulls: [{ repo: "o/app", pr: 7, head: "aaa" }], method: "squash" },
  });
});

it("asks again when there is a new commit before the second click", () => {
  const { rerender } = render(inside(<MergeButton pulls={[pull("aaa")]} />));
  click("Merge");
  rerender(inside(<MergeButton pulls={[pull("bbb")]} />));
  expect(screen.getByRole("status").textContent).toContain("It changed");
  click("Merge");
  expect(screen.getByText("Merge into main?")).toBeTruthy();
  expect(sent).toEqual([]);
});

it("closes a finding only in a way that is offered, for the commit it was opened on", async () => {
  // jsdom has no dialogs.
  HTMLDialogElement.prototype.showModal = function () {
    this.open = true;
  };
  HTMLDialogElement.prototype.close = () => {};
  const finding = (id: string): Finding => ({
    id: "thread:T1",
    reviewer: "codex",
    title: "Too long",
    thread: true,
    also: [
      { id: "thread:T2", reviewer: "coderabbit", title: "Long", thread: true },
      { id: "thread:T3", reviewer: "codex", title: "Of somebody else" },
      { id: "body-1", reviewer: "sol", title: "Long" },
    ],
    actions: [{ id }],
  });
  const page = (head: string, id: string) =>
    inside(<Findings pull={pull(head)} findings={[finding(id)]} />);
  const { rerender } = render(page("aaa", "resolve"));
  click("Close it");
  const submit = () => fireEvent.submit(document.querySelector("dialog form") as HTMLFormElement);
  submit();
  await waitFor(() => expect(sent).toHaveLength(1));
  expect(sent[0].body).toEqual({
    repo: "o/app",
    pr: 7,
    head: "aaa",
    threads: ["thread:T1", "thread:T2"],
    do: "resolve",
  });

  rerender(page("aaa", "dismiss"));
  await waitFor(() => expect(document.querySelector("dialog")).toBeNull());
  click("Close it");
  // It must not turn into an answer on GitHub while the reason is written.
  rerender(page("aaa", "decline"));
  submit();
  expect(screen.getByRole("alert").textContent).toContain("It changed");
  rerender(page("bbb", "dismiss"));
  submit();
  expect(sent).toHaveLength(1);
  click("Look again");
  submit();
  await waitFor(() => expect(sent).toHaveLength(2));
  expect(sent[1].body).toMatchObject({ head: "bbb", findings: ["body-1"] });
});
