/** What a bot wrote, without its badges and markup. It is shown as text, never as HTML. */
export function plain(markdown: string) {
  return markdown
    .replace(/<!--[\s\S]*?-->/g, "")
    .replace(/!\[[^\]]*\]\([^)]*\)/g, "")
    .replace(/<\/?[a-z][^>]*>/gi, "")
    .replace(/\[([^\]]+)\]\((?:[^)]*)\)/g, "$1")
    .replace(/^#{1,6}\s+/gm, "")
    .replace(/\*\*(.*?)\*\*/gs, "$1")
    .replace(/&nbsp;/g, " ")
    .replace(/[ \t]+$/gm, "")
    .replace(/\n{3,}/g, "\n\n")
    .trim();
}

/** Text and fenced code in turn. */
export function blocks(markdown: string) {
  return markdown
    .split(/^```[^\n]*$/m)
    .map((text, i) => ({
      code: i % 2 === 1,
      text: i % 2 ? text.replace(/^\n|\n$/g, "") : plain(text),
    }))
    .filter((block) => block.text);
}

/** The text below a finding, unless it only repeats its title. */
export function details(title: string, text = "") {
  const all = blocks(text);
  if (all[0] && !all[0].code) {
    const rest = all[0].text.startsWith(title)
      ? all[0].text.slice(title.length).trim()
      : all[0].text;
    if (rest) all[0] = { code: false, text: rest };
    else all.shift();
  }
  return all;
}

export const Prose = ({ parts }: { parts: { code: boolean; text: string }[] }) => (
  <div className="mt-1.5 grid gap-2">
    {parts.map((part, i) =>
      part.code ? (
        // biome-ignore lint/suspicious/noArrayIndexKey: the parts of one text never move
        <pre key={i} className="overflow-x-auto rounded bg-sunk px-3 py-2 font-mono text-[13px]">
          {part.text}
        </pre>
      ) : (
        // biome-ignore lint/suspicious/noArrayIndexKey: the parts of one text never move
        <p key={i} className="break-words whitespace-pre-wrap">
          {part.text}
        </p>
      ),
    )}
  </div>
);
