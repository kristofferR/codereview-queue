import { useEffect, useState } from "react";

const MINUTE = 60_000;

/** The current time, moving on every half minute so that "3 minutes" stays true. */
export function useNow(every = MINUTE / 2) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), every);
    return () => clearInterval(timer);
  }, [every]);
  return now;
}

export const many = (n: number, one: string, more = `${one}s`) =>
  `${n.toLocaleString("en")} ${n === 1 ? one : more}`;

export function span(ms: number) {
  const minutes = Math.max(0, Math.round(ms / MINUTE));
  if (minutes < 1) return "less than a minute";
  if (minutes < 60) return many(minutes, "minute");
  if (minutes < 48 * 60) return many(Math.round(minutes / 60), "hour");
  return many(Math.round(minutes / 1440), "day");
}

export const since = (at: string, now: number) => span(now - Date.parse(at));

const clockFormat = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit" });
const dayFormat = new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short" });

/** 00:19, or 24 Dec 00:19 when that is not within a day. */
export function clock(at: string | number, now = Date.now()) {
  const time = typeof at === "number" ? at : Date.parse(at);
  const text = clockFormat.format(time);
  return Math.abs(time - now) < 20 * 60 * MINUTE ? text : `${dayFormat.format(time)} ${text}`;
}

export const day = (at: string) => dayFormat.format(Date.parse(at));

/** 360 seconds as "6 min". */
export const seconds = (n: number) => (n < 90 ? `${Math.round(n)} s` : `${Math.round(n / 60)} min`);

/** Go durations such as "1h30m0s", in minutes. Undefined for anything else. */
export function minutes(go: string | undefined) {
  if (!go) return undefined;
  const parts = [...go.matchAll(/(\d+(?:\.\d+)?)(h|m|s)/g)];
  if (parts.map((p) => p[0]).join("") !== go) return undefined;
  const unit = { h: 60, m: 1, s: 1 / 60 };
  return parts.reduce((sum, [, n, u]) => sum + Number(n) * unit[u as keyof typeof unit], 0);
}

export function duration(go: string | undefined) {
  const m = minutes(go);
  if (m === undefined) return go ?? "";
  if (m === 0) return "no limit";
  if (m < 1) return many(Math.round(m * 60), "second");
  if (m % 1440 === 0) return many(m / 1440, "day");
  if (m % 60 === 0) return many(m / 60, "hour");
  return m > 60
    ? `${Math.floor(m / 60)} h ${Math.round(m % 60)} min`
    : many(Math.round(m), "minute");
}
