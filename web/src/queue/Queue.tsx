import { useSuspenseQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { type ReactNode, useDeferredValue, useState } from "react";
import { queries } from "../api/client";
import type { Pull, ReviewerNow } from "../api/types";
import { ActionButton, find, MergeButton, mainAction } from "../pull/actions";
import {
  Button,
  Count,
  Dot,
  headline,
  Input,
  Lamp,
  Mute,
  Page,
  Panel,
  PullLink,
  Ref,
  split,
} from "../ui/parts";
import { clock, many, seconds, since, useNow } from "../ui/time";

const SHOWN = 6;

const matches = (pull: Pull, words: string) =>
  words
    .toLowerCase()
    .split(/\s+/)
    .every((word) =>
      `${pull.key} ${pull.title} ${pull.author} ${pull.branch}`.toLowerCase().includes(word),
    );

/** Ready ones per repository, the fullest first. */
export function byRepo(pulls: Pull[]) {
  const groups = new Map<string, Pull[]>();
  for (const pull of pulls) groups.set(pull.repo, [...(groups.get(pull.repo) ?? []), pull]);
  return [...groups].sort((a, b) => b[1].length - a[1].length || a[0].localeCompare(b[0]));
}

export function Queue() {
  const { data } = useSuspenseQuery(queries.dashboard());
  const [words, setWords] = useState("");
  const search = useDeferredValue(words);
  const now = useNow();
  const pulls = search ? data.pulls.filter((p) => matches(p, search)) : data.pulls;
  const of = (...turns: Pull["turn"][]) => pulls.filter((p) => turns.includes(p.turn));
  const ready = of("you").filter((p) => p.reason_code === "ready_to_merge");
  const answer = of("you").filter((p) => p.reason_code !== "ready_to_merge");
  const nobody = of("nobody");
  const moving = of("agent", "reviewer", "github");
  const parked = of("parked");
  // The line of reviewers says who cannot review, and the System page that no fixer runs.
  const notices = data.notices.filter((n) => n.code !== "account_out" && n.code !== "no_fixer");

  if (!data.pulls.length && !data.reviewers.length) return <FirstRun />;
  return (
    <Page>
      <header className="grid gap-x-6 gap-y-3 sm:grid-cols-[minmax(0,1fr)_220px] sm:items-end">
        <div>
          <Headline answer={answer.length} ready={ready.length} nobody={nobody.length} />
          <p className="mt-2.5 text-mute">
            {many(pulls.length, "pull request")} {search ? "found" : "open"}.
            {!search && ` ${moving.length} moving, ${parked.length} parked.`}
          </p>
        </div>
        <Input
          type="search"
          placeholder="Search"
          aria-label="Search pull requests"
          className="w-full"
          value={words}
          onChange={(event) => setWords(event.target.value)}
        />
      </header>
      <Reviewers reviewers={data.reviewers} now={now} />
      {notices.length > 0 && (
        <ul className="mt-5 grid gap-2" aria-label="Problems">
          {notices.map((notice) => (
            <li
              key={`${notice.code}${notice.key ?? notice.repo ?? notice.reviewer ?? ""}`}
              className="flex gap-3 rounded border border-line bg-panel px-4 py-2.5"
            >
              <Lamp state={notice.level === "bad" ? "out" : "limited"} />
              <span className="-ml-3">
                {notice.text}
                {notice.until && <Mute> Until {clock(notice.until, now)}.</Mute>}{" "}
                {notice.key && (
                  <PullLink at={notice.key} className="underline">
                    <Ref at={notice.key} />
                  </PullLink>
                )}
              </span>
            </li>
          ))}
        </ul>
      )}

      {answer.length > 0 && (
        <Section id="answer" turn="you" title="Needs your answer" count={answer.length}>
          <Rows pulls={answer} now={now} />
        </Section>
      )}
      {ready.length > 0 && (
        <Section id="ready" turn="you" title="Ready to merge" count={ready.length}>
          <Panel>
            {byRepo(ready).map(([repo, group]) => (
              <Ready key={repo} repo={repo} pulls={group} now={now} />
            ))}
          </Panel>
        </Section>
      )}
      {nobody.length > 0 && (
        <Section
          id="nobody"
          turn="nobody"
          title="Needs a fix, nobody is on it"
          count={nobody.length}
        >
          <Rows pulls={nobody} now={now} limit={search ? undefined : SHOWN} />
        </Section>
      )}
      {moving.length > 0 && (
        <Section id="moving" turn="agent" title="Moving" count={moving.length}>
          <Rows pulls={moving} now={now} limit={search ? undefined : 12} />
        </Section>
      )}
      {parked.length > 0 && (
        <details className="mt-9" open={search ? true : undefined}>
          <summary className="mb-2.5 text-lg font-semibold">
            <Dot turn="parked" />
            Parked <Count>{parked.length}</Count>
          </summary>
          <Rows pulls={parked} now={now} />
        </details>
      )}
      {!pulls.length && (
        <p className="mt-10 text-mute">
          {search ? `Nothing matches "${search}".` : "No open pull requests."}
        </p>
      )}
    </Page>
  );
}

/** What a person has to know first, in at most two sentences that jump to the part they are about. */
function Headline({ answer, ready, nobody }: { answer: number; ready: number; nobody: number }) {
  const lines: [string, string][] = [];
  if (answer) lines.push(["answer", `${answer} ${answer === 1 ? "needs" : "need"} your answer.`]);
  if (ready)
    lines.push([
      "ready",
      `${many(ready, "pull request")} ${ready === 1 ? "is" : "are"} ready to merge.`,
    ]);
  if (nobody)
    lines.push([
      "nobody",
      `${nobody} ${nobody === 1 ? "needs" : "need"} a fix, and nobody is on ${nobody === 1 ? "it" : "them"}.`,
    ]);
  return (
    <h1 className="text-2xl leading-[1.25] font-bold tracking-[-0.02em] text-balance sm:text-[30px]">
      {lines.length
        ? lines.map(([id, text]) => (
            <button
              key={id}
              type="button"
              className="block text-left underline decoration-line decoration-[3px] underline-offset-[5px] hover:decoration-accent"
              onClick={() => document.getElementById(id)?.scrollIntoView({ block: "start" })}
            >
              {text}
            </button>
          ))
        : "Nothing is waiting for you."}
    </h1>
  );
}

export function reviewerLine(r: ReviewerNow, now: number) {
  const line = r.waiting ? `, ${r.waiting} waiting` : "";
  if (r.state === "out") return "cannot review";
  if (r.state === "limited")
    return r.until ? `free at ${clock(r.until, now)}${line}` : `used up its allowance${line}`;
  if (r.state === "busy") return `reading${line}`;
  return r.usual ? `answers in ${seconds(r.usual.median_seconds)}${line}` : `ready${line}`;
}

const Reviewers = ({ reviewers, now }: { reviewers: ReviewerNow[]; now: number }) => (
  <ul
    className="mt-5 flex flex-col gap-x-6 gap-y-1.5 border-y border-line py-3 sm:flex-row sm:flex-wrap"
    aria-label="Reviewers"
  >
    {reviewers.map((r) => (
      <li key={r.name}>
        <Link
          to="/reviewers"
          search={{ name: r.name }}
          className="group inline-block py-1 text-mute"
        >
          <Lamp state={r.state} />
          <b className="text-ink group-hover:underline">{r.title}</b> {reviewerLine(r, now)}
        </Link>
      </li>
    ))}
  </ul>
);

function Section({
  id,
  turn,
  title,
  count,
  children,
}: {
  id: string;
  turn: NonNullable<Pull["turn"]>;
  title: string;
  count: number;
  children: ReactNode;
}) {
  return (
    <section id={id} className="mt-9 scroll-mt-20">
      <h2 className="mb-2.5 text-lg font-semibold">
        <Dot turn={turn} />
        {title} <Count>{count}</Count>
      </h2>
      {children}
    </section>
  );
}

function Ready({ repo, pulls, now }: { repo: string; pulls: Pull[]; now: number }) {
  const [all, setAll] = useState(false);
  // crq takes a hundred at a time.
  const mergeable = pulls
    .filter((p) => find(p, "merge") && !find(p, "merge")?.unavailable)
    .slice(0, 100);
  const oldest = pulls.reduce((a, b) => ((a.since ?? "") < (b.since ?? "") ? a : b));
  const shown = all ? pulls : pulls.slice(0, 8);
  return (
    <div className="grid gap-2 border-line p-3.5 not-first:border-t sm:grid-cols-[210px_minmax(0,1fr)] sm:gap-4.5 sm:px-4">
      <div className="flex flex-wrap items-center justify-between gap-2 sm:block">
        <div>
          <b className="break-words" title={repo}>
            {split(repo).name}
          </b>
          {oldest.since && (
            <p className="text-mute">
              {pulls.length > 1 ? "oldest " : "for "}
              {since(oldest.since, now)}
            </p>
          )}
        </div>
        {mergeable.length > 1 && (
          <div className="sm:mt-2">
            <MergeButton pulls={mergeable}>
              {mergeable.length < pulls.length ? "Merge" : "Merge all"} {mergeable.length}
            </MergeButton>
          </div>
        )}
      </div>
      <ul>
        {shown.map((pull) => (
          <li
            key={pull.key}
            className="flex min-h-[42px] flex-wrap items-center justify-between gap-x-3 gap-y-1 py-0.5"
          >
            <PullLink at={pull.key} className="min-w-0 flex-1 basis-60">
              <Mute className="mr-2 inline-block min-w-[38px] tabular-nums">#{pull.pr}</Mute>
              {headline(pull.title)}
            </PullLink>
            <Act pull={pull} />
          </li>
        ))}
        {pulls.length > shown.length && (
          <li>
            <Button look="quiet" onClick={() => setAll(true)}>
              Show {pulls.length - shown.length} more
            </Button>
          </li>
        )}
      </ul>
    </div>
  );
}

function Act({ pull }: { pull: Pull }) {
  const action = mainAction(pull);
  if (action) return <ActionButton pull={pull} action={action} />;
  return pull.reading && pull.turn === "you" ? <Mute>reading it again</Mute> : null;
}

/** When the next thing happens, for one that somebody is busy with. */
function When({ pull, now }: { pull: Pull; now: number }) {
  if (pull.turn === "agent" && pull.agent) return <Mute>{since(pull.agent.since, now)}</Mute>;
  const at = pull.next?.at;
  if (!at || Date.parse(at) < now) return null;
  return <Mute>about {clock(at, now)}</Mute>;
}

function Rows({ pulls, now, limit }: { pulls: Pull[]; now: number; limit?: number }) {
  const [all, setAll] = useState(false);
  const shown = all || !limit ? pulls : pulls.slice(0, limit);
  return (
    <>
      <ul className="rounded bg-panel">
        {shown.map((pull) => (
          <li
            key={pull.key}
            className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4.5 gap-y-1 border-line px-3.5 py-2.5 not-first:border-t sm:grid-cols-[minmax(0,1fr)_200px_minmax(110px,auto)] sm:px-4"
          >
            <PullLink at={pull.key} className="group col-span-2 no-underline! sm:col-span-1">
              <b className="block font-semibold group-hover:underline">{headline(pull.title)}</b>
              <Mute>
                {pull.reason}
                {pull.waits_for && ` It waits for #${split(pull.waits_for).pr}.`}
                {pull.priority && " Moved to the front."}
                {pull.reading && " crq is reading it again."}
              </Mute>
            </PullLink>
            <Mute className="text-[0.94em]">
              <Ref at={pull.key} />
            </Mute>
            <span className="justify-self-end text-right">
              {pull.turn === "you" || mainAction(pull) ? (
                <Act pull={pull} />
              ) : (
                <When pull={pull} now={now} />
              )}
            </span>
          </li>
        ))}
      </ul>
      {pulls.length > shown.length && (
        <Button look="quiet" className="mt-2" onClick={() => setAll(true)}>
          Show {pulls.length - shown.length} more
        </Button>
      )}
    </>
  );
}

const FirstRun = () => (
  <Page>
    <h1 className="text-[30px] font-bold tracking-[-0.02em]">Nothing is reviewed yet.</h1>
    <ol className="mt-6 grid max-w-[640px] list-decimal gap-3 pl-5">
      <li>
        <Link to="/repos" search={{ add: true }} className="font-semibold text-accent underline">
          Add repositories
        </Link>
        , one at a time or everything that belongs to one owner.
      </li>
      <li>
        Choose{" "}
        <Link to="/repos" className="font-semibold text-accent underline">
          who reviews them
        </Link>
        . Each bot has to be installed on GitHub, and its page here says how.
      </li>
      <li>
        Tell your agent to run <code className="rounded bg-sunk px-1.5 font-mono">crq next</code> in
        the checkout of a pull request, and to do what it says.
      </li>
    </ol>
  </Page>
);
