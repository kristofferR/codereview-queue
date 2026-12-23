import clsx from "clsx";
import { Button } from "../ui/parts";
import { useEditing, usePreview } from "./edits";

/** Shows up with the first unsaved change, and says what saving would do. */
export function SaveBar({ className }: { className?: string }) {
  const { settings, pending, saving, save, discard } = useEditing();
  const { text, refused } = usePreview(settings.revision, pending);
  if (!pending.length && !saving) return null;
  return (
    <div
      role="status"
      className={clsx(
        "flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded border border-accent bg-panel px-4 py-3",
        className,
      )}
    >
      <p className={clsx("min-w-0 flex-1 basis-60", refused && "text-bad")}>
        {pending.length > 0 && <b>Not saved. </b>}
        {pending.length > 0 ? (text ?? "Working out what this changes.") : "Saving."}
      </p>
      <div className="flex gap-2">
        <Button onClick={discard} disabled={saving}>
          Discard
        </Button>
        <Button look="primary" onClick={save} disabled={saving || !!refused}>
          {saving ? "Saving" : "Save"}
        </Button>
      </div>
    </div>
  );
}
