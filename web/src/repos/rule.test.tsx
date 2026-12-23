import { QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { Suspense } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { client } from "../api/client";
import type { Rule, Settings } from "../api/types";
import { RuleDialog } from "./Extra";
import { EditingContext, useSettingsDraft } from "./edits";

const rule: Rule = {
  id: "strict",
  scope: { repo: "o/gone", label: "money" },
  reviewers: { codex: { mode: "required", must_answer: true, stage: 1 } },
  budget_cents: 0,
  max_review_rounds: 0,
  one_pass: false,
  deadline: "45m0s",
};
const sent: { changes: unknown[] }[] = [];

beforeEach(() => {
  sent.length = 0;
  client.clear();
  HTMLDialogElement.prototype.showModal = function () {
    this.open = true;
  };
  HTMLDialogElement.prototype.close = () => {};
  const settings = {
    now: "2026-12-23T00:04:00Z",
    revision: 1,
    everywhere: { options: {} },
    repositories: [],
    owners: [],
    removed: [],
    filters: { skip_authors: [], skip_labels: [] },
    rules: [{ rule, gives: [], open: 0 }],
    reviewers: [{ name: "codex", title: "Codex" }],
  } as unknown as Settings;
  vi.stubGlobal("fetch", async (_: string, init?: RequestInit) => {
    if (init?.method === "POST") sent.push(JSON.parse(String(init.body)));
    return Response.json(init?.method === "POST" ? { accepted: true } : settings);
  });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function Page() {
  const editing = useSettingsDraft();
  return (
    <EditingContext value={editing}>
      <RuleDialog scope={rule.scope} rule={rule} onClose={() => {}} />
    </EditingContext>
  );
}

it("saves a rule as it was, with only the change", async () => {
  render(
    <QueryClientProvider client={client}>
      <Suspense>
        <Page />
      </Suspense>
    </QueryClientProvider>,
  );
  const form = await waitFor(() => {
    const found = document.querySelector("form");
    if (!found) throw new Error("not yet");
    return found;
  });
  fireEvent.change(form.querySelector("[name=late]") as HTMLSelectElement, {
    target: { value: "skip" },
  });
  fireEvent.change(form.querySelector("[name=mode-codex]") as HTMLSelectElement, {
    target: { value: "optional" },
  });
  fireEvent.submit(form);
  await waitFor(() => expect(sent).toHaveLength(1));
  const reviewers = { codex: { mode: "optional", stage: 1 } };
  expect(sent[0]).toEqual({ changes: [{ rule: { ...rule, reviewers, on_timeout: "skip" } }] });
});
