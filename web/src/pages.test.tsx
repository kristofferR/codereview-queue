import { readFileSync } from "node:fs";
import { QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, it, vi } from "vitest";
import { client } from "./api/client";

// The answers that a Go test keeps the same as what the server really says.
const answer = (name: string) =>
  readFileSync(`../internal/writer/testdata/dashboard/${name}.json`, "utf8");

beforeEach(() => {
  vi.stubGlobal(
    "EventSource",
    class {
      addEventListener() {}
      close() {}
    },
  );
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {} }));
  vi.stubGlobal("localStorage", { getItem: () => null });
  vi.stubGlobal("scrollTo", () => {});
  vi.stubGlobal("fetch", async (path: string) => {
    const name = path.split(/[/?]/)[2];
    return new Response(answer(name), { headers: { "Content-Type": "application/json" } });
  });
});
afterEach(() => {
  cleanup();
  client.clear();
  vi.unstubAllGlobals();
});

it.each([
  ["/", "Needs a fix, nobody is on it"],
  ["/pr/example/app/104", "Retry forever when the server is gone"],
  ["/repos", "Never reviewed"],
  ["/reviewers", "Usual answer"],
  ["/activity", "What crq did, the newest first."],
  ["/system", "Is everything in place"],
])("shows %s", async (path, text) => {
  const { router } = await import("./router");
  router.update({ history: createMemoryHistory({ initialEntries: [path] }) });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  await screen.findAllByText(text, { exact: false }, { timeout: 4000 });
});
