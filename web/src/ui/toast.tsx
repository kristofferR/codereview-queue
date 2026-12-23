import { useEffect, useRef, useSyncExternalStore } from "react";
import { Button } from "./parts";

type Toast = { text: string; bad?: boolean };
let toast: Toast | undefined;
let timer: ReturnType<typeof setTimeout> | undefined;
const listeners = new Set<() => void>();

const set = (next: Toast | undefined) => {
  toast = next;
  clearTimeout(timer);
  // A problem stays until it is closed.
  if (next && !next.bad) timer = setTimeout(() => set(undefined), 4000);
  for (const tell of listeners) tell();
};

export const say = (text: string) => set({ text });
export const complain = (error: unknown) =>
  set({ text: error instanceof Error ? error.message : String(error), bad: true });

export function Toasts() {
  const now = useSyncExternalStore(
    (tell) => {
      listeners.add(tell);
      return () => listeners.delete(tell);
    },
    () => toast,
  );
  // On the top layer, so that it is not behind an open dialog.
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!now) return;
    box.current?.showPopover?.();
    return () => box.current?.hidePopover?.();
  }, [now]);
  return (
    <div
      ref={box}
      popover="manual"
      role={now?.bad ? "alert" : "status"}
      className="pointer-events-none fixed inset-x-0 top-auto bottom-5 m-0 w-full justify-center overflow-visible bg-transparent px-4 open:flex"
    >
      {now && (
        <p className="pointer-events-auto flex max-w-[720px] items-center gap-3 rounded bg-ink py-2 pr-2 pl-4 font-semibold text-bg shadow-xl">
          <span className="py-1">{now.text}</span>
          {now.bad && (
            <Button
              look="quiet"
              className="text-bg/75 hover:text-ink"
              onClick={() => set(undefined)}
            >
              Close
            </Button>
          )}
        </p>
      )}
    </div>
  );
}
