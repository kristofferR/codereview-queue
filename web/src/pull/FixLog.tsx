import { useQuery } from "@tanstack/react-query";
import { useLayoutEffect, useRef } from "react";
import { queries } from "../api/client";
import { Dialog } from "../ui/Dialog";
import { Mute } from "../ui/parts";

/** What a fixer does or did, as text. It keeps to the end while it is written. */
export function FixLogDialog({ receipt, onClose }: { receipt: number; onClose: () => void }) {
  const { data, error } = useQuery(queries.log(receipt));
  const box = useRef<HTMLPreElement>(null);
  const atEnd = useRef(true);
  // biome-ignore lint/correctness/useExhaustiveDependencies: new text moves the end
  useLayoutEffect(() => {
    if (box.current && atEnd.current) box.current.scrollTop = box.current.scrollHeight;
  }, [data?.text]);
  return (
    <Dialog title="What the fixer did" onClose={onClose}>
      {error && <p className="text-bad">{error.message}</p>}
      {data && (
        <>
          <Mute>
            {error
              ? "This is what was there before."
              : data.live
                ? "It is still working, and this follows it."
                : "It has ended."}
            {data.truncated && " The middle is left out, because it is long."}
          </Mute>
          <pre
            ref={box}
            // biome-ignore lint/a11y/noNoninteractiveTabindex: it scrolls, also with the keyboard
            tabIndex={0}
            onScroll={({ currentTarget: el }) => {
              atEnd.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
            }}
            className="max-h-[62dvh] overflow-auto rounded bg-sunk p-3 font-mono text-[13px] break-words whitespace-pre-wrap"
          >
            {data.text || "Nothing yet."}
          </pre>
        </>
      )}
    </Dialog>
  );
}
