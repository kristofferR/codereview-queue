import { useQueryErrorResetBoundary } from "@tanstack/react-query";
import { Link, Outlet, useRouterState } from "@tanstack/react-router";
import clsx from "clsx";
import { Suspense, useEffect, useEffectEvent } from "react";
import { ApiError } from "./api/client";
import { connect, useLive } from "./api/live";
import { Button, Mute, Page, Title } from "./ui/parts";
import { Toasts } from "./ui/toast";

const NAV = [
  ["/", "Queue"],
  ["/repos", "Repositories"],
  ["/reviewers", "Reviewers"],
  ["/activity", "Activity"],
  ["/system", "System"],
] as const;

export function App() {
  useEffect(connect, []);
  const live = useLive();
  const path = useRouterState({ select: (state) => state.location.pathname });
  const current = path.startsWith("/pr/") ? "/" : path;
  return (
    <>
      <header className="sticky top-0 z-40 flex min-h-[54px] items-center gap-2.5 border-b border-line bg-panel px-3.5 sm:gap-4.5 sm:px-6">
        <Link to="/" className="text-lg font-extrabold tracking-[-0.02em]">
          crq
        </Link>
        <nav
          aria-label="Main"
          className="flex flex-1 gap-0.5 overflow-x-auto [scrollbar-width:none]"
        >
          {NAV.map(([to, label]) => (
            <Link
              key={to}
              to={to}
              aria-current={current === to ? "page" : undefined}
              className={clsx(
                "rounded px-3 py-2 whitespace-nowrap",
                current === to ? "bg-sunk font-semibold" : "text-mute hover:text-ink",
              )}
            >
              {label}
            </Link>
          ))}
        </nav>
        <span className="flex items-center gap-1.5 text-sm text-mute max-sm:hidden" role="status">
          <i
            aria-hidden
            className={clsx(
              "size-2 rounded-full",
              live === "live" ? "bg-ok" : live === "lost" ? "bg-bad" : "bg-parked",
            )}
          />
          {live === "live" ? "Live" : live === "lost" ? "Not connected" : "Connecting"}
        </span>
      </header>
      {live === "lost" && (
        <p role="alert" className="border-b border-line bg-sunk px-3.5 py-2.5 sm:px-6">
          <b>crq does not answer.</b> This is what it last said. It connects again by itself.
        </p>
      )}
      <Suspense
        fallback={
          <Page>
            <Mute>Loading.</Mute>
          </Page>
        }
      >
        <Outlet />
      </Suspense>
      <Toasts />
    </>
  );
}

export function Failed({ error, reset }: { error: Error; reset: () => void }) {
  // crq is away, or restarting. It is worth trying again without a click.
  const away = error instanceof ApiError && (error.status === 0 || error.status >= 500);
  const queries = useQueryErrorResetBoundary();
  const retry = () => {
    queries.reset();
    reset();
  };
  const again = useEffectEvent(retry);
  useEffect(() => {
    if (!away) return;
    const timer = setInterval(() => again(), 10_000);
    return () => clearInterval(timer);
  }, [away]);
  return (
    <Page>
      <Title>This page did not load</Title>
      <p className="my-4">{error.message}</p>
      <Button onClick={retry}>Try again</Button>
    </Page>
  );
}

export const NotFound = () => (
  <Page>
    <Title>There is no such page</Title>
    <p className="mt-4">
      <Link to="/" className="underline">
        Go to the queue
      </Link>
    </p>
  </Page>
);
