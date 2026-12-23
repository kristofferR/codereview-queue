import clsx from "clsx";
import { type ReactNode, useEffect, useRef } from "react";
import { Button } from "./parts";

/** A native dialog, so the browser keeps the focus inside and Escape closes it. */
export function Dialog({
  title,
  onClose,
  side,
  children,
}: {
  title: string;
  onClose: () => void;
  side?: boolean;
  children: ReactNode;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const node = ref.current;
    if (node && !node.open) node.showModal();
    return () => node?.close();
  }, []);
  return (
    // biome-ignore lint/a11y/useKeyWithClickEvents: Escape and the button close it too
    <dialog
      ref={ref}
      aria-label={title}
      onClose={onClose}
      onClick={(event) => event.target === ref.current && onClose()}
      className={clsx(
        "bg-panel text-ink shadow-2xl",
        side
          ? "mt-0 mr-0 mb-0 ml-auto h-dvh max-h-none w-[min(430px,100vw)] max-w-none"
          : "m-auto max-h-[86dvh] w-[min(640px,calc(100vw-20px))] rounded-xl",
      )}
    >
      <div className="grid gap-4 p-5">
        <header className="flex items-start justify-between gap-3">
          <h2 className="text-xl font-bold break-words">{title}</h2>
          <Button look="quiet" onClick={onClose}>
            Close
          </Button>
        </header>
        {children}
      </div>
    </dialog>
  );
}
