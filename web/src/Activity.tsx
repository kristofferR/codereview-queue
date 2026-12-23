import { useInfiniteQuery, useSuspenseQuery } from "@tanstack/react-query";
import clsx from "clsx";
import { useState } from "react";
import { queries, readActivity } from "./api/client";
import type { LogItem } from "./api/types";
import { Button, headline, Mute, Page, PullLink, Ref, Select, split, Title } from "./ui/parts";
import { day } from "./ui/time";

const time = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit" });

/** Newest first, with a heading for each day. */
export function byDay(items: LogItem[]) {
  const days = new Map<string, LogItem[]>();
  for (const item of items) {
    const key = day(item.at);
    days.set(key, [...(days.get(key) ?? []), item]);
  }
  return [...days];
}

export function Activity() {
  const { data: dashboard } = useSuspenseQuery(queries.dashboard());
  const [repo, setRepo] = useState("");
  const log = useInfiniteQuery({
    queryKey: ["activity", repo],
    queryFn: ({ pageParam, signal }) => readActivity(pageParam, repo, signal),
    initialPageParam: undefined as number | undefined,
    getNextPageParam: (last) => last.next,
  });
  const items = log.data?.pages.flatMap((page) => page.items) ?? [];
  const repos = [...new Set(dashboard.pulls.map((p) => p.repo))].sort();
  return (
    <Page>
      <header className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <Title>Activity</Title>
          <p className="mt-1 text-mute">What crq did, the newest first.</p>
        </div>
        <Select
          aria-label="Repository"
          value={repo}
          onChange={(event) => setRepo(event.target.value)}
        >
          <option value="">Every repository</option>
          {repos.map((name) => (
            <option key={name} value={name}>
              {split(name).name}
            </option>
          ))}
        </Select>
      </header>
      {log.error && <p className="mt-6 text-bad">{log.error.message}</p>}
      {log.data && !items.length && <p className="mt-6 text-mute">Nothing yet.</p>}
      {byDay(items).map(([name, list]) => (
        <section key={name} className="mt-7">
          <h2 className="mb-2 font-semibold">{name}</h2>
          <ul className="rounded bg-panel">
            {list.map((item) => (
              <li
                key={item.seq}
                className="grid grid-cols-[52px_minmax(0,1fr)] gap-x-3 border-line px-4 py-2 not-first:border-t sm:grid-cols-[52px_minmax(0,1fr)_200px]"
              >
                <Mute className="tabular-nums">{time.format(Date.parse(item.at))}</Mute>
                <span>
                  <span
                    className={clsx(
                      "font-medium",
                      item.level === "bad" && "text-bad",
                      item.level === "ok" && "text-ok",
                    )}
                  >
                    {item.text}
                  </span>{" "}
                  {item.key && (
                    <PullLink at={item.key} className="text-mute">
                      {item.title && headline(item.title)}
                    </PullLink>
                  )}
                </span>
                {(item.key || item.repo) && (
                  <Mute className="max-sm:col-start-2">
                    <Ref at={item.key ?? item.repo ?? ""} />
                  </Mute>
                )}
              </li>
            ))}
          </ul>
        </section>
      ))}
      {log.hasNextPage && (
        <Button
          className="mt-4"
          disabled={log.isFetchingNextPage}
          onClick={() => log.fetchNextPage()}
        >
          Show older
        </Button>
      )}
    </Page>
  );
}
