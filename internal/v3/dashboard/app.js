const $ = (selector) => document.querySelector(selector);
const actions = {
  review: "Proposed", wait: "Waiting", fix: "Fix", blocked: "Blocked",
  advance: "Advance", done: "Done", closed: "Closed",
};
const groups = {attention: "Needs attention", progress: "In progress", done: "Ready to merge", closed: "Closed"};
const byAction = {review: "progress", wait: "progress", fix: "attention", blocked: "attention", advance: "attention", done: "done", closed: "closed"};
const colors = {
  review: "purple", wait: "blue", fix: "orange", blocked: "red", advance: "orange", done: "green",
  clean: "green", answered_once: "green", findings: "orange", running: "blue", requested: "blue", stalled: "red", timed_out: "red",
  unavailable: "red", budget: "red", cooldown: "orange", capacity: "purple", ready: "purple", skipped: "orange",
  waived: "orange", not_asked: "red",
  pass: "green", fail: "red", pending: "blue",
};
const search = $("input");
const layout = $("#layout");
const rows = new Map();
let snapshot;
let filter = "all";
let repo = "";

// All text from GitHub or policy records is appended as text, including titles.
function el(tag, className, ...children) {
  const node = document.createElement(tag);
  node.className = className;
  node.append(...children.filter((child) => child != null));
  return node;
}

const small = (...children) => el("small", "", ...children);
const badge = (status, label) => el("strong", `dot ${colors[status] ?? "muted"}`, label);
const money = (cents) => cents == null ? "Unknown" : `$${(cents / 100).toFixed(2)}`;
const date = (iso) => new Date(iso).toLocaleString();
const key = (pr) => `${pr.repo}#${pr.pr}`;

function icon(name) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  const use = document.createElementNS(svg.namespaceURI, "use");
  use.setAttribute("href", "#" + name);
  svg.setAttribute("viewBox", "0 0 20 20");
  svg.setAttribute("aria-hidden", "true");
  svg.append(use);
  return svg;
}

function remaining(deadline) {
  if (!deadline) return "—";
  const seconds = Math.ceil((Date.parse(deadline) - Date.parse(snapshot.now)) / 1000);
  if (seconds <= 0) return "Elapsed";
  if (seconds >= 86400) return `${Math.floor(seconds / 86400)}d ${Math.floor(seconds / 3600) % 24}h`;
  if (seconds >= 3600) return `${Math.floor(seconds / 3600)}h ${Math.floor(seconds / 60) % 60}m`;
  return [Math.floor(seconds / 60), seconds % 60].map(n => String(n).padStart(2, "0")).join(":");
}

function statusLabel(job, status) {
  if (status === "ready") return job.action === "review" ? "proposed" : "available";
  return status.replaceAll("_", " ");
}

function reviewDeadline(job, reviewer) {
  return reviewer.no_deadline ? null : reviewer.deadline ?? job.deadline;
}

function nextDeadline(job) {
  let next;
  for (const r of job.reviewers) {
    if (r.mode !== "required" || r.answered_head) continue;
    const due = reviewDeadline(job, r);
    if (due && (!next || Date.parse(due) < Date.parse(next))) next = due;
  }
  return next;
}

// Construct destinations from the job identity. Never navigate to a supplied check or comment URL.
function pullURL(p) {
  if (!/^[a-z0-9-]+\/(?!\.{1,2}$)[a-z0-9_.-]+$/.test(p.repo) || !Number.isSafeInteger(p.pr) || p.pr < 1) return null;
  return `https://github.com/${p.repo}/pull/${p.pr}`;
}

function commit(p) {
  if (!pullURL(p) || !/^(?:[a-f0-9]{40}|[a-f0-9]{64})$/i.test(p.head)) return el("code", "", p.head);
  const node = link(`https://github.com/${p.repo}/commit/${p.head}`, p.head.slice(0, 12));
  node.title = p.head;
  return node;
}

function link(url, label) {
  if (!url) return label;
  const node = el("a", "", label, " ↗");
  node.href = url;
  node.target = "_blank";
  node.rel = "noopener noreferrer";
  return node;
}

function facts(fields) {
  return el("dl", "", ...Object.entries(fields).filter(([, value]) => value != null)
    .map(([name, value]) => el("div", "", el("dt", "", name), el("dd", "", value))));
}

function detail(job) {
  const p = job.pull;
  const params = new URLSearchParams({repo: p.repo, pr: p.pr});
  const url = pullURL(p);
  const parent = job.restack_onto;
  const body = el("div", "detail",
    el("div", "links", link(url, p.title || key(p)), url && link(`/api/summary?${params}`, "Summary")),
    el("p", "", job.reason),
    facts({
      "Pull request": key(p),
      Author: p.author,
      Head: commit(p),
      Branch: p.branch,
      Base: p.base_branch,
      Stack: p.stack,
      Labels: p.labels?.join(", "),
      "Suggested labels": job.advisory_labels?.join(", "),
      "Decision needed": job.decision_packet?.question,
      "Affected reviewers": job.decision_packet?.reviewers?.join(", "),
      Options: job.decision_packet?.options?.join(" · "),
      Merge: [p.merge, p.reason].filter(Boolean).join(" · ") || "Unknown",
      Started: job.started_at && date(job.started_at),
      Updated: job.pull_updated_at && date(job.pull_updated_at),
      Priority: job.priority && `Event ${job.priority}`,
      "Round default": job.deadline && date(job.deadline),
      "Default deadline rule": job.deadline_rule,
      "Confirm after": job.confirmation_after && date(job.confirmation_after),
      "One pass": job.one_pass ? "Yes" : null,
      "Reviewed heads": job.reviewed_heads == null ? null : `${job.reviewed_heads} / ${job.max_review_rounds || "unlimited"}`,
      Hold: job.hold && (p.closed ? `Dormant · ${job.hold}` : job.hold),
      "Fix host": job.autofix_host ?? snapshot.autofix_hosts?.[p.repo] ?? "Disabled",
      "GitHub access": p.observation_only ? "Observation only" : null,
      "Fix paused": job.stack_plan ? null : job.autofix_blocked ?? job.proposal_blocked,
      "Stack update": job.stack_plan && `Parent fix ${job.stack_plan.parent_receipt} eligible for validation`,
      Recheck: job.recheck_at && date(job.recheck_at),
      "Matched rules": job.matched_rules?.join(" → ") || "None",
      Disabled: job.disabled && Object.entries(job.disabled).map(([name, rule]) => `${name} (${rule})`).join(", "),
      Budgets: job.budgets?.map(b => `${b.rule} · ${money(b.spent_cents)} of ${money(b.limit_cents)}`).join(", "),
    }),
  );
  if (job.unverified) body.append(el("p", "orange", "Waiting for a complete GitHub observation."));
  const work = job.work;
  if (work) {
    const stack = work.runner === "stack";
    const title = stack ? (work.acknowledged ? "Last stack update" : "Pending stack update") : (work.acknowledged ? "Last fix" : "Fix session");
    body.append(el("h3", "", title),
      el("p", work.expired || work.cancel_requested ? "orange" : "", work.next),
      facts({
        Owner: `${work.host} · ${work.runner}`, Receipt: work.receipt,
        Phase: work.phase, "Last update": date(work.updated),
        Heartbeat: work.lease_until && (work.expired ? "Overdue" : `Due by ${date(work.lease_until)}`),
        "T3 thread": work.thread_id, "Assigned head": commit(work),
        "Parent receipt": work.propagation?.parent_receipt,
        "Publish until": stack && !work.acknowledged ? date(work.publish_until) : null,
        "Saved commit": work.commit && (work.pushed ? commit({...work, head: work.commit}) : `${work.commit} · ${stack ? "unconfirmed" : "local"}`),
        Checkout: work.dirty ? "Edits retained" : null,
      }));
  }
  if (parent) body.append(el("p", "", "Suggested restack onto ", link(pullURL(parent), key(parent)), " at ", commit(parent)));
  if (p.checks?.length) {
    const checks = p.checks.map(c => el("li", "", badge(c.pass_reason ?? c.state, c.pass_reason ?? c.state), " · ", [c.app_slug, c.name].filter(Boolean).join(" / ")));
    body.append(el("h3", "", "CI checks"), el("ul", "ci", ...checks));
  }
  if (job.suggested_checks?.length) {
    body.append(el("h3", "", "Suggested checks"));
    if (job.suggested_checks[0].reason === "incomplete_diff") {
      body.append(el("p", "", "File list incomplete. Showing all checks suggested by matching rules."));
    }
    body.append(el("ul", "ci", ...job.suggested_checks.map(c =>
      el("li", "", badge(c.state, c.state.replace("_", " ")), " · ", c.app_slug, " / ", c.name, " · ", c.rule))));
  }
  for (const retry of job.retry_checks ?? []) {
    body.append(el("p", "orange", `Suggested rerun · ${retry.app_slug} / ${retry.name} (rule ${retry.rule})`));
  }
  if (job.findings.length) {
    const items = job.findings.map(f => {
      const anchor = url && f.url?.startsWith(url) && f.url.slice(url.length);
      const valid = /^#(?:discussion_r|issuecomment-|pullrequestreview-)\d+$/.test(anchor);
      return el("li", "", valid ? link(url + anchor, f.title) : f.title);
    });
    body.append(el("h3", "orange", `Open findings (${items.length})`), el("ul", "", ...items));
  }
  if (job.resolutions?.length) {
    body.append(el("h3", "", "Dismissals"), el("ul", "", ...job.resolutions.map(r =>
      el("li", "", commit(r), ` · ${r.id} · ${r.reason}`))));
  }
  if (job.reviewers.length) body.append(el("h3", "", "Reviewers"));
  for (const r of job.reviewers) {
    const times = [];
    const due = reviewDeadline(job, r);
    const timeout = r.on_timeout ?? (r.must_answer ? "halt" : "advance");
    if (r.no_deadline) times.push(small("No deadline"));
    else if (due && (r.mode === "required" || r.status === "skipped")) times.push(small(`Deadline ${date(due)} · ${timeout}`));
    if (r.requested_at) times.push(small(`Receipt ${r.handoff} · ${date(r.requested_at)}`));
    if (r.status === "requested" && r.retry_after) times.push(small(`Retry eligible after ${date(r.retry_after)}`));
    if (r.in_flight) times.push(small("Worker holds a slot"));
    if (r.observed_at) times.push(small(`Observed ${date(r.observed_at)}`));
    if (r.account) times.push(small(`Account ${r.account.key} out since ${date(r.account.since)}${r.account.evidence ? ` (notice on ${r.account.evidence})` : ""} · ${r.account.restore}`));
    body.append(el("div", "reviewer",
      el("div", "", el("strong", "", r.name), small(`Stage ${r.stage ?? 0} · ${r.mode}`)),
      el("div", "", badge(r.status, statusLabel(job, r.status)), r.reason && small(r.reason)),
      el("div", "", `Rule · ${r.rule}`, r.deadline_rule && small(`Deadline rule · ${r.deadline_rule}`)),
      el("div", "", `Estimate ${money(r.estimate_cents)}`, ...times),
    ));
    if (r.notice) body.append(el("p", "orange", `${r.name} · Unconfirmed notice at ${date(r.notice.observed)} · ${r.notice.message}`));
  }
  if (job.suggestions?.length) {
    body.append(el("h3", "", "Eligible open-source reviewers"), el("p", "", job.suggestions.join(", ")));
  }
  return body;
}

function jobRow(job) {
  const p = job.pull;
  const title = p.title || p.branch || key(p);
  const reviews = job.reviewers.map(r => `${r.name} · ${statusLabel(job, r.status)}`).join(", ");
  const marks = el("span", "checks");
  for (const r of job.reviewers.slice(0, 3)) {
    const color = colors[r.status] ?? "muted";
    const glyph = r.status === "clean" ? icon("check") : color === "red" || r.status === "findings" ? "!" : "·";
    marks.append(el("i", color, glyph));
  }
  if (job.reviewers.length > 3) marks.append(small(`+${job.reviewers.length - 3}`));
  marks.title = reviews || "No reviewers";
  const count = job.findings.length;
  const reason = job.action === "fix" && count ? `${count} open ${count === 1 ? "finding" : "findings"}` : job.reason;
  const name = el("span", "name", el("b", "", title),
    small(`${p.repo} #${p.pr}`, el("span", "reason", ` · ${reason}`)));
  name.title = title;
  const time = el("code", "time");
  const due = nextDeadline(job);
  time.title = due ? `Deadline ${date(due)}` : "No pending review deadline";
  const tint = p.repo.charCodeAt(p.repo.length - 1) % 4;
  const summary = el("summary", "",
    el("span", `square tint-${tint}`, icon("branch")),
    name, badge(job.action, actions[job.action]), marks, time,
  );
  summary.setAttribute("aria-label", [
    [key(p), p.author].filter(Boolean).join(" by "), title, actions[job.action], job.reason, reviews, time.title,
  ].join(". "));
  const node = el("details", "", summary);
  node.ontoggle = () => {
    if (node.open && node.childElementCount === 1) node.append(detail(job));
  };
  const text = [key(p), title, p.author, p.branch, p.stack, job.reason, job.work?.host, job.work?.thread_id,
    ...job.reviewers.flatMap(r => [r.name, r.notice?.message])].join(" ").toLowerCase();
  return {node, time, text, repo: p.repo, action: job.action};
}

for (const [id, label] of Object.entries(groups)) {
  const section = el("section", "panel", el("h2", "", label, small(0)), el("div", "list"));
  section.id = id;
  $("#groups").append(section);
}
for (const [id, label] of Object.entries(actions)) $("#action").add(new Option(label, id));

function applyFilters() {
  const q = search.value.trim().toLowerCase();
  const counts = {all: 0, attention: 0, progress: 0, done: 0};
  const visible = {attention: 0, progress: 0, done: 0, closed: 0};
  let total = 0;
  for (const row of rows.values()) {
    const group = byAction[row.action];
    const matches = row.text.includes(q) && (!repo || layout.value !== "focus" || repo === row.repo);
    if (matches) {
      counts.all++;
      if (group !== "closed") counts[group]++;
    }
    const show = matches && (filter === "all" || filter === group || filter === row.action);
    if (show) {
      visible[group]++;
      total++;
    }
    if (!show && row.node.contains(document.activeElement)) ($("#filters [aria-pressed=true]") ?? $("#action")).focus();
    row.node.hidden = !show;
  }
  for (const button of $("#filters").children) {
    button.setAttribute("aria-pressed", String(button.value === filter));
    button.lastChild.textContent = counts[button.value];
  }
  for (const [id, count] of Object.entries(visible)) {
    $("#" + id).hidden = !count;
    $("#" + id + " h2 small").textContent = count;
  }
  const result = `${total} matching pull ${total === 1 ? "request" : "requests"}`;
  if ($("#result").textContent !== result) $("#result").textContent = result;
  $("#rows").hidden = !total;
  // When only ready PRs match, give them the full column.
  const side = layout.value === "fleet" && visible.done > 0 && total > visible.done;
  if (side && $("#done").parentElement !== $("aside")) $("aside").append($("#done"));
  if (!side && $("#done").parentElement !== $("#groups")) $("#closed").before($("#done"));
  $(".empty").hidden = total > 0;
  $(".empty h2").textContent = rows.size ? "No matching pull requests" : "No pull requests yet";
  $(".empty p").textContent = rows.size ? "Try another search or action." : "Jobs will appear when the first pull request is observed.";
  $(".empty button").hidden = !rows.size;
}

for (const button of $("#filters").children) {
  button.onclick = () => {
    filter = button.value;
    $("#action").value = "";
    applyFilters();
  };
}
$("#action").onchange = () => {
  filter = $("#action").value || "all";
  applyFilters();
};
search.oninput = applyFilters;

function chooseRepo(name) {
  repo = name;
  for (const button of $("#repos").children) button.setAttribute("aria-pressed", String(button.value === repo));
  applyFilters();
}
$(".empty button").onclick = () => {
  filter = "all";
  $("#action").value = "";
  search.value = "";
  chooseRepo("");
  search.focus();
};

function repositories(counts) {
  const list = $("#repos");
  if (!counts.has(repo)) repo = "";
  // Keep focused filter buttons in place on an unchanged refresh.
  let i = 0;
  for (const [name, count] of counts) {
    let button = list.children[i++];
    if (!button) {
      button = el("button", "", el("span", ""), el("code", ""));
      button.onclick = () => chooseRepo(button.value);
      list.append(button);
    }
    button.value = name;
    button.firstChild.textContent = name || "All repositories";
    button.lastChild.textContent = count;
    button.setAttribute("aria-pressed", String(name === repo));
  }
  while (list.children.length > i) list.lastChild.remove();
}

function metrics(jobs) {
  const counts = {attention: 0, progress: 0, done: 0, closed: 0};
  let next;
  const activity = new Map();
  for (const job of jobs) {
    counts[byAction[job.action]]++;
    if (job.action === "closed") continue;
    for (const r of job.reviewers) {
      const deadline = reviewDeadline(job, r);
      if (r.mode === "required" && !r.answered_head && Date.parse(deadline) > Date.parse(snapshot.now) &&
          (!next || Date.parse(deadline) < Date.parse(next))) next = deadline;
      const stats = activity.get(r.name) ?? new Map();
      const label = ["clean", "findings"].includes(r.status) ? "complete" : statusLabel(job, r.status);
      stats.set(label, (stats.get(label) ?? 0) + 1);
      activity.set(r.name, stats);
    }
  }
  const n = counts.attention;
  $("#headline").textContent = !n ? "No pull requests need attention"
    : n === 1 ? "One pull request needs attention" : `${n} pull requests need attention`;
  $("#next").textContent = next ? `Next deadline · ${remaining(next)} left` : "No upcoming deadlines";
  $("#open").textContent = jobs.length - counts.closed;
  $("#active").textContent = counts.progress;
  $("#ready").textContent = counts.done;
  const stats = [];
  for (const [name, statuses] of activity) {
    const until = snapshot.until?.[name];
    const paused = Date.parse(until) > Date.parse(snapshot.now);
    const label = ["running", "requested", "timed out", "proposed", "waiting"].find(s => statuses.has(s)) ?? statuses.keys().next().value;
    const color = paused || label === "timed out" ? "orange" : label === "complete" ? "green" : colors[label] ?? "blue";
    const value = el("small", color, paused ? `Paused · ${remaining(until)}` : `${statuses.get(label)} ${label}`);
    value.title = [...statuses].map(([status, count]) => `${count} ${status}`).join(" · ");
    stats.push(el("div", "stat", icon("bot"), el("b", "", name), value));
  }
  $("#activity").hidden = !stats.length;
  $("#activity div").replaceChildren(...stats);
}

function queue(jobs) {
  metrics(jobs);
  const seen = new Set();
  const repos = new Map([["", jobs.length]]);
  const previous = new Map();
  for (const job of jobs) {
    const p = job.pull;
    const id = key(p);
    seen.add(id);
    repos.set(p.repo, (repos.get(p.repo) ?? 0) + 1);
    const old = rows.get(id);
    const version = JSON.stringify(job);
    let row = old;
    if (old?.version !== version) {
      row = jobRow(job);
      row.version = version;
      row.node.open = old?.node.open ?? false;
      rows.set(id, row);
    }
    const list = $("#" + byAction[job.action] + " .list");
    const prev = previous.get(list);
    const before = prev ? prev.nextSibling : list.firstChild;
    if (before !== row.node) list.insertBefore(row.node, before);
    previous.set(list, row.node);
    if (old && row !== old) {
      const focused = old.node.contains(document.activeElement);
      old.node.remove();
      if (focused) row.node.firstChild.focus({preventScroll: true});
    }
    row.time.textContent = job.action === "closed" || job.action === "done" ? "—" : remaining(nextDeadline(job));
  }
  for (const [id, row] of rows) {
    if (!seen.has(id)) {
      row.node.remove();
      rows.delete(id);
    }
  }
  repositories(repos);
  applyFilters();
}

function reviewer([name, r]) {
  const until = snapshot.until?.[name];
  const delayed = Date.parse(until) > Date.parse(snapshot.now);
  return el("article", "",
    el("h2", "", name, delayed ? small(`On cooldown until ${date(until)}`) : null),
    facts({
      Account: r.login, Model: r.model, Effort: r.effort, Slots: r.slots ?? "Unlimited",
      Source: r.model ? "Worker" : r.command ? "Command proposal" : "Observe only",
      Interval: r.interval ?? "None", Estimate: money(r.estimate_cents),
      "Check name": r.check_name, Cleanup: r.cleanup ?? "keep",
    }),
  );
}

function rule(r) {
  const expired = Date.parse(r.expires) <= Date.parse(snapshot.now);
  const budget = r.budget_cents == null ? null : `${money(snapshot.usage?.[r.id] ?? 0)} of ${money(r.budget_cents)}`;
  const scope = Object.entries(r.scope).map(([k,v]) => `${k} = ${v}`).join(" · ");
  const selections = Object.entries(r.reviewers ?? {}).map(([name, sel]) =>
    `${name} (${sel.mode}${sel.mode === "off" ? "" : ` · stage ${sel.stage ?? 0}`}${sel.must_answer ? " · must answer" : ""}${sel.once ? " · once per PR" : ""})`);
  return el("article", "",
    el("h2", "", r.id, expired ? small("Expired") : null),
    facts({ Scope: scope || "All pull requests", Budget: budget,
      Deadline: r.deadline === "0s" ? "No deadline" : r.deadline,
      "Deadline for": r.deadline_for,
      "On timeout": r.on_timeout,
      "Reviewed head limit": r.max_review_rounds === 0 ? "Unlimited" : r.max_review_rounds,
      Confirmation: r.one_pass == null ? null : r.one_pass ? "One pass" : "Required after dismissal",
      Expires: r.expires && date(r.expires),
      "Suggested retries": r.retry_checks?.map(c => `${c.app_slug} / ${c.name}`).join(", ") }),
    el("p", "", selections.join(" · ")),
  );
}

function intake(status) {
  $("#intake").hidden = !status;
  if (!status) return;
  const parts = [`${status.webhook_pending} webhook updates pending`, `${status.poll_pending} polls pending`];
  const repos = Object.entries(status.repositories ?? {});
  const failures = Object.entries(status.read_failures ?? {});
  const failed = repos.filter(([, r]) => r.issue).length;
  if (failed) parts.unshift(`${failed} repository scans failed`);
  if (failures.length) parts.unshift(`${failures.length} PR reads failed`);
  if (status.next_sweep) parts.push(`Next scan ${remaining(status.next_sweep)}`);
  const limit = status.blocked_until || status.low_until;
  const label = status.blocked_until ? "GitHub reads paused" : "GitHub reads slowed";
  $("#intake").className = limit || failed || failures.length ? "orange" : "muted";
  $("#intake summary").textContent = [limit ? `${label} until ${date(limit)}` : "GitHub", ...parts].join(" · ");
  const lines = [];
  if (status.blocked_by) lines.push(el("p", "orange", status.blocked_by));
  if (status.last_failure) lines.push(el("p", "", `Last error · ${status.last_failure} at ${date(status.failed_at)}`));
  for (const [pr, problem] of failures) lines.push(el("p", "orange", `${pr} · ${problem}`));
  lines.push(facts(Object.fromEntries(repos.map(([name, r]) => [name, el("div", "",
    r.issue ? el("span", "orange", r.issue) : r.archived ? "Archived" : r.complete_at ? `${r.open} open` : "Awaiting first scan",
    small(r.complete_at ? `Last complete scan · ${date(r.complete_at)}` : "No complete scan"),
    r.observed_at && small(`Last PR read · ${date(r.observed_at)}`),
    r.suggestions?.length && small(`Suggested reviewers · ${r.suggestions.map(s => s.newly_eligible ? s.reviewer + " (new)" : s.reviewer).join(", ")}`),
  )]))));
  $("#intake .panel").replaceChildren(...lines);
}

function render() {
  const pages = [...document.querySelectorAll("nav a")];
  const current = pages.find((a) => a.hash === location.hash) ?? pages[0];
  for (const a of pages) a.removeAttribute("aria-current");
  current.setAttribute("aria-current", "page");
  const overview = current.hash === "#queue";
  $("h1").textContent = overview ? "Pull requests" : current.textContent.trim();
  document.title = `${$("h1").textContent} · crq`;
  $(".title").classList.toggle("sr-only", overview && layout.value !== "focus");
  $("#repositories").hidden = !overview || layout.value !== "focus" || !snapshot;
  if (!snapshot) return;
  intake(snapshot.intake);
  $("#overview").hidden = !overview;
  $("#settings").hidden = overview;
  if (overview) {
    queue(snapshot.jobs ?? []);
  } else {
    const content = current.hash === "#rules" ? (snapshot.policy.rules ?? []).map(rule)
      : Object.entries(snapshot.policy.reviewers ?? {}).map(reviewer);
    $("#settings").replaceChildren(...(content.length ? content : [el("p", "empty", "No configuration yet.")]));
  }
  $("#stamp").textContent = `Read only · Event ${snapshot.sequence} · Policy ${snapshot.policy_revision} · Updated ${date(snapshot.now)}`;
}

async function refresh() {
  const button = $("#refresh");
  if (button.ariaDisabled === "true" || document.hidden) return;
  // The native disabled attribute would drop keyboard focus on every refresh.
  button.ariaDisabled = "true";
  try {
    const res = await fetch("/api/overview", {cache: "no-store", signal: AbortSignal.timeout(12000)});
    if (!res.ok) throw new Error(res.status);
    const data = await res.json();
    if (!data.now || !data.policy || !Array.isArray(data.jobs ?? [])) throw new Error("invalid overview");
    snapshot = data;
    render();
    const degraded = data.intake && (data.intake.blocked_until || Object.keys(data.intake.read_failures ?? {}).length ||
      Object.values(data.intake.repositories ?? {}).some(r => r.issue));
    const scanning = Object.values(data.intake?.repositories ?? {}).some(r => !r.complete_at);
    $("#connection").textContent = degraded ? "Degraded" : scanning ? "Scanning" : data.intake ? "Live" : "Local";
    $("#connection").className = degraded ? "dot orange" : "dot green";
    $("#updated").textContent = new Date(snapshot.now).toLocaleTimeString([], {hour: "2-digit", minute: "2-digit"});
    $("#updated").dateTime = snapshot.now;
    $("#error").hidden = true;
  } catch {
    $("#connection").textContent = "Offline";
    $("#connection").className = "dot red";
    $("#error").textContent = snapshot ? "Couldn’t refresh. Showing the last snapshot." : "Couldn’t load the queue. Check the server and refresh.";
    $("#error").hidden = false;
  } finally {
    button.ariaDisabled = "false";
  }
}

$("#refresh").onclick = refresh;
window.addEventListener("hashchange", render);
document.addEventListener("visibilitychange", refresh);
setInterval(refresh, 15000);

function setLayout() {
  const mode = layout.value;
  document.body.className = mode;
  $(mode === "focus" ? ".title" : "header").append($(".sync"));
  render();
}
const preference = "crq.v3.layout";
try {
  const saved = localStorage.getItem(preference);
  if ([...layout.options].some(o => o.value === saved)) layout.value = saved;
} catch { /* Storage may be disabled. */ }
layout.onchange = () => {
  setLayout();
  try { localStorage.setItem(preference, layout.value); } catch { /* Session only. */ }
};
setLayout();
refresh();
