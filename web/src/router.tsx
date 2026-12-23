import { QueryErrorResetBoundary } from "@tanstack/react-query";
import {
  createHashHistory,
  createRootRoute,
  createRoute,
  createRouter,
  lazyRouteComponent,
  notFound,
  redirect,
} from "@tanstack/react-router";
import { App, Failed, NotFound } from "./App";
import { client, queries } from "./api/client";

const rootRoute = createRootRoute({ component: App, notFoundComponent: NotFound });
const getParentRoute = () => rootRoute;

const text = (value: unknown) => (typeof value === "string" && value ? value : undefined);

const routes = [
  createRoute({
    getParentRoute,
    path: "/",
    loader: () => void client.prefetchQuery(queries.dashboard()),
    component: lazyRouteComponent(() => import("./queue/Queue"), "Queue"),
  }),
  createRoute({
    getParentRoute,
    path: "/pr/$owner/$name/$pr",
    params: {
      parse: ({ owner, name, pr }) => ({ owner, name, pr: Number(pr) }),
      stringify: ({ owner, name, pr }) => ({ owner, name, pr: String(pr) }),
    },
    beforeLoad: ({ params }) => {
      if (!Number.isInteger(params.pr) || params.pr <= 0) throw notFound();
    },
    loader: ({ params: { owner, name, pr } }) =>
      void client.prefetchQuery(queries.pull(`${owner}/${name}`, pr)),
    component: lazyRouteComponent(() => import("./pull/PullPage"), "PullPage"),
  }),
  createRoute({
    getParentRoute,
    path: "/repos",
    validateSearch: (search): { repo?: string; add?: boolean } => ({
      repo: text(search.repo),
      add: search.add === true || undefined,
    }),
    loader: () => void client.prefetchQuery(queries.settings()),
    component: lazyRouteComponent(() => import("./repos/Repositories"), "Repositories"),
  }),
  createRoute({
    getParentRoute,
    path: "/reviewers",
    validateSearch: (search): { name?: string } => ({ name: text(search.name) }),
    loader: () => {
      void client.prefetchQuery(queries.dashboard());
      void client.prefetchQuery(queries.timeline());
      void client.prefetchQuery(queries.settings());
    },
    component: lazyRouteComponent(() => import("./reviewers/Reviewers"), "Reviewers"),
  }),
  createRoute({
    getParentRoute,
    path: "/activity",
    component: lazyRouteComponent(() => import("./Activity"), "Activity"),
  }),
  createRoute({
    getParentRoute,
    path: "/system",
    loader: () => void client.prefetchQuery(queries.system()),
    component: lazyRouteComponent(() => import("./System"), "System"),
  }),
] as const;

// Where the pages of 2.x were.
const moved = [
  ["/bots", "/reviewers"],
  ["/setup", "/system"],
  ["/settings", "/repos"],
] as const;

export const router = createRouter({
  routeTree: rootRoute.addChildren([
    ...routes,
    ...moved.map(([path, to]) =>
      createRoute({
        getParentRoute,
        path,
        beforeLoad: () => {
          throw redirect({ to, replace: true });
        },
      }),
    ),
  ]),
  history: createHashHistory(),
  defaultPreload: "intent",
  defaultPreloadStaleTime: 0,
  scrollRestoration: true,
  defaultErrorComponent: ({ error, reset }) => (
    <QueryErrorResetBoundary>
      {({ reset: again }) => (
        <Failed
          error={error}
          reset={() => {
            again();
            reset();
          }}
        />
      )}
    </QueryErrorResetBoundary>
  ),
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
