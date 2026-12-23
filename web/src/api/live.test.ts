import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { client, queries } from "./client";
import { connect } from "./live";

type Listener = (event: { data: string }) => void;
let tell: Listener;
let fail: () => void;
class Stream {
  addEventListener(_: string, listener: Listener) {
    tell = listener;
  }
  set onerror(value: () => void) {
    fail = value;
  }
  close() {}
}
const event = (revision: number) =>
  tell({ data: JSON.stringify({ revision, settings_revision: 1 }) });

const answers: ((revision: number) => void)[] = [];
let stop: () => void;
beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("EventSource", Stream);
  vi.stubGlobal(
    "fetch",
    () =>
      new Promise((done) =>
        answers.push((revision) => done(Response.json({ revision, pulls: [] }))),
      ),
  );
  stop = connect();
});
afterEach(() => {
  stop();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("reads again when a change came before the first answer, and after being away", async () => {
  const read = client.fetchQuery(queries.dashboard());
  const watch = client.getQueryCache().find({ queryKey: ["dashboard"] });
  event(5);
  await vi.advanceTimersByTimeAsync(1100);
  expect(answers).toHaveLength(1);
  answers[0](4); // older than the change
  await read;
  await vi.advanceTimersByTimeAsync(0);
  expect(watch?.state.isInvalidated).toBe(true);

  const again = client.fetchQuery(queries.dashboard());
  answers[1](5);
  await again;
  expect(watch?.state.isInvalidated).toBe(false);
  event(5);
  await vi.advanceTimersByTimeAsync(1100);
  expect(watch?.state.isInvalidated).toBe(false);
  fail();
  event(5);
  await vi.advanceTimersByTimeAsync(1100);
  expect(watch?.state.isInvalidated).toBe(true);
});
