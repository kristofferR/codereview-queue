import clsx from "clsx";
import { Button } from "../ui/parts";
import { useEditing, usePreview } from "./edits";

/** Shows up with the first unsaved change, and says what saving would do. */
export function SaveBar({ className }: { className?: string }) {
  const { settings, pending, saving, save, discard } = useEditing();
  const preview = usePreview(settings.revision, pending);
  if (!pending.length) return null;
  return (
    <div
      role="status"
      className={clsx(
        "flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded border border-accent bg-panel px-4 py-3",
        className,
      )}
    >
      <p className={clsx("min-w-0 flex-1 basis-60", preview.error && "text-bad")}>
        <b>Not saved.</b>{" "}
        {preview.error
          ? preview.error.message
          : (preview.current && preview.data?.text) || "Working out what this changes."}
      </p>
      <div className="flex gap-2">
        <Button onClick={discard} disabled={saving}>
          Discard
        </Button>
        <Button look="primary" onClick={save} disabled={saving || !!preview.error}>
          {saving ? "Saving" : "Save"}
        </Button>
      </div>
    </div>
  );
}
