import { existsSync, readFileSync } from "node:fs";
import type { IncomingMessage, ServerResponse } from "node:http";
import { join } from "node:path";
import type { Plugin } from "vite";

const TIME = /"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?Z)"/g;

/** The example answers of the Go tests, moved to the present. */
function example(dir: string, name: string) {
  const file = join(dir, `${name}.json`);
  if (!existsSync(file)) return undefined;
  const text = readFileSync(file, "utf8");
  const now = JSON.parse(text).now as string | undefined;
  const ago = now ? Date.now() - Date.parse(now) : 0;
  return text.replace(TIME, (_, at) => `"${new Date(Date.parse(at) + ago).toISOString()}"`);
}

const NAMES: [RegExp, string][] = [
  [/^\/api\/pr\//, "pr"],
  [/^\/api\/system\/log\//, "system-log"],
  [/^\/api\/dashboard\/settings\/preview/, "settings-preview"],
  [/^\/api\/dashboard\/merge/, "merge"],
  [/^\/api\/(\w+)/, "$1"],
];

/** `CRQ_EXAMPLES=folder bun run dev` shows the pages without a crq. Nothing is saved. */
export function examples(dir: string): Plugin {
  const serve = (request: IncomingMessage, response: ServerResponse, next: () => void) => {
    const path = request.url?.split("?")[0] ?? "";
    if (!path.startsWith("/api/")) return next();
    if (path === "/api/events") {
      response.writeHead(200, { "Content-Type": "text/event-stream" });
      response.write('event: change\ndata: {"revision":1,"settings_revision":1}\n\n');
      return;
    }
    const send = (status: number, body: string) => {
      response.writeHead(status, { "Content-Type": "application/json" });
      response.end(body);
    };
    if (path === "/api/dashboard/fix") return send(409, example(dir, "fix-no-runner") ?? "{}");
    const [pattern, to] = NAMES.find(([p]) => p.test(path)) ?? [/^/, ""];
    const name = path.match(pattern)?.[1] && to === "$1" ? (path.match(pattern)?.[1] ?? "") : to;
    if (request.method === "POST" && name !== "merge" && name !== "settings-preview")
      return send(200, '{"accepted":true}');
    const body = example(dir, name);
    if (body) send(200, body);
    else send(404, JSON.stringify({ error: `There is no example ${name}.json.`, code: "unknown" }));
  };
  return {
    name: "crq-examples",
    configureServer: (server) => void server.middlewares.use(serve),
    configurePreviewServer: (server) => void server.middlewares.use(serve),
  };
}
