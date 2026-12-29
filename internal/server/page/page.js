"use strict";
// The Upkeep server's page (decisions 46, 49 and 51). It reads what it shows from the API, as upkeepctl does, and asks the
// API for every change: nothing is decided here. It writes what agents, their scripts and people say as text, never as
// HTML. The UI demo is this same file (decision 64): after a change here, make demo copies it to website/demo/.

const $ = (id) => document.getElementById(id);
const main = $("main");
const enc = encodeURIComponent;

// ---------- the API ----------

// SignedOut is the server's answer without a session that is good; canSignIn is false when nobody can sign in to it.
class SignedOut extends Error {
  constructor(canSignIn) {
    super("not signed in");
    this.canSignIn = canSignIn !== false;
  }
}

async function ask(path, signal, more) {
  const r = await fetch("/api/v1" + path, { credentials: "same-origin", headers: { Accept: "application/json" }, signal, ...more }).catch((e) => {
    if (e.name === "AbortError") throw e;
    throw new Error("No answer from the Upkeep server" + (more && !path.endsWith("/check") ? ". It may have been done all the same: look before you ask again" : ""));
  });
  if (r.ok) return r;
  const body = await r.json().catch(() => ({}));
  if (r.status === 401) throw new SignedOut(body.sign_in);
  throw Object.assign(new Error(body.error || r.status + " " + r.statusText), { status: r.status, second: !!body.second_factor, despite: body.despite });
}

// What takes longer than this has no answer: a network that drops a request without a word would keep the page as it is for minutes.
const PATIENCE = 20 * 1000;
// A page may need something of each of a hundred agents, and the server answers a person at most 64 requests at once: so a few at a time.
// What a page still asks for when somebody leaves it ends there (left), or the next one would wait for it. What is not the page's,
// such as the search's and a change's, goes on (stays), and so has a line of its own.
const ITS = { most: 12, asking: 0, wait: [] }, OTHERS = { most: 4, asking: 0, wait: [] }, stays = new AbortController().signal;
let left = new AbortController();
const patient = (signal) => AbortSignal.any([signal, AbortSignal.timeout(PATIENCE)]);
async function api(path, signal = left.signal, read = (r) => r.json()) {
  const line = signal === stays ? OTHERS : ITS;
  if (line.asking < line.most) line.asking++;
  else await new Promise((go) => line.wait.push(go));
  try {
    signal.throwIfAborted();
    return await read(await ask(path, patient(signal)));
  } finally {
    if (line.wait.length) line.wait.shift()();
    else line.asking--;
  }
}
const send = async (method, path, body, signal) => (await ask(path, signal, { method, headers: { Accept: "application/json", "Content-Type": "application/json" }, body: JSON.stringify(body) })).json();

// stream calls each with the messages that a path gives, one JSON object a line, some at a time, until it ends.
async function stream(path, each, signal) {
  const reader = (await ask(path, signal)).body.pipeThrough(new TextDecoderStream()).getReader();
  let rest = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    const lines = (rest + value).split("\n");
    rest = lines.pop();
    const batch = lines.filter(Boolean).map((l) => JSON.parse(l));
    if (batch.length) each(batch);
  }
}

// ---------- elements ----------

// h makes an element: h("a", {href: "#/agents", class: "s ok"}, "text", child, [more]). A style is an object: the page's
// Content-Security-Policy takes no style attribute.
function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k === "style") Object.assign(e.style, v);
    else e.setAttribute(k, v === true ? "" : String(v));
  }
  e.append(...flat(kids));
  return e;
}
const flat = (kids) => [kids].flat(Infinity).filter((k) => k !== null && k !== undefined && k !== false && k !== "");

const SHAPES = {
  key: ["M7.6 8H14.4M11.4 8v2.6M14.2 8v2", [4.6, 8, 3]],
  ok: ["M3 8.5l3.2 3.2L13 4.8"],
  bad: ["M4 4l8 8M12 4l-8 8"],
  warn: ["M8 3v6M8 12.4v.2"],
  idle: ["M4.5 8h7"],
  run: ["M8 2.5A5.5 5.5 0 1 1 2.5 8"],
  wait: ["", [8, 8, 4.5]],
  cv: ["M4 6l4 4 4-4"],
};
function ic(name, more = "") {
  const NS = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(NS, "svg");
  svg.setAttribute("class", `ic ${name} ${more}`.trim());
  svg.setAttribute("viewBox", "0 0 16 16");
  svg.setAttribute("aria-hidden", "true");
  const [d, c] = SHAPES[name];
  if (d) svg.append(document.createElementNS(NS, "path"));
  if (d) svg.lastChild.setAttribute("d", d);
  if (c) {
    const o = document.createElementNS(NS, "circle");
    ["cx", "cy", "r"].forEach((k, i) => o.setAttribute(k, c[i]));
    svg.append(o);
  }
  return svg;
}

// put makes el's children what kids are, and leaves each one alone that is the same already, so that what a person points
// at, has selected or has the focus on stays there while the page looks again.
function put(el, ...kids) {
  if (!el) return;
  const want = flat(kids).map((k) => (k instanceof Node ? k : document.createTextNode(String(k))));
  const focus = el.contains(document.activeElement) ? document.activeElement : null;
  // Links with the same address are told apart by their row, and in it by their order.
  const id = (x) => x.dataset.keep || x.getAttribute("href") || JSON.stringify(x.dataset), rowOf = (x) => x.closest("[data-h]")?.dataset.h, where = focus && id(focus), its = focus && rowOf(focus);
  const inRow = () => [...el.querySelectorAll("a[href]:not([aria-hidden]),[data-act],[data-keep]")].filter((x) => rowOf(x) === its), same = (L) => L.filter((x) => id(x) === where), nth = where ? same(inRow()).indexOf(focus) : 0;
  want.forEach((n, i) => {
    const old = el.childNodes[i];
    if (!old) el.append(n);
    else if (!old.isEqualNode(n)) old.replaceWith(n);
  });
  while (el.childNodes.length > want.length) el.lastChild.remove();
  if (!where || focus.isConnected) return;
  const L = inRow(), S = same(L);
  (S[nth] || S[0] || (its && L[0]))?.focus({ preventScroll: true });
}

// ---------- words and times ----------

const MIN = 60e3, HOUR = 60 * MIN, DAY = 24 * HOUR;
const DOW = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MON = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const pad = (n) => String(n).padStart(2, "0");
const cap = (x) => (/^\S*\.\S/.test(x) ? x : x.charAt(0).toUpperCase() + x.slice(1)); // a name such as lb01.example.com stays as it is
const and = (L, word = "and") => (L.length < 2 ? L.join("") : `${L.slice(0, -1).join(", ")} ${word} ${L.at(-1)}`);
// Up to four names; of more, how many there are, which opens them.
const fewH = (id, L, say) => {
  if (!L?.length) return null;
  const names = L.map((a, i) => [i ? (i === L.length - 1 ? " and " : ", ") : "", agentA(a)]);
  return L.length > 4 ? h("details", { id, open: !!$(id)?.open }, h("summary", {}, plural(L.length, "agent"), say(L.length)), names) : [" ", names, say(L.length)];
};
const plural = (n, w) => `${n} ${n === 1 ? w : w + "s"}`;
const dayStart = (t) => new Date(t).setHours(0, 0, 0, 0);
const hm = (t) => `${pad(new Date(t).getHours())}:${pad(new Date(t).getMinutes())}`;
const hms = (t) => `${hm(t)}:${pad(new Date(t).getSeconds())}`;
const full = (t) => `${DOW[new Date(t).getDay()]} ${date(t)} ${new Date(t).getFullYear()} ${hms(t)}`;
const on = (t) => `${DOW[new Date(t).getDay()]} ${date(t)} ${new Date(t).getFullYear()}`;
const date = (t) => `${new Date(t).getDate()} ${MON[new Date(t).getMonth()]}`;
function day(t, words = { 0: "today", 1: "tomorrow", [-1]: "yesterday" }) {
  const n = Math.round((dayStart(t) - dayStart(Date.now())) / DAY);
  const year = new Date(t).getFullYear() === new Date().getFullYear() || Math.abs(n) < 180 ? "" : " " + new Date(t).getFullYear();
  return words[n] || `${DOW[new Date(t).getDay()]} ${date(t)}${year}`;
}
const at = (t) => `${day(t)} ${hm(t)}`;
// From a to b to the second, to find it in other logs. The end has its day if that is another.
const during = (a, b) => `${day(a)} ${hms(a)}${b ? ` – ${dayStart(a) === dayStart(b) ? "" : day(b) + " "}${hms(b)}` : ""}`;
function took(ms) {
  const s = Math.round(Math.max(0, ms) / 1000), m = Math.floor(s / 60), hr = Math.floor(m / 60);
  if (s < 60) return s + "s";
  if (m < 60) return `${m}m ${pad(s % 60)}s`;
  return hr < 48 ? `${hr}h ${pad(m % 60)}m` : `${Math.floor(hr / 24)}d ${hr % 24}h`;
}
const days = (ms) => Math.round(ms / DAY);
function ago(t) {
  const d = Date.now() - t;
  if (d < MIN) return "just now";
  if (d < HOUR) return Math.floor(d / MIN) + " min ago";
  if (d < 36 * HOUR) return Math.floor(d / HOUR) + "h ago";
  return plural(days(d), "day") + " ago";
}
// Times that go on by themselves: how long ago t was, and for how long now.
const agoH = (t) => h("span", { class: "tk", "data-ago": t, title: full(t) }, ago(t));
const forH = (t) => h("span", { class: "tk", "data-for": t, title: "since " + full(t) }, took(Date.now() - t));
setInterval(() => {
  for (const x of document.querySelectorAll(".tk")) {
    const v = x.dataset.ago ? ago(+x.dataset.ago) : took(Date.now() - x.dataset.for);
    if (x.textContent !== v) x.textContent = v;
  }
}, 1000);

// A name with its first label first: ldap01 .infra.example.com
const first = (n) => n.split(".")[0];
const host = (n) => (D?.twice?.has(first(n)) ? n : first(n)); // the whole name where two agents have the same first label
const nameH = (n) => h("span", { class: "nm" }, h("b", {}, first(n)), h("span", { class: "dom" }, n.slice(first(n).length).split(/(?=\.)/).map((x) => [h("wbr"), x])));
const agentHref = (a) => "#/agents/" + enc(a);
const jobHref = (a, j) => `${agentHref(a)}/jobs/${enc(j)}`;
const factsHref = (a, j, k, v) => `${jobHref(a, j)}?view=facts&${k}=${enc(v)}`; // of one run, by its number, or one key over the runs
const runHref = (a, r) => `${agentHref(a)}/runs/${enc(r)}`;
const groupHref = (g) => "#/groups/" + enc(g);
const schedHref = (s) => "#/schedules/" + enc(s);
const srunHref = (s, n) => `${schedHref(s)}/runs/${n}`;
const agentA = (a) => h("a", { href: agentHref(a) }, nameH(a));
const groupA = (g) => h("a", { href: groupHref(g) }, g);
const schedA = (s) => h("a", { href: schedHref(s) }, s);
const numberOf = (run) => run.slice(run.lastIndexOf("-") + 1);
const jobOf = (run) => run.slice(0, run.lastIndexOf("-"));
const runT = (run) => `${jobOf(run)} #${numberOf(run)}`; // patch #15 for patch-15
const srunT = (s, n) => `schedule ${s} #${n}`; // with the word everywhere but on the schedule's own page, as a schedule may have its job's name
const runA = (a, run) => h("a", { href: runHref(a, run) }, runT(run));

// S is a state: its icon, its word in its colour, and what goes with it in small.
const S = (c, word, ...more) => [h("span", { class: "s " + c }, SHAPES[c] ? ic(c) : null, word), flat(more).length ? [" ", h("small", {}, more)] : null];

// How a run ended: the colour, the word, and what goes with it.
const RESULT = {
  succeeded: ["ok", "Succeeded"],
  "nothing to do": ["ok", "Nothing to do"],
  "reboot pending": ["ok", "Succeeded", "reboot pending"],
  deferred: ["warn", "Deferred"],
  aborted: ["idle", "Aborted"],
  failed: ["bad", "Failed"],
  blocked: ["bad", "Blocked"],
  // An agent's turn in a schedule's run, and the run itself.
  refused: ["warn", "Refused"],
  skipped: ["idle", "Skipped"],
  lost: ["bad", "Lost"],
  waiting: ["wait", "Waiting"],
  asking: ["run", "Starting"],
  running: ["run", "Running"],
  stopped: ["idle", "Stopped"],
  incomplete: ["warn", "Not all passed"],
};
const res = (r) => (Object.hasOwn(RESULT, r || "running") ? RESULT[r || "running"] : ["idle", cap(r)]);
const saysOf = (r) => res(r).slice(1).join(", ");
// A result is also found by the word that the page had for it in 0.1.0: some type it, and an address may have it. And whoever looks
// for what failed is told of what is blocked too.
const BEFORE = { __proto__: null, succeeded: "Passed", "nothing to do": "Passed", "reboot pending": "Passed", blocked: "Failed" };
const foundBy = (r) => `${saysOf(r)} ${BEFORE[r] || ""}`;
// How far a schedule's run is on these agents. One that refused, was skipped or is lost has not finished anything.
function doneT(turns) {
  const n = (state) => turns.filter((t) => t.state === state).length, out = ["refused", "skipped", "lost"];
  return [`${turns.filter((t) => t.ended && !out.includes(t.state)).length} of ${turns.length} finished`, ...out.filter(n).map((s) => `${n(s)} ${s}`)].join(", ");
}
// The step at which a run went wrong: the last one of which the agent last said that something failed.
const failedAt = (r) => (res(r.result)[0] === "bad" ? (r.steps || []).findLast((s) => s.bad)?.name : "");
const endH = (r) => {
  const [c, word, more] = res(r.result), step = failedAt(r);
  return S(c, word, step ? "at " + step : more);
};

// ---------- what the server knows, for every page ----------

let D = null; // {agents, list, groups, doc, freezes, frozen, status, warnings, zone, twice}
const twiceIn = (L) => new Set(L.filter((x, i, all) => i !== all.indexOf(x)));
const agentOf = (a) => D.agents.find((x) => x.name === a);
async function base() {
  const [a, g, s] = await Promise.all([api("/agents"), api("/groups"), api("/schedules")]);
  D = { agents: a.agents, list: a, groups: g.groups, doc: s.schedules, freezes: s.freezes, frozen: s.frozen, status: s.status, warnings: s.warnings, zone: s.time_zone, twice: twiceIn(a.agents.map((x) => first(x.name))) };
}
// An agent's config, as it last told the server: null when the server has none, and then why.
const CONFIGS = new Map();
async function config(a, signal) {
  const c = CONFIGS.get(a);
  if (agentOf(a)?.never_connected) return { config: null, why: "It has not connected yet, so its jobs are not known." };
  if (c && Date.now() - c.at < MIN) return c;
  const n = await api(`/agents/${enc(a)}/config`, signal).then((config) => ({ config }), (e) => {
    if (e.status !== 404) throw e;
    return { config: null, why: "Not known yet: " + e.message + "." };
  });
  n.at = Date.now();
  CONFIGS.set(a, n);
  return n;
}
const runsOf = async (a, which = "") => (await api(`/agents/${enc(a)}/runs${which}`)).runs; // which: ?job= or ?each=
const srunsOf = async (s) => (await api(`/schedules/${enc(s)}/runs`)).runs;

// The latest facts of every agent's jobs, to find agents by them. They are asked for when somebody looks for what no name has.
const FACTS = { at: 0, of: null, why: "" };
function wantFacts() {
  if (Date.now() - FACTS.at < MIN) return;
  FACTS.at = Date.now();
  api("/facts", stays).then((f) => Object.assign(FACTS, { of: f.agents, from: f.from, why: "" }), (e) => { FACTS.why = e.message; }).then(() => { redraw(); if ($("pal").open) palDraw(); });
}
// gone: the agent has no such job any more, so nothing will ever replace the fact.
const factsOn = (a) => { const jobs = agentOf(a)?.jobs; return Object.entries(FACTS.of?.[a] || {}).flatMap(([job, of]) => Object.entries(of).map(([key, value]) => ({ agent: a, job, key, text: `${key}=${value}`, value, gone: !!jobs && !jobs.includes(job), ...FACTS.from[a][job][key] }))); };
// What can be asked of a fact beside a part of its text: updates.pending>0 and the like, os=alma*, and !key for the agents that do not
// report it, or not any more.
const TERM = /^([a-z][a-z0-9_.]*)(>=|<=|!=|>|<|=)(.*)$/, LACKS = /^!([a-z][a-z0-9_.]*)$/, NUMBER = /^-?\d+(\.\d+)?$/;
const THAN = { ">": (x, y) => x > y, ">=": (x, y) => x >= y, "<": (x, y) => x < y, "<=": (x, y) => x <= y };
// ofJob takes a job's name from before what is asked of a fact, such as find-updates:updates.pending=0: [the job, or "", the rest].
const NAMED = /^(!?)([a-z][a-z0-9-]*):([a-z][a-z0-9_.*]*(?:[<>=!].*)?)$/;
const ofJob = (t) => { const [, no, job, rest] = NAMED.exec(t) || []; return job && D.agents.some((a) => a.jobs?.includes(job)) ? [job, no + rest] : ["", t]; };
// likes makes a test of a text that may have a * for any text. It is no regular expression, as many of them would take one very long.
function likes(t) {
  const [head, ...L] = t.split("*"), tail = L.pop(), parts = L.filter(Boolean);
  if (tail === undefined) return (s) => s === t;
  return (s) => {
    if (!s.startsWith(head)) return false;
    let i = head.length;
    for (const x of parts) {
      const at = s.indexOf(x, i);
      if (at < 0) return false;
      i = at + x.length;
    }
    return s.length - tail.length >= i && s.endsWith(tail);
  };
}
function inFact(t) {
  const [, key, op, v] = TERM.exec(t) || [];
  // A key with a value has to be a whole word of a fact, or updates.pending=1 would find 10 too. With a * it may be all of the fact.
  if (op === "=" && v) {
    const like = likes(t);
    return (f) => [...words(f.text), f.text.toLowerCase()].some(like);
  }
  if (op === "!=") { const is = inFact(`${key}=${v}`); return (f) => f.key === key && (v ? !is(f) : f.value !== ""); }
  if (THAN[op]) return (f) => f.key === key && (!v || (NUMBER.test(v) && NUMBER.test(f.value) && THAN[op](+f.value, +v)));
  if (t.includes("*")) { const like = likes(t); return (f) => [f.text, f.value].some((x) => [...words(x), x.toLowerCase()].some(like)); }
  return (f) => f.text.toLowerCase().includes(t);
}
// noneH says that nothing matches, and what may be wrong with the words, if it is that.
function noneH(T, none, job) {
  if (T[0] === "version") return `${none} The versions are ${and([...new Set(D.agents.map(versionOf))].sort())}.`;
  if (!FACTS.of) return FACTS.why ? `${none} The facts cannot be read: ${FACTS.why}.` : "Reading the facts…";
  const chosen = job, b = (x) => h("b", {}, x);
  for (const typed of T) {
    const [own, t] = ofJob(typed), job = own || chosen, on = (a) => factsOn(a.name).filter((f) => !job || f.job === job), F = D.agents.flatMap(on);
    if (!own && NAMED.test(typed)) return [none, " No agent has a job ", b(NAMED.exec(typed)[2]), "."];
    if (own && chosen && own !== chosen) return [none, ` Only the facts of ${chosen} count, which is chosen above.`];
    const [, key, op, v] = TERM.exec(t) || [, /^!(.+)/.exec(t)?.[1]];
    if (!key || (op && F.some(inFact(t)))) continue;
    const of = F.filter((f) => f.key === key), like = [...new Set(F.map((f) => f.key))].filter((k) => k.includes(key.replaceAll("*", ""))).sort().slice(0, 5);
    if (!of.length && (op !== "=" || like.length)) return [none, " No agent reports a fact ", b(key), job ? ` from ${job}.` : ".", ...(like.length ? [like.length > 1 ? " There are " : " There is ", b(and(like)), "."] : [])];
    if (!op && D.agents.every((a) => (job && !a.jobs?.includes(job)) || on(a).some((f) => f.key === key && !f.old && !f.gone))) return [none, ...(job ? [` ${cap(job)} reports `, b(key), " on each."] : [" Each has a job that reports ", b(key), "."])];
    if (THAN[op]) {
      if (!NUMBER.test(v)) return [none, ` ${op} compares numbers, and `, b(v), " is not one."];
      const odd = new Set(of.filter((f) => !NUMBER.test(f.value)).map((f) => f.agent)).size;
      if (of.every((f) => !NUMBER.test(f.value))) return [none, " ", b(key), ` is not a number on any agent, so ${op} cannot compare it. != and * can.`];
      return [none, " No ", b(key), ` is ${{ ">": "more than", ">=": "at least", "<": "less than", "<=": "at most" }[op]} ${v}.`, odd ? ` On ${plural(odd, "agent")} it is not a number.` : ""];
    }
    if (op === "=" && v && !v.includes("*")) return [none, " ", b(typed), " is looked for exactly. Without its key, ", b(v), " is looked for anywhere."];
  }
  return none;
}
// "version 0.1.0" is one thing to look for, and whole, as 0.1.0 is in 10.1.0 too, if an agent has that one. An agent that never
// connected has none.
const versionOf = (a) => a.version || "unknown", versionIn = (a) => "version=" + words(versionOf(a)).join(" ");
function versions(T) {
  const i = T.indexOf("version");
  for (let n = T.length; i >= 0 && n > i + 1; n--) { // it may be of more words than one
    const v = "version=" + T.slice(i + 1, n).join(" ");
    if (D.agents.some((a) => versionIn(a) === v)) return T.toSpliced(i, n - i, v);
  }
  return T;
}
// What is typed to find agents, in words. A comparison is one, also with spaces in it.
const typedIn = (q) => versions(words(q.slice(0, 400).replace(/([\w.])\s*(>=|<=|=>|=<|!=|[<>=])\s*/g, (_, x, op) => x + ({ "=>": ">=", "=<": "<=" }[op] || op)).replace(/(^|\s)!\s+/g, "$1!")));
const inAgent = (a, t) => hay(a).includes(t) || t === versionIn(a);
// matching gives the agents where every word is in the name, the group or the status. Only when there are none, the facts
// count too: "kernel" then lists every agent with its kernel. Each comes with its facts that matched. With a job, only that one's facts count.
function matching(T, job) {
  const named = D.agents.filter((a) => T.every((t) => inAgent(a, t)));
  if (named.length || !T.length) return named.map((a) => [a, []]);
  wantFacts();
  if (!FACTS.of) return [];
  const ON = new Map(D.agents.map((a) => [a, factsOn(a.name).filter((f) => !job || f.job === job)]));
  const asks = T.map((typed) => {
    const [own, t] = ofJob(typed), is = (f) => !own || f.job === own, key = LACKS.exec(t)?.[1], fits = key || inFact(t), reported = (key) => [...ON.values()].some((F) => F.some((f) => f.key === key && is(f)));
    // Another job may have said since that it is otherwise: that is said too, if no job is named.
    if (!key) return [typed, (F) => F.filter((f) => is(f) && fits(f)).map((f) => ({ ...f, but: TERM.test(t) && !own ? F.filter((x) => x.key === f.key && x.at > f.at && !fits(x)).sort((x, y) => y.at - x.at)[0] : null }))];
    if (!reported(key)) return [typed, () => []]; // a mistyped one would find them all
    return [typed, (F, a) => { if (own && !a.jobs?.includes(own)) return []; const L = F.filter((f) => f.key === key && is(f)), last = L.sort((x, y) => y.at - x.at)[0]; return L.some((f) => !f.old && !f.gone) ? [] : [{ ...last, lacks: key }]; }];
  });
  return D.agents.flatMap((a) => {
    const had = new Set(), all = asks.every(([t, of]) => { if (inAgent(a, t)) return true; const L = of(ON.get(a), a); for (const f of L) had.add(f); return !!L.length; });
    return all ? [[a, [...had]]] : [];
  });
}
// A fact that was found, and where it is from: [what it says, the run, when, what else there is to it].
const cut = (s, n) => (s.length > n ? s.slice(0, n) + "…" : s);
const foundIs = (f, n, run, when) => { // run and when make what names a run, and its age
  const from = (x) => [run(x), ", ", when(x)];
  if (f.lacks) return [f.lacks, " not reported", f.run ? [" since ", from(f)] : ""];
  return [cut(f.text, n), " (", from(f), f.gone ? ", not in its config any more" : f.old ? ", not reported since" : "", f.but ? ["; ", run(f.but), " reported ", cut(f.but.value, 30) || "nothing", ", ", when(f.but)] : "", ")"];
};
const foundH = (facts) => facts.map((f) => [" ", h("small", { class: "ff", title: f.lacks || f.text }, foundIs(f, 90, (x) => h("a", { href: factsHref(x.agent, x.job, "run", numberOf(x.run)) }, h("u", {}, runT(x.run))), (x) => agoH(x.at)))]);
const foundS = (f) => foundIs(f, 60, (x) => runT(x.run), (x) => ago(x.at)).flat(9).join("");

const dash = (w) => w.replace("-", "–"), between = (w) => w.replace("-", " and "); // a window such as 02:00-05:00
// An agent's status: [colour, word, more, why], as the server says which one it has. why is for a tooltip.
const daysTo = (t) => Math.max(0, Math.ceil((t - Date.now()) / DAY)), inDays = (t) => (daysTo(t) ? "expires in " + plural(daysTo(t), "day") : "expired");
function status(a) {
  switch (a.status) {
    case "quarantined": return ["bad", "Quarantined", "by " + a.quarantined.by];
    case "paused": return a.paused.until ? ["idle", "Paused", "until " + at(a.paused.until), `By ${a.paused.by}: ${a.paused.reason}`] : ["idle", "Paused", "by " + a.paused.by];
    case "lost": return a.never_connected ? ["bad", "Never connected", null] : ["bad", "Lost", a.lost_since ? agoH(a.lost_since) : null];
    case "down": return ["run", "Down", ["rebooting for ", forH(a.down_since)]];
    case "blocked": { const [b] = a.blocked; return ["bad", "Blocked", b.step ? `at ${b.step}, ${runT(b.run)}` : "by " + runT(b.run), b.why]; }
    case "config differs": return ["bad", "Config differs", a.outside ? "its group does not name it" : "from its group"];
    case "running": { const s = stepNow(a.running); return ["run", "Running", [runT(a.running.run), s ? [": ", s.name, " ", forH(s.from)] : null]]; }
    case "reboot pending": return a.reboot.window ? ["wait", "Reboot pending", "may reboot " + dash(a.reboot.window), `Since ${at(a.reboot.since)}. It may reboot only between ${between(a.reboot.window)}, by the machine's clock.`] : ["wait", "Reboot pending", ["since ", agoH(a.reboot.since)]];
    case "runs unknown": return ["warn", "Runs unknown", "the server cannot read them", a.runs_unknown];
    case "unlisted": return ["warn", "Unknown", "not in the server's list of machines"];
    case "state unknown": return ["warn", "State unknown", "it may be blocked", a.state_unknown];
    case "online": return ["on", "Online", null];
    default: return ["idle", cap(a.status), null];
  }
}
const stepNow = (r) => (r.steps || []).at(-1);
const holds = (a) => !!(a.lease && a.lease.held);
// What a status leads to: the run that brought it, for one of the connection the tab that has its events, or the page that says why. A block with then has no run.
const statusHref = (a) => {
  const [b] = a.blocked || [], run = { blocked: !b?.then && b, running: a.running, down: a.running, "reboot pending": a.reboot }[a.status]?.run;
  return run ? runHref(a.name, run) : ["lost", "quarantined", "down"].includes(a.status) ? agentHref(a.name) + "?tab=connection" : ["blocked", "state unknown", "runs unknown"].includes(a.status) ? agentHref(a.name) : null;
};
const linkH = (href, ...kids) => (href ? h("a", { href }, kids) : kids);
// links is for wherever the status is not in a link itself, as in the search.
const statusH = (a, links) => {
  const [c, word, more, why] = status(a);
  const said = S(c, word, more), href = links && statusHref(a);
  return [why ? h(href ? "a" : "span", { href, title: why }, said) : linkH(href, said), holds(a) ? [" ", h("span", { title: (byHand(jobOf(a.lease.run)) ? "Root has the lease" : "Holds the lease of " + (a.group ? "group " + a.group : "its group")) + (a.said_at ? ", as it last said" : "") }, ic("key"))] : null,
    unsaid(a)];
};
// What the server does not know of an agent, beside a status that it knows without. always is for where that status is not shown.
const unsaid = (a, always) => [["state unknown", a.state_unknown, "own state unknown"], ["runs unknown", a.runs_unknown, "runs unknown"]].filter(([s, why]) => why && (always || a.status !== s))
  .map(([, why, says], i) => [i ? ", " : " ", h("small", { class: "unk", title: why }, says)]);
const unknownOf = (a) => !!(a.state_unknown || a.runs_unknown);
const offline = (a) => ["lost", "down", "quarantined"].includes(a.status);
// Its last run failed or blocked it, and that job has not passed since.
const unmet = (a) => !!a.last && res(a.last.result)[0] === "bad";
// An agent needs attention while its status is one that waits for a person, or the server does not know something of it. A run that
// failed is shown, and is over; a reboot waits for its time.
const needs = (a) => ["bad", "warn"].includes(status(a)[0]) || unknownOf(a);
// A member of a group as an agent, also one that the server's list of machines does not have.
const memberOf = (m) => agentOf(m) || { name: m, status: "unlisted" };
const groupNeeds = (g) => !!g.differ || g.members.some((m) => needs(memberOf(m)));
// The last run that may have changed the machine, or before it that of any job which failed and has not passed since. Of one job, its last.
const changeOf = (a) => (unmet(a) ? a.last : a.last_change);
const endOf = (a, job) => (job ? a.last : changeOf(a));
const noEnd = (a, job) => (a.runs_unknown || !a.version ? "unknown" : job || a.lease_jobs ? "never" : "none"); // only its config says which jobs would
// One that blocked the agent is its last change only once a later run has passed: first of all the one that resumed it. A reboot that
// waits is in the status, for as long as it does.
const asChange = (a, r) => (r === a.last_change && r.result === "blocked" ? ["idle", "Blocked", "unblocked since"] : res(r.result).slice(0, 2));
const NONE = { none: "No step of its jobs has lease: true, so Upkeep cannot tell which of them may change the machine", never: "No run of the jobs in its config counts as a change, as far as the server knows" };
function lastH(a, job) {
  const r = endOf(a, job), change = a.last_change, none = noEnd(a, job), [c, word, since = a.last_reboot === "done" ? "rebooted since" : ""] = r ? asChange(a, r) : [], left = job && r && res(r.result)[2];
  const below = change && change.run !== r.run ? [change, "last change: ", ", "] : [a.nothing_to_do, "", a.nothing_to_do?.result === "nothing to do" ? " had nothing to do, " : " passed, "];
  return [r ? h("a", { href: runHref(a.name, r.run) }, S(c, word, job ? left && left + ", " : r.job + ", ", agoH(r.ended), since ? ", " + since : "")) : h("small", { title: job ? null : NONE[none] }, none),
    below[0] ? h("div", {}, h("small", {}, h("a", { href: runHref(a.name, below[0].run) }, below[1], below[0].job, below[2], agoH(below[0].ended)))) : null];
}
// When the job last succeeded, and that its reboot is still to come: until then a newer run is not a success.
const successH = (a, job) => [a.last_success ? h("a", { href: runHref(a.name, a.last_success.run) }, agoH(a.last_success.ended)) : h("small", {}, noEnd(a, job)), a.last_reboot === "waits" || (a.reboot && jobOf(a.reboot.run) === job) ? h("div", {}, h("small", { class: "s wait" }, "reboot pending")) : null];

// A run of another job than the list is of that failed, and has not passed since.
const otherH = (a) => {
  const { last, name } = agentOf(a.name) || {};
  return last && unmet({ last }) && last.run !== a.last?.run && statusHref(a) !== runHref(name, last.run) ? h("div", {}, h("small", {}, h("a", { href: runHref(name, last.run) }, `${last.job} ${res(last.result)[1].toLowerCase()} `, agoH(last.ended)))) : null;
};

// The next time that the schedules start a job of the agent that needs the lease, or one job.
const nextOf = (a, job) => (a.next || []).find((n) => (job ? n.job === job : n.lease));
const offHere = (n) => (n?.off === "job paused" ? `${n.job} is paused` : /^agent /.test(n?.off) ? `the ${n.off.replace(" ", " is ")}` : ""); // on this agent alone: that it is paused or quarantined, or the job is paused on it
const offH = (n) => h("small", {}, offHere(n) || h("a", { class: n.off === "blocked" ? "s bad" : "", href: schedHref(n.schedule) }, `schedule ${n.schedule} is ${n.off}`));
const stuck = (a, job, n) => a.status === "blocked" && (!job || !!n?.lease);
function nextH(a, job, n = nextOf(a, job)) {
  if (stuck(a, job, n)) return h("small", {}, "not while blocked");
  if (!n) return h("small", {}, job ? "not scheduled" : "none");
  if (n.waits) return ["now ", h("small", {}, "waiting in ", h("a", { href: srunHref(n.schedule, n.waits) }, srunT(n.schedule, n.waits)))];
  if (n.off) return offH(n);
  return n.at ? [h("a", { href: schedHref(n.schedule), title: "By schedule " + n.schedule }, at(n.at)), job ? null : [" ", h("small", {}, n.job)], n.frozen ? h("small", {}, job ? " after a freeze" : ", after a freeze") : null] : h("small", {}, "none");
}
// The first of each kind in a list of next starts. A schedule has two while a run of it still goes by its older settings.
const once = (L, kind) => L.filter((n, i) => L.findIndex((m) => kind(m) === kind(n)) === i);
// Every schedule that runs a job on an agent, with its name below its time. What keeps the agent from all of them is said once.
function nextsH(a, job) {
  const barred = (n) => (a.status === "blocked" && n.lease) || offHere(n);
  const L = once((a.next || []).filter((n) => n.job === job), (n) => (barred(n) ? "" : n.schedule));
  return L.length ? L.map((n) => h("div", { class: "nx" }, nextH(a, job, n), n.at && !n.waits && !n.off && !barred(n) ? [h("br"), h("small", {}, h("u", {}, schedA(n.schedule)))] : null)) : nextH(a, job);
}

// ---------- a run as a bar: a piece for each step, as wide as it took, on a yellow line while it had the lease ----------

// How a job's steps are, by its agent's config: which need the lease, and which reboot.
const jobIn = (c, job) => c?.config?.jobs.find((j) => j.name === job);
const stepIn = (c, job, step) => jobIn(c, job)?.steps?.find((s) => s.name === step);
const leased = (c, job, step) => !!(c?.config?.group && stepIn(c, job, step)?.lease);
const withLease = (r, c, s) => (r.lease_taken || r.lease_over
  ? s.from >= (r.lease_taken || 0) && (!r.lease_over || s.from < r.lease_over)
  : !["deferred", "aborted", "refused"].includes(r.result) && leased(c, r.job, s.name)); // an older agent, or one that had it before
// What became of a reboot, by how long its step took. No machine reboots in less than a second. That nobody had asked for it is certain
// only if the run ended well: else the limit may have refused it, and only the output says which.
const noReboot = (step, ms, result) => (step?.reboot && ms < 1000 ? (step.reboot === "if_requested" && GOOD.slice(0, 2).includes(result) ? "not needed" : "not done") : "");
function pieces(r, c) {
  return (r.steps || []).map((s, i, all) => {
    const now = !r.result && !r.ended && i === all.length - 1;
    const wrong = res(r.result)[0] === "bad" && s.bad;
    const step = stepIn(c, r.job, s.name), kind = step?.reboot, stayed = r.ended && !wrong && noReboot(step, (s.to || r.ended) - s.from, r.result);
    return { name: s.name, from: s.from, to: s.to || r.ended || Date.now(), key: withLease(r, c, s), stayed,
      c: wrong ? "bad" : now ? "run" : kind ? "re" : "" };
  });
}
// The label that fits in a piece of so many pixels: its name and time, its name, or nothing.
const fit = (px, name, time) => {
  const n = name.length * 7.6 + 18;
  return px > n + time.length * 7.2 + 5 ? `${name} ${time}` : px > n ? name : "";
};
const width = () => { const c = getComputedStyle(main); return main.clientWidth - parseFloat(c.paddingLeft) - parseFloat(c.paddingRight); };
function barH(r, c, W) {
  const P = pieces(r, c).filter((p) => !p.stayed), D = (p) => Math.max(1000, p.to - p.from), sum = P.reduce((n, p) => n + D(p), 0);
  if (!P.length) return h("small", {}, whyOf(r.text));
  // A run that came to no step with the lease did little: its bar is not as wide as a whole run's.
  const rest = r.result && P.length < (jobIn(c, r.job)?.steps?.length || 0) && r.result === "deferred" ? sum * 2 : 0;
  return h("span", { class: "bar" },
    P.map((p) => {
      const d = took(p.to - p.from), label = fit((D(p) / (sum + rest)) * W - 4, p.name, d);
      return h("span", { class: `sg ${p.c} ${p.key ? "k" : ""}`.trim(), style: { flex: `${Math.max(1, Math.round(D(p) / 1000))} 1 0px` }, title: `${p.name}: ${d}` }, label ? h("span", {}, label) : null);
    }),
    rest ? h("span", { class: "gh", style: { flex: `${Math.round(rest / 1000)} 1 0px` } }) : null);
}

// Where a time is on a line, in percent. While none of the runs is going on for longer than a minute, such as between two
// agents, that takes a small, fixed width, or the steps, which take seconds, had no room; real is to scale. wait is how long
// the schedule waits between two agents, in ms. all is the scale of the lines that this one is compared with: see oneScale.
let toScale = false;
function scaleOf(spans, { wait = 0, real = false, all = null } = {}) {
  const P = [];
  for (const [f, t] of [...spans].sort((a, b) => a[0] - b[0])) {
    const last = P.at(-1);
    if (last && f <= last[1] + MIN) last[1] = Math.max(last[1], t);
    else P.push([f, t]);
  }
  const from = P[0][0], to = P.at(-1)[1] = Math.max(P.at(-1)[1], from + 1000), work = P.reduce((n, [f, t]) => n + t - f, 0);
  const gaps = P.slice(1).map(([f], i) => ({ from: P[i][1], to: f, waits: !!wait && f - P[i][1] >= wait - 2000 && f - P[i][1] <= wait + MIN }));
  const gap = gaps.length ? Math.min(10, 40 / gaps.length) : 0, fits = (100 - gap * gaps.length) / work, each = all ? Math.min(fits, Math.max(all.each, all.least / work)) : fits;
  const x = (t) => {
    if (real) return ((Math.max(from, Math.min(to, t)) - from) / (to - from)) * 100;
    let at = 0;
    for (const [i, [f, e]] of P.entries()) {
      if (t <= e || i === P.length - 1) return at + Math.max(0, Math.min(t, e) - f) * each;
      at += (e - f) * each + gap;
    }
    return at;
  };
  return { P, gaps, x, from, to, work, fits, waited: gaps.reduce((n, g) => n + (g.waits ? g.to - g.from : 0), 0) };
}
// One scale for lines of W pixels, on which the longest fits: each is the percent that a millisecond takes. A line of less work than
// under is drawn longer than that, or nobody could read it: so that 60 pixels are for work, or a third of the line if most were
// shorter than that, as beside one run of hours.
function oneScale(lines, W) {
  if (!lines.length) return null;
  const each = Math.min(...lines.map((s) => s.fits)), works = lines.map((s) => s.work).sort((a, b) => a - b);
  const least = ((works[works.length >> 1] * each * W) / 100 < 60 ? 1 / 3 : 60 / W) * 100;
  return { each, least, under: works[0] * each < least - 0.01 ? Math.round(least / each) : 0 };
}
const spanOf = (run) => [run.started, Math.max(run.started, run.ended || Date.now())];
const waitOf = (sc) => { let ms = 0; for (const [, n, u] of (sc?.wait || "").matchAll(/(\d+)([dhms])/g)) ms += n * { d: DAY, h: HOUR, m: MIN, s: 1000 }[u]; return ms; };
const long = (ms) => took(ms).replace(/ 00[ms]$/, ""); // 10m, not 10m 00s
const statusS = (c) => S(c[0], c[1]); // where S is a scale
// The time in which nothing ran, on each line. The first one says how long it was.
const gapsH = (S, W, says) => S.gaps.map((g) => {
  const l = S.x(g.from), w = S.x(g.to) - l, d = long(g.to - g.from), text = g.waits ? d + " wait" : d;
  return h("span", { class: "gap", style: { left: l + "%", width: w + "%" }, title: g.waits ? `The schedule waits ${d} between two agents` : `None of these ran for ${d}` }, says && (w / 100) * W > text.length * 7 + 4 ? h("span", {}, text) : null);
});
// One agent's run on a time line: a piece for each step, and yellow below while it held the lease. Each piece leads to the
// step's output if the server has the run (href), and so do the names of stepsH. Where those are, the keyboard and a screen
// reader have them, and pass over the pieces. says: see gapsH.
const stepHref = (href, p) => (p.name ? href + "?step=" + enc(p.name) : href);
function laneH(run, config, S, W, { href, named, says } = {}) {
  const P = pieces(run, config), K = P.filter((p) => p.key);
  if (!P.length) P.push({ name: "", from: run.started, to: spanOf(run)[1], c: res(run.result)[0] === "bad" ? "bad" : run.result ? "" : "run" });
  return h("span", { class: "tk0" }, P.map((p, i) => {
    if (p.stayed) return null;
    const l = S.x(p.from), w = S.x(p.to) - l, d = took(p.to - p.from), label = p.name && fit((w / 100) * W, p.name, d), what = { class: ("sg " + p.c).trim(), title: p.name ? `${p.name}: ${d}` : d, style: { left: l + "%", width: w + "%" } };
    return href ? h("a", { ...what, href: stepHref(href, p), "data-p": i, tabindex: named ? "-1" : null, "aria-hidden": named ? "true" : null }, h("span", { class: label ? "" : "sr" }, label || p.name || "The run")) : h("span", what, label ? h("span", {}, label) : null);
  }), K.length ? h("i", { class: "kb", title: "It held the lease", style: { left: S.x(K[0].from) + "%", width: S.x(K.at(-1).to) - S.x(K[0].from) + "%" } }) : null, gapsH(S, W, says));
}
// Its steps by name, with how long each took.
const stepsH = (P, href) => h("span", { class: "stp" }, P.map((p, i) => {
  const what = [h("b", { class: p.c === "bad" ? "bad" : null }, p.name), " ", p.stayed ? p.stayed : p.c === "run" ? forH(p.from) : took(p.to - p.from)];
  return [i ? [h("i", {}, "→"), " "] : null, href ? h("a", { href: stepHref(href, p), "data-p": i }, what) : h("span", {}, what)];
}));
const legendH = (lease, reboot) => (lease || reboot ? h("p", { class: "lg" }, lease ? h("span", {}, h("i", {}), "while it holds the lease") : null, reboot ? h("span", {}, h("i", { class: "hs" }), "reboot") : null) : null);

// Agents on one time line, so that one sees who was out when. Each item is {agent, run, span, config, state, note}: span is
// from when to when, also for a run that the server has nothing of. A schedule
// that gave up on a run says lost, and stays with that however the run ended afterwards. here marks the one that a link asked for.
function lanesH(items, wait) {
  const R = items.filter((x) => x.run), noted = (x) => h("div", { class: "tk0" }, h("span", { class: "tx" }, x.note));
  const first = R.find((x) => pieces(x.run, x.config).length), hrefOf = (x) => (x.run ? runHref(x.agent, x.run.run) : null);
  const line = (x, bar, steps, why) => h("div", { class: "ln" + (x.here ? " here" : ""), "data-h": hrefOf(x) }, h("div", {}, agentA(x.agent), x.run ? [" ", h("small", { class: "nw" }, h("u", {}, runA(x.agent, x.run.run)))] : null, steps), bar, why);
  if (!R.length) return h("div", { class: "lanes" }, items.map((x) => line(x, noted(x))));
  const W = width() - 414, S = scaleOf(items.flatMap((x) => (x.span ? [x.span] : [])), { wait, real: toScale }), px = (t) => (S.x(t) / 100) * W;
  const over = toScale ? S.to - S.from : S.work, step = [1e4, 3e4, MIN, 2 * MIN, 5 * MIN, 10 * MIN, 20 * MIN, HOUR, 2 * HOUR, 6 * HOUR, DAY].find((d) => over / d <= Math.max(1, Math.min(9, Math.floor(W / 90)))) || 7 * DAY;
  // The time at which each stretch of work begins, and round ones in it, where there is room.
  const marks = [], room = step < MIN ? 72 : 52, mark = (t, text) => marks.push({ t, text });
  for (const [f, t] of S.P) {
    if (!marks.length || px(f) - px(marks.at(-1).t) >= room) mark(f, step < MIN ? hms(f) : hm(f + MIN / 2));
    for (let m = Math.ceil(f / step) * step; m <= t && marks.length < 60; m += step) if (px(m) - px(marks.at(-1).t) >= room && px(m) < W - 20) mark(m, step < MIN ? hms(m) : hm(m));
  }
  return h("div", { class: "lanes" },
    items.map((x) => {
      if (!x.run) return line(x, noted(x));
      const how = x.state === "lost" ? "lost" : x.run.result, P = pieces(x.run, x.config), c = res(how);
      const why = how && !["succeeded", "nothing to do"].includes(how)
        ? h("div", { class: "why" }, h("a", { href: runHref(x.agent, x.run.run) }, statusS(c)), " ", h("small", {}, how === "lost" ? x.note : stoppedH(x.agent, x.run.run, x.run.text || x.note)), " ", h("a", { href: runHref(x.agent, x.run.run) }, h("u", {}, "See the output")), x.more ? h("div", {}, h("small", {}, x.more)) : null, x.said?.length ? h("pre", { class: "y" }, x.said.join("\n")) : null)
        : null;
      return line(x, P.length ? laneH(x.run, x.config, S, W, { href: hrefOf(x), named: true, says: x === first }) : h("div", { class: "tk0" }, h("span", { class: "tx" }, x.run.text || c[1])), P.length ? stepsH(P, hrefOf(x)) : null, why);
    }),
    h("div", { class: "ax", "aria-hidden": "true" }, marks.map((m) => h("span", { style: { left: S.x(m.t) + "%" } }, m.text))));
}

// ---------- pages ----------
// Each has its frame, made once, and draw, which puts what the server says now in it. load gets what draw needs besides D.

const crumbs = (...parts) => h("p", { class: "bc" }, parts.filter(Boolean).flatMap((p, i) => [i ? " / " : null, p]));
// A command to run on a machine, with a button that copies it. A browser lets a page copy only over HTTPS.
const COPIES = !!globalThis.navigator?.clipboard;
const toRunH = (cmd) => [h("code", {}, cmd), COPIES ? [" ", h("button", { type: "button", class: "btn sm", "data-act": "copy", "data-v": cmd, "aria-label": "Copy " + cmd }, "Copy")] : null];
// An agent's sentence, and in it the command that ends a block.
const withRun = (text) => text.split(/(sudo upkeep-agent resume(?: --from-step [\w-]+)?)/).map((x, i) => (i % 2 ? toRunH(x) : x));
// What to do about a block, as jobs.ThenResume has it. The agent resumes the first job that blocked it before the others. If there is none to
// resume, the agent says what to do. The command in that has a button only if it is about this machine: with another's name it lets go of a
// lease that may be in use.
const resumeH = (a, b) => {
  const [first] = a.blocked.filter((x) => !x.then), end = "sudo upkeep-agent lease forget " + a.name;
  return b.then ? (b.then.endsWith(" " + end) ? [b.then.slice(0, -end.length), toRunH(end)] : b.then) : b === first ? toResumeH(b.step) : ["First resume ", runT(first.run), ". After that, the same command goes on with this one."];
};
const toResumeH = (step) => ["Look at the machine, repair what is wrong, and then run there: ", toRunH("sudo upkeep-agent resume" + (step ? "" : " --from-step STEP")), step ? [" It runs step ", h("b", {}, step), " again, and every step after it."] : " Name the step to go on from."];
const note = (c, ...kids) => h("div", { class: ("note " + c).trim() }, h("div", {}, kids));
const noteWith = (button, ...of) => { const n = note(...of); if (button) n.append(button); return n; };
// The way to the guide: to its part with this id, named by its heading.
const GUIDE = "https://kabsdk.github.io/upkeep/";
const guideA = (id, heading) => [" ", h("a", { class: "gd", href: GUIDE + "#" + id, target: "_blank", rel: "noreferrer" }, h("u", {}, `Guide: ${heading}`))];
const tabsH = (list, on) => h("nav", { class: "tabs", "aria-label": "Show" }, list.map(([k, title, href]) => h("a", { href, "data-keep": "tab-" + k, "aria-current": k === on ? "true" : null }, title)));
const row = (href, ...cells) => h("tr", { "data-h": href }, cells);
const th = (...titles) => h("thead", {}, h("tr", {}, titles.map((t) => h("th", {}, t))));

// ---------- agents ----------
const LIST = { menu: null, kept: null }; // kept: the values of the open menu, which keep their places
const RANK = { bad: 0, warn: 1, run: 2, wait: 3, idle: 4, on: 5 };
const slug = (x) => x.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "");
const dayKey = (t) => { const d = new Date(t); return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`; };
// value is what an agent has in the column: [key, text, order, colour]. The column's menu lists
// those, to tick. In the address they are ?status=blocked,lost&next=2026-12-17. With a job, which is there as ?job=patch,
// the agents are the server's answer for that job, and what they last did and do next is only of it.
const endedIn = (r, job, w = res(r.result)[1]) => (job ? w : `${w} ${r.job}`);
const colsFor = (job) => [
  { k: "name", title: "Agent", tip: "Sort", by: (a) => a.name, sort: ["A to Z", "Z to A"] },
  { k: "group", title: "Group", by: (a) => a.group || "~", sort: ["A to Z", "Z to A"], value: (a) => (a.group ? [a.group, a.group, a.group] : ["single", "single", "~"]) },
  { k: "status", title: "Status", by: (a) => Math.min(RANK[status(a)[0]], unknownOf(a) ? 1 : 9), sort: ["Worst first", "Best first"],
    value: (a) => { const [c, w] = status(a), l = a.status === "running" ? "Running " + a.running.job : w; return [slug(l), l, RANK[c], c]; } },
  { k: "ended", sort: ["Newest first", "Oldest first"], ...(job ? { title: "Last run", said: Object.fromEntries(Object.keys(RESULT).map((r) => [slug(saysOf(r)), saysOf(r)])) } : { title: "Last change", tip: "Sort by the last run that may have changed the machine, and filter. A run that failed, of any job, stands above that until the job passes." }),
    by: (a) => { const r = job ? a.last : a.last_change; return r ? -r.ended : Infinity; },
    value: (a) => { const r = endOf(a, job), none = noEnd(a, job); if (!r) return [none, none, none === "unknown" ? 1 : 9]; const [c, w, since] = asChange(a, r), l = endedIn(r, job, job ? saysOf(r.result) : w); return since ? [`unblocked-${r.job}`, `${l}, ${since}`, 2, c] : [slug(l), l, { bad: 0, warn: 1, ok: 3 }[c] ?? 2, c]; } },
  job ? { k: "success", title: "Last success", tip: "Sort and filter. This is the last run that succeeded or had nothing to do. One that left a reboot to do is not here: nothing has checked the machine after that.", sort: ["Newest first", "Oldest first"], said: AGES,
    by: (a) => (a.last_success ? -a.last_success.ended : Infinity),
    value: (a) => { const r = a.last_success, d = r && days(Date.now() - r.ended), k = !r ? noEnd(a, job) : d <= 7 ? "7-days" : d <= 30 ? "30-days" : "older"; return [k, AGES[k], Object.keys(AGES).indexOf(k)]; } } : null,
  { k: "next", sort: ["Soonest first", "Latest first"], ...(job ? { title: "Next" } : { title: "Next change", tip: "Sort and filter. This is the next job that can take the machine down: one that cannot, such as a search for updates, is not here." }),
    by: (a) => { const n = nextOf(a, job); return stuck(a, job, n) || !n ? Infinity : n.waits ? 0 : n.at || Infinity; },
    value: (a) => {
      const n = nextOf(a, job);
      if (stuck(a, job, n)) return ["blocked", "not while blocked", 1e15];
      if (n?.waits) return ["now", "now", 0];
      if (n?.at) return [dayKey(n.at), day(n.at), dayStart(n.at)];
      if (offHere(n)) return [n.off.replace(" ", "-"), n.off === "job paused" ? "the job is paused" : offHere(n), 2.5e15];
      return n?.off === "blocked" ? ["schedule-blocked", "schedule is blocked", 2e15, "bad"] : n?.off ? ["schedule-paused", "schedule is paused", 3e15] : ["none", job ? "not scheduled" : "none", 4e15];
    } },
].filter(Boolean);
const AGES = { "7-days": "in the last 7 days", "30-days": "8 to 30 days ago", older: "more than 30 days ago", never: "never", unknown: "unknown" };
const COLS = new Map(); // by job
const jobIs = (q) => q.get("job") || "";
const colsOf = (q) => COLS.get(jobIs(q)) || COLS.set(jobIs(q), colsFor(jobIs(q))).get(jobIs(q));
const compare = (x, y) => (x < y ? -1 : x > y ? 1 : 0);
// The filter of this column in an address of 0.1.0, ?last=failed-patch, in the words of today.
const endedOf = (last) => last.split(",").flatMap((k) => (k.startsWith("passed-") ? "succeeded" + k.slice(6) : k.startsWith("failed-") ? [k, "blocked" + k.slice(6)] : k)).join(",");
// What a value in the address says when no agent has it now.
const saidOf = (c, k) => { if (c.said && Object.hasOwn(c.said, k)) return c.said[k]; if (c.k === "ended" && k.startsWith("unblocked-")) return `Blocked ${k.slice(10)}, unblocked since`; const [, w] = (["ended", "status"].includes(c.k) ? Object.values(RESULT) : []).find(([, w]) => k === slug(w) || k.startsWith(slug(w) + "-")) || []; return w ? `${w} ${k.slice(slug(w).length + 1)}`.trim() : k.replace(/-/g, /^\d{4}-/.test(k) ? "-" : " "); };
const ticked = (q, k) => (q.get(k) || "").split(",").filter((x) => /^[a-z0-9-]+$/.test(x));
// The address of a list with its filters; q is what was typed.
const listHref = (q, path = "agents") => { const s = [...q].filter(([, v]) => v).map(([k, v]) => `${k}=${enc(v).replace(/%2C/g, ",")}`).join("&"); return `#/${path}` + (s ? "?" + s : ""); };
// The order of the list, which is there too: ?sort=ended, or ?sort=-ended for the other way round.
const orderIn = (q) => { const [, down, k] = /^(-?)(.*)$/.exec(q.get("sort") || ""), C = colsOf(q), c = C.find((c) => c.k === k); return [c || C[0], !!c && down === "-"]; };
const words = (s) => s.toLowerCase().split(/\s+/).filter(Boolean);
const hay = (a) => `${a.name} ${a.group ? "group " + a.group : "single"} ${status(a)[1]} ${a.status} ${offline(a) ? "offline" : ""} ${pausedJobs(a).map((j) => j + " paused").join(" ")}`.toLowerCase();
const passes = (a, q, but) => (q.get("f") !== "needs" || needs(agentOf(a.name) || a)) && colsOf(q).every((c) => { const T = ticked(q, c.k); return !c.value || c.k === but || !T.length || T.includes(c.value(a)[0]); });

// A run, with the ones of its job right before and after it: null while the server does not have it.
const runOf = (a, run) => api(`/agents/${enc(a)}/runs/${enc(run)}`).catch((e) => { if (e.status === 404) return null; throw e; });
// The way to those two, and to all. An arrow without a run says why, and stays, so that whoever pressed it last is not thrown off it.
const stepperH = (is, href, all) => {
  const go = (run, name, text, none) => h("a", { class: "btn sm", "data-keep": name, ...(run ? { href: href(run) } : { role: "link", tabindex: "0", "aria-disabled": "true" }), title: run ? runT(run) : is ? none : "The server does not have this run yet" }, text);
  return [go(is?.older, "older", "← Older", "The server has no older run of this job"), all ? h("a", { class: "btn sm", href: all }, "All runs") : null, go(is?.newer, "newer", "Newer →", "This is the job's latest run")];
};

const PAGES = {};
PAGES.agents = {
  nav: "agents",
  title: () => "Agents",
  load: (p) => (jobIs(p.q) ? api("/agents?job=" + enc(jobIs(p.q))) : null),
  frame: (p) => {
    const job = jobIs(p.q);
    LIST.menu = null;
    return [
      h("header", { class: "hd" }, h("div", {}, h("h1", {}, "Agents"), h("div", { class: "sub", id: "x-sum" }))),
      h("div", { class: "fb" }, h("input", { class: "f", type: "search", id: "x-q", placeholder: "Filter by name or fact", "aria-label": "Filter agents by name, group, status or fact", value: p.q.get("q") }),
        h("label", { class: "to" }, h("small", {}, "Job"), h("select", { class: "f", id: "x-job", "data-keep": "x-job" })), h("div", { class: "chips", id: "x-chips" })),
      job ? h("div", { class: "mu mt", id: "x-of" }) : null,
      h("div", { class: "lw", id: "x-lw" },
        h("table", { class: "stack fl" + (job ? " of" : "") }, h("thead", {}, h("tr", {}, colsOf(p.q).map((c) => h("th", { id: "th-" + c.k }, h("button", { type: "button", "data-act": "col", "data-k": c.k, title: c.tip || "Sort and filter", "aria-haspopup": "dialog", "aria-expanded": "false" }))))), h("tbody", { id: "x-b" })),
        h("div", { class: "menu", id: "x-menu", role: "dialog", "aria-label": "Sort and filter", tabindex: "-1", hidden: true })),
      h("p", { class: "none", id: "x-none", hidden: true }),
    ];
  },
  draw: (p, d) => {
    const q = p.q, all = D.agents, job = jobIs(q), C = colsOf(q), L = job ? d.agents : all, T = typedIn(q.get("q") || ""), M = new Map(matching(T, job).map(([a, f]) => [a.name, f])), found = L.filter((a) => M.has(a.name));
    const [col, down] = orderIn(q);
    const V = found.filter((a) => passes(a, q)).sort((a, b) => compare(col.by(a), col.by(b)) * (down ? -1 : 1) || compare(a.name, b.name));
    const jobs = [...new Set(["", ...(job ? [job] : []), ...all.flatMap((a) => a.jobs || [])])].sort(), choice = $("x-job");
    if (jobs.join() !== [...choice.options].map((o) => o.value).join()) {
      put(choice, jobs.map((j) => h("option", { value: j }, j || "Any change")));
      choice.value = job;
    }
    const off = all.filter((a) => offline(a) && a.status !== "down"), run = all.filter((a) => a.status === "running"), bad = all.filter(needs);
    const only = (k, v) => listHref(new Map([[k, v], ["sort", job ? "" : q.get("sort")]])), states = (list) => only("status", [...new Set(list.map((a) => C[2].value(a)[0]))].join(","));
    put($("x-sum"), h("span", {}, plural(all.length, "agent")),
      off.length ? h("a", { href: states(off) }, S("bad", off.length + " offline")) : h("span", {}, "none offline"),
      run.length ? h("a", { href: states(run) }, S("run", run.length + " running")) : h("span", {}, "none running"),
      bad.length ? h("a", { href: only("f", "needs") }, h("span", { class: "s bad" }, `${bad.length} ${bad.length === 1 ? "needs" : "need"} attention`)) : null);
    if (job) put($("x-of"), h("b", {}, job), ` is on ${L.length === all.length && L.length > 1 ? "all" : L.length + " of"} ${plural(all.length, "agent")}.`, fewH("x-no", d.without, (n) => (n === 1 ? " does not have it." : " do not have it.")), fewH("x-un", d.unknown, (n) => ` may have it: the server does not know ${n === 1 ? "its config" : "their configs"}.`));
    for (const c of C) {
      const e = $("th-" + c.k), n = c.value ? ticked(q, c.k).length : 0, on = c === col;
      if (on) e.setAttribute("aria-sort", down ? "descending" : "ascending");
      else e.removeAttribute("aria-sort");
      e.classList.toggle("on", n > 0);
      put(e.firstChild, c.title + (on ? (down ? " ↓" : " ↑") : ""), n ? [" ", h("i", {}, n)] : null, ic("cv"));
    }
    const label = (c, k) => { const a = L.find((x) => c.value(x)[0] === k); return a ? c.value(a)[1] : saidOf(c, k); };
    const chip = (k, title, list) => h("span", { class: "chip" }, title, list.map(([v, t]) => h("button", { type: "button", "data-act": "unchip", "data-k": k, "data-v": v, "aria-label": "Remove the filter " + title + " " + t }, t, h("i", { "aria-hidden": "true" }, "×"))));
    const chips = [q.get("f") === "needs" ? chip("f", "", [["needs", "Needs attention"]]) : null, ...C.filter((c) => c.value).map((c) => { const t = ticked(q, c.k); return t.length ? chip(c.k, c.title + ":", t.map((k) => [k, label(c, k)])) : null; })].filter(Boolean);
    const less = chips.length || T.length;
    put($("x-chips"), less ? [h("span", { class: "mu" }, `${V.length} of ${L.length}`), h("button", { class: "btn sm", type: "button", "data-act": "unfilter" }, "Show all"), chips] : null);
    put($("x-b"), V.map((a) => row(agentHref(a.name), h("td", {}, agentA(a.name), foundH(M.get(a.name))), h("td", { "data-l": "Group" }, a.group ? groupA(a.group) : h("small", {}, "single")), h("td", { "data-l": "Status" }, statusH(a, true), job ? otherH(a) : null), h("td", { "data-l": job ? "Last run" : "Change" }, lastH(a, job)), job ? h("td", { "data-l": "Success" }, successH(a, job)) : null, h("td", { "data-l": "Next" }, nextH(a, job)))));
    $("x-none").hidden = V.length > 0;
    put($("x-none"), L.length ? ((none) => (M.size ? none : noneH(T, none, job)))(`No agent ${job && `with the job ${job} `}matches.`) : all.length ? `No agent ${d.unknown?.length ? "is known to have" : "has"} the job ${job}.` : "The server's list of machines has no agent.");
    menuDraw(L, found, q);
  },
};

function menuDraw(L, found, q) {
  const m = $("x-menu"), C = colsOf(q), c = C.find((x) => x.k === LIST.menu), job = jobIs(q);
  for (const x of C) $("th-" + x.k).firstChild.setAttribute("aria-expanded", x === c);
  if (!c) {
    m.hidden = true;
    LIST.kept = null;
    m.parentElement.style.minHeight = "";
    return;
  }
  const T = c.value ? ticked(q, c.k) : [], V = new Map(), opens = !LIST.kept;
  for (const k of T) V.set(k, { text: saidOf(c, k), order: 9e15, n: 0 });
  for (const a of c.value ? L : []) {
    const [k, text, order, colour] = c.value(a), n = V.get(k)?.n || 0;
    V.set(k, { text, order, colour, n: n + (found.includes(a) && passes(a, q, c.k) ? 1 : 0) });
  }
  // Failed and Blocked come together, so that whoever filters by one sees the other, also before an agent has it.
  const bad = ["failed", "blocked"];
  for (const { last } of c.k === "ended" ? L : []) if (bad.includes(last?.result)) for (const r of bad) { const text = endedIn(last, job, res(r)[1]), k = slug(text); V.set(k, { n: 0, ...V.get(k), text, order: 0, colour: "bad", both: true }); }
  const kept = LIST.kept || [], place = (k) => (kept.includes(k) ? kept.indexOf(k) : 1e9);
  const list = [...V].filter(([k, v]) => v.n || v.both || T.includes(k) || kept.includes(k)).sort(([k, v], [l, w]) => place(k) - place(l) || compare(v.order, w.order) || compare(v.text, w.text));
  LIST.kept = list.map(([k]) => k);
  // The boxes stay as they are while the menu is open: only their numbers and ticks change.
  if (opens || m.querySelectorAll("input").length !== list.length) {
    m.replaceChildren(...flat([
      c.value ? h("div", { class: "mv", role: "group", "aria-label": "Show only" }, list.map(([k, v]) => h("label", {}, h("input", { type: "checkbox", value: k }), v.colour && SHAPES[v.colour] ? S(v.colour, v.text) : h("span", {}, v.text), h("i", {})))) : null,
      c.k === "ended" && !job ? h("p", { class: "mu" }, "A job that failed or blocked its agent stays here until it ends well.") : null,
      c.value ? h("button", { type: "button", "data-act": "untick" }, "Untick all") : null,
      h("div", { class: "ms", role: "group", "aria-label": "Sort by " + c.title }, c.sort.map((t, i) => h("button", { type: "button", "data-act": "sort", "data-down": i }, `${i ? "↓" : "↑"} ${t}`))),
    ]));
  }
  [...m.querySelectorAll("input")].forEach((x, i) => {
    x.checked = T.includes(x.value);
    x.parentElement.lastChild.textContent = list[i][1].n;
  });
  const untick = m.querySelector('[data-act="untick"]');
  if (untick) untick.disabled = !T.length;
  const [col, down] = orderIn(q);
  for (const b of m.querySelectorAll('[data-act="sort"]')) b.setAttribute("aria-pressed", col === c && down === (b.dataset.down === "1"));
  m.hidden = false;
  if (!opens) return;
  m.parentElement.style.minHeight = m.parentElement.offsetHeight + "px";
  const b = $("th-" + c.k).firstChild.getBoundingClientRect(), w = m.parentElement.getBoundingClientRect();
  m.style.left = Math.max(0, Math.min(b.left - w.left - 8, w.width - m.offsetWidth)) + "px";
  m.style.top = b.bottom - w.top + 6 + "px";
}
function menuClose(focus) {
  if (!LIST.menu) return;
  const k = LIST.menu;
  LIST.menu = null;
  redraw();
  if (focus) $("th-" + k)?.firstChild.focus();
}
// refilter puts a list's choices in the address, without a new page: so they are there when one comes back to it, or opens it elsewhere.
function refilter(change, again) { // again: the server has to be asked for something else
  const q = new Map(cur.q);
  change(q);
  history.replaceState(history.state, "", listHref(q, location.hash.replace(/^#\/?/, "").split("?")[0] || "agents"));
  Object.assign(cur, { hash: location.hash, q: parse().q });
  if (again) cur.why = "";
  redraw();
  if (again) look(cur);
}

// ---------- one agent ----------

// Since when a pause is, until when, by whom and why.
const pausedT = (p) => ` since ${at(p.at)}${p.until ? `, until ${at(p.until)}${yours()}` : ""}, by ${p.by}: ${p.reason}`;

const pausedJobs = (a) => Object.keys(a.paused_jobs || {}).sort(); // those that somebody paused on their own
const pausedAlone = (a, j) => (Object.hasOwn(a.paused_jobs || {}, j) ? a.paused_jobs[j] : undefined); // a job can have the name constructor
// pauseOf is the pause that has the schedules skip job j on the agent: the agent's or the job's, whichever is longer.
const pauseOf = (a, j) => { const p = a.paused, q = pausedAlone(a, j); return q && (!p || (p.until && !(q.until <= p.until))) ? q : p; };

// What the members of a group have that differs: their configs, or each other's keys.
const configsDiffer = (g) => (g.differ || []).some((m) => m.group !== g.name || [[m.members, g.members], [m.peer_check, g.differ[0].peer_check], [m.shared_check, g.differ[0].shared_check]].some(([x, y]) => String(x) !== String(y)));
const differsT = (group) => { const g = D.groups.find((x) => x.name === group); return g?.keys_differ && !configsDiffer(g) ? `different keys for ${and(g.keys_differ.map(host))}` : "different configs"; };

// notesOf is what an agent says of itself that a person should see: what blocked it, the reboot it needs; for one that is not connected, as it said last. job leaves out what does not matter to that job.
// c is its config, if the page has it, said the last lines that the check printed which blocked it, and job the one that the page is about, if it is one.
function notesOf(a, c, said = [], job = "") {
  const out = [], run = (r) => h("a", { href: runHref(a.name, r) }, h("u", {}, runT(r)));
  const roots = a.lease?.held && byHand(jobOf(a.lease.run)) && a.lease.checks !== "running" && a.running?.run !== a.lease.run; // while it still checks the others, it may not keep it
  if (a.quarantined) out.push(note("bad", h("b", {}, "The Upkeep server refuses it"), ` since ${at(a.quarantined.at)}, until an admin ends that. ${a.quarantined.by} quarantined it: ${a.quarantined.reason}`));
  if (a.paused) out.push(note("", h("b", {}, "Schedules skip it"), pausedT(a.paused)));
  for (const j of pausedJobs(a)) if (!job || j === job) out.push(note("", h("b", {}, "Schedules skip ", h("a", { href: jobHref(a.name, j) }, h("u", {}, j)), " on it"), pausedT(a.paused_jobs[j])));
  if (a.status === "lost") out.push(note("bad", h("b", {}, a.never_connected ? "It has never connected" : "No connection", a.lost_since ? [" for ", forH(a.lost_since)] : null, "."), a.no_key ? null : [" Check its network, and the agent there: ", h("code", {}, "systemctl status upkeep-connect")],
    a.never_connected ? null : [h("br"), "What it was running carries on, and its output arrives when it is back."]));
  if (a.no_key) out.push(note("bad", h("b", {}, "The server's list of machines has no key for it"), ", so it cannot connect.", a.refused ? [" Somebody with its name was last refused ", agoH(a.refused.at), `, from ${a.refused.from}.`] : null, guideA("keys", "When a key has to change")));
  else if (a.key?.out && !a.quarantined) out.push(note("bad", h("b", {}, "The server refuses its key"), ", which a quarantine", a.key.of ? [" of ", agentA(a.key.of)] : null, " put out ", agoH(a.key.out), ". ",
    a.key.newer ? [oldAgainH(a.key), " "] : [a.key.of ? ["Put in the line that ", h("code", {}, "sudo upkeep-agent key"), " prints on that machine. If that has the same key, it needs another one. Once the agent there is stopped: ", toRunH("sudo upkeep-agent key --new")] : ["If the machine is gone for good, take its line out. Else it needs another key. Once the agent there is stopped: ", toRunH("sudo upkeep-agent key --new")]], a.key.of ? guideA("one-key-twice", "If two machines had the same key in the list") : guideA("machine-broken-into", "Somebody has broken into a machine")));
  else if (a.refused) out.push(note(a.connected ? "warn" : "bad", h("b", {}, "The server refused ", a.connected ? "" : "it, or ", "somebody with its name"), " ", agoH(a.refused.at), `, from ${a.refused.from}: ${a.refused.why}.`, guideA("keys", "When a key has to change")));
  if (a.status === "down") out.push(note("", h("b", {}, "It went down for its reboot ", forH(a.down_since), " ago."), a.group && holds(a) ? " It keeps the lease, so no other member goes down." : null, h("br"), "Once it is back, its run goes on by itself."));
  if (a.said_at && (a.blocked || a.reboot || roots)) out.push(h("p", { class: "mu mt" }, "As it said ", agoH(a.said_at), ", before its connection ended:"));
  for (const b of a.blocked || []) out.push(note("bad", h("b", {}, "Blocked", b.since ? " since " + at(b.since) : "", " by "), b.then ? runT(b.run) : run(b.run), ": ", withRun(b.why), " ",
    b.then ? null : h("a", { href: runHref(a.name, b.run) + (b.step ? "?step=" + enc(b.step) : "") }, h("u", {}, "See the output")), b === a.blocked[0] && said.length ? h("pre", { class: "y" }, said.join("\n")) : h("br"), resumeH(a, b),
    b.then ? guideA("unknown-lease", "No job in the config can have had the lease") : guideA("recover", "When an agent is blocked")));
  if (a.more_blocked) out.push(note("bad", plural(a.more_blocked, "more run") + " blocked it"));
  if (a.outside) out.push(note("bad", h("b", {}, "It says that it is in group ", groupA(a.differs_in), ", and none of that group's members names it."), " It gets no lease there, and the group's schedules leave it out.", guideA("lease-rules", "How the lease works")));
  else if (a.differs_in) out.push(note("bad", h("b", {}, "The members of group ", groupA(a.differs_in), ` have ${differsT(a.differs_in)}.`), " None of them can take the lease until they are the same.", guideA("lease-rules", "How the lease works")));
  // A step that reboots needs the lease, which nobody gets who is blocked or whose group's configs differ.
  const does = a.blocked || a.differs_in ? [] : (c?.config?.jobs || []).filter((j) => j.reboot), past = (a.running?.steps || []).slice(0, -1).map((s) => s.name), when = a.reboot?.window ? `, between ${between(a.reboot.window)} by the machine's clock` : "";
  if (a.reboot) out.push(note("", h("b", {}, "Reboot pending", a.reboot.since ? " since " + at(a.reboot.since) : "", "."), " Step " + a.reboot.step + " of ", run(a.reboot.run), " asked for it.", does.some((j) => j.name === a.running?.job && j.steps?.some((s) => s.reboot && !past.includes(s.name))) ? [" ", run(a.running.run), `, which runs now, can do it${when}.`]
    : does.length ? ` The next run of ${and(does.map((j) => j.name), "or")} can do it${when}.` : when ? ` It may reboot only${when.slice(1)}.` : "", guideA("reboots", "Reboots")));
  if (roots) out.push(note("", h("b", {}, "Root has the lease", a.lease.since ? " since " + at(a.lease.since) : ""), ", to work on the machine by hand: ", run(a.lease.run), `. No ${a.blocked ? "other " : ""}job that needs the lease starts here${a.group && !a.outside ? ", and none gets it on another member," : ""} until ${a.blocked ? "the block has ended and " : ""}somebody runs on this machine: `, h("code", {}, "sudo upkeep-agent lease release"),
    a.lease.checks ? [". This machine has no record that the checks of the other members passed, so nobody knows whether they are well. Before you take this one down, run that, and then: ", h("code", {}, "sudo upkeep-agent lease take")] : a.last?.result === "failed" && byHand(jobOf(a.last.run)) ? [". A run by hand failed: ", run(a.last.run)] : null, guideA("by-hand", "Working on a machine by hand")));
  if (a.lease && !a.lease.held && !a.said_at) {
    const waits = a.lease.waits ? ": " + a.lease.waits : "";
    out.push(byHand(jobOf(a.lease.run)) && a.running?.run !== a.lease.run
      ? note("", h("b", {}, "It asks again for root's lease by hand,"), " as the machine has booted, its group has changed or it has lost its files since: ", run(a.lease.run), waits, `. Do not take the machine down before it has the lease. Or${a.blocked ? ", once the block has ended," : ""} give it up on this machine: `, h("code", {}, "sudo upkeep-agent lease release"), guideA("by-hand", "Working on a machine by hand"))
      : note("", "It asks for the group's lease for ", run(a.lease.run), waits));
  }
  if (a.state_unknown) out.push(note("warn", h("b", {}, "Its own state is unknown:"), " " + a.state_unknown));
  if (a.runs_unknown) out.push(note("warn", h("b", {}, "Its runs are unknown:"), " " + a.runs_unknown + "."));
  return out;
}

// The runs in which root takes the lease to work on the machine, and gives it back, are of a job that no config has.
const byHand = (job) => job === "lease" && "work by hand: root asked for the lease, or for its end";
// What such a run came to, by how its agent ends it (handVerdict in internal/jobs/hand.go), for Activity and for the lease's log.
const LEASE_OVER = /^the lease is over/, HAND = [[/^the machine has the lease/, "took the lease, to work on the machine by hand"], [LEASE_OVER, "gave the lease back"], [/^the machine does not have the lease/, "did not get the lease", "did not get it"], [/The machine keeps the lease$/, "did not give the lease back", "did not give it back"]];
const handEnd = (text) => HAND.find(([says]) => says.test(text || "")) || [];

// A job's steps on one line. The step at which its last run failed is red.
const stepName = (s) => s.name + (s.reboot === "if_requested" ? " if needed" : "");
const stepsLine = (job, last) => {
  const bad = last && failedAt(last);
  return job?.steps?.length ? h("span", { class: "sl" }, job.steps.flatMap((s, i) => [i ? [" ", h("i", {}, "→"), " "] : null, h("span", { class: s.name === bad ? "bad" : null }, stepName(s))])) : null;
};
// Who asked for a run, as the agent has it: root on the machine, or through the server a schedule or a person.
const forSchedule = (by) => /^the Upkeep server, for schedule /.test(by || "");
const askedFor = (by) => /^the Upkeep server, for (?:schedule (\S+?)(?:, (run now|asked for) by (.+))?|(.+))$/.exec(by || "") || [];
function byH(by, turn) { // turn: the schedule's run of which it was a turn. Another schedule may have asked for the same run, and got no answer
  const [, schedule, how, who, name] = askedFor(by);
  return !by ? null : schedule ? [turn?.schedule === schedule ? ["by ", h("a", { href: srunHref(schedule, turn.n) }, h("u", {}, srunT(schedule, turn.n)))] : ["by schedule ", schedA(schedule)], who ? `, ${how} by ${who}` : null] : ["by ", name || by];
}
const byWhom = (by) => { const [, schedule, , who, name] = askedFor(by); return who || (schedule ? "schedule " + schedule : name || by); };
// Why a run ended as it did, without the word and the time that the page has beside it.
const whyOf = (text) => cap((text || "").replace(/^([a-z ]+ after [^:]*|failed|deferred|aborted): /, ""));
// What the agent says to do after it goes along only while the run blocks it: another one may have gone on with it since.
const blockOf = (agent, run) => (agentOf(agent)?.blocked || []).find((b) => b.run === run);
const stoppedOf = (text) => whyOf(text).replace(/ Look at the machine, .*$/s, "");
const stoppedH = (agent, run, text) => withRun(blockOf(agent, run) ? whyOf(text) : stoppedOf(text));
const squareH = (r) => {
  const c = res(r.result)[0], step = failedAt(r), said = `${runT(r.run)}: ${saysOf(r.result)}${step ? " at " + step : ""}`;
  return h("a", { class: c, href: runHref(r.agent, r.run), title: `${said}, ${at(r.started)}` }, ic(c), h("span", { class: "sr" }, said));
};

const agentTabs = (a, on) => tabsH([["jobs", "Jobs", agentHref(a)], ["activity", "Activity", agentHref(a) + "?tab=activity"], ["connection", "Connection", agentHref(a) + "?tab=connection"], ["config", "Config", agentHref(a) + "?tab=config"]], on);
// The last lines that the command printed at which a run blocked its agent: the run's last one, if it is of that step. None if that
// one printed nothing, as those before it had their tries after them, or if no command brought the block.
const SAID = new Map();
async function saidIn(agent, run, step) {
  if (!step) return []; // an older agent does not say it
  const key = `${agent}/${run}/${step}`;
  if (!SAID.has(key)) {
    const L = await api(`/agents/${enc(agent)}/runs/${enc(run)}/messages?last=40`, left.signal, (r) => r.text()).then((t) => t.split("\n").filter(Boolean).map((l) => JSON.parse(l)), (e) => { if (e instanceof SignedOut || e.name === "AbortError") throw e; return null; });
    if (!L) return []; // the note says why without them
    const end = L.findLastIndex((m) => m.command || commandH(m)), n = L[end]?.command, of = L.slice(Math.max(end, 0)).find((m) => m.step)?.step;
    const said = n && of === step ? L.slice(0, end + 1).filter((m) => m.command === n).slice(-5).map((m) => m.text) : [];
    if (!L.some((m) => m.result)) return said; // the rest may still come
    SAID.set(key, said);
  }
  return SAID.get(key);
}
const saidOfBlock = (a) => (a?.blocked ? saidIn(a.name, a.blocked[0].run, a.blocked[0].step) : []);
const known = (a) => { if (!agentOf(a)) throw new Error(`There is no agent ${a} in the Upkeep server's list.`); };
PAGES.agent = {
  nav: "agents",
  title: (p) => host(p.agent),
  tab: (p) => (["activity", "connection", "config"].includes(p.q.get("tab")) ? p.q.get("tab") : "jobs"),
  load: async (p) => {
    known(p.agent);
    const t = PAGES.agent.tab(p);
    const [c, said, runs, feed, facts] = await Promise.all([config(p.agent), saidOfBlock(agentOf(p.agent)), t === "jobs" ? runsOf(p.agent, "?each=11") : null, t === "activity" ? FEED.load(p) : t === "connection" ? api(`/activity?kind=connection&agent=${enc(p.agent)}`) : null, t === "jobs" ? api(`/agents/${enc(p.agent)}/facts`) : null]);
    return { c, said, runs, feed, facts: facts?.facts };
  },
  frame: (p) => [
    crumbs(h("a", { href: "#/agents" }, "Agents")),
    h("header", { class: "hd" }, h("div", {}, h("h1", {}, host(p.agent), h("span", { class: "dom" }, p.agent.slice(host(p.agent).length))), h("div", { class: "sub", id: "x-st" })), h("div", { class: "acts", id: "x-acts" })),
    h("div", { id: "x-ban" }),
    agentTabs(p.agent, PAGES.agent.tab(p)),
    h("div", { id: "x-in" }),
  ],
  draw: (p, { c, said, runs, feed, facts }) => {
    const a = agentOf(p.agent), t = PAGES.agent.tab(p), turns = once((a.next || []).filter((n) => n.waits), (n) => n.schedule);
    put($("x-st"), h("span", {}, statusH(a, true)), h("span", {}, a.group ? [h("small", {}, "in group "), groupA(a.group)] : h("small", {}, "single")),
      turns.map((n) => h("span", {}, h("small", {}, "waiting in "), h("a", { href: srunHref(n.schedule, n.waits) }, srunT(n.schedule, n.waits)))));
    put($("x-ban"), notesOf(a, c, said));
    put($("x-acts"), a.paused ? btn("Resume all jobs", "resume", { a: a.name }, barred()) : btn("Pause all jobs", "pause", { a: a.name }, barred()),
      ME.role === "admin" ? (a.quarantined ? btn("End quarantine", "unquarantine", { a: a.name }, barred("admin")) : btn("Quarantine", "quarantine", { a: a.name }, barred("admin"), "red")) : null);
    if (t === "activity") {
      if (!$("x-feed")) $("x-in").replaceChildren(h("div", { class: "ch by" }, FEED.choices(p.q, true)), ...FEED.frame());
      return FEED.draw(p, feed);
    }
    if (t === "connection") return put($("x-in"), connectionH(a, feed.entries));
    if (t === "config") return put($("x-in"), configH(a, c));
    const names = c.config ? c.config.jobs.map((j) => j.name) : [];
    for (const j of [...new Set([...runs.map((r) => r.job).filter((j) => !byHand(j)), ...pausedJobs(a)])].sort()) if (!names.includes(j)) names.push(j);
    if (!names.length) return put($("x-in"), h("p", { class: "none" }, c.why || "It has no jobs."));
    if (!$("x-jb")) put($("x-in"), h("table", { class: "stack jbs" }, th("Job and steps", "Last run", "Reported", "Earlier runs", "Next", ""), h("tbody", { id: "x-jb" })));
    put($("x-jb"), names.map((j) => {
      const L = runs.filter((r) => r.job === j).slice(0, 11), r = L[0], s = r && !r.result && stepNow(r), job = jobIn(c, j);
      return row(jobHref(a.name, j),
        h("td", {}, h("a", { class: "jn", href: jobHref(a.name, j) }, j), job ? stepsLine(job, r) : h("span", { class: "sl" }, c.config ? "not in its config any more" : "")),
        h("td", { "data-l": "Last run" }, r ? [h("a", { href: runHref(a.name, r.run) }, endH(r)), h("br"), h("small", {}, s ? [s.name, " ", forH(s.from)] : r.ended ? agoH(r.ended) : "")] : h("small", {}, "never")),
        h("td", { class: "rp", "data-l": "Reported" }, reportedH(a.name, j, facts, r)),
        h("td", { "data-l": "Earlier" }, L.length > 1 ? [h("span", { class: "ps" }, L.slice(1).map(squareH)), h("br"), h("small", {}, h("u", {}, h("a", { href: jobHref(a.name, j) }, "All runs")))] : h("small", {}, "none")),
        h("td", { class: "nw", "data-l": "Next" }, nextsH(a, j)),
        h("td", { class: "ar" }, runBtn(a, c, j, "Run…", "sm")));
    }));
  },
};

const noFacts = (none) => [none + ". A script reports them, as key=value lines in the file that ", h("code", {}, "$UPKEEP_FACTS"), " names."];
// What a job last reported on an agent: its summary, and the way to its facts. Each job has its own, so one never hides
// another's.
function reportedH(a, j, facts, last) {
  const F = facts.filter((f) => f.job === j), is = newestOf(F), from = is?.run;
  if (!from) return h("small", {}, "no facts");
  const R = F.filter((f) => f.run === from), n = R.filter((f) => f.key !== "summary").length, sum = R.find((f) => f.key === "summary")?.value;
  return [sum || null, sum && n ? h("br") : null, n ? h("a", { href: factsHref(a, j, "run", numberOf(from)) }, h("small", {}, h("u", {}, plural(n, "fact")))) : null,
    from !== last?.run ? [" ", h("small", {}, h("a", { href: runHref(a, from) }, h("u", {}, "from #" + numberOf(from))), ", ", agoH(is.at))] : null];
}
const newestOf = (F) => F.reduce((x, f) => (!x || f.at > x.at ? f : x), null);

const factsOf = async (a, run) => (await api(`/agents/${enc(a)}/runs/${enc(run)}/facts`)).facts;
const latestOf = async (a) => (await api(`/agents/${enc(a)}/facts`)).facts;
// A run's facts, and what the job's other runs have to do with them: that a later one reported newer facts, or what an earlier one
// reported and this one, the latest with any, did not. It goes by when they were reported, as the server has it: a machine that was built
// anew counts from 1 again, and the clock of one may have been ahead when the run began.
function factsIn(a, j, r, facts, latest, over) {
  const F = latest.filter((f) => f.job === j && f.run !== r?.run), is = newestOf(F), own = r && newestOf(latest.filter((f) => f.job === j && f.run === r.run));
  const newer = !!(r && is && (own ? is.at > own.at : facts.length || is.at > r.started)); // with none of its own left, all have newer values
  const rest = newer || !r?.result ? [] : F.filter((f) => f.key !== "summary" && !facts.some((x) => x.key === f.key));
  return [newer ? h("p", { class: "mu" }, h("a", { href: factsHref(a, j, "run", numberOf(is.run)) }, h("u", {}, runT(is.run))), " reported newer facts, ", agoH(is.at), ".") : null, factsH(a, j, r, facts, over),
    rest.length ? [h("h2", {}, "Not reported by this run"), h("table", { class: "stack" }, th("Fact", "Last value", "Reported by"), h("tbody", {}, rest.map((f) => h("tr", {}, h("td", {}, factKeyH(a, j, f.key)), h("td", { "data-l": "Last value" }, f.value), h("td", { "data-l": "By" }, h("a", { href: factsHref(a, j, "run", numberOf(f.run)) }, h("u", {}, runT(f.run))), ", ", agoH(f.at))))))] : null];
}
const factKeyH = (a, j, key) => h("a", { href: factsHref(a, j, "key", key), title: "Its value in each run" }, h("u", {}, h("code", {}, key)));
// The steps that reported a fact in any of these runs, in the order in which the runs have them. At most so many, the last ones of the
// latest runs, and how many more there are: an agent can say any names.
const COLUMNS = 12;
function reportersOf(runs) {
  const names = new Set(runs.flatMap((r) => r.values.map((v) => v.step).toReversed())), few = new Set([...names].slice(0, COLUMNS)), all = [];
  for (const r of runs) {
    let at = all.length;
    for (const { step } of r.values.toReversed()) if (!few.has(step)) continue; else if (all.includes(step)) at = all.indexOf(step); else all.splice(at, 0, step);
  }
  return [all, names.size - all.length];
}
// One fact over a job's runs, with a column for each step that reported it.
function valuesH(a, job, key, L) {
  if (!L.all.length) return h("p", { class: "none" }, `No run of ${job} has reported ${key}.`);
  const [steps, more] = reportersOf(L.all);
  return [h("p", { class: "mu" }, "Runs that did not report it are not listed.", more ? ` ${plural(more, "more step")} reported it, and ${more === 1 ? "has" : "have"} no column: each run has them all.` : ""), h("div", { class: "tw" }, h("table", { class: "stack vals" }, th("Run", "When", ...steps), h("tbody", {}, L.all.map((r) => h("tr", {},
    h("td", {}, h("a", { href: runHref(a, r.run) + "?view=facts" }, runT(r.run))), h("td", { "data-l": "When", title: full(r.started) }, at(r.started)),
    steps.map((step) => h("td", { "data-l": step }, r.values.find((v) => v.step === step)?.value ?? h("small", {}, "not reported")))))))), restH(L)];
}
// A run's facts under the steps that reported them. They come in the order of the run.
function factsH(a, j, r, facts, over) {
  const F = facts.filter((f) => f.key !== "summary");
  if (!F.length) return h("p", { class: "none" }, over ? noFacts("None") : "Nothing reported yet.");
  return h("table", { class: "bystep", "aria-label": "Facts by step" }, [...new Set(F.map((f) => f.step))].map((step) => h("tbody", {},
    h("tr", {}, h("th", { colspan: 2, scope: "rowgroup" }, r ? h("a", { href: stepHref(runHref(a, r.run), { name: step }), title: "Its output" }, step) : step)),
    F.filter((f) => f.step === step).map((f) => h("tr", {}, h("td", {}, factKeyH(a, j, f.key)), h("td", {}, f.value))))));
}

// oldAgainH says of an old key what is wrong if the list had a newer one: not the machine, but the list.
const oldAgainH = (k) => ["An old list has been put back: until ", at(k.newer.until), " it had ", keyH({ hash: k.newer.key }), ". Put that line back, which ", h("code", {}, "sudo upkeep-agent key"), " prints on that machine, and see what wrote the old one."];
const keyH = (k) => h("code", { title: k.hash }, k.hash.slice(0, 16) + "…"); // as the server's log and upkeepctl have it
function connectionH(a, feed) {
  const v = [["Connection", a.connected ? S("ok", "Connected", a.connected_since ? ["for ", forH(a.connected_since)] : null) : S("bad", cap(a.status), a.lost_since || a.down_since ? ["for ", forH(a.lost_since || a.down_since)] : null)],
    ["Agent", a.version ? "version " + a.version : "unknown"], ["Key", a.key ? [keyH(a.key), " ", h("small", {}, `in the server's list of machines since ${at(a.key.since)}`)] : "none in the server's list of machines"]];
  return [h("dl", {}, v.flatMap(([k, x]) => [h("dt", {}, k), h("dd", {}, x)])), h("h2", {}, "Events"),
    feed.length ? h("ul", { class: "feed" }, feed.slice(0, 8).map((e) => h("li", {}, h("small", { title: full(e.at) }, at(e.at)), h("span", {}, cap(e.text))))) : h("p", { class: "none" }, "None yet."),
    feed.length > 8 ? h("p", { class: "rest" }, h("a", { class: "btn sm", href: agentHref(a.name) + "?tab=activity&kind=connection" }, "All of them"), h("small", {}, "Back to " + at(feed[7].at))) : null];
}

function configH(a, { config: c, why }) {
  if (!c) return h("p", { class: "none" }, why);
  const who = (j) => (j.remote ? ["the server", j.remote_window ? ", in " + j.remote_window.replace("-", "–") : "", j.remote_min_interval ? ", not sooner than " + short(j.remote_min_interval) + " after its last run" : ""] : "only root on the machine");
  if (c.file) return [h("p", { class: "mu mt" }, h("code", {}, "/etc/upkeep/agent.yaml"), " on the machine. The Upkeep server cannot change it."), h("pre", { class: "y" }, c.file)];
  return [h("p", { class: "mu mt" }, "What the agent says of ", h("code", {}, "/etc/upkeep/agent.yaml"), " on the machine, which has the rest. The Upkeep server cannot change it."),
    h("table", {}, th("Job", "Steps", "Who may start it"), h("tbody", {}, c.jobs.map((j) => h("tr", {}, h("td", {}, h("b", {}, j.name)),
      h("td", {}, j.steps?.length ? j.steps.map((s, i) => [i ? ", " : "", stepName(s), s.lease && c.group ? [" ", h("span", { title: "with the lease" }, ic("key"))] : null]) : h("small", {}, "unknown: the agent is older than the server")), h("td", {}, who(j)))))),
    h("dl", {}, h("dt", {}, "Group"), h("dd", {}, c.group ? [groupA(c.group), ": ", c.members.map((m, i) => [i ? ", " : "", agentA(m)])] : "none, it is a single"),
      h("dt", {}, "Back from a reboot within"), h("dd", {}, short(c.boot_timeout)), h("dt", {}, "Time zone"), h("dd", {}, c.time_zone || "unknown"))];
}
const short = (d) => d.replace(/(\D)0s$/, "$1").replace(/(\D)0m$/, "$1"); // 16h0m0s is 16h

// ---------- one job on an agent: its runs ----------
PAGES.job = {
  nav: "agents",
  title: (p) => `${p.job} · ${host(p.agent)}`,
  load: async (p) => {
    known(p.agent);
    const of = PAGES.job.facts(p), [c, said, L] = await Promise.all([config(p.agent), saidOfBlock(agentOf(p.agent)), listOf(p, "runs", `/agents/${enc(p.agent)}/runs`, of ? ["job=" + enc(p.job)] : PAGES.job.asks(p))]);
    if (!L.all.length && !jobIn(c, p.job) && (L.path === asked(L.base, ["job=" + enc(p.job)]) || !(await runsOf(p.agent, "?job=" + enc(p.job))).length)) throw new Error(`${p.agent} has no job ${p.job}, and no runs of it.`);
    if (!of) return { c, said, L };
    const key = PAGES.job.key(p);
    if (key) { const [V, latest] = await Promise.all([listOf(p, "values", `/agents/${enc(p.agent)}/jobs/${enc(p.job)}/facts/${enc(key)}`, []), latestOf(p.agent)]); return { c, said, L, V, latest }; }
    // The facts of one run: the one in the address, or the latest that came to a step.
    const last = L.all.find((r) => r.steps?.length), n = p.q.get("run"), is = (n && (await runOf(p.agent, `${p.job}-${n}`))) || (last && (await runOf(p.agent, last.run)));
    const [facts, latest] = is ? await Promise.all([factsOf(p.agent, is.run.run), latestOf(p.agent)]) : [];
    return { c, said, L, is, facts, latest };
  },
  facts: (p) => p.q.get("view") === "facts" && !byHand(p.job),
  key: (p) => p.q.get("key"),
  asks: (p) => ["job=" + enc(p.job), ...askedOf(p.q)],
  frame: (p) => [crumbs(h("a", { href: "#/agents" }, "Agents"), h("a", { href: agentHref(p.agent) }, p.agent)),
    h("header", { class: "hd" }, h("div", {}, h("h1", {}, p.job), h("div", { class: "sub", id: "x-st" })), h("div", { class: "acts", id: "x-acts" })), h("div", { id: "x-ban" }), h("div", { id: "x-fl" }),
    byHand(p.job) ? null : tabsH([["runs", "Runs", jobHref(p.agent, p.job)], ["facts", "Facts", jobHref(p.agent, p.job) + "?view=facts"]], PAGES.job.facts(p) ? "facts" : "runs"),
    PAGES.job.facts(p) ? [h("div", { class: "fsel", id: "x-fs" }), h("div", { class: "fct", id: "x-ft" })] : [h("div", { class: "ch by" }, choicesH(p.q, "Person, schedule, step or text", "Filter its runs by person, schedule, step or text")), h("div", { id: "x-say" }), h("p", { class: "mu how", id: "x-how", hidden: true }, "Each bar shows how that run's time was divided. The total is on its right."), h("div", { id: "x-rl" }), h("div", { id: "x-rest" })]],
  draw: (p, { c, said, L, is, facts, V, latest }) => {
    const a = agentOf(p.agent), job = jobIn(c, p.job), W = width() - 46 - 128 - 72 - 176 - 76;
    put($("x-st"), h("span", {}, "on ", agentA(a.name)), h("span", {}, statusH(a, true)), byHand(p.job) ? null : h("span", {}, h("small", {}, "next "), nextH(a, p.job)));
    put($("x-ban"), notesOf(a, c, said, p.job));
    put($("x-acts"), byHand(p.job) ? null : [runBtn(a, c, p.job, `Run ${p.job}…`), pausedAlone(a, p.job) ? btn("End pause…", "resume", { a: a.name, j: p.job }, barred()) : btn(`Pause ${p.job}…`, "pause", { a: a.name, j: p.job }, barred())]);
    const steps = job?.steps || [], key = c.config?.group && steps.some((s) => s.lease);
    put($("x-fl"), steps.length ? h("ol", { class: "flow", "aria-label": "Its steps" }, h("li", { class: "h" }, "Steps"), steps.map((s) => h("li", { class: key && s.lease ? "k" : null }, h("span", {}, s.name, s.reboot === "if_requested" ? h("em", {}, " if needed") : null)))) : null,
      key ? h("p", { class: "lg" }, h("i", {}), "while it holds the lease of group ", groupA(c.config.group)) : !job && byHand(p.job) ? h("p", { class: "mu mt" }, cap(byHand(p.job)) + ".") : null);
    if (V) {
      const key = PAGES.job.key(p), f = latest.find((f) => f.job === p.job && f.key === key);
      put($("x-fs"), h("a", { class: "btn sm", href: jobHref(a.name, p.job) + "?view=facts" }, "All facts"), h("b", {}, h("code", {}, key)), f?.old ? h("small", {}, `not reported since #${numberOf(f.run)}`) : null);
      return put($("x-ft"), valuesH(a.name, p.job, key, V));
    }
    if (PAGES.job.facts(p)) {
      const r = is?.run;
      put($("x-fs"), r ? [stepperH(is, (run) => factsHref(a.name, p.job, "run", numberOf(run))), h("a", { href: runHref(a.name, r.run) }, h("b", {}, runT(r.run))), h("span", {}, endH(r)), h("small", {}, at(r.started))] : null);
      return put($("x-ft"), r ? factsIn(a.name, p.job, r, facts, latest, !!r.result) : h("p", { class: "none" }, L.all.length ? noFacts("None") : "Never run."));
    }
    const some = foundIn(L, PAGES.job.asks(p), p.q);
    put($("x-say"), some ? farH(L, p.q) : null);
    $("x-how").hidden = !some?.length || !!byHand(p.job); // which has no steps to draw
    put($("x-rest"), some ? restH(L, some) : null);
    put($("x-rl"), !some ? h("p", { class: "none" }, p.why ? `Not loaded: ${p.why}` : "Loading…") : some.length ? some.slice(0, L.shown).map((r) => h("a", { class: "rr", href: runHref(a.name, r.run) }, h("b", {}, "#" + numberOf(r.run)), h("span", {}, endH(r)), barH(r, c, W), h("span", { class: "nw" }, r.ended ? took(r.ended - r.started) : forH(r.started)),
      h("small", { title: `${full(r.started)}${r.by ? ", asked for by " + r.by : ""}` }, at(r.started), r.by && !forSchedule(r.by) ? [", ", byH(r.by)] : ""))) : h("p", { class: "none" }, L.all.length || PAGES.job.asks(p).length > 1 ? "Nothing matches." : "Never run."));
  },
};

// ---------- one run: its steps beside its output ----------
let RV = null; // the run on show
PAGES.run = {
  nav: "agents",
  title: (p) => `${runT(p.run)} · ${host(p.agent)}`,
  view: (p) => ((byHand(jobOf(p.run)) ? ["config"] : ["facts", "config"]).includes(p.q.get("view")) ? p.q.get("view") : ""),
  facts: (p) => PAGES.run.view(p) === "facts",
  fit: (p) => !PAGES.run.view(p),
  load: async (p) => {
    known(p.agent);
    // A run that the server does not have yet has no facts either: its page waits for it.
    const none = (e) => { if (e.status === 404) return []; throw e; }, find = p.q.get("find") || "";
    if (RV?.key === p.agent + "/" + p.run) {
      const v = RV, had = !!v.end, its = runOf(p.agent, p.run), [facts, is, latest, cfg] = await Promise.all([had && v.had ? v.facts : factsOf(p.agent, p.run).catch(none), its, PAGES.run.facts(p) ? latestOf(p.agent) : v.latest, beganWith(p, its, v.cfg)]);
      return Object.assign(v, { facts, is, had, latest, cfg });
    }
    const its = runOf(p.agent, p.run), [c, runs, facts, is, latest, cfg] = await Promise.all([config(p.agent), runsOf(p.agent, "?job=" + enc(jobOf(p.run))), factsOf(p.agent, p.run).catch(none), its, PAGES.run.facts(p) ? latestOf(p.agent) : [], beganWith(p, its)]);
    return { key: p.agent + "/" + p.run, c, facts, latest, cfg, summary: is?.run.summary, n: 0, is, runs: runs.filter((r) => r.run !== p.run), parts: [], folds: [], end: null, first: null, sel: "", auto: true, hits: [], hit: -1, want: p.q.get("step"), find };
  },
  frame: (p) => [
    h("div", { class: "bcs" }, crumbs(h("a", { href: "#/agents" }, "Agents"), h("a", { href: agentHref(p.agent) }, p.agent), h("a", { href: jobHref(p.agent, jobOf(p.run)) }, jobOf(p.run))), h("div", { class: "stepper", id: "x-nx" })),
    h("header", { class: "hd" }, h("div", {}, h("h1", {}, runT(p.run), " on ", agentA(p.agent)), h("div", { class: "sub", id: "x-m" })), h("div", { class: "acts", id: "x-acts" })),
    h("div", { id: "x-res" }), h("div", { id: "x-tb" }), h("div", { class: "fct", id: "x-ft", hidden: true }), h("div", { class: "cfg", id: "x-cf", hidden: true }),
    h("div", { class: "runv", id: "x-rv" }, h("nav", { class: "steps", id: "x-steps", "aria-label": "Steps" }),
      h("section", { class: "out", "aria-label": "Output" },
        h("div", { class: "obar" }, h("input", { type: "search", id: "o-q", placeholder: "Find in output", "aria-label": "Find in output" }), h("span", { id: "o-n", role: "status" }),
          h("span", { id: "o-go", hidden: true }, [["Previous match", "Shift+Enter", -1, "up"], ["Next match", "Enter", 1, ""]].map(([w, key, d, c]) => h("button", { type: "button", "data-act": "hit", "data-v": d, "aria-label": w, title: `${w} (${key})` }, ic("cv", c)))),
          h("span", { class: "r" }, h("label", {}, h("input", { type: "checkbox", id: "o-wrap", checked: pref("wrap") !== "0" }), "Wrap"), COPIES ? h("button", { type: "button", "data-act": "copy", title: "Copy this step, or all output, with every try" }, "Copy") : null, h("button", { type: "button", "data-act": "download", title: "Download all output" }, "Download"))),
        h("div", { class: "log" + (pref("wrap") === "0" ? "" : " wrap"), id: "o-log", tabindex: "0", "aria-label": "Output" }), h("button", { class: "jump", id: "o-jump", type: "button", "data-act": "newest", hidden: true }, "Newest output"))),
  ],
  start: (p, d) => {
    RV = d;
    const log = $("o-log");
    $("o-wrap").addEventListener("change", (e) => { log.classList.toggle("wrap", e.target.checked); pref("wrap", e.target.checked ? "1" : "0"); });
    $("o-q").addEventListener("input", runFind);
    $("o-q").addEventListener("keydown", (e) => { if (e.key === "Enter") runHit(e.shiftKey ? -1 : 1); });
    log.addEventListener("scroll", () => {
      if (RV !== d) return; // the page has been left
      d.bottom = atEnd();
      if (d.bottom) $("o-jump").hidden = true;
    });
    RV.bottom = true;
    if (d.find) $("o-q").value = d.find;
    follow(p);
  },
  // Its views are one page: the output stays while one looks at the facts or the config.
  turn: (p) => { const is = PAGES.run.view(p); main.className = is ? "" : "fit"; for (const [id, view] of [["x-rv", ""], ["x-ft", "facts"], ["x-cf", "config"]]) $(id).hidden = view !== is; },
  draw: (p) => {
    PAGES.run.turn(p);
    const v = RV, href = runHref(p.agent, p.run);
    put($("x-tb"), tabsH([["out", "Output", href], ...(byHand(jobOf(p.run)) ? [] : [["facts", "Facts", href + "?view=facts"]]), ["config", ["Config", beganElse(v.cfg) ? [" ", h("i", {}, "changed")] : null], href + "?view=config"]], PAGES.run.view(p) || "out"));
    put($("x-cf"), PAGES.run.view(p) === "config" ? beganH(p, v) : null);
    put($("x-ft"), factsIn(p.agent, jobOf(p.run), v.is?.run, v.facts, v.latest, !!v.end));
    v.summary = v.is?.run.summary;
    runDraw();
  },
};
// The config that a run began with. It stays what it is, but the agent's may change, and once the run has ended there may be one to compare it with.
// Of one that did not pass, the tab says so without being opened.
async function beganWith(p, its, had) {
  const is = await its, result = is?.run.result || "", shown = PAGES.run.view(p) === "config", came = agentOf(p.agent)?.connected_since;
  if (!shown && (!result || GOOD.includes(result))) return had;
  if (!is) return { why: "the server has nothing of this run yet" };
  if (had?.result === result && had.came === came && Date.now() - had.at < MIN) return had;
  return api(`/agents/${enc(p.agent)}/runs/${enc(p.run)}/config`).then((c) => ({ ...c, result, came, at: Date.now() }), (e) => { if (shown) throw e; return had; });
}
const beganElse = (c) => !!c?.passed?.sha256 && !!c.sha256 && c.passed.sha256 !== c.sha256; // than the last run that passed before it
function beganH(p, v) {
  const c = v.cfg, bad = c?.result && !GOOD.includes(c.result);
  if (!c) return h("p", { class: "mu" }, "Asking the server…");
  if (!c.sha256) return h("p", { class: "none" }, `Not known: ${c.why}.`);
  return [c.passed ? [h("h2", {}, "What changed since ", h("a", { href: runHref(p.agent, c.passed.run) }, h("u", {}, runT(c.passed.run))), ", the last run that passed before this one"), changesH(c.passed, c, "it began with the same config")] : bad ? h("p", { class: "mu mt" }, `The server has no run of ${jobOf(p.run)} before this one that passed.`) : null,
    h("h2", {}, "What has changed since this run began"), c.now.heard && !agentOf(p.agent)?.connected ? h("p", { class: "mu" }, "By what the agent said last, ", h("span", { title: full(c.now.heard) }, at(c.now.heard)), ", as it is not connected.") : null, changesH(c, c.now, "the agent still goes by the same config"),
    h("h2", {}, "The config that this run began with"), c.file ? h("pre", { class: "y" }, c.file) : h("p", { class: "mu" }, `It cannot be shown: ${c.why}. Its SHA-256 is `, h("code", {}, c.sha256), ".")];
}
// From one version of a config to another. Whether they are the same, their hashes say, also when a text is missing.
function changesH(was, is, same) {
  if (!was.sha256 || !is.sha256) return h("p", { class: "mu" }, `Not known: ${was.sha256 ? is.why : was.why}.`);
  if (was.sha256 === is.sha256) return h("p", {}, `Nothing: ${same}.`);
  if (!was.file || !is.file) return h("p", {}, `It is another file. What changed cannot be shown: ${was.file ? is.why : was.why}.`);
  const D = diffOf(was.file, is.file), n = (op) => D.filter(([x]) => x === op).length, [more, less] = [n("+"), n("-")];
  if (!more && !less) return h("p", {}, "Only a line break at its end, or characters that are shown here as ?.");
  return [h("p", { class: "mu" }, [more && `${plural(more, "line")} added`, less && `${plural(less, "line")} removed`].filter(Boolean).join(", ") + "."),
    h("pre", { class: "y df" }, hunksOf(D).map(([at, L, path]) => [h("small", {}, `line ${at}${path ? ", in " + path : ""}`), L.map(([op, line]) => h({ "+": "ins", "-": "del", " ": "span" }[op], {}, `${op} ${line}`))]))];
}
// The lines of two texts, each with " " if both have it, "-" if only the first does and "+" if only the second: the fewest of these (Myers' algorithm).
// Of two that differ in more than most lines it gives those of the one and then of the other, as it would take long.
function diffOf(a, b, most = 1000) {
  const X = a.replace(/\n$/, "").split("\n"), Y = b.replace(/\n$/, "").split("\n"), head = [], tail = [], trace = [];
  while (X.length && Y.length && X[0] === Y[0]) { head.push([" ", X.shift()]); Y.shift(); }
  while (X.length && Y.length && X.at(-1) === Y.at(-1)) { tail.unshift([" ", X.pop()]); Y.pop(); }
  const V = new Map([[1, 0]]), down = (V, k, d) => k === -d || (k !== d && V.get(k - 1) < V.get(k + 1)); // V: how far the first d differences lead in X, for each k = x - y
  let [x, y] = [0, 0];
  for (let d = 0; x < X.length || y < Y.length; d++) {
    if (d > most) return [...head, ...X.map((l) => ["-", l]), ...Y.map((l) => ["+", l]), ...tail];
    trace.push(new Map(V));
    for (let k = -d; k <= d && (x < X.length || y < Y.length); k += 2) {
      x = down(V, k, d) ? V.get(k + 1) : V.get(k - 1) + 1;
      for (y = x - k; x < X.length && y < Y.length && X[x] === Y[y]; y++) x++;
      V.set(k, x);
    }
  }
  const mid = [];
  for (let d = trace.length - 1; d >= 0; d--) { // back the same way
    const from = down(trace[d], x - y, d) ? x - y + 1 : x - y - 1, px = trace[d].get(from), py = px - from;
    for (; x > px && y > py; y--) mid.push([" ", X[--x]]);
    if (d) mid.push(from > x - y ? ["+", Y[--y]] : ["-", X[--x]]);
  }
  return [...head, ...mid.reverse(), ...tail];
}
// The lines that differ, with some around them: each part with the number of its first line in the second text. In each block what went stands before what came.
// Each part says what its first changed line is in, such as jobs › patch › steps › post-check, by what is indented less above it.
function hunksOf(D, around = 3) {
  const out = [], up = { "-": [], "+": [] }, near = (i) => D.slice(Math.max(0, i - around), i + around + 1).some(([op]) => op !== " ");
  let n = 1, block = [];
  D.forEach(([op, line], i) => {
    if (near(i)) {
      if (!i || !near(i - 1)) out.push([n, (block = [])]);
      const at = op === "-" ? block.findLastIndex(([x]) => x !== "+") + 1 : block.length;
      block.splice(at, 0, [op, line]);
    }
    const d = line.search(/\S/), item = line.startsWith("- ", d);
    for (const side of op === " " ? ["-", "+"] : [op]) {
      const over = d < 0 ? up[side] : up[side].filter((x) => x.d < d || (x.d === d && item && !x.item));
      if (op !== " ") out.at(-1)[2] ??= over.map((x) => x.name).filter(Boolean).join(" › ");
      if (d >= 0 && line[d] !== "#") up[side] = [...over, { d, item, name: (item ? /^- +name: *(.*)/ : /^([^:]*):/).exec(line.slice(d))?.[1] }];
    }
    if (op !== "-") n++;
  });
  return out;
}
function pref(k, v) {
  try {
    if (v === undefined) return localStorage.getItem("upkeep." + k);
    localStorage.setItem("upkeep." + k, v);
  } catch { /* the browser keeps nothing for the page */ }
  return null;
}
async function follow(p) {
  const v = RV, stop = new AbortController();
  cur.stops.push(() => { stop.abort(); if (RV === v) RV = null; });
  // The server ends it after hours, or when the session gets a new cookie in another tab, and a connection can break. Then
  // it is asked for again, from where it was. A browser has about six connections to one server for all its tabs, and this takes one for as long
  // as the run goes on: with some tabs more nothing would load any more. So a tab that nobody sees lets go of it.
  for (let wait = 0; RV === v && !v.end; ) {
    if (wait) await new Promise((r) => setTimeout(r, wait));
    while (document.hidden) await new Promise((go) => document.addEventListener("visibilitychange", go, { once: true }));
    if (RV !== v) return;
    const had = v.n, unseen = new AbortController(), hide = () => { if (document.hidden) unseen.abort(); };
    document.addEventListener("visibilitychange", hide);
    try {
      await stream(`/agents/${enc(p.agent)}/runs/${enc(p.run)}/messages?follow=1&from=${v.n + 1}`, (batch) => { if (RV === v) runAdd(batch); }, AbortSignal.any([stop.signal, unseen.signal]));
      v.cut = null;
    } catch (e) {
      if (RV !== v) return;
      if (unseen.signal.aborted) {
        wait = 0;
        continue;
      }
      if (e.name === "AbortError") return;
      if (e instanceof SignedOut) return signIn(e.canSignIn);
      if (!v.first && e.status) return cannot(e);
      v.cut = e.message;
    } finally {
      document.removeEventListener("visibilitychange", hide);
    }
    wait = v.n > had ? 0 : Math.min(2 * wait || 1000, 15000);
    if (RV === v) runDraw();
  }
}
// What a terminal would take for more than text, left out of a script's line as upkeepctl does (internal/text): people copy it into one.
const clean = (s) => (/[^\P{C}\t]|[\u2028\u2029]/u.test(s) ? s.replace(/\x1b\[[0-9:;<=>?]*[ -/]*[@-~]/g, "").replace(/[\r\n]+$/, "").replace(/[\n\v\f\r\x85\u2028\u2029]/g, " ").replace(/[^\P{C}\t\u200c\u200d]/gu, "") : s);
// What the agent says of a command that it starts, as a shell shows it; or nothing for its other lines.
function commandH(m) {
  const [, what, more, argv] = (!m.command && !m.bad && !m.result && /^(step \S+|the (?:peer|shared) check[^:,]*)(?:, ([^:]*))?: command \d+, ([^]*)$/.exec(m.text)) || [];
  const note = [m.step ? "" : what, more].filter(Boolean).join(", ");
  return argv ? h("span", { title: m.text }, argv, note ? h("em", {}, "  # " + note) : null) : null;
}
// A command that passed and printed nothing: which one it was, the line above says.
const silentH = (m) => { const [, how] = (!m.command && !m.bad && /^command \d+ (printed nothing, and passed in [^]*)$/.exec(m.text)) || []; return how ? h("span", { title: m.text }, how) : null; };
// Tries of a step that say the same as the one before are folded, but for the first and the last of them. The same is the same output, and
// the same lines of the agent but for their numbers and times, which differ in each try. These are its sentences (internal/jobs/events.go),
// and a line that is not known makes a try another one. Once output is missing, nobody can tell. An agent of 0.1.0 says so only at the end, with the other form.
const missesIn = (text) => /^from here on, output is missing: |^\d+ lines of output (?:were not|weren't) sent |^\d+ of the run's messages for the Upkeep server were lost/.test(text);
const triedIn = (m) => !m.command && (m.bad ? /; the next try is in [^;]*$|^step \S+ failed after / : /^step \S+ passed (?:in|\d+ of) /).test(m.text);
const sameIn = (text) => (/^step \S+ reported /.test(text) ? text : text.replace(/^step \S+ passed (?:in|\d+ of) .*/, "passed").replace(/^(step \S+) failed after [^:]*/, "$1").replace(/; the next try is in [^;]*$/, "")
  .replace(/, try \d+/, "").replace(/\bcommand \d+/, "command").replace(/(printed nothing, and passed in) \S+/, "$1"));
const foldOf = new WeakMap(); // by line
function tryAdd(v, part, m, div) {
  if (v.misses) return;
  const t = (part.try ??= { says: "", lines: [] }), f = part.same;
  t.lines.push(div);
  t.says += (m.command ? ">" + m.text : sameIn(m.text)) + "\n";
  if (!triedIn(m)) return;
  part.try = null;
  if (f?.says !== t.says) part.same = { says: t.says, last: null, mid: [], open: false };
  else {
    if (f.last) f.mid.push(f.last);
    f.last = t.lines;
    if (f.mid.length < 2) return;
    if (!f.el) v.folds.push(f);
    const folds = f.el ? [f.mid.at(-1)] : f.mid, opens = f.open ? null : folds.flat().find((d) => d.classList.contains("here") || v.marked?.intersectsNode(d)), y = opens?.getBoundingClientRect().top;
    if (opens) f.open = "for a hit";
    foldDraw(f, opens ? f.mid : folds);
    if (opens) $("o-log").scrollTop += opens.getBoundingClientRect().top - y;
  }
}
// The hit on show, and what somebody has marked to copy, stay where they are while the run goes on.
function markedIn(log) {
  const s = getSelection(), r = s.rangeCount && !s.isCollapsed && s.getRangeAt(0);
  return r && r.intersectsNode(log) ? r : null;
}
const reads = (v) => v.hits[v.hit] || markedIn($("o-log"));
function foldDraw(f, tries = f.mid) {
  if (!f.el) f.mid[0][0].before((f.el = h("p", {}, h("span"), h("button", { type: "button", "data-act": "fold" }))));
  const [says, b] = f.el.childNodes;
  foldOf.set(f.el, f);
  says.textContent = `${f.mid.length} more tries with the same output and the same end. `;
  b.textContent = f.open ? "Fold them" : "Show them";
  b.setAttribute("aria-expanded", !!f.open);
  for (const div of tries.flat()) {
    foldOf.set(div, f);
    div.hidden = !f.open;
  }
}
// runAdd puts messages in the output, each in its part: a step, what was before the first, or taking and releasing the lease.
function runAdd(batch) {
  const v = RV, log = $("o-log");
  v.cut = null;
  v.marked = markedIn(log);
  for (const m of batch) {
    v.first ??= m;
    v.n = m.n;
    if (m.command) m.text = clean(m.text);
    let part = v.parts.at(-1);
    if (!m.command && missesIn(m.text)) {
      if (!v.misses && /^\d+ lines /.test(m.text)) for (const f of v.folds) {
        foldDraw(Object.assign(f, { open: true }));
        f.el.remove();
      }
      v.misses = true;
    }
    const says = !m.command && !m.step, over = says && LEASE_OVER.test(m.text);
    if (says && /^aborted by /.test(m.text)) v.aborting = true;
    if (says && /^an abort is refused: /.test(m.text)) [v.asked, v.refused] = [0, m.text.slice(21)];
    const lease = over || (says && part && !m.result && /\blease\b/.test(m.text) && part.kind !== "lease" && !leased(v.c, cur.job, part.name));
    const name = m.step || (over ? "release lease" : lease ? "take lease" : part ? "" : "request");
    if (name && !(part && part.name === name && (part.kind === "step") === !!m.step)) {
      if (part) part.to ??= m.at;
      part = { name, kind: m.step ? "step" : lease ? "lease" : name, from: m.at, key: m.step ? leased(v.c, cur.job, name) : lease, main: !!(m.step && stepIn(v.c, cur.job, name)?.lease) };
      part.el = h("section", {}, h("h3", {}, name));
      log.append(part.el);
      v.parts.push(part);
    }
    if (m.step && !m.result) part.bad = !!m.bad;
    // What the agent says of no step ends the one before, unless that goes on, as the server counts it (stepsOf).
    if (part.kind === "step" && !m.command && m.result !== "lost") part.to = m.step && !m.result ? null : (part.to ?? m.at);
    const cmd = commandH(m);
    if (m.command || cmd) part.ran = true;
    if (cmd) part.said = "";
    if (m.command && m.text.trim()) part.said = m.text.trim();
    if (m.result) {
      v.end = m;
      if (m.result !== "lost") part.to ??= m.at; // else nobody knows
    }
    const c = m.result ? (m.bad ? "end bad" : "end") : m.bad ? "bad" : m.command ? "" : cmd ? "cmd" : "ag";
    const div = h("div", { class: c || null }, h("time", { title: full(m.at) }, hms(m.at)), cmd || silentH(m) || h("span", {}, m.text));
    part.el.append(div);
    if (isHit(div)) v.hits.push(div);
    if (part.kind === "step" && !m.result) tryAdd(v, part, m, div);
  }
  if (v.find && (v.end || v.hits.length)) { // the search led here: the first line that has it
    v.find = "";
    runFind();
  } else {
    runDraw();
    runCount();
  }
  if (v.end) return;
  if (v.bottom && reads(v)) v.bottom = atEnd();
  if (!v.bottom) $("o-jump").hidden = false;
}
const runBad = (v, p) => p.bad && (!v.end || res(v.end.result)[0] === "bad");
function runDraw() {
  const v = RV, log = $("o-log");
  if (!v || !log) return;
  const a = agentOf(cur.agent), last = v.parts.at(-1), end = v.end, gone = end?.result === "lost", failed = end && v.parts.findLast((p) => runBad(v, p));
  if (v.want === "" || v.parts.some((p) => p.name === v.want)) [v.sel, v.auto, v.want] = [v.want, false, null]; // "" is all output
  if (v.auto && last) v.sel = end ? (failed || v.parts.find((p) => p.main) || v.parts.find((p) => p.kind === "step") || last).name : last.name;
  // Only what somebody chose goes along: the other run has a step of its own to open at, the one that failed or that runs now.
  const [sel, auto] = v.before || [v.sel, v.auto], chosen = v.want ?? (auto ? null : sel);
  put($("x-nx"), stepperH(v.is, (run) => runHref(cur.agent, run) + (PAGES.run.view(cur) ? "?view=" + PAGES.run.view(cur) : chosen === null ? "" : "?step=" + enc(chosen)), jobHref(cur.agent, cur.job)));
  // What went wrong, or stopped it.
  const after = /^started, to go on with (\S+) #([\d.]+)/.exec(v.first?.text);
  const [c, word, more] = end ? res(end.result) : v.first ? ["run", "Running"] : ["idle", "Nothing of it yet"];
  put($("x-m"), h("span", {}, S(v.cut && !end ? "warn" : c, v.cut && !end ? "Cut off" : word, failed ? "at " + failed.name : more)), v.first ? h("span", {}, gone ? "its end is not known" : end ? took(end.at - v.first.at) : forH(v.first.at)) : null,
    v.first ? h("small", { title: full(v.first.at) + (end && !gone ? " – " + full(end.at) : "") }, during(v.first.at, gone ? null : end?.at), v.first.by ? [", ", byH(v.first.by, v.is?.schedule_run)] : "", after ? [", to go on with ", h("u", {}, runA(cur.agent, `${after[1]}-${after[2]}`))] : null) : null, v.summary ? h("span", {}, `“${v.summary}”`) : null);
  // Once a step with the lease has started a command, the agent aborts it no more, and one that goes on with a blocked run never.
  const late = after || v.parts.some((p) => p.ran && p.kind === "step" && stepIn(v.c, cur.job, p.name)?.lease);
  const asked = v.aborting || Date.now() - (v.asked || 0) < 30000; // an older agent does not say that it refuses
  put($("x-acts"), byHand(cur.job) ? null : end ? runBtn(a, v.c, cur.job, "Run again…") : v.first ? btn(asked && !late ? "Aborting…" : "Abort", "abort", { a: a.name, r: cur.run },
    barred() || (late && "The change has started, so stopping now could leave the machine half done") || (!a.connected && "It is not connected") || (asked && "It was asked to"), "red") : null);
  // The agent says that a run blocks it right after that run's end. Until then, that end itself says what to do.
  const here = end && blockOf(a.name, cur.run), past = !here && end?.result === "blocked" && Date.now() - end.at > MIN, now = past && (a.blocked || []).find((b) => !b.then && jobOf(b.run) === cur.job), said = failed?.said;
  const why = end && (here || past ? stoppedOf(end.text) : whyOf(end.text));
  const same = cur.run.replace(/\.\d+$/, ""), taken = same !== cur.run, lost = taken && gone; // whose name another took: patch-1.1
  put($("x-res"),
    taken ? note(lost ? "bad" : "", h("b", {}, lost ? "Its end never came:" : "An older run:"), ` the machine was rebuilt or restored ${lost ? "in the middle of it" : "since"}, and there is another `, runA(cur.agent, same), ".") : null,
    v.cut && !end ? note("warn", h("b", {}, "Its output stopped here:"), ` ${v.cut}. It goes on by itself once the server answers.`) : null,
    v.refused && !end ? note("warn", h("b", {}, "Not aborted:"), ` ${v.refused}.`) : null,
    end && !lost && !["succeeded", "nothing to do"].includes(end.result) ? note(c === "bad" ? "bad" : "warn", h("b", {}, failed ? cap(failed.name) + " failed:" : word + ":"), " ", withRun(cap(failed ? why.replace(`Step ${failed.name}: `, "") : why)), said ? [h("br"), h("code", {}, said.length > 300 ? said.slice(0, 300) + "…" : said)] : null,
      here ? [h("br"), "It still blocks the agent. ", resumeH(a, here)] : now ? [h("br"), h("u", {}, runA(a.name, now.run)), " went on with it, and blocks the agent now."] : past ? [h("br"), "It does not block the agent any more."] : null) : null,
    !end && offline(a) ? note(a.status === "down" ? "" : "bad", h("b", {}, "It is not connected."), " The run carries on there, and its output arrives when it is back.") : null);
  // The steps: those it came to, and those of the config that it did not. What the config was in an old run is not known: with
  // a step that the config does not have any more, only the run's own are listed; and a run that passed came to all it had to.
  const cfg = jobIn(v.c, cur.job)?.steps || [], rows = [], had = new Set(v.parts.filter((p) => p.kind === "step").map((p) => p.name));
  // One of version 0.1.0 that only unblocked the agent ran the last step with the lease alone.
  const fits = v.first && [...had].every((n) => cfg.some((s) => s.name === n)) && !/^started, to unblock/.test(v.first?.text), upto = cfg.findLastIndex((s) => had.has(s.name));
  // A resumed run begins at a step, and the agent says which ones root left out.
  const [, from, , out] = (after && v.first.text.match(/^started, to go on with .*? from step ([\w-]+)(.* left out ([\w, -]+)$)?/)) || [], start = cfg.findIndex((s) => s.name === from);
  let next = 0;
  const missing = (to) => {
    for (; fits && next < to; next++) {
      if (next < start) {
        if (out?.split(", ").includes(cfg[next].name)) rows.push({ name: cfg[next].name, off: true, left: true });
        continue;
      }
      const s = cfg[next], maybe = s.reboot === "if_requested", before = next > 0 && v.parts.find((p) => p.name === cfg[next - 1].name);
      const over = maybe && before && (next < upto || c === "ok") && end?.result !== "reboot pending"; // the run went past it
      if (!had.has(s.name) && (over || (next > upto && c !== "ok"))) rows.push({ name: s.name, off: true, past: over && !runBad(v, before), maybe });
    }
  };
  for (const p of v.parts) {
    if (p.kind === "step") missing(cfg.findIndex((s) => s.name === p.name));
    else if (p.name === "release lease") missing(cfg.findLastIndex((s) => s.lease) + 1);
    rows.push(p);
  }
  missing(cfg.length);
  const stayed = (p) => (end && !gone && p.kind === "step" && p.to && !runBad(v, p) ? noReboot(stepIn(v.c, cur.job, p.name), p.to - p.from, end.result) : "");
  const icon = (p) => (p.off ? (end || p.past || p.left ? "idle" : "wait") : runBad(v, p) ? "bad" : !end && p === last ? "run" : end && p === last && c !== "ok" && (!failed || end.result === "lost") ? (c === "bad" ? "warn" : c) : stayed(p) ? "idle" : p.kind === "lease" ? "key" : "ok");
  const usual = (p) => {
    const t = v.runs.filter((r) => r.result === "succeeded").flatMap((r) => (r.steps || []).filter((s) => s.name === p.name && s.to).map((s) => s.to - s.from)).slice(0, 15).sort((x, y) => x - y);
    return t.length < 3 ? null : t[t.length >> 1];
  };
  const running = !end && last?.kind === "step" ? usual(last) : null;
  put($("x-steps"),
    h("button", { type: "button", "data-act": "part", "data-v": "", "aria-current": v.sel === "" ? "true" : null }, ic("idle"), h("span", { class: "off" }, "all output"), h("small")),
    rows.map((p) => h("button", { type: "button", "data-act": "part", "data-v": p.name, class: p.key && end?.result !== "deferred" ? "k" : null, disabled: !!p.off, title: p.off ? null : p.to && (end || p !== last) ? during(p.from, p.to) : gone ? during(p.from) + ", and its end is not known" : "since " + during(p.from), "aria-current": v.sel === p.name && !p.off ? "true" : null },
      ic(icon(p)), h("span", { class: p.off ? "off" : null }, p.name, p.maybe && !end && !p.past ? " if needed" : ""), h("small", {}, p.off || stayed(p) ? "" : p.to && (end || p !== last) ? took(p.to - p.from) : gone ? "" : forH(p.from)), stayed(p) ? h("em", {}, stayed(p)) : running && p === last ? h("em", {}, "usually " + took(running)) : p.left ? h("em", {}, "left out") : p.off && (end || p.past) ? h("em", {}, p.past ? "not needed" : "not reached") : null)));
  log.classList.toggle("one", v.sel !== "");
  for (const p of v.parts) p.el.hidden = v.sel !== "" && p.name !== v.sel;
  if (v.sel !== v.was) {
    v.was = v.sel;
    log.scrollTop = end && !(failed && failed.name === v.sel) ? 0 : log.scrollHeight;
    v.bottom = true;
  } else if (!end && v.bottom && !reads(v)) log.scrollTop = log.scrollHeight;
}
const isHit = (div) => { const q = $("o-q").value.trim().toLowerCase(), on = q !== "" && div.lastChild.textContent.toLowerCase().includes(q); div.classList.toggle("hit", on); return on; };
// What is found may be in any step, so all output shows while something is; then the step that was chosen comes back.
function runFind() {
  const v = RV, q = $("o-q").value.trim();
  v.hits = [...document.querySelectorAll("#o-log div")].filter(isHit);
  v.hit = -1;
  for (const f of v.folds) if (f.open === "for a hit") foldDraw(Object.assign(f, { open: false }));
  if (v.hits.length && !v.before) [v.before, v.sel, v.auto] = [[v.sel, v.auto], "", false];
  if (!q && v.before) [[v.sel, v.auto], v.before] = [v.before, null];
  runDraw();
  runHit(1);
}
function runHit(d) {
  const v = RV;
  for (const x of document.querySelectorAll("#o-log .here")) x.classList.remove("here");
  if (v.hits.length) {
    v.hit = v.hit < 0 ? 0 : (v.hit + d + v.hits.length) % v.hits.length;
    const div = v.hits[v.hit];
    if (div.hidden) foldDraw(Object.assign(foldOf.get(div), { open: "for a hit" }));
    div.classList.add("here");
    div.scrollIntoView({ block: "center" });
    v.bottom = atEnd(); // or the next line would take the reader away from it
  }
  runCount();
}
function runCount() {
  const n = RV.hits.length;
  put($("o-n"), n ? `${Math.max(RV.hit, 0) + 1} of ${n}` : $("o-q").value.trim() ? "no match" : "");
  $("o-go").hidden = n < 2;
}
function atEnd() {
  const log = $("o-log");
  return log.scrollTop + log.clientHeight >= log.scrollHeight - 40;
}

// ---------- groups: who has the lease ----------
let older = 12; // how many past runs a group's page lists

// The runs of schedules that go on now, with the turns of a group's members.
const goingIn = (g, going) => going.map((r) => ({ r, turns: r.agents.filter((t) => g.members.includes(t.agent)) })).filter((x) => x.turns.some((t) => ["waiting", "asking", "running"].includes(t.state)));
const loadGoing = async () => (await Promise.all(D.status.filter((s) => s.going).map((s) => srunsOf(s.name)))).map((L) => L.find((r) => !r.ended)).filter(Boolean);
function nowCard(g, going, mini) {
  const M = g.members.map(memberOf), N = goingIn(g, going);
  const holder = M.find((m) => holds(m) && !m.said_at) || M.find(holds), stuck = holder && ["blocked", "lost", "quarantined"].includes(holder.status) ? holder : null;
  const alone = M.filter((m) => m.running && !N.some((x) => x.turns.some((t) => t.agent === m.name && t.run === m.running.run)));
  // Those that may have the lease without the server knowing it: not connected and silent since, or of a state it does not know.
  const asks = M.filter((m) => m.lease && !m.lease.held), unsure = M.filter((m) => (!m.connected && !m.said_at) || m.state_unknown || (m.said_at && asks.includes(m)));
  const next = M.flatMap((m) => (m.next || []).filter((n) => n.lease)).sort((a, b) => (a.at || Infinity) - (b.at || Infinity))[0];
  const skipping = next ? null : D.doc.find((sc) => skipsGroup(sc, g.name, M));
  const line = [
    stuck ? h("span", {}, h("b", { class: "s bad" }, ic("bad"), `${host(stuck.name)} is ${stuck.status}`), h("small", {}, "and holds the lease, so no other member goes down")) : null,
    N.map(({ r, turns }) => h("span", {}, h("b", { class: "s run" }, ic("run"), "Running"), h("a", { href: srunHref(r.schedule, r.n) + "?group=" + enc(g.name) }, h("b", {}, srunT(r.schedule, r.n))),
      h("small", {}, `${r.settings.job}, ${doneT(turns)}, for `, forH(r.started)))),
    alone.map((m) => h("span", {}, h("b", { class: "s run" }, ic("run"), "Running"), h("a", { href: runHref(m.name, m.running.run) }, h("b", {}, runT(m.running.run))), h("small", {}, `on ${host(m.name)}`, m.running.by ? [", ", byH(m.running.by)] : "", ", for ", forH(m.running.started)))),
  ];
  const quiet = !stuck && !N.length && !alone.length, blind = M.filter((m) => m.runs_unknown || m.status === "unlisted");
  if (quiet && blind.length) line.push(h("span", { class: "s warn", title: blind.map((m) => m.name).join(", ") }, `Whether anything runs on ${blind.map((m) => host(m.name)).join(" or ")} is not known`));
  else if (quiet) line.push(h("span", {}, h("b", {}, "Nothing is running"), next?.off ? offH(next) : h("small", {}, next?.at ? ["next: ", h("a", { href: schedHref(next.schedule) }, `${next.job}, ${at(next.at)}`), next.frozen ? ", after a freeze" : ""] : skipping ? [schedA(skipping.name), " ", skipsH(skipping)] : "not scheduled")));
  const key = holder ? null
    : unsure.length ? h("span", { class: "s warn", title: unsure.map((m) => m.name).join(", ") }, `Whether ${unsure.map((m) => host(m.name)).join(" or ")} holds the lease is not known`)
    : h("span", { class: "s idle" }, ic("key"), asks.length ? `${and(asks.map((m) => host(m.name)))} ${asks.length > 1 ? "ask" : "asks"} for the lease` : "Lease is free");
  return h("section", { class: "now" + (stuck ? " bad" : quiet ? "" : " run") }, h("header", {}, mini ? h("h2", {}, groupA(g.name)) : null, h("div", { class: "nl" }, line), key), boardH(M, N, mini), mini ? null : schedulesH(g, M));
}
// A schedule for a group runs on each member that the server lists. If it cannot tell who is in the group, it runs on none, and their next starts do not have it.
const isOn = (sc, m) => (m.next || []).some((n) => n.schedule === sc.name);
const skipsGroup = (sc, name, M) => sc.targets.includes("group:" + name) && (!M.length || M.some((m) => m.status !== "unlisted" && !isOn(sc, m)));
// The schedules of a group's members, the next to start first.
function schedulesH(g, M) {
  const L = D.doc.map((sc) => ({ sc, st: stateOf(sc.name), skipped: skipsGroup(sc, g.name, M), on: M.filter((m) => isOn(sc, m)) })).filter((x) => x.skipped || x.on.length).sort((a, b) => soonest(a.st) - soonest(b.st) || 0);
  if (!L.length) return h("p", { class: "gs" }, `No schedule runs anything on ${g.name}.`);
  return h("div", { class: "gs" }, h("p", {}, `Schedules on ${g.name}`), L.map(({ sc, st, skipped, on }) => {
    const t = st.paused || st.blocked ? askedRun(st)?.start : soonest(st), out = t ? on.filter((m) => outOf(m, sc.job, t)) : []; // of what it starts next, if it does
    return h("p", {}, schedA(sc.name), h("small", {}, sc.job, ", "), whenNext(st, { q: "?group=" + enc(g.name) }), skipped ? [" ", skipsH(sc)] : out.length && !st.going ? h("small", {}, `, skips ${some(out.map((m) => `${host(m.name)} (${outOf(m, sc.job, t)})`))}`) : null);
  }));
}
// Why a run of job j that begins at t skips the agent, or "".
const outOf = (a, j, t) => { const p = pauseOf(a, j); return a.quarantined ? "quarantined" : p && !(p.until <= t) ? (p === a.paused ? "paused" : j + " paused") : ""; };
function waitsT(a, j) {
  const p = a && pauseOf(a, j);
  if (!a || !outOf(a, j)) return "Waiting for its turn";
  return p?.until && !a.quarantined ? `Waiting for its turn, and skipped if that comes before ${at(p.until)}` : `Will be skipped: ${!a.quarantined && p !== a.paused ? j + " is paused on it" : "it is " + outOf(a, j)}`;
}
const skipsH = (sc) => h("a", { href: schedHref(sc.name) }, S("warn", "Skips this group", "as the server cannot tell who is in it"));
function boardH(M, N, mini) {
  return h("div", { class: `brd ${mini ? "mini" : ""} ${M.length > 4 ? "many" : ""}`.trim() }, M.map((m) => {
    const key = holds(m), hand = m.lease && byHand(jobOf(m.lease.run)) ? " by hand" : "", asks = !key && m.lease && [" for the lease", hand || [" for ", runT(m.lease.run)]], turn = N.flatMap((x) => x.turns.map((t) => ({ ...t, r: x.r }))).find((t) => t.agent === m.name);
    let [c, word, more, why] = status(m);
    const own = c === "bad" || m.status === "down"; // its status says more than its turn
    if (m.status === "running") {
      const s = stepNow(m.running);
      word = [ic("run"), s ? s.name : "starting"];
      more = key ? [`Holds the lease${hand}, `, forH(m.lease.since || m.running.started)] : asks ? ["Asks", asks] : [runT(m.running.run), ", ", forH(m.running.started)];
    } else if (!own && turn && over(turn)) {
      const [tc, tw, tm] = res(turn.state);
      word = S(tc, tc === "ok" ? "Done" : tw);
      more = turn.note || tm || (turn.started && turn.ended ? "took " + took(turn.ended - turn.started) : "");
    } else if (!own && turn) {
      word = waitsT(m, turn.r.settings.job);
      more = "in " + srunT(turn.r.schedule, turn.r.n);
    } else if (c === "on" && !key) {
      more = asks ? ["asks", asks] : m.last_out ? ["last had the lease ", agoH(m.last_out)] : null;
    }
    if (key && m.status !== "running") more = [more, more ? ", " : "", m.said_at ? `held the lease${hand} when it last said` : ["holds the lease" + hand, m.lease.since ? [" for ", forH(m.lease.since)] : null]];
    if (turn && !own) why = null; // the turn stands where the status would
    more = [more, unsaid(m, !!turn && !own)];
    return h("a", { class: `tl ${c} ${key ? "key" : ""}`.trim(), href: m.running ? runHref(m.name, m.running.run) : statusHref(m) || agentHref(m.name) }, nameH(m.name), h("span", { class: "w" }, word), h("p", { title: why }, more), key ? ic("key", "ky") : null);
  }));
}
PAGES.groups = {
  nav: "groups",
  title: () => "Groups",
  load: loadGoing,
  frame: () => [h("header", { class: "hd" }, h("h1", {}, "Groups"), h("small", {}, "Only the member that holds the lease may go down.")), h("div", { id: "x-gs" })],
  draw: (p, going) => {
    const order = (g) => (groupNeeds(g) ? 0 : g.members.some((m) => agentOf(m)?.running) || goingIn(g, going).length ? 1 : 2);
    put($("x-gs"), D.groups.length ? [...D.groups].sort((a, b) => order(a) - order(b) || compare(a.name, b.name)).map((g) => [nowCard(g, going, true)]) : h("p", { class: "none" }, "No agent has said that it is in a group."));
  },
};

// The turns of a group's members in a schedule's run, or none if its job needs no lease.
function inGroup(g, r, configs) {
  const turns = r.agents.filter((t) => g.members.includes(t.agent));
  return turns.some((t) => jobIn(configs.get(t.agent), r.settings.job)?.lease ?? true) ? turns : [];
}
// A past run over a group: a schedule's run with its members' runs, or a run of one member that somebody asked for.
function pastRuns(g, runs, sruns, configs) {
  const all = [], used = new Set();
  for (const r of sruns) {
    const turns = inGroup(g, r, configs);
    for (const t of turns) if (t.run) used.add(t.agent + "/" + t.run);
    if (r.ended && turns.length) all.push({ r, turns, at: r.started });
  }
  for (const r of runs) if (r.result && !used.has(r.agent + "/" + r.run) && jobIn(configs.get(r.agent), r.job)?.lease) all.push({ run: r, at: r.started });
  return all.sort((a, b) => b.at - a.at);
}
// What a past run was: its job, when and by whom, and on one time line what each member did, with the wait between two. The
// job leads to all of it, and a member to its own run. Of many members, only those whose run failed have their steps named.
const GOOD = ["succeeded", "nothing to do", "reboot pending"];
const turnsOf = (x) => (x.r ? x.turns : [{ agent: x.run.agent, state: x.run.result, started: x.run.started, ended: x.run.ended, run: x.run.run }]);
const pastW = () => width() - 370 - 100;
const runOfTurn = (x, t, byRun) => { const r = byRun.get(t.agent + "/" + t.run); return r ? { ...r, ended: r.ended || t.ended } : { job: x.r?.settings.job, started: t.started, ended: t.ended || t.started, result: t.state }; };
function pastH(g, x, d, byRun, all) {
  const T = turnsOf(x), wait = waitOf(x.r?.settings), worst = ["lost", "blocked", "failed", "refused", "deferred", "aborted", "skipped"].find((w) => T.some((t) => t.state === w)) || T.find((t) => !GOOD.includes(t.state))?.state;
  // The server has a member's steps as long as it lists the run. Else its turn is one piece.
  const runs = new Map(T.filter((t) => t.run && t.started).map((t) => [t, runOfTurn(x, t, byRun)]));
  const said = worst || (T.every((t) => t.state === "nothing to do") ? "nothing to do" : T.some((t) => t.state === "reboot pending") ? "reboot pending" : "succeeded");
  const [c, word, more] = res(said), odd = T.filter((t) => t.state === said);
  const W = pastW(), P = [...runs.values()].map(spanOf), S = P.length ? scaleOf(P, { wait, all }) : null;
  const first = T.find((t) => runs.has(t)), many = T.length > 5;
  const member = (t) => {
    const r = byRun.get(t.agent + "/" + t.run), href = r ? runHref(t.agent, t.run) : null, C = d.configs.get(t.agent), N = r ? pieces(runs.get(t) || r, C) : [], named = N.length > 0 && (!many || N.some((p) => p.c === "bad"));
    return h("div", { class: "gl", "data-h": href }, h(href ? "a" : "b", { href, title: t.agent }, host(t.agent)),
      runs.has(t) ? laneH(runs.get(t), C, S, W, { href, named, says: t === first }) : h("span", { class: "tk0" }, h("span", { class: "tx", title: t.note || "" }, saysOf(t.state))), named ? stepsH(N, href) : null);
  };
  return h("div", { class: "rr gq" },
    h("a", { class: "jb", href: x.r ? srunHref(x.r.schedule, x.r.n) + "?group=" + enc(g.name) : runHref(x.run.agent, x.run.run) }, h("b", { class: "s " + c }, ic(c), h("span", { class: "sr" }, saysOf(said)), h("span", { class: "jn" }, x.r ? x.r.settings.job : x.run.job)), h("small", { title: full(x.at) }, at(x.at)),
      h("small", {}, x.r ? srunT(x.r.schedule, x.r.n) : [runT(x.run.run), x.run.by ? ", by " + byWhom(x.run.by) : null])),
    h("div", { class: "pl" + (many ? " many" : "") }, T.map(member)),
    h("div", { class: "du" }, S ? h("b", {}, took(S.to - S.from - S.waited)) : null, S?.waited ? h("small", {}, `+ ${long(S.waited)} wait`) : null,
      c === "ok" && !more ? null : h("small", { class: c === "bad" || c === "warn" ? c : null }, T.length > 1 ? `${more || word}: ${odd.length > 2 ? plural(odd.length, "member") : and(odd.map((t) => host(t.agent)))}` : more || word)));
}
const pastScale = (x, byRun) => { const P = turnsOf(x).filter((t) => t.run && t.started).map((t) => spanOf(runOfTurn(x, t, byRun))); return P.length ? scaleOf(P) : null; };
// Who had the lease and when, as the members' runs say it, the latest first. A run that blocked its agent keeps the lease
// until the one that goes on with it ends it.
function leaseLog(g, runs) {
  const all = [];
  for (const r of runs.filter((x) => g.members.includes(x.agent))) {
    const say = (t, what, why) => all.push({ t, what: what + (byHand(r.job) ? ", by hand" : ""), why, r });
    if (byHand(r.job) && r.result && r.result !== "succeeded") {
      say(r.ended, handEnd(r.text)[2] || res(r.result)[1].toLowerCase(), stoppedH(r.agent, r.run, r.text));
      if (r.lease_over) continue; // it had the lease only while it checked the others
    }
    if (r.lease_taken) say(r.lease_taken, "took");
    if (r.lease_over) say(r.lease_over, "was done");
    else if (r.lease_taken && r.result && !byHand(r.job)) say(r.ended, r.result === "blocked" ? "keeps it, blocked" : "was done");
  }
  return all.sort((a, b) => b.t - a.t);
}
// What the members check on each other: the same for all, or each by itself while their configs differ.
function checksH(g, configs) {
  const lines = (c) => [...(c?.peer_check || []).map((x) => "each member:  " + x), ...(c?.shared_check || []).map((x) => "the service:  " + x)].join("\n");
  const says = (g.differ ? g.differ.map((m) => [m.agent, lines(m)]) : g.members.map((m) => [m, lines(configs.get(m)?.config)])).filter(([, t]) => t);
  return says.length && (g.differ || []).some((m) => lines(m) !== lines(g.differ[0])) ? says.map(([m, t]) => `${m}\n${t}`).join("\n\n") : says[0]?.[1] || "";
}
const EACH = 50; // so many runs of each job of a member
PAGES.group = {
  nav: "groups",
  title: (p) => p.group,
  load: async (p) => {
    const g = D.groups.find((x) => x.name === p.group);
    if (!g) throw new Error(`No agent says that it is in a group ${p.group}.`);
    const M = g.members.filter(agentOf), names = [...new Set(M.flatMap((m) => (agentOf(m).next || []).map((n) => n.schedule)))];
    const [going, configs, ...L] = await Promise.all([loadGoing(), Promise.all(M.map(async (m) => [m, await config(m)])), ...M.map((m) => runsOf(m, "?each=" + EACH)), ...names.map((s) => api(`/schedules/${enc(s)}/runs`))]);
    const of = new Map(configs), runs = L.slice(0, M.length).flat(), S = L.slice(M.length), first = (x) => x.at(-1).started;
    // Since when all is here of what the page shows: of what needs the lease, or did when it ran, or that no config has, as root's work
    // by hand, and of the schedules that the past runs have.
    const jobs = Object.values(Object.groupBy(runs, (r) => r.agent + " " + r.job)).filter((x) => x.length >= EACH && ((jobIn(of.get(x[0].agent), x[0].job)?.lease ?? true) || x.some((r) => r.lease_taken || r.lease_over)));
    const lease = Math.max(0, ...jobs.map(first));
    return { going, runs, sruns: S.flatMap((x) => x.runs), lease, since: Math.max(lease, ...S.filter((x) => x.more && x.runs.some((r) => inGroup(g, r, of).length)).map((x) => first(x.runs))), configs: of };
  },
  frame: (p) => [crumbs(h("a", { href: "#/groups" }, "Groups")), h("h1", {}, p.group), h("div", { id: "x-ban" }), h("div", { id: "x-now" }), h("h2", {}, "Past runs"), h("div", { id: "x-lg" }), h("div", { id: "x-rd" }), h("div", { id: "x-more" }),
    h("details", { id: "x-ck", open: true }, h("summary", {}, "What its members check on each other"), h("pre", { class: "y", id: "x-pc" })),
    h("details", {}, h("summary", {}, "The lease's log"), h("p", { class: "mu", id: "x-kn" }), h("p", { class: "mu" }, "A member has the lease when every other one has said yes. It ends once that member's last step with the lease has passed, once its run is deferred or aborted before such a step has begun, or, if root took it by hand, once root gives it back there. No other machine can end it."), h("table", {}, th("When", "Member", "", "For"), h("tbody", { id: "x-kl" })))],
  draw: (p, d) => {
    const g = D.groups.find((x) => x.name === p.group);
    if (!g) return;
    put($("x-ban"), [(g.outside || []).map((m) => note("warn", h("b", {}, agentA(m.agent), " says that it is in this group, and none of its members names it."), " It gets no lease here, and the group's schedules leave it out. It says: " + (m.members || []).join(", "))), configsDiffer(g) ? note("bad", h("b", {}, "Its members have different group configs."), " None of them can take the lease until they are the same. Each says:",
      h("ul", {}, g.differ.map((m) => h("li", {}, agentA(m.agent), ": ", m.group !== g.name ? h("b", {}, m.group ? "it is in the group " + m.group : "it is in no group") : (m.members || []).join(", ")))),
      g.differ.some((m) => m.group === g.name && String([m.peer_check, m.shared_check]) !== String([g.differ[0].peer_check, g.differ[0].shared_check])) ? "What they check on each other differs too, and is below." : null, guideA("lease-rules", "How the lease works")) : null,
      g.keys_differ ? note("bad", h("b", {}, "Its members have different keys for ", g.keys_differ.map((m, i) => [i ? ", " : "", agentA(m)]), "."), " None of them can take the lease until they are the same. Each has them from ", h("code", {}, "/etc/upkeep/machines"), ", as it was when its agent started.", guideA("keys", "When a key has to change")) : null]);
    put($("x-now"), nowCard(g, d.going));
    const L = pastRuns(g, d.runs, d.sruns, d.configs);
    const some = L.slice(0, older), byRun = new Map(d.runs.map((r) => [r.agent + "/" + r.run, r])), all = oneScale(some.map((x) => pastScale(x, byRun)).filter(Boolean), pastW());
    const seen = some.flatMap(turnsOf).map((t) => byRun.get(t.agent + "/" + t.run)).filter(Boolean);
    put($("x-lg"), all?.under ? h("p", { class: "mu" }, `A bar is as long as its run took. Those of less than ${long(Math.ceil(all.under / 1000) * 1000)} are drawn longer, so that they can be read.`) : null, legendH(seen.some((r) => r.lease_taken), seen.some((r) => pieces(r, d.configs.get(r.agent)).some((q) => q.c === "re" && !q.stayed))));
    put($("x-rd"), some.length ? some.map((x) => pastH(g, x, d, byRun, all)) : h("p", { class: "none" }, d.since ? `None since ${at(d.since)}.` : "No member has had one yet."));
    const end = L.length > older ? {} : { tabindex: "-1", "data-keep": "more" }; // as in restH
    put($("x-more"), h("p", { class: "rest" }, L.length > older ? h("button", { class: "btn sm", type: "button", "data-act": "more", "data-keep": "more" }, "Older") : null,
      L.length > older ? h("small", {}, "Back to " + at(some.at(-1).at)) : L.length && !d.since ? h("small", end, "That is the end of the list") : null),
    d.since && !(L.length > older && some.at(-1).at >= d.since) ? h("p", { class: "mu", ...end }, `Complete since ${at(d.since)}. What is older and not here is on the pages of its members and schedules.`) : null);
    const checks = checksH(g, d.configs), times = leaseLog(g, d.runs), last = times.filter((x) => !x.why)[39], log = times.filter((x) => !last || x.t >= last.t), rest = times.length > log.length, since = d.lease && !(rest && log.at(-1).t >= d.lease) && `omplete since ${at(d.lease)}.`;
    put($("x-kn"), rest ? "The latest 40 times" + (since ? ", c" + since : ".") : since ? "C" + since : null);
    $("x-kn").hidden = !rest && !since;
    $("x-ck").hidden = !checks;
    put($("x-pc"), checks);
    put($("x-kl"), log.length ? log.map((x) => h("tr", {}, h("td", { class: "nw", title: full(x.t) }, at(x.t)), h("td", {}, agentA(x.r.agent)), h("td", {}, x.what, x.why ? [h("br"), h("small", {}, x.why)] : null), h("td", {}, runA(x.r.agent, x.r.run), byHand(x.r.job) && x.r.by ? h("small", {}, ", by " + byWhom(x.r.by)) : null))) : h("tr", {}, h("td", { colspan: 4, class: "none" }, d.lease ? "None of these runs had it." : "No member has had it yet.")));
  },
};

// ---------- schedules ----------
const stateOf = (name) => D.status.find((s) => s.name === name) || {};
const mine = () => Intl.DateTimeFormat().resolvedOptions().timeZone;
const abroad = () => !!D.zone && D.zone !== mine(); // the server's clock is not the browser's
// Of a freeze: its days, which are the server's, and the one that a time is in.
const freezeT = (f) => { const [from, to] = [f.from, f.to].map((d) => day(new Date(d + "T12:00"), {})); return (f.from === f.to ? "on " + from : `from ${from} to ${to}`) + (abroad() ? ", " + D.zone : ""); };
const dot = (text) => text.replace(/[^.!?…]$/, "$&."); // of what a person wrote, which may have one
const freezeAt = (t) => { const d = onServer(t).slice(0, 10); return D.freezes.find((f) => f.from <= d && d <= f.to); };
const zoned = (text) => (abroad() ? text.replace(/\b\d\d:\d\d(-\d\d:\d\d)?\b/g, "$& " + D.zone) : text);
const yours = () => (abroad() ? ", your time" : ""); // after a time that somebody gave by the server's clock
const zoneH = () => (abroad() ? h("small", { title: "Schedules go by the server's time zone. Other times here are in yours, " + mine() }, " ", D.zone.split("/").map((x, i) => [i ? ["/", h("wbr")] : null, x])) : null);
const WEEK = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"];
// The days as words: "every day", "Wed, Sat", or "Mon–Fri" for three or more in a row.
function daysT(days) {
  if (!days?.length || days.length === 7) return "every day";
  const rows = [];
  WEEK.forEach((d, i) => { if (!days.includes(d)) return; if (i && days.includes(WEEK[i - 1])) rows.at(-1).push(cap(d)); else rows.push([cap(d)]); });
  return rows.map((r) => (r.length > 2 ? `${r[0]}–${r.at(-1)}` : r.join(", "))).join(", ");
}
const whenH = (sc) => [h("span", { class: "nw dy" }, daysT(sc.days)), " ", h("span", { class: "nw" }, sc.at || sc.window.replace("-", "–"), zoneH())];
const targetH = (t) => (t.startsWith("group:") ? [h("small", {}, "group "), groupA(t.slice(6))] : agentA(t));
const onH = (sc) => [sc.targets.slice(0, 4).map((t, i) => [i ? h("br") : null, targetH(t)]), sc.targets.length > 4 ? [h("br"), h("small", {}, `and ${sc.targets.length - 4} more`)] : null];
const some = (names) => (names.length > 5 ? `${names.slice(0, 4).join(", ")} and ${names.length - 4} more` : and(names)); // of up to 100
const blockedBy = (st) => some(st.blocked.failed.map((f) => host(f.agent)));
// When a schedule starts next, by itself or because a person asked for a run then.
const askedRun = (st) => (st.once && !st.once_off ? st.once : null); // the run that a person asked for, if it is to be made
const soonest = (st) => Math.min(st.next || Infinity, askedRun(st)?.start || Infinity);
// When it starts next, and who asked for that if it is not by itself.
const nextT = (st, mark) => [at(soonest(st)), mark ? h("small", {}, yours()) : null, askedRun(st)?.start === soonest(st) ? [", ", h("small", {}, `asked for by ${askedRun(st).by}`)] : st.frozen && !mark ? [", ", h("small", {}, "after a freeze")] : null];
// links is for wherever it is not in a link itself, as in the search: here on the schedule's own page, and q for its run's address.
function whenNext(st, links) {
  const F = st.blocked?.failed || [], one = F.length === 1 && F[0].run && runHref(F[0].agent, F[0].run); // of more than one, the schedule has them all
  const blocked = st.blocked && linkH(links && (one || (!links.here && schedHref(st.name))), S("bad", "Blocked", F.length ? "by " + blockedBy(st) : "", st.paused && !st.going ? ", and paused" : ""));
  if (st.going) return [linkH(links && srunHref(st.name, st.going) + (links.q || ""), S("run", "Running", st.going_since ? ["for ", forH(st.going_since)] : null)), blocked ? [" ", blocked] : null];
  const once = askedRun(st) && !links?.here ? h("small", {}, `, runs once ${at(askedRun(st).start)}`) : null; // its own page has a note for it
  if (blocked) return [blocked, once];
  return st.paused ? [S("idle", "Paused", st.paused.until ? "until " + at(st.paused.until) + (links?.here ? yours() : "") : null), once] : soonest(st) < Infinity ? nextT(st, links?.here) : h("small", {}, "none");
}
// One line of a change, such as "added lb-nightly: patch on group:lb, every day at 02:00".
function whatH(line) {
  const [, verb, name, rest] = /^(added|changed|removed) ([a-z][^\s:]*)([^]*)$/.exec(line) || [];
  return verb ? [verb, " ", h("b", {}, schedA(name)), zoned(rest)] : zoned(line);
}
// The line of a freeze has its reason, which is mostly the change's too.
const reasonIn = (text, reason) => !reason || (/(^|; )froze /.test(text) && (text + "; ").includes(`: ${reason}; `));
const changeH = (c) => h("li", {}, h("small", {}, at(c.at)), h("span", {}, h("b", {}, c.by), " ", c.what.map((w, i) => [i ? h("br") : null, whatH(w)]), reasonIn(c.what.join("; "), c.reason) ? null : [h("br"), h("small", {}, c.reason)]));
// The changes of one schedule: their lines name it.
const changesIn = (p) => listOf(p, "changes", "/schedules/changes", []);
const changesOf = (all, name, also) => all.map((c) => ({ ...c, what: c.what.filter((w) => w.split(" ", 2)[1]?.replace(/:$/, "") === name || also?.(w)) })).filter((c) => c.what.length);
// Those and the freezes since it is there, as they are why it did not run.
function changesFor(all, name) {
  const since = changesOf(all, name).findLast((c) => c.what.some((w) => w.startsWith("added ")))?.at || 0;
  return changesOf(all.filter((c) => c.at >= since), name, (w) => /^\w+ \d{4}-\d\d-\d\d\b/.test(w));
}
// Who did not pass: the names of those that went wrong, or else of the worst there are, with what became of them; and of the others how many.
function notPassed(L) {
  const of = Object.entries(Object.groupBy(L, (x) => (res(x.state)[0] === "bad" ? "" : saysOf(x.state).toLowerCase()))).sort(([, [x]], [, [y]]) => RANK[res(x.state)[0]] - RANK[res(y.state)[0]]);
  return of.map(([word, X], i) => [i ? X.length : X.length > 3 ? `${X.slice(0, 2).map((x) => host(x.agent)).join(", ")} and ${X.length - 2} more` : and(X.map((x) => host(x.agent))), word].filter(Boolean).join(" ")).join(", ");
}
// What the schedules do in the next days. The server reads runs of all their agents for it, so it is asked again only when a schedule has changed or has started.
async function comingIn(p) {
  const key = JSON.stringify([D.doc, D.freezes, D.status.map((s) => [s.name, s.next, s.going, s.paused?.at, s.paused?.until, !!s.blocked, s.once?.start, s.once_off])]);
  if (p.upOf === key || (p.upWhy && Date.now() < p.upNot)) return;
  p.upOf = key;
  p.upNot = Date.now() + 60_000; // so long it does not ask again if this fails
  const got = await api("/schedules/coming").catch((e) => e), bad = got instanceof Error;
  if (cur !== p || p.upOf !== key) return;
  if (got instanceof SignedOut) return signIn(got.canSignIn);
  Object.assign(p, bad ? { upOf: "", upWhy: got.message } : { up: got, upWhy: "" });
  redraw();
}
const UP = 40; // so many starts show at once
function comingDraw(p) {
  const { starts: all = [] } = p.up || {}, why = p.upWhy, L = p.all ? all : all.slice(0, UP);
  put($("x-ch"), "Coming up", all.length || why || !p.up ? h("small", {}, ` the next ${p.up?.days || 7} days${abroad() ? ", your time" : ""}`) : null);
  put($("x-up"), why ? h("p", { class: "mu" }, `The server cannot say it now: ${why}.`) : null,
    L.length ? h("table", { class: "stack up" }, th("When", "Schedule", "Runs", "On", "Usually takes", ""), Object.values(Object.groupBy(L, (c) => dayKey(c.at))).map((of) => h("tbody", {},
      h("tr", { class: "dy" }, h("th", { colspan: 6, scope: "rowgroup" }, cap(day(of[0].at)))),
      of.map((c) => h("tr", { "data-h": schedHref(c.schedule), class: c.off ? "off" : null }, h("td", { class: "nw", "data-l": "When" }, hm(c.at), c.until ? h("small", {}, " until ", dayStart(c.at) === dayStart(c.until) ? "" : day(c.until) + " ", hm(c.until)) : null),
        h("td", { class: "nw", "data-l": "Schedule" }, schedA(c.schedule)), h("td", { class: "nw", "data-l": "Runs" }, c.job), h("td", { class: "nw", "data-l": "On" }, plural(c.agents, "agent")), h("td", { class: "nw", "data-l": "Usually" }, c.usually ? took(c.usually) : h("small", {}, "unknown")),
        h("td", { class: "wy" }, c.off ? S(c.off === "blocked" ? "bad" : "idle", cap(c.off), "it starts nothing") : null, c.by ? h("div", {}, h("small", {}, `asked for by ${c.by}`)) : null, c.late ? h("div", {}, S("warn", "May be too long", `it has taken up to ${took(c.most)}, so the last agents may not get their turn ${c.freeze ? "before the freeze begins" : "in the window"}`)) : c.freeze && !c.off ? h("div", {}, h("small", {}, "a freeze begins then: agents that still wait are skipped")) : null, (c.overlaps || []).map((o) => h("div", {}, overlapH(c, o))), c.more_overlaps ? h("div", {}, h("small", {}, `and ${c.more_overlaps} more overlaps`)) : null)))))) : why ? null : h("p", { class: "mu" }, p.up ? "No schedule starts anything." : "Asking the server…"));
  const more = all.slice(L.length), warned = more.filter((c) => c.late || c.overlaps).length;
  if (more.length) $("x-up").append(h("p", { class: "rest" }, h("button", { class: "btn sm", type: "button", "data-act": "upall" }, `Show all ${all.length} starts`), warned ? h("small", {}, ` ${warned} more with a warning`) : null));
}
const overlapH = (c, o) => {
  const run = o.run && h("a", { href: srunHref(o.schedule, o.run) }, srunT(o.schedule, o.run));
  const list = (L, more, one) => L.map((x, i) => [i ? (i === L.length - 1 && !more ? " and " : ", ") : "", one(x)]).concat(more ? [` and ${more} more`] : []);
  if (o.schedule === c.schedule) return S("warn", "May be missed", run || `its run at ${hm(o.at)}`, run ? " is running now, and usually still is then" : " usually still goes on then");
  return S("warn", "Overlap", run || schedA(o.schedule), run ? " is running now, and usually still is then" : o.at === c.at ? " starts at the same time" : " usually still goes on then", o.agents ? [", also on ", list(o.agents, o.more_agents, (a) => h("a", { href: agentHref(a) }, host(a))), o.agents.length > 1 ? ", which refuse it while that runs there" : ", which refuses it while that runs there"] : "",
    o.groups ? [o.agents ? "; and on others of group " : ", on others of group ", list(o.groups, o.more_groups, groupA), ": deferred while one of them has the lease"] : "");
};
PAGES.schedules = {
  nav: "schedules",
  title: () => "Schedules",
  load: (p) => { comingIn(p); return changesIn(p); }, // the page does not wait for it, as it can take the server long
  frame: () => [h("header", { class: "hd" }, h("h1", {}, "Schedules"), h("div", { class: "acts", id: "x-acts" })), h("div", { id: "x-ban" }), h("div", { class: "tw mt" }, h("table", { class: "stack sch" }, th("Schedule", "Runs", "On", "When", "Last run", abroad() ? "Next, your time" : "Next"), h("tbody", { id: "x-b" }))), h("h2", { id: "x-ch" }), h("div", { class: "tw", id: "x-up" }), h("h2", {}, "Changes"), h("ul", { class: "feed", id: "x-hi" }), h("div", { id: "x-rest" })],
  draw: (p, L) => {
    comingDraw(p);
    put($("x-acts"), btn("Freeze…", "freeze", {}, barred()), linkBtn("New schedule", "#/new-schedule"));
    const on = (f) => f.from === D.frozen?.from && f.to === D.frozen.to;
    const F = D.freezes.map((f) => noteWith(btn("Remove…", "unfreeze", { from: f.from, to: f.to }, barred(), "sm"), "", h("b", {}, `Freeze ${freezeT(f)}`), `: ${dot(f.reason)}`, on(f) ? " No schedule starts anything by itself now." : "")), few = F.length > 3 ? 2 : 3;
    put($("x-ban"), F.slice(0, few), F.length > few ? h("details", { id: "x-fr", open: !!$("x-fr")?.open }, h("summary", {}, `${F.length - few} more freezes`), F.slice(few)) : null,
      D.warnings.length ? note("warn", h("b", {}, "This may not go as meant:"), h("ul", {}, D.warnings.map((w) => h("li", {}, w)))) : null);
    // Those that need somebody first, then what runs, and what comes next.
    const rank = (s) => (s.blocked ? 0 : s.going ? 1 : s.paused ? 4 : s.next ? 2 : 3), order = (a, b) => rank(a) - rank(b) || (rank(a) === 2 ? soonest(a) - soonest(b) : 0);
    put($("x-b"), D.doc.length ? [...D.doc].sort((a, b) => order(stateOf(a.name), stateOf(b.name))).map((sc) => {
      const st = stateOf(sc.name), l = st.last;
      return row(schedHref(sc.name), h("td", { class: "nw" }, h("a", { href: schedHref(sc.name) }, h("b", {}, sc.name))), h("td", { class: "nw", "data-l": "Runs" }, sc.job), h("td", { "data-l": "On" }, onH(sc)), h("td", { class: "wn", "data-l": "When" }, whenH(sc)),
        h("td", { "data-l": "Last run" }, l ? h("a", { href: srunHref(sc.name, l.n), title: l.summary }, S(...res(l.result).slice(0, 2), l.not_passed?.length ? notPassed(l.not_passed) + ", " : "", agoH(l.ended))) : h("small", {}, "never")), h("td", { class: "nw", "data-l": "Next" }, whenNext(st, {})));
    }) : h("tr", {}, h("td", { colspan: 6, class: "none" }, "There are none yet.")));
    put($("x-hi"), L.all.slice(0, L.shown).map(changeH));
    put($("x-rest"), restH(L));
  },
};
// With many agents, a choice shows only those that did not pass. In the address it is ?only=not-passed.
const passed = (t) => GOOD.includes(t.state), over = (t) => !["waiting", "asking", "running"].includes(t.state);
const onlyIn = (q) => q.get("only") === "not-passed";
const onlyH = (q, n, text) => (n > 40 || onlyIn(q) ? h("select", { class: "f", id: "x-only", "data-keep": "x-only", "aria-label": "Which agents" }, [["", `All ${plural(n, "agent")}`], ["not-passed", text]].map(([k, t]) => h("option", { value: k, selected: onlyIn(q) === !!k }, t))) : null);
// What a list of only those that did not pass says when it has none.
const allPassed = (turns, where = "") => (turns.some(over) ? cap(`${where}each that ended has passed.`) : "None has ended yet.");
// The start that it skips, if that is still to come: afterwards it stands there until the next one.
const skipsOne = (st) => st.skipped?.start > Date.now();
const skipWhy = (st) => (st.blocked ? "It is blocked, so it starts nothing by itself" : st.paused && !st.paused.until ? "It is paused, so it starts nothing by itself" : skipsOne(st) ? `It skips its start ${at(st.skipped.start)} already. For more than one, pause it until a time` : "");
PAGES.schedule = {
  nav: "schedules",
  title: (p) => p.schedule,
  load: async (p) => {
    const sc = D.doc.find((x) => x.name === p.schedule);
    const [R, C] = await Promise.all([listOf(p, "sruns", `/schedules/${enc(p.schedule)}/runs`, []).catch((e) => { if (e.status === 404) return null; throw e; }), changesIn(p)]);
    if (!sc && !R?.all.length && !changesOf(C.all, p.schedule).length) throw new Error(`There is no schedule ${p.schedule}.`);
    await Promise.all(failedOf(p.schedule).slice(0, 10).map((a) => config(a).catch(() => null))); // whether it takes the job from here
    return { sc, R, C };
  },
  frame: (p) => [crumbs(h("a", { href: "#/schedules" }, "Schedules")), h("header", { class: "hd" }, h("div", {}, h("h1", {}, p.schedule), h("div", { class: "sub", id: "x-d" })), h("div", { class: "acts", id: "x-acts" })), h("div", { id: "x-ban" }),
    h("div", { class: "hd2" }, h("h2", {}, "Last runs by agent"), h("div", { id: "x-on" })), h("div", { class: "tw", id: "x-tw" }, h("table", { class: "mx", id: "x-mx" }, h("thead", { id: "x-mh" }), h("tbody", { id: "x-mb" }))), h("div", { id: "x-more" }), h("h2", {}, "Changes"), h("ul", { class: "feed", id: "x-hi" }), h("div", { id: "x-rest" })],
  draw: (p, { sc, R, C }) => {
    const st = stateOf(p.schedule), L = R ? R.all.slice(0, R.shown) : [], changes = (sc ? changesFor : changesOf)(C.all, p.schedule);
    put($("x-d"), sc ? [h("span", {}, h("small", {}, "job "), sc.job), h("span", {}, whenH(sc)), h("span", {}, `${sc.at_once || 1} at a time${sc.wait ? `, ${sc.wait} between two` : ""}`), h("span", {}, st.going || st.blocked || st.paused ? null : h("small", {}, "next "), whenNext(st, { here: true })), st.going && soonest(st) < Infinity && !st.blocked && !st.paused ? h("span", {}, h("small", {}, "next "), nextT(st, true)) : null, sc.stop_on_failure === false ? h("small", {}, "continues if an agent fails") : null] : null);
    put($("x-acts"), sc ? [st.paused ? btn("Resume", "sresume", { s: sc.name }, barred()) : btn("Pause", "spause", { s: sc.name }, barred()),
      btn("Skip next…", "sskip", { s: sc.name }, barred() || skipWhy(st)),
      btn("Run now…", "srun", { s: sc.name }, barred() || (st.blocked ? `The schedule is blocked by ${blockedBy(st)}. The note below says what to do` : "") || (st.going && st.once ? `It is running now, and takes one run at another time: ${onceT(sc.name)}` : "")), linkBtn("Edit", schedHref(sc.name) + "/edit"), linkBtn("Duplicate", "#/new-schedule?of=" + enc(sc.name))] : null);
    put($("x-ban"),
      sc ? null : note("", h("b", {}, "Removed."), changes[0] ? ` ${at(changes[0].at)}, by ${changes[0].by}: ${changes[0].reason}` : ""),
      st.blocked ? noteWith(sc ? btn("Resume anyway…", "sanyway", { s: sc.name }, barred(), "sm") : null, "bad", h("b", {}, "Blocked"), " since " + at(st.blocked.at), h("ul", {}, st.blocked.failed.map((f) => h("li", {}, agentA(f.agent), ": ", f.why, f.run ? [". ", h("a", { href: runHref(f.agent, f.run) }, h("u", {}, "See the output"))] : null, sc ? againH(f.agent, sc.job) : null))),
        `Nobody can start a run of the schedule until ${sc ? sc.job : "its job"} succeeds on ${st.blocked.failed.length === 1 ? blockedBy(st) : "each"}, resumed or in a new run. One with nothing to do or a reboot pending is not enough.`) : null,
      st.paused ? note("", h("b", {}, "Paused"), pausedT(st.paused), st.paused.until && st.next && !st.blocked && !st.frozen ? h("p", {}, `By itself it starts again ${at(st.next)}${yours()}.`) : null) : null,
      sc && st.frozen ? note("", h("b", {}, `Freeze ${freezeT(st.frozen)}`), `: ${dot(st.frozen.reason)}`, st.next && !st.blocked && (!st.paused || st.paused.until) ? ` By itself it starts again ${at(st.next)}${yours()}.` : "") : null,
      sc && skipsOne(st) ? noteWith(btn("Undo", "sunskip", { s: sc.name }, barred(), "sm"), "", h("b", {}, `It skips its start ${at(st.skipped.start)}${yours()}`), `, by ${st.skipped.by}: ${st.skipped.reason}`) : null,
      sc && st.once ? noteWith(btn("Undo", "suncall", { s: sc.name }, barred(), "sm"), st.once_off ? "warn" : "", h("b", {}, st.once_off ? `It does not run ${at(st.once.start)}${yours()}, as ${st.once_off === "frozen" ? "that day" : "it"} was ${st.once_off} after ${st.once.by} asked for that` : `It runs once ${at(st.once.start)}${yours()}`), st.once_off ? `: ${st.once.reason}` : `, asked for by ${st.once.by}: ${st.once.reason}`) : null,
      st.missed && (st.missed.by || !st.blocked) && st.missed.start > (st.last_start || 0) ? note("warn", h("b", {}, st.missed.by ? `It did not make the run that ${st.missed.by} had asked for` : "It did not start"), `${st.missed.by ? "," : ""} ${at(st.missed.start)}${yours()}: ${st.missed.why}`) : null,
      D.warnings.filter((w) => w.startsWith(`schedule ${p.schedule}:`)).map((w) => note("warn", cap(w.slice(`schedule ${p.schedule}: `.length)))));
    const now = sc ? D.agents.filter((a) => (a.next || []).some((n) => n.schedule === sc.name)).map((a) => a.name) : [];
    const order = [...new Set([...(sc ? sc.targets.flatMap((t) => (t.startsWith("group:") ? D.groups.find((g) => g.name === t.slice(6))?.members || [] : [t])) : []), ...now, ...L.flatMap((r) => r.agents.map((t) => t.agent))])];
    // There can be a hundred thousand turns: so each is found at once, and is one element.
    const turns = L.map((r) => new Map(r.agents.map((t) => [t.agent, t]))), only = onlyIn(p.q), some = only ? order.filter((a) => turns.some((T) => { const t = T.get(a); return t && over(t) && !passed(t); })) : order;
    put($("x-on"), onlyH(p.q, order.length, "Only those that did not pass in one of these"));
    put($("x-mh"), h("tr", {}, h("th", {}), L.length ? L.map((r) => h("th", {}, h("a", { href: srunHref(r.schedule, r.n) + (only ? "?only=not-passed" : "") }, "#" + r.n, h("br"), date(r.started)))) : h("th", {}, "never run")));
    put($("x-mb"), some.length || !only ? some.map((a) => h("tr", {}, h("td", {}, agentA(a), agentOf(a)?.group ? [" ", h("small", { class: "of" }, "group " + agentOf(a).group)] : null), L.map((r, i) => {
      const t = turns[i].get(a);
      if (!t) return h("td", { title: "Not in it then" });
      const [c] = res(t.state);
      return h("td", {}, h("a", { class: c, href: t.run ? runHref(a, t.run) : `${srunHref(r.schedule, r.n)}?agent=${enc(a)}${only ? "&only=not-passed" : ""}`, title: `${host(a)}: ${saysOf(t.state)}${t.note ? ", " + t.note : ""}` }, c === "run" ? ic(c) : null));
    }))) : h("tr", {}, h("td", { class: "none", colspan: L.length + 1 }, allPassed(L.flatMap((r) => r.agents), L.length > 1 ? `in these ${L.length} runs, ` : "in this run, "))));
    // The names stay at the left when the runs scroll: so what gets the focus stops beside them.
    $("x-tw").style.scrollPaddingLeft = $("x-mh").firstChild.firstChild.offsetWidth + 8 + "px";
    put($("x-more"), R ? restH(R) : null);
    if (R?.asked && !R.busy) { // the ones that came are at its end
      R.asked = false;
      $("x-tw").scrollLeft = $("x-tw").scrollWidth;
    }
    put($("x-hi"), changes.length || !C.more ? changes.slice(0, C.shown).map(changeH) : h("li", {}, h("span"), h("span", { class: "mu" }, `None since ${backTo(C)}.`)));
    put($("x-rest"), restH(C, changes));
  },
};
PAGES.srun = {
  nav: "schedules",
  title: (p) => cap(srunT(p.schedule, p.n)),
  load: async (p) => {
    const d = await api(`/schedules/${enc(p.schedule)}/runs/${p.n}`);
    const few = new Set(PAGES.srun.shows(p, d.run).map((t) => t.agent)), configs = new Map(await Promise.all([...new Set(d.runs.map((r) => r.agent))].filter((a) => few.has(a)).map(async (a) => [a, await config(a)])));
    const said = new Map(await Promise.all(d.runs.filter((r) => few.has(r.agent) && r.result === "blocked").slice(0, 4).map(async (r) => [r.agent, await saidIn(r.agent, r.run, failedAt(r))])));
    return { r: d.run, runs: d.runs, configs, said };
  },
  frame: (p) => {
    const g = p.q.get("group");
    return [g ? crumbs(h("a", { href: "#/groups" }, "Groups"), groupA(g)) : crumbs(h("a", { href: "#/schedules" }, "Schedules"), schedA(p.schedule)),
      h("header", { class: "hd" }, h("div", {}, h("h1", {}, cap(srunT(p.schedule, p.n))), h("div", { class: "sub", id: "x-m" })), h("div", { class: "acts", id: "x-acts" })), h("div", { id: "x-ban" }), h("div", { id: "x-lg" }), h("div", { id: "x-ls" }), h("details", { open: true }, h("summary", {}, "Log"), h("table", { class: "lgt" }, h("tbody", { id: "x-log" })))];
  },
  // As seen from a group: only its members, and a link to the rest.
  turns: (p, r) => r.agents.filter((t) => !p.q.get("group") || t.group === p.q.get("group")),
  shows: (p, r) => PAGES.srun.turns(p, r).filter((t) => !onlyIn(p.q) || (over(t) && !passed(t))),
  // What happened in it, in order: [when, agent, what], and of the schedule itself without an agent. few: the agents to say it of.
  log: (r, runs, configs, few) => {
    const all = [[r.started, null, `${cap(srunT(r.schedule, r.n))} started${r.by ? `, ${r.asked ? "asked for " : ""}by ${r.by}${inFreezeT(r)}: ${r.reason}` : ", at its time"}: ${r.settings.job} on ${plural(r.agents.length, "agent")}`]], P = [];
    if (r.stopped) all.push([r.stopped.at, null, `Stopped by ${r.stopped.by}: ${r.stopped.reason}`]);
    for (const t of r.agents) {
      const L = few.includes(t.agent) ? all : [], run = runs.find((x) => x.agent === t.agent && x.run === t.run), word = saysOf(t.state).toLowerCase();
      if (t.started && !run) L.push([t.started, t.agent, t.run ? `${runT(t.run)} started` : `is asked for ${r.settings.job}`]);
      if (t.started) P.push(run ? spanOf({ ...run, ended: run.ended || t.ended }) : [t.started, t.ended || Date.now()]);
      if (run) {
        if (run.lease_taken) L.push([run.lease_taken, t.agent, "gets the lease: every other member says yes"]);
        for (const p of pieces({ ...run, ended: run.ended || t.ended }, configs.get(t.agent))) {
          const d = took(p.to - p.from);
          L.push([p.from, t.agent, h("a", { href: runHref(t.agent, t.run) + "?step=" + enc(p.name) }, p.name), p.c === "run" ? [" runs, for ", forH(p.from)] : p.c === "bad" ? h("span", { class: "s bad" }, ` failed after ${d}`) : p.stayed ? ` was ${p.stayed}` : ` took ${d}`]);
        }
        if (run.lease_over) L.push([run.lease_over, t.agent, "gives the lease back"]);
      }
      if (t.ended) L.push([run?.ended || t.ended, t.agent, h("b", {}, cap(word)), run ? ` after ${took((run.ended || t.ended) - run.started)}` : "", t.note && !["ok"].includes(res(t.state)[0]) ? ": " + t.note : run?.summary ? ": " + run.summary : ""]);
      else if (t.state === "skipped") L.push([r.stopped?.at || r.ended || r.started, t.agent, `skipped${t.note ? ": " + t.note : ""}`]);
    }
    const wait = waitOf(r.settings);
    if (P.length) for (const g of scaleOf(P, { wait }).gaps) if (g.waits) all.push([g.from, null, `Waits ${long(g.to - g.from)} before the next agent, as the schedule says`]);
    // Nobody runs now, and somebody will: that is the wait, or the moment before the next one starts.
    const over = P.length ? Math.max(...P.map((x) => x[1])) : 0;
    if (wait && over && !r.ended && !r.stopped && r.agents.every((t) => t.ended || !t.started) && r.agents.some((t) => t.state === "waiting")) all.push([over, null, `Waits ${long(wait)} before the next agent, as the schedule says, until ${hms(over + wait)}`]);
    if (r.ended) all.push([r.ended, null, `It ended: ${r.summary || res(r.result)[1]}`]);
    return all.map((x, i) => [x, i]).sort(([a, i], [b, j]) => a[0] - b[0] || i - j).map(([[t, a, ...what]]) => h("tr", { class: a ? null : "w" }, h("td", { class: "nw", title: full(t) }, hms(t)), h("td", { title: a }, a ? host(a) : ""), h("td", {}, what)));
  },
  at: () => document.querySelector(".ln.here")?.scrollIntoView({ block: "center" }),
  draw: (p, { r, runs, configs, said }) => {
    const T = PAGES.srun.turns(p, r), few = PAGES.srun.shows(p, r), part = T.length < r.agents.length;
    const [c, word] = res(r.ended ? r.result : "running"), okN = T.filter((t) => res(t.state)[0] === "ok").length;
    put($("x-m"), h("span", {}, h("small", {}, "job "), r.settings.job), h("span", {}, S(c, word, r.ended ? `${okN} of ${T.length} passed` : doneT(T))), h("b", {}, r.ended ? took(r.ended - r.started) : forH(r.started)), h("small", { id: "x-wt" }),
      h("small", {}, at(r.started), r.by ? `, ${r.asked ? `asked for ${at(r.asked)} ` : ""}by ${r.by}${inFreezeT(r)}: ${r.reason}` : ", at its time"), part ? h("a", { href: srunHref(p.schedule, p.n) }, h("u", {}, `All ${r.agents.length} agents`)) : null);
    put($("x-acts"), r.ended ? null : !r.stopped ? btn("Stop this run…", "sstop", { s: r.schedule, n: r.n }, barred(), "red") : btn("Stop waiting…", "sforget", { s: r.schedule, n: r.n }, barred(), "red"));
    put($("x-ban"), r.stopped ? note("", h("b", {}, "Stopped"), ` ${at(r.stopped.at)}, by ${r.stopped.by}: ${r.stopped.reason}`) : null, (r.notes || []).map((n) => note("warn", cap(n))));
    const items = T.map((t) => {
      const run = runs.find((x) => x.agent === t.agent && x.run === t.run), lost = t.state === "lost";
      const one = run && lost && !run.ended ? { ...run, ended: t.ended } : run;
      return { agent: t.agent, here: t.agent === p.q.get("agent"), run: one, span: one ? spanOf(one) : t.started ? [t.started, t.ended || Date.now()] : null, config: configs.get(t.agent), said: said.get(t.agent), state: t.state,
        more: t.state === "failed" && t.note ? cap(t.note) + "." : null, note: t.state === "waiting" ? waitsT(agentOf(t.agent), r.settings.job) : run && lost ? cap(t.note || "") : `${saysOf(t.state)}${t.note ? ": " + t.note : ""}` };
    });
    const wait = waitOf(r.settings), scaleIn = (L) => { const on = L.flatMap((x) => (x.span ? [x.span] : [])); return on.length ? scaleOf(on, { wait }) : null; }, scale = scaleIn(items), seen = items.filter((x, i) => few.includes(T[i]));
    put($("x-wt"), scale?.waited ? `${took(scale.to - scale.from - scale.waited)} of work, ${long(scale.waited)} of waiting` : null);
    const Q = seen.flatMap((x) => (x.run ? pieces(x.run, x.config) : []));
    put($("x-lg"), h("div", { class: "topl" }, legendH(Q.some((q) => q.key), Q.some((q) => q.c === "re" && !q.stayed)) || h("span"),
      h("div", { class: "ch" }, onlyH(p.q, T.length, "Only those that did not pass"), scaleIn(seen)?.gaps.length ? h("button", { class: "btn sm", type: "button", "data-act": "scale" }, toScale ? "Shorten the wait" : "Show the wait to scale") : null)));
    put($("x-ls"), seen.length ? lanesH(seen, wait) : h("p", { class: "none" }, allPassed(T)));
    put($("x-log"), PAGES.srun.log(part ? { ...r, agents: T } : r, runs, configs, few.map((t) => t.agent)));
  },
};

// ---------- doing something ----------
// Every change is asked for in a dialog, with its reason, and the API says whether it is done. The server wants a second
// factor for it, once a session: what was being asked for is kept in this tab while the provider asks for that, and is
// there again when the person is back. It is not done by itself then: the person still says yes to it.

let ME = { role: "viewer", changes: false }; // who looks, as /me says

// barred is why this person cannot change anything here, or nothing.
const barred = (role) => (ME.role === "viewer" ? "Viewers cannot change anything" : role === "admin" && ME.role !== "admin" ? "Only an admin can"
  : ME.changes || ME.second_factor ? "" : "Here people can only look, as the server has no second factor set up. upkeepctl with an API token can change it");
const btn = (label, act, data, why, c = "") => h("button", { class: `btn ${c}`.trim(), type: "button", "data-act": act, ...Object.fromEntries(Object.entries(data).map(([k, v]) => ["data-" + k, v])), disabled: !!why, title: why || null }, label);
const linkBtn = (label, href) => (barred() ? h("button", { class: "btn", type: "button", disabled: true, title: barred() }, label) : h("a", { class: "btn", href }, label));
// runWhy is why an agent cannot be asked for a job now, as far as the page can tell; the agent decides.
function runWhy(a, c, j) {
  const job = jobIn(c, j);
  if (barred()) return barred();
  if (a.quarantined) return "It is quarantined";
  if (!a.connected) return "It is not connected";
  if (!job) return c?.config ? `Its config has no job ${j}` : "Its config is not known yet";
  if (!job.remote) return "Only root on the machine may start it, says the agent's config";
  if (job.lease && a.status === "blocked") return "It is blocked";
  if (job.lease && a.outside) return `None of the members of group ${a.differs_in} names it`;
  return job.lease && a.differs_in ? `The members of group ${a.differs_in} have ${differsT(a.differs_in)}` : "";
}
const failedOf = (s) => (stateOf(s).blocked?.failed || []).map((f) => f.agent).filter(agentOf);
// againH is how to have the job succeed on an agent that blocks a schedule: from here if the agent would take it, or on the machine if it is blocked itself.
function againH(a, j) {
  const x = agentOf(a), c = CONFIGS.get(a);
  if (x?.status === "blocked") return ". The agent's page says what to run there";
  return x && c && !runWhy(x, c, j) ? [" ", runBtn(x, c, j, `Run ${j}…`, "sm")] : null;
}
// nowH is what a run of schedule s would do now, as the server says it: who runs its job, by name, and then the others, each with its
// reason. One that gets no lease is not one of those on which nothing happens: its run starts, and does the steps before that. WHY says a reason that is another one for each agent, where many of them are folded together.
const WHY = { member: "no lease, because of another member", differs: "no lease, as their groups' configs or keys differ", outside: "no lease, as their groups leave them out", lease: "no run may have the lease now", window: "outside the window in their config", away: "not connected", "many starts": "too many starts in the last hour" };
function nowH(s, x) {
  const of = (turn) => x.agents.filter((t) => t.turn === turn), runs = of("runs"), may = of("may"), part = of("no lease"), not = x.agents.filter((t) => !["runs", "may", "no lease"].includes(t.turn)), many = x.agents.length;
  const names = (L) => (L.length > 10 ? h("details", {}, h("summary", {}, plural(L.length, "agent")), L.map((t) => host(t.agent)).join(", ")) : h("b", {}, and(L.map((t) => host(t.agent)))));
  const each = (T) => h("li", {}, names(T), " ", h("small", {}, T[0].text, T[0].from ? `, until ${at(T[0].from)}` : ""));
  const why = (L) => h("ul", { class: "why2" }, Object.values(Object.groupBy(L, (t) => t.why)).flatMap((W) => {
    const T = Object.values(Object.groupBy(W, (t) => t.text + (t.from || "")));
    return T.length > 10 ? h("li", {}, h("details", {}, h("summary", {}, plural(W.length, "agent"), " ", h("small", {}, WHY[W[0].why] || W[0].why)), h("ul", { class: "why2" }, T.map(each)))) : T.map(each);
  }));
  if (x.going) return [h("p", {}, h("b", {}, `${cap(srunT(s, x.going))} is running now.`), " Run now is refused until that has ended.")];
  return [h("p", {}, runs.length ? ["As it is now, it runs ", h("b", {}, x.job), ` on ${runs.length === many ? (many > 1 ? "all " : "") : runs.length + " of "}${plural(many, "agent")}${runs.length > x.at_once ? `, ${x.at_once} at a time` : ""}:`] : ["As it is now, ", may.length ? "it is not known to run " : "it runs ", h("b", {}, x.job), " on ", many && may.length ? "any agent." : "no agent."]),
    runs.length ? h("div", { class: "on2" }, names(runs)) : null,
    may.length ? [h("p", {}, runs.length ? "Perhaps also on:" : "Perhaps on:"), why(may)] : null,
    part.length ? [h("p", {}, "Only its first steps, up to the one that needs the lease, on:"), why(part), h("p", { class: "mu" }, "It goes on there if the lease comes within a minute.")] : null, not.length ? [h("p", {}, "Not on:"), why(not)] : null, (x.notes || []).map((n) => h("p", {}, `It leaves out a group: ${n}.`)),
    x.outside ? h("p", {}, `Now is outside its ${x.outside}, ${[x.outside === "days" ? daysT(x.days) : "", x.window ? dash(x.window) : ""].filter(Boolean).join(" ")}${abroad() ? " " + D.zone : ""}. The run starts all the same.`) : null,
    x.off === "blocked" ? h("p", {}, h("b", {}, "The schedule is blocked,"), " so no run of it starts.") : null,
    h("p", { class: "mu" }, "Each agent decides at its turn, by what is so then.")];
}
const inFreezeT = (r) => (r.frozen ? ", also in a freeze" : ""); // of a run that no freeze ends
// What a start would pass, as the API names it, and what the dialog says of it.
const pauseWay = (what, p) => ["pause", h("b", {}, `${what} is paused`), dot(pausedT(p)), " It stays paused."];
const freezeWay = (f) => ["freeze", h("b", {}, `There is a freeze ${freezeT(f)}`), ": " + dot(f.reason)];
const runBtn = (a, c, j, label, size) => btn(label, "run", { a: a.name, j }, runWhy(a, c, j), size);

// What goes on, for whoever is about to pause something: a pause stops no run.
function goesOn(s) {
  const st = stateOf(s), left = D.agents.filter((a) => (a.next || []).some((n) => n.schedule === s && n.waits && !pauseOf(a, n.job))).map((a) => host(a.name));
  return st.going ? h("p", {}, h("b", {}, `${cap(srunT(s, st.going))} is running now and carries on.`), left.length ? ` It will still run on ${left.length > 6 ? plural(left.length, "agent") : and(left)}. To keep one out, pause the job on that agent.` : "") : null;
}
// What a schedule's run does when the schedule is deleted: it stops.
function endsNow(s) {
  const st = stateOf(s), left = D.agents.filter((a) => (a.next || []).some((n) => n.schedule === s && n.waits)).map((a) => host(a.name));
  return st.going ? h("p", {}, h("b", {}, `${cap(srunT(s, st.going))} is running now.`), " What runs on an agent now finishes", left.length ? `, and ${left.length > 6 ? plural(left.length, "agent") : and(left)} ${left.length > 1 ? "do not" : "does not"} start.` : ".") : null;
}
// The run that somebody asked for, such as "today 23:00 that ann asked for".
const onceT = (s) => { const x = stateOf(s).once; return `${at(x.start)}${yours()} that ${x.by} asked for`; };
const nextStart = (s) => { const { next: n, frozen } = stateOf(s); return n ? `Next run: ${at(n)}${frozen ? ", after a freeze" : ""}.` : ""; };
const agentDo = (a, what) => `/agents/${enc(a)}/${what}`;
const schedDo = (s, what) => `/schedules/${enc(s)}/${what}`;

// A time that a dialog asks for: at first none, then some that are so many days from now, or one of the person's own, which is offered so many
// hours from now. field has it in the request, as text by the server's clock. says is what comes of it.
const UNTIL = { field: "until", label: "Until", none: "Someone resumes it", days: [1, 7], own: "Another time…", from: 24 };
const firstFrom = (s, t) => api(`/schedules/${enc(s)}/first?from=${enc(t)}`);
// A time as the server's clock has it, such as 2026-12-30 08:00, or "" if this browser does not know its zone.
const onServer = (t) => { try { return new Intl.DateTimeFormat("sv-SE", { timeZone: D.zone, year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" }).format(t); } catch { return ""; } };

// DO is each change: the dialog's title, text and button; the API's path, or how it is sent; and what to say, or do, then.
const DO = {
  run: (a, j) => {
    const g = agentOf(a).group, on = agentOf(a).running, steps = jobIn(CONFIGS.get(a), j)?.steps || [], holder = D.agents.find((x) => x.group === g && x.name !== a && holds(x));
    return { title: `Run ${j} on ${host(a)}?`, ok: `Run ${j}`, path: `/agents/${enc(a)}/jobs/${enc(j)}/run`, way: [agentOf(a).paused && pauseWay(host(a), agentOf(a).paused), pausedAlone(agentOf(a), j) && pauseWay(`${j} on ${host(a)}`, pausedAlone(agentOf(a), j)), D.frozen && freezeWay(D.frozen)].filter(Boolean), then: ({ run }) => { location.hash = runHref(a, run); },
      body: [steps.length ? h("p", {}, steps.map(stepName).join(" → ")) : null, on ? h("p", {}, h("b", {}, `${runT(on.run)} is running on it.`), " It refuses another one until that has ended.") : null, g && steps.some((s) => s.lease) ? h("p", { class: "mu" }, `It needs the lease of group ${g}${holder ? `, which ${host(holder.name)} holds now` : ""}.`) : null] };
  },
  abort: (a, r) => {
    return { title: `Abort ${runT(r)}?`, ok: "Abort", path: agentDo(a, `runs/${enc(r)}/abort`), said: "Abort sent", then: () => { if (RV) [RV.asked, RV.refused] = [Date.now(), null]; },
      body: h("p", {}, "It stops at the step that it is at, and no other step runs.") };
  },
  // Of job j on the agent, or of all its jobs.
  pause: (a, j) => {
    const x = agentOf(a), w = (x.next || []).find((n) => n.waits && (!j || n.job === j)), on = x.running && (!j || x.running.job === j) ? x.running.run : "", own = j ? [] : pausedJobs(x), path = j ? agentDo(a, `jobs/${enc(j)}/pause`) : agentDo(a, "pause");
    return { title: `Pause ${j || "all jobs"} on ${host(a)}?`, ok: "Pause", path, said: "Paused", when: { ...UNTIL, says: async (t) => `${j && x.paused ? "This pause ends" : "Schedules include it again from"} ${at((await api("/time?at=" + enc(t))).at)}${yours()}.` },
      body: [h("p", {}, j ? `Schedules skip ${j} on ${host(a)} until then.${x.paused ? "" : " Its other jobs go on."}` : "Schedules skip it until then."), j && x.paused ? h("p", {}, h("b", {}, `${host(a)} itself is paused too`), dot(pausedT(x.paused))) : null, on ? h("p", {}, h("b", {}, `${runT(on)} is running on it now and finishes.`)) : w ? h("p", {}, h("b", {}, `${cap(srunT(w.schedule, w.waits))} is waiting to run it, and skips it if its turn comes in the pause.`)) : null,
        own.length ? h("p", {}, h("b", {}, `${and(own)} ${own.length > 1 ? "are" : "is"} paused on ${own.length > 1 ? "their" : "its"} own already.`), ` Resume all jobs ends ${own.length > 1 ? "those" : "that"} too.`) : null, j ? null : h("p", { class: "mu" }, "To pause one job alone, open that job.")] };
  },
  resume: (a, j) => {
    const x = agentOf(a), own = j ? [] : pausedJobs(x), path = j ? agentDo(a, `jobs/${enc(j)}/resume`) : agentDo(a, "resume");
    return { title: j ? `End the pause of ${j} on ${host(a)}?` : `Resume all jobs on ${host(a)}?`, ok: j ? "End pause" : "Resume", path, said: ({ jobs }) => (j ? "Pause ended" : jobs ? `Resumed, and ${and(Object.keys(jobs).sort())} with it` : "Resumed"),
      body: [h("p", {}, j && x.paused ? [h("b", {}, `${host(a)} itself stays paused`), dot(pausedT(x.paused))] : `Schedules include ${j || "it"} again.${x.status === "blocked" ? " The agent stays blocked." : ""}`),
        own.map((o) => h("p", {}, h("b", {}, `${o} is also paused on its own`), dot(pausedT(x.paused_jobs[o])), " That ends too."))] };
  },
  quarantine: (a) => ({ title: `Quarantine ${host(a)}?`, ok: "Quarantine", path: agentDo(a, "quarantine"), said: ({ also }) => (also?.length ? `Quarantined. ${also.map(host).join(", ")} had the same key, and the server refuses that there too` : "Quarantined"),
    body: [h("p", {}, "The server drops its connection and refuses it. If its key may be stolen, it needs a new one before that ends."), agentOf(a).group ? h("p", {}, `No member of group ${agentOf(a).group} can take the lease until it is back, as each asks all the others.`) : null] }),
  unquarantine: (a) => {
    if (!agentOf(a)) return null; // it has left the list meanwhile
    const k = agentOf(a).key, since = k && `, which the list of machines has had since ${at(k.since)}.`;
    return { title: `End the quarantine of ${host(a)}?`, ok: "End it", path: agentDo(a, "quarantine/end"), more: { key: k?.hash || "none" }, said: ({ also }) => (!k ? "Ended" : also?.length ? `It may connect again, and so may ${also.map(host).join(", ")}` : "It may connect again"), anew: true,
      tick: k?.before ? { field: "same_key", text: "Nobody else can have this key" } : null, body: !k ? h("p", {}, "The list of machines has no key for it, so it cannot connect until there is one. The keys that it had stay refused.")
        : k.newer ? h("p", {}, h("b", {}, "The list of machines has an old key for it: "), keyH(k), " ", oldAgainH(k))
        : k.out && !k.before ? h("p", {}, h("b", {}, k.of ? `The list of machines has a key for it that a quarantine of ${k.of} put out: ` : "The list of machines has an old key for it: "), keyH(k), k.of ? (k.first ? " If that was a false alarm too, end that one first. Else put in the line that" : " Put in the line that") + " sudo upkeep-agent key prints on that machine. If that has the same key, it needs another one." : " It stays out, so this cannot end before the list has another one, or none.", guideA("machine-broken-into", "Somebody has broken into a machine"))
        : k.out ? [h("p", {}, h("b", {}, k.since > agentOf(a).quarantined.at ? "The list of machines got this key after the quarantine had begun, and it counts as the one from before: " : "It still has the key from before the quarantine: "), keyH(k), since, " If somebody may have taken it, the machine needs another one before this ends.", guideA("machine-broken-into", "Somebody has broken into a machine")),
          k.also ? h("p", {}, `With the box ticked, ${k.also.map(host).join(", ")} may connect again too.`) : null]
        : [h("p", {}, "It may connect again, with the key ", keyH(k), since, " Those that it had before stay refused."), h("p", { class: "mu" }, "On the machine, ", h("code", {}, "sudo upkeep-agent key"), " prints the one that it really has.")] };
  },
  spause: (s) => ({ title: `Pause schedule ${s}?`, ok: "Pause", path: schedDo(s, "pause"), said: "Paused", when: { ...UNTIL, says: async (t) => { const { first, past } = await firstFrom(s, t); return stateOf(s).blocked ? "It stays blocked." : `Its first start from then on: ${at(first)}${yours()}${past ? `, as there is a freeze ${freezeT(past)}` : ""}. No start before that is made up.`; } },
    body: [h("p", {}, "It starts no new run until then."), askedRun(stateOf(s)) ? h("p", {}, h("b", {}, `If the pause goes past ${onceT(s)}, that run is not made.`)) : null, goesOn(s)] }),
  sskip: (s) => {
    const { next } = stateOf(s);
    return next ? { title: `Skip the start ${at(next)}?`, ok: "Skip it", path: schedDo(s, "skip"), more: { start: next }, said: "Skipped", body: [h("p", {}, `Schedule ${s} does not run then, and goes on with its start after that.`), askedRun(stateOf(s)) ? h("p", {}, `It still makes the run ${onceT(s)}.`) : null, goesOn(s)] } : null;
  },
  sunskip: (s) => {
    const st = stateOf(s), x = st.skipped, off = st.blocked ? "blocked" : st.paused && !(st.paused.until <= x?.start) ? "paused" : "", freeze = x && freezeAt(x.start);
    return x ? { title: `Undo the skip of ${at(x.start)}?`, ok: "Undo it", path: schedDo(s, "skip/undo"), more: { start: x.start }, said: "Undone", body: [h("p", {}, `${x.by} had schedule ${s} skip that start: ${x.reason}`), h("p", {}, off ? `It is ${off}, and stays so.` : freeze ? `It does not start then all the same, as there is a freeze ${freezeT(freeze)}.` : D.freezes.length && !onServer(x.start) ? "It starts then after all, unless that day is frozen." : "It starts then after all.")] } : null;
  },
  suncall: (s) => {
    const x = stateOf(s).once;
    return x ? { title: `Undo the run ${at(x.start)}?`, ok: "Undo it", path: schedDo(s, "run/undo"), more: { start: x.start }, said: "Undone", body: h("p", {}, `${x.by} asked for it: ${x.reason}. The schedule's own starts stay as they are.`) } : null;
  },
  sresume: (s) => ({ title: `Resume schedule ${s}?`, ok: "Resume", path: schedDo(s, "resume"), said: "Resumed",
    body: h("p", {}, stateOf(s).blocked ? `It stays blocked by ${blockedBy(stateOf(s))}.` : stateOf(s).paused?.until ? "It goes on with its next start." : nextStart(s), " No start before that is made up.") }),
  sanyway: (s) => {
    const st = stateOf(s), job = D.doc.find((x) => x.name === s)?.job;
    if (!st.blocked) return null;
    return { title: `Resume ${s} anyway?`, ok: "Resume", path: schedDo(s, "resume-anyway"), said: "Resumed",
      body: [h("p", {}, `${job} has not succeeded on ${blockedBy(st)} since it failed. `, st.paused ? `The schedule is also paused${pausedT(st.paused)}. It stays so.` : nextStart(s)), h("p", { class: "mu" }, "An agent that is blocked itself still refuses.")] };
  },
  srun: (s) => {
    const sc = D.doc.find((x) => x.name === s), st = stateOf(s), way = (frozen, t) => [st.paused && !(st.paused.until <= t) && pauseWay("The schedule", st.paused), frozen && freezeWay(frozen)].filter(Boolean);
    if (!sc) return null;
    return { way: way(D.frozen, Date.now()), title: `Run ${s}?`, ok: "Run now", path: schedDo(s, "run"), said: ({ start }) => (start ? `It runs ${at(start)}${yours()}` : ""), then: ({ run }) => { if (run) location.hash = srunHref(s, run); },
      when: { field: "at", label: "When", none: !st.going && "Now", days: [], own: "Once, at another time…", not: st.once && `Once more: only when the run ${onceT(s)} is over or undone`, ok: "Run it then", from: 1, says: async (t) => { const { from, frozen } = await firstFrom(s, t), W = way(frozen, from); return { way: W, text: `It starts ${at(from)}${yours()}, whatever its days and window are: but not if somebody pauses it${W.some(([x]) => x === "pause") ? " again" : ""}${frozen ? "" : ", freezes that day"} or a failure blocks it before that, or while a run of it still goes on.` }; } }, first: st.going ? null : () => api(`/schedules/${enc(s)}/now`).then((x) => nowH(s, x)),
      body: st.going ? h("p", {}, h("b", {}, `${cap(srunT(s, st.going))} is running now.`), " Another run can start once that has ended.") : null };
  },
  freeze: () => ({ title: "Freeze some days?", ok: "Freeze", said: "Frozen", days: true, send: (reason, days) => freezesSend(reason, (F) => [...F, { ...days, reason }]),
    body: [h("p", {}, "No schedule starts anything by itself from the first day to the last."), h("p", { class: "mu" }, "A schedule's run that goes on when the freeze begins finishes on the agents where it has started, and skips those that wait. A person can still run something then, despite the freeze.")] }),
  unfreeze: (from, to) => {
    const is = (x) => x.from === from && x.to === to, f = D.freezes.find(is);
    const without = (F) => { if (F.some(is)) return F.filter((x) => !is(x)); throw new Error("Not done: somebody has changed or removed it meanwhile. Cancel to see what"); };
    return f ? { title: "Remove the freeze?", ok: "Remove", said: "Removed", send: (reason) => freezesSend(reason, without), also: async () => thaws(f, (await freezesTry(without(D.freezes))).what),
      body: [h("p", {}, `It is ${freezeT(f)}: ${dot(f.reason)}`), h("p", {}, "No start that it has held back is made up.")] } : null;
  },
  sstop: (s, n) => {
    const T = data?.r?.agents || [], of = (...L) => T.filter((t) => L.includes(t.state)).map((t) => host(t.agent)), on = of("running", "asking"), q = of("waiting");
    return { title: `Stop ${srunT(s, n)}?`, ok: "Stop it", path: schedDo(s, `runs/${enc(n)}/stop`), said: "Stopped",
      body: [h("p", {}, on.length ? `${and(on)} ${on.length > 1 ? "finish" : "finishes"}. ` : "", q.length ? `${q.length > 3 ? plural(q.length, "agent") : and(q)} ${q.length > 1 ? "do not" : "does not"} start.` : ""), h("p", { class: "mu" }, "The schedule's next run stays as it is.")] };
  },
  sforget: (s, n) => {
    const on = (data?.r?.agents || []).filter((t) => t.state === "running" || t.state === "asking").map((t) => host(t.agent));
    return { title: `Stop waiting for ${and(on) || "its agents"}?`, ok: "Stop waiting", path: schedDo(s, `runs/${enc(n)}/stop-waiting`), said: "It no longer waits",
      body: h("p", {}, `What runs there carries on. Here it counts as lost, which is a failure${data?.r?.settings.stop_on_failure === false ? "" : ", so it blocks the schedule"}.`) };
  },
  save: () => ({ title: ED.old ? `Save ${ED.name}?` : `Add schedule ${ED.name}?`, ok: "Save", said: "Saved", send: (reason) => edSend(reason, edValue()), then: () => { const to = schedHref(ED.name); ED = null; location.hash = to; },
    body: [h("ul", {}, (EV.got?.what || []).map((w) => h("li", {}, zoned(w.replace(/^added [^\s:]+: |^changed [^\s:]+: /, ""))))), EV.got?.unblocks ? h("p", {}, "This unblocks the schedule: " + EV.got.unblocks + ".") : null] }),
  sremove: (s) => ({ title: `Delete schedule ${s}?`, ok: "Delete", said: "Deleted", send: (reason) => edSend(reason, null), then: () => { ED = null; location.hash = "#/schedules"; },
    body: [h("p", {}, "It starts no more runs. Its past runs stay."), endsNow(s)] }),
  cli: () => ({ title: "Use upkeepctl as yourself?", ok: "Show a code", noReason: true, send: () => send("POST", "/sign-in/code"), then: (c) => asks("code", c),
    body: h("p", {}, "You get a code for ", h("code", {}, "upkeepctl sign-in"), ". Then it can do what you can, and the log has your name.") }),
  code: (c) => ({ title: "Your code for upkeepctl", ok: "Done", plain: true, one: true, then: () => {},
    body: [h("p", {}, "Run ", h("code", {}, "upkeepctl sign-in"), " and type this:"), h("p", { class: "code" }, c.code), h("p", { class: "mu" }, `It works once, until ${hms(c.until)}. upkeepctl is signed in until ${at(c.session_until)}, or until you sign out here. Give it to nobody: with it, they are you.`)] }),
  discard: (to) => ({ title: "Discard your changes?", ok: "Discard", plain: true, then: () => { ED = null; location.hash = to; },
    body: h("p", {}, ED?.old ? `Your changes to schedule ${ED.name} are not saved.` : "The new schedule is not saved.") }),
};

let ASK = null; // what the open dialog asks for
// firstly puts in a dialog what the server says first, if it is still the one that is open. Without that one can go on all the same.
async function firstly(q, of, into) {
  const says = await of().catch((e) => (e instanceof SignedOut ? e : h("p", {}, `The server cannot say what it would do now: ${e.message}.`)));
  if (ASK !== q) return;
  if (says instanceof SignedOut) return signIn(says.canSignIn);
  put($(into), says);
}
// timeGiven is the time that the dialog has, as the server takes it, or "" for none.
const timeGiven = () => (!ASK?.when || !$("m-pick").value ? "" : $("m-pick").value === "own" ? $("m-time").value.replace("T", " ") : $("m-pick").value);
function whenFor(w, was) {
  $("m-when").hidden = !w;
  if (!w) return;
  const at0 = Date.now(), days = w.days.map((d) => at0 + d * DAY).filter(onServer);
  $("m-pick-l").textContent = w.label;
  put($("m-pick"), w.none ? h("option", { value: "" }, w.none) : null, days.map((t) => h("option", { value: onServer(t) }, cap(at(t)))), h("option", { value: "own", disabled: !!w.not }, w.not || w.own));
  $("m-time-l").textContent = "Day and time" + (abroad() ? `, by the server's clock, ${D.zone}` : "");
  $("m-time").value = (was || onServer(at0 + w.from * HOUR)).replace(" ", "T");
  $("m-pick").value = was || !w.none ? "own" : "";
  picked();
}
let picking = 0;
// The days that a dialog asks for, by the server's clock, or null if it has none or one of them is missing.
const daysGiven = () => (ASK?.days && $("m-from").value && $("m-to").value ? { from: $("m-from").value, to: $("m-to").value } : null);
// What the server says of a change of the freezes, and what of that is more than the freeze itself.
const freezesTry = (freezes) => send("POST", "/schedules/check", { schedules: D.doc, freezes });
const besides = (what) => (what.length > 1 ? h("ul", {}, what.slice(1).map((w) => h("li", {}, zoned(w.replace(/^changed \S+: s(chedule \S+ #\d+) skips/, "S$1 goes on now, and skips").replace(/[^\s,]+\.[^\s,]+/g, (a) => (agentOf(a) ? host(a) : a)).replace(/^changed ([^:]+):/, "Schedule $1").replace(/, because of the freeze$/, "."))))) : null);
// What removing a freeze does, as another one may have some of its days.
function thaws(f, what) {
  const kept = what.map((w) => /^kept (\S+)(?: to (\S+))? frozen/.exec(w)).filter(Boolean).map(([, from, to = from]) => ({ from, to }));
  return [h("p", {}, !kept.length ? "The schedules start again on these days." : kept[0].from === f.from && kept[0].to === f.to ? "Its days stay frozen, as another freeze has them too." : `The schedules start again on these days, but not ${kept.map(freezeT).join(", nor ")}: another freeze has them too.`), besides(what.filter((w) => !w.startsWith("kept ")))];
}
// Why the server froze nothing, as its clock may be another one than the browser's.
const notFrozen = ({ what, warnings }) => (what.length ? "" : warnings.find((w) => w.startsWith("the freeze ")) || "nothing changes by it");
// freezesSend changes the freezes, in the document as it is now.
async function freezesSend(reason, change) {
  const { revision, schedules, freezes } = await api("/schedules", stays);
  const got = await send("PUT", "/schedules", { revision, schedules, freezes: change(freezes), reason });
  if (notFrozen(got)) throw new Error("Not done: " + notFrozen(got));
  return got;
}
function daysFor(on, was) {
  $("m-days").hidden = !on;
  [$("m-from").value, $("m-to").value] = [was?.from || "", was?.to || ""];
  $("m-from").min = $("m-to").min = onServer(Date.now()).slice(0, 10);
  if (on) daysPicked();
}
// daysPicked is for other days: what the server says that freezing them does besides.
async function daysPicked() {
  const q = ASK, mine = ++picking, days = daysGiven(), say = (x) => { if (mine === picking && ASK === q) put($("m-says"), x); };
  $("m-err").textContent = "";
  say(abroad() ? `By the server's clock, ${D.zone}.` : "");
  if (!days) return;
  try {
    const got = await freezesTry([...D.freezes, { ...days, reason: "x" }]), { what, problems } = got;
    say(problems ? cap(problems[0].replace(/^freeze \d+: /, "")) + "." : notFrozen(got) ? cap(notFrozen(got)) + "." : [abroad() ? `By the server's clock, ${D.zone}. ` : "", plural(Math.round((new Date(days.to) - new Date(days.from)) / DAY) + 1, "day") + ".", besides(what)]);
  } catch (e) {
    if (e instanceof SignedOut) signIn(e.canSignIn);
    else say(cap(e.message) + ".");
  }
}
$("m-from").addEventListener("input", () => { if ($("m-to").value < $("m-from").value) $("m-to").value = $("m-from").value; daysPicked(); });
$("m-to").addEventListener("input", daysPicked);
// picked is for another time: what the button does then, and what the server says of it.
function picked() {
  const q = ASK, w = q.when, mine = ++picking, t = timeGiven();
  $("m-own").hidden = $("m-pick").value !== "own";
  $("m-ok").textContent = ($("m-pick").value && w.ok) || q.ok;
  $("m-err").textContent = "";
  if ($("m-first")) $("m-first").hidden = !!$("m-pick").value; // that is about now
  if (q.way) inWay(t ? [] : q.way);
  const say = (x) => {
    if (mine !== picking || ASK !== q) return;
    $("m-says").textContent = x.text ?? x;
    if (x.way) inWay(x.way);
  };
  if (!t) return say("");
  w.says(t).then(say, (e) => (e instanceof SignedOut ? signIn(e.canSignIn) : say(cap(e.message.replace(/^from: /, "")) + ".")));
}
$("m-pick").addEventListener("change", () => { picked(); if (!$("m-own").hidden) $("m-time").focus(); });
$("m-time").addEventListener("input", picked);
// inWay says in the open dialog what its start would pass, and has the request name that and nothing else: so nobody passes what they were not told.
function inWay(way) {
  ASK.despite = [...new Set(way.map(([what]) => what))];
  put($("m-way"), way.map(([, ...says]) => h("p", {}, says)));
  $("m-ok").textContent = way.length ? "Run anyway" : ($("m-pick").value && ASK.when?.ok) || ASK.ok;
}
function asks(act, ...args) {
  const d = Object.hasOwn(DO, act) ? DO[act](...args) : null;
  if (!d) return;
  ASK = { ...d, act, args };
  $("m-title").textContent = d.title;
  put($("m-body"), d.way ? h("div", { id: "m-way", role: "status" }) : null, d.first ? h("div", { id: "m-first", role: "status" }, h("p", { class: "mu wait" }, "Asking the server what it would do now…")) : null, d.body, d.tick ? h("label", { class: "tick" }, h("input", { type: "checkbox", id: "m-tick" }), d.tick.text) : null);
  if (d.first) firstly(ASK, d.first, "m-first");
  if (d.also) firstly(ASK, d.also, "m-says");
  $("m-why").hidden = !!d.plain || !!d.noReason;
  $("m-two").hidden = !!d.plain || !ME.second_factor;
  $("m-cancel").hidden = !!d.one;
  $("m-reason").value = $("m-err").textContent = "";
  $("m-ok").textContent = d.ok;
  $("m-ok").disabled = false;
  $("m-cancel").textContent = d.plain ? "Keep editing" : "Cancel";
  $("m-says").textContent = "";
  whenFor(d.when);
  if (d.way && !d.when) inWay(d.way);
  daysFor(d.days);
  if (!$("dlg").open) $("dlg").showModal();
  $(d.one || d.noReason ? "m-ok" : d.plain ? "m-cancel" : d.days ? "m-from" : "m-reason").focus();
}
$("m-cancel").addEventListener("click", () => $("dlg").close());
$("dlg").addEventListener("close", () => { if (!$("dlg").open) ASK = null; }); // it comes later, and another one may be open by then
$("mform").addEventListener("submit", async (e) => {
  e.preventDefault();
  const q = ASK, reason = $("m-reason").value.trim();
  if (!q || $("m-ok").disabled) return;
  if (q.plain) {
    $("dlg").close();
    return q.then();
  }
  if (q.days && !daysGiven()) {
    $("m-err").textContent = "Give the first and the last day.";
    return $($("m-from").value ? "m-to" : "m-from").focus();
  }
  if (!reason && !q.noReason) {
    $("m-err").textContent = "Give a reason. It goes into the log.";
    return $("m-reason").focus();
  }
  if ($("m-pick").value === "own" && q.when && !timeGiven()) {
    $("m-err").textContent = "Give a day and a time.";
    return $("m-time").focus();
  }
  if (ME.second_factor) return confirmed(reason);
  const days = daysGiven(), body = { reason, ...q.more, ...(q.tick && { [q.tick.field]: $("m-tick").checked }), ...(timeGiven() && { [q.when.field]: timeGiven() }), ...(q.despite?.length && { despite: q.despite }) }; // as they are now: a person may open another dialog while this one waits
  $("m-ok").disabled = true;
  $("m-err").textContent = "";
  const shown = () => ASK === q; // a person may close the dialog meanwhile, and the server does it all the same
  try {
    const answer = q.send ? await q.send(reason, days) : await send("POST", q.path, body);
    const still = shown();
    if (still) $("dlg").close();
    const said = q.said?.call ? q.said(answer) : q.said;
    if (said) toast(said);
    if (still) q.then?.(answer);
    if (location.hash === cur.hash) look(cur); // else another page is on its way
  } catch (x) {
    if (x instanceof SignedOut) return signIn(x.canSignIn);
    if (x.second && shown()) return confirmed(reason);
    if (!shown()) return toast(cap(x.message));
    if (q.anew || x.despite) { // what the dialog shows may have changed, and be why
      const time = timeGiven();
      await base().catch(() => {});
      if (!shown()) return toast(cap(x.message));
      asks(q.act, ...q.args);
      if (time && ASK.when) whenFor(ASK.when, time);
      $("m-reason").value = reason;
    }
    $("m-err").textContent = x.despite ? "Not started: " + x.message : cap(x.message);
    $("m-ok").disabled = false;
  }
});
let toasted = 0;
function toast(text) {
  $("toast").textContent = text;
  $("toast").classList.add("on");
  clearTimeout(toasted);
  toasted = setTimeout(() => $("toast").classList.remove("on"), 4000);
}

// What is kept in this tab while the person is away to sign in: where they were, what they asked for, and what they edited.
let leaving = false;
function keep(more) {
  try {
    sessionStorage.setItem("upkeep.kept", JSON.stringify({ at: Date.now(), who: ME.name, hash: cur.hash, ed: cur.page === "editor" ? ED : null, ...more }));
  } catch { /* the browser keeps nothing for the page, so they start again */ }
}
function kept() {
  try {
    const was = JSON.parse(sessionStorage.getItem("upkeep.kept"));
    sessionStorage.removeItem("upkeep.kept");
    const old = Date.now() - was?.at;
    if (!was || was.who !== ME.name || !(old < 12 * 60 * MIN) || !/^#\//.test(was.hash)) return null;
    return old < 15 * MIN ? was : { ...was, act: null }; // what was edited is worth more than a question
  } catch {
    return null;
  }
}
// confirmed sends the person to the provider, to confirm the session with a second factor.
function confirmed(reason) {
  keep({ act: ASK.act, args: ASK.args, reason, time: timeGiven(), days: daysGiven(), tick: $("m-tick")?.checked && ASK.more.key });
  leaving = true;
  location.assign("/sign-in?second=1&to=" + enc(cur.hash.replace(/^#/, "")));
}

// ---------- a schedule's editor ----------
// It checks no more than that the form is filled in. What a change would do, and what is wrong with it, the API says.

let ED = null; // what is being edited; old is the schedule as it was, or null for a new one
const EV = { got: null, timer: 0, stop: null, why: "" }; // what the API says of it
const isTime = (t) => /^([01]\d|2[0-3]):[0-5]\d$/.test(t);
const later = (t, m) => { const n = (+t.slice(0, 2) * 60 + +t.slice(3) + m) % 1440; return `${pad(Math.floor(n / 60))}:${pad(n % 60)}`; };
function edOf(sc, anew) { // anew: a new one, with what sc has
  const from = sc ? sc.at || sc.window.slice(0, 5) : "02:00";
  const e = { name: anew ? "" : sc?.name || "", job: sc?.job || "", targets: [...(sc?.targets || [])], days: sc?.days?.length ? [...sc.days] : [...WEEK], win: !!sc?.window, from, to: sc?.window ? sc.window.slice(6) : later(from, 60),
    many: String(sc?.at_once || 1), wait: sc?.wait || "", stop: sc?.stop_on_failure !== false, auto: !sc, old: anew ? null : sc || null };
  return { ...e, was: JSON.stringify(edValue(e)) };
}
// edValue is the schedule that the form says, as the API takes it. A stop that nobody chose is left to the server.
const edValue = (e = ED) => ({ name: e.name, job: e.job, targets: e.targets, days: e.days.length === 7 ? undefined : WEEK.filter((d) => e.days.includes(d)), at: e.win ? undefined : e.from, window: e.win ? `${e.from}-${e.to}` : undefined,
  at_once: +e.many, wait: e.wait || undefined, stop_on_failure: e.auto ? undefined : e.stop });
const unsaved = () => !!ED && JSON.stringify(edValue()) !== ED.was;
// edMissing is what the form still needs: the field, and what to write in it. Without a name, the rest can be tried.
function edMissing(named = true) {
  const e = ED;
  if (named && !e.old && !/^[a-z][a-z0-9-]{0,62}$/.test(e.name)) return ["e-name", "Give it a name: small letters, digits and hyphens, starting with a letter."];
  if (named && !e.old && D.doc.some((x) => x.name === e.name)) return ["e-name", `There is already a schedule called ${e.name}.`];
  if (!e.job) return ["e-job", "Choose a job."];
  if (!e.targets.length) return ["e-add", "Choose at least one group or agent."];
  if (!e.days.length) return ["e-all", "Choose at least one day."];
  if (!isTime(e.from)) return ["e-from", "Write the time as HH:MM, such as 02:00."];
  if (e.win && !isTime(e.to)) return ["e-to", "Write the end as HH:MM, such as 05:00."];
  if (e.win && e.to === e.from) return ["e-to", "The window has to end at another time than it starts."];
  return /^[1-9]\d{0,2}$/.test(e.many) ? null : ["e-many", "Write how many agents may run at a time."];
}
// edWith is the document with this schedule in it, or without it.
const edWith = (doc, v, name) => (v ? (doc.some((x) => x.name === v.name) ? doc.map((x) => (x.name === v.name ? v : x)) : [...doc, v]) : doc.filter((x) => x.name !== name));
const edSame = (doc, e = ED) => JSON.stringify(doc.find((x) => x.name === e.name) || null) === JSON.stringify(e.old);
// edTry asks the API what the change would do.
async function edTry() {
  clearTimeout(EV.timer);
  EV.stop?.abort();
  const stop = (EV.stop = new AbortController()), v = edValue();
  if (edMissing(false)) [EV.got, EV.why] = [null, ""];
  else {
    if (edMissing()) for (v.name = "new-schedule"; D.doc.some((x) => x.name === v.name); ) v.name += "-x";
    EV.name = v.name;
    try {
      EV.got = await send("POST", "/schedules/check", { schedules: edWith(D.doc, v), freezes: D.freezes, name: v.name }, stop.signal);
      EV.why = "";
    } catch (e) {
      if (e.name === "AbortError") return false;
      if (e instanceof SignedOut) { signIn(e.canSignIn); return false; }
      EV.got = null;
      EV.why = e.message;
    }
  }
  if (EV.stop !== stop || !ED || cur.page !== "editor") return false;
  if (ED.auto && EV.got?.schedule) $("e-stop").checked = ED.stop = EV.got.schedule.stop_on_failure;
  edDraw();
  return true;
}
function edChanged() {
  $("e-err").textContent = "";
  edDraw();
  clearTimeout(EV.timer);
  EV.timer = setTimeout(edTry, 300);
}
function edSay(id, text) {
  const x = $(id);
  x.closest(".fld").append($("e-err"));
  $("e-err").textContent = text;
  x.focus({ preventScroll: true });
  $("e-err").scrollIntoView({ block: "center" });
}
// edWrong says what the API found, at the field that it is about, or else beside Save.
function edOwn(x) { // another schedule's keeps its name
  const [, name, rest] = /^schedule \d+(?: \(([^)]*)\))?: ([^]*)$/.exec(x) || [];
  return !rest ? cap(x) : !name || name === EV.name ? cap(rest) : `Schedule ${name}: ${rest}`;
}
function edWrong(text) {
  const own = edOwn(text), at = { name: "e-name", job: "e-job", targets: "e-add", days: "e-all", at: "e-from", window: "e-from", at_once: "e-many", wait: "e-wait" }[/^\w*/.exec(own)[0].toLowerCase()];
  if (at && $(at)) return edSay(at, own);
  $("e-f").lastElementChild.before($("e-err"));
  $("e-err").textContent = own;
}
async function edSave() {
  const miss = edMissing();
  if (miss) return edSay(...miss);
  try { // others may have changed other schedules meanwhile, which is not this change
    ({ schedules: D.doc, freezes: D.freezes, frozen: D.frozen } = await api("/schedules"));
  } catch (e) {
    return e instanceof SignedOut ? signIn(e.canSignIn) : edWrong(e.message);
  }
  if (!ED || cur.page !== "editor") return;
  const now = edMissing(); // as when somebody has just taken the name
  if (now) return edSay(...now);
  if (!edSame(D.doc)) {
    redraw();
    return scrollTo(0, 0); // the page says it there
  }
  if (!(await edTry())) return;
  if (!EV.got || EV.got.problems) return edWrong(EV.got ? EV.got.problems[0] : EV.why);
  if (EV.got.what.length) return asks("save");
  toast("Nothing changed");
  const to = schedHref(ED.name);
  ED = null;
  location.hash = to;
}
// edSend changes the schedules: this one, in the document as it is now, if nobody changed it meanwhile.
async function edSend(reason, v) {
  const e = ED, now = await api("/schedules", stays); // somebody may leave the page meanwhile, and ED is gone then
  if (!edSame(now.schedules, e)) throw new Error(e.old ? "Not done: somebody changed it while you were editing. Cancel to see what" : `Not saved: somebody else made a schedule ${e.name} meanwhile`);
  return send("PUT", "/schedules", { revision: now.revision, schedules: edWith(now.schedules, v, e.name), freezes: now.freezes, reason });
}
function edMove(i, o) {
  const T = ED.targets, k = o === "x" ? i : o === "up" ? i - 1 : i + 1;
  if (o === "x") T.splice(i, 1);
  else [T[i], T[k]] = [T[k], T[i]];
  edChanged();
  const it = (w) => $("e-tg").querySelector(`[data-i="${k}"][data-o="${w}"]:not(:disabled)`);
  (o === "x" ? $("e-add") : it(o) || it(o === "up" ? "down" : "up"))?.focus();
}
function edDraw() {
  const e = ED, T = e.targets, st = stateOf(e.name), t = EV.got, members = (g) => D.groups.find((x) => x.name === g)?.members;
  const b = (i, o, label, sign, off) => h("button", { class: "btn sm", type: "button", "data-act": "target", "data-i": i, "data-o": o, "aria-label": `${label} ${T[i]}`, disabled: !!off }, sign);
  put($("e-tg"), T.map((x, i) => h("li", {}, h("span", {}, x.startsWith("group:") ? [h("b", {}, x.slice(6)), " ", h("small", {}, "group, " + plural(members(x.slice(6))?.length || 0, "agent"))] : nameH(x)),
    b(i, "up", "Earlier:", "↑", !i), b(i, "down", "Later:", "↓", i === T.length - 1), b(i, "x", "Remove", "×"))));
  $("e-tow").hidden = !e.win;
  $("e-tx").textContent = (e.win ? `Starts at ${e.from}. No agent starts after ${e.to}${isTime(e.to) && e.to < e.from ? " the next day" : ""}; those that are left are skipped.` : `Starts at ${e.from}, and goes on until every agent has had its turn.`) + (D.zone ? ` Server time, ${D.zone}.` : "");
  $("e-sx").textContent = e.stop ? "The agents that are left are skipped. The schedule goes on by itself once the job has succeeded there. A run that failed without changing the machine does not block it." : "The other agents still get their turn, and so does the next run.";
  const long = (ms) => took(Math.ceil(ms / MIN) * MIN).replace(/ 00[sm]$/, "");
  put($("e-pv"), h("h2", {}, "Next runs", abroad() ? h("small", {}, " your time") : null),
    e.old && st.paused ? note("warn", st.paused.until ? `It is paused until ${at(st.paused.until)}, and starts none of these before that.` : "It is paused, so none of these start until somebody resumes it.") : null,
    e.old && st.blocked ? (t?.unblocks ? note("", `It is blocked by ${blockedBy(st)}. Saving this unblocks it.`) : note("warn", `It is blocked, so none of these start until ${e.old.job} succeeds on ${blockedBy(st)}.`)) : null,
    t?.next ? h("ul", {}, t.next.map((x) => h("li", {}, at(x)))) : h("p", { class: "mu" }, t?.problems ? "Not known, as this cannot be saved:" : EV.why ? "Not known now." : "Choose the job, what it runs on, the days and the time."),
    D.freezes.filter((f) => t?.next && f.from <= onServer(t.next.at(-1)).slice(0, 10)).map((f) => h("p", {}, `None in the freeze ${freezeT(f)}: ${dot(f.reason)}`)),
    t?.usually ? h("p", {}, "Usually takes ", h("b", {}, long(t.usually)), long(t.at_most) === long(t.usually) ? "" : [", at most ", h("b", {}, long(t.at_most))], " ", h("small", {}, "going by past runs")) : null,
    (t?.problems || (EV.why && !t ? [EV.why] : [])).map((x) => note("bad", edOwn(x))), (t?.warnings || []).map((x) => note("warn", cap(x) + ".")),
    e.old && st.going ? note("", "It is running now. A change counts from its next run.") : null);
}
// The groups and agents that can be added, as somebody types.
const SUG = { i: 0 };
function sugMark(i) {
  SUG.i = i;
  for (const x of $("e-sug").children) x.setAttribute("aria-selected", x.id === "es-" + i);
  $("e-add").setAttribute("aria-activedescendant", "es-" + i);
  $("es-" + i)?.scrollIntoView({ block: "nearest" });
}
function sugShow(on) {
  const box = $("e-sug");
  box.hidden = !on;
  $("e-add").setAttribute("aria-expanded", String(on));
  $("e-add").removeAttribute("aria-activedescendant");
  if (!on) return;
  const T = words($("e-add").value), had = new Set(ED.targets.flatMap((t) => [t, ...((t.startsWith("group:") && D.groups.find((g) => g.name === t.slice(6))?.members) || [])]));
  const all = [...D.groups.map((g) => ({ t: "group:" + g.name, hay: `group ${g.name} ${g.members.map(host).join(" ")}`, name: g.name, say: [h("b", {}, g.name), " ", h("small", {}, "group, " + plural(g.members.length, "agent"))] })),
    ...D.agents.map((a) => ({ t: a.name, hay: a.name + (a.group ? " group " + a.group : ""), name: a.name, say: [nameH(a.name), a.group ? [" ", h("small", { class: "of" }, "group " + a.group)] : null] }))];
  const hit = all.filter((x) => T.every((w) => x.hay.includes(w))), L = hit.filter((x) => !had.has(x.t)), first = (x) => (T[0] && !x.name.startsWith(T[0]) ? 1 : 0);
  L.sort((x, y) => first(x) - first(y));
  put(box, L.length ? L.map((x, i) => h("div", { role: "option", id: "es-" + i, "data-t": x.t }, x.say)) : h("p", { class: "mu" }, hit.length ? "Already in the list." : "Nothing matches."));
  if (L.length) sugMark(0);
}
PAGES.editor = {
  nav: "schedules",
  title: (p) => (p.schedule ? "Edit " + p.schedule : "New schedule"),
  load: async (p) => {
    const of = p.schedule || p.q.get("of"), sc = D.doc.find((x) => x.name === of);
    if (ED?.page === p.hash) return null;
    if (of && !sc) throw new Error(`There is no schedule ${of}.`);
    if (barred()) throw new Error(barred() + ".");
    ED = { ...edOf(sc, !p.schedule), page: p.hash };
    EV.got = null;
    EV.why = "";
    return null;
  },
  frame: (p) => {
    const jobs = [...new Set([...D.agents.flatMap((a) => a.jobs || []), ED.job].filter(Boolean))].sort();
    const field = (label, id, ...more) => h("div", { class: "fld" }, h("label", { for: id }, label), more), set = (legend, ...more) => h("fieldset", { class: "fld" }, h("legend", {}, legend), more);
    const text = (id, label, value, max, more) => h("input", { class: "f t", id, "aria-label": label, autocomplete: "off", maxlength: max, value, ...more }), pick = (value, label) => h("label", {}, h("input", { type: "radio", name: "e-win", value, checked: ED.win === !!value }), " ", label);
    return [crumbs(h("a", { href: "#/schedules" }, "Schedules"), p.schedule ? schedA(p.schedule) : null), h("h1", {}, PAGES.editor.title(p)), h("div", { id: "x-ban" }),
      h("div", { class: "frm" }, h("form", { id: "e-f", novalidate: true },
        p.schedule ? null : field("Name", "e-name", h("input", { class: "f", id: "e-name", autocomplete: "off", spellcheck: "false", maxlength: 63, placeholder: "web-servers", value: ED.name })),
        field("Job", "e-job", h("select", { class: "f", id: "e-job" }, ED.job ? null : h("option", { value: "", selected: true, disabled: true }, "Choose a job"), jobs.map((j) => h("option", { selected: j === ED.job }, j)))),
        set("Runs on, in this order", h("ol", { class: "tg", id: "e-tg" }), h("div", { class: "add" }, h("input", { class: "f", id: "e-add", autocomplete: "off", spellcheck: "false", placeholder: "Add a group or an agent", "aria-label": "Add a group or an agent", role: "combobox", "aria-expanded": "false", "aria-autocomplete": "list", "aria-controls": "e-sug" }),
          h("div", { class: "sug", id: "e-sug", role: "listbox", "aria-label": "Groups and agents", tabindex: "-1", hidden: true }))),
        set("Days", h("div", { class: "days", id: "e-days" }, WEEK.map((d) => h("label", {}, h("input", { type: "checkbox", value: d, checked: ED.days.includes(d) }), h("span", {}, cap(d)))), h("button", { class: "btn sm", type: "button", id: "e-all", "data-act": "everyday" }, "Every day"))),
        set("Time", h("div", { class: "tm" }, pick("", "At an exact time"), pick("1", "In a time window")),
          h("div", { class: "tm tw2" }, text("e-from", "Start, as HH:MM", ED.from, 5), h("span", { id: "e-tow" }, "to ", text("e-to", "End, as HH:MM", ED.to, 5))), h("p", { class: "mu", id: "e-tx" })),
        field("Agents at a time", "e-many", text("e-many", "Agents at a time", ED.many, 3, { inputmode: "numeric" }), h("p", { class: "mu" }, "In a group, the next agent waits until the previous one's turn has ended.")),
        field("Wait between two agents", "e-wait", text("e-wait", "Wait between two agents, such as 10m", ED.wait, 8, { placeholder: "none" }), h("p", { class: "mu" }, "From one agent's end to the next one's start, such as 10m or 1h.")),
        set("When an agent fails", h("div", { class: "tm" }, h("label", {}, h("input", { type: "checkbox", id: "e-stop", checked: ED.stop }), " Stop, and block the schedule")), h("p", { class: "mu", id: "e-sx" })),
        h("p", { class: "err", id: "e-err", role: "alert" }),
        h("div", { class: "acts" }, h("button", { class: "btn", type: "submit" }, "Save…"), h("a", { class: "btn q", href: p.schedule ? schedHref(p.schedule) : "#/schedules" }, "Cancel"), p.schedule ? btn("Delete…", "sremove", { s: p.schedule }, "", "red far") : null)),
      h("aside", { class: "prv", id: "e-pv", "aria-live": "polite" }))];
  },
  start: () => {
    const f = $("e-f"), add = $("e-add"), box = $("e-sug");
    f.addEventListener("submit", (e) => { e.preventDefault(); edSave(); });
    f.addEventListener("input", ({ target: t }) => {
      if (t === add) return sugShow(true);
      const field = { "e-name": "name", "e-job": "job", "e-from": "from", "e-to": "to", "e-many": "many", "e-wait": "wait" }[t.id];
      if (field) ED[field] = t.value.trim();
      else if (t.id === "e-stop") [ED.stop, ED.auto] = [t.checked, false];
      else if (t.name === "e-win") {
        ED.win = !!t.value;
        if (ED.win && isTime(ED.from) && (!isTime(ED.to) || ED.to === ED.from)) $("e-to").value = ED.to = later(ED.from, 60);
      } else ED.days = [...$("e-days").querySelectorAll("input:checked")].map((x) => x.value);
      edChanged();
    });
    // "130" or "1:30" becomes 01:30 when one leaves the field.
    f.addEventListener("focusout", ({ target: t }) => {
      if (t === add) return sugShow(false);
      const m = (t.id === "e-from" || t.id === "e-to") && ED && /^(\d{1,2})[:.]?(\d{2})?$/.exec(t.value.trim());
      if (!m) return;
      t.value = ED[t.id.slice(2)] = `${m[1].padStart(2, "0")}:${m[2] || "00"}`;
      edChanged();
    });
    for (const x of ["focus", "click"]) add.addEventListener(x, () => sugShow(true)); // it has the focus already after a choice
    add.addEventListener("keydown", (e) => {
      const L = [...box.querySelectorAll("[data-t]")], d = { ArrowDown: 1, ArrowUp: -1 }[e.key];
      if (e.key === "Enter") {
        e.preventDefault();
        if (!box.hidden) L[SUG.i]?.click();
      } else if (d) {
        e.preventDefault();
        if (box.hidden) sugShow(true);
        else if (L.length) sugMark((SUG.i + d + L.length) % L.length);
      } else if (e.key === "Escape") sugShow(false);
    });
    box.addEventListener("mousedown", (e) => e.preventDefault()); // the field keeps the focus
    box.addEventListener("click", (e) => {
      const x = e.target.closest("[data-t]");
      if (!x) return;
      ED.targets.push(x.dataset.t);
      add.value = "";
      edChanged();
      sugShow(false);
    });
    edTry();
  },
  draw: (p) => {
    const now = D.doc.find((x) => x.name === p.schedule);
    put($("x-ban"), !p.schedule || !ED || edSame(D.doc) ? null : [noteWith(now ? h("button", { class: "btn sm", type: "button", "data-act": "reload" }, "Drop mine and load the new version") : null, "bad",
      h("b", {}, now ? "Somebody changed this schedule while you were editing." : "Somebody deleted this schedule while you were editing."), " What they did is on ", h("a", { href: schedHref(p.schedule) }, h("u", {}, "its page")), ".")]);
    if (ED) edDraw();
  },
};

// ---------- lists that go on ----------
// Of these the server gives a part at a time, the latest first. The page asks for the newest part again and again, and keeps the
// older ones that a person has asked for, also for when they come back (WAS). Of each list: what is in an answer, when it was, which it is,
// what the text box goes by, of whom the server left something out or dropped it, and how many the page shows at first and
// with each press of Older, if not all that it has. A schedule's runs go on by their number, which is no time.
const said = (x) => [x.by, x.agent, x.run && runT(x.run), x.text, x.summary];
const LONG = {
  activity: { of: (a) => a.entries, when: (e) => e.at, which: (e) => (e.kind === "run" && e.agent ? `${e.agent}/${e.run}` : JSON.stringify(e)), left: (a) => Object.keys(a.left_out || {}), dropped: (a) => a.dropped || [],
    text: (e) => [...said(e), e.schedule && (e.n ? srunT(e.schedule, e.n) : "schedule " + e.schedule), e.reason, e.kind === "run" ? foundBy(e.result) : ""] },
  runs: { of: (a) => a.runs, when: (r) => r.started, which: (r) => r.run, text: (r) => [...said(r), ...(r.steps || []).map((s) => s.name), foundBy(r.result)], first: 12, step: 24 },
  sruns: { of: (a) => a.runs, when: (r) => r.n, time: (r) => r.started, which: (r) => r.n, first: 12, step: 12 },
  values: { of: (a) => a.values, when: (r) => r.started, which: (r) => r.run },
  changes: { of: (a) => a.changes, when: (c) => c.at, which: (c) => c.revision, first: 8, step: 24 },
};
const beforeOf = (path, before) => { const [at, q] = path.split("?"), u = new URLSearchParams(q); u.set("before", before); return at + "?" + u; }; // in place of the day that somebody chose
const asked = (path, q) => path + (q.length ? "?" + q.join("&") : "");
const timeOf = (more) => (more ? parseInt(more, 10) : -Infinity); // how far back a part goes that says this as more: a time, or a schedule's run
// fill puts a part into a list, of what was before a time: what the list had in between is as the server says now. Only one that a
// person asked for makes the list longer.
function fill(L, part, from = Infinity, longer) {
  const { of, when, which, left = () => [] } = LONG[L.name], end = longer ? -Infinity : timeOf(L.more), some = of(part).filter((x) => when(x) >= end), has = new Set(some.map(which)), to = Math.max(timeOf(part.more), end);
  const rest = L.all.filter((x) => !has.has(which(x)) && (when(x) >= from || when(x) <= to));
  L.all = [...rest.filter((x) => when(x) >= from), ...some, ...rest.filter((x) => when(x) < from)];
  if (longer) L.more = part.more || "";
  for (const a of left(part)) L.left.add(a);
}
async function listOf(p, name, base, q) {
  const turn = (p.turns[name] = (p.turns[name] || 0) + 1), path = asked(base, q), was = p.lists[name], { when, dropped = () => [] } = LONG[name], parts = [];
  const next = async (more) => { const part = await api(beforeOf(path, more)); parts.push([part, timeOf(more)]); return part.more; };
  const first = await api(path), L = was?.path === path ? was : { name, base, path, all: [], left: new Set(), shown: LONG[name].first || Infinity };
  let more = first.more;
  if (L.on) { // somebody asked for older ones
    while (more && L.all.length && timeOf(more) >= when(L.all[0])) more = await next(more); // what came since is more than a part
    // And one of the older parts, each in its turn: an agent that was cut off tells late what it did.
    if (L.again && timeOf(L.again) < timeOf(more)) more = L.again;
    L.again = timeOf(more) > timeOf(L.more) ? await next(more) : "";
  }
  if (p.turns[name] !== turn) return L; // somebody has chosen something else meanwhile
  if (!L.on) Object.assign(L, { all: [], left: new Set() });
  fill(L, first, Infinity, !L.on);
  for (const x of parts) fill(L, ...x);
  L.dropped = dropped(first);
  return (p.lists[name] = L);
}
// goOn gets the next older part of a list.
async function goOn(p, L) {
  if (L.busy) return;
  Object.assign(L, { on: true, busy: true, why: "" });
  redraw();
  try {
    const from = L.more;
    fill(L, await api(beforeOf(L.path, from)), timeOf(from), true);
  } catch (e) {
    if (e instanceof SignedOut) return signIn(e.canSignIn);
    if (e.name !== "AbortError") L.why = e.message;
  } finally {
    L.busy = false;
    if (cur.lists?.[L.name] === L) redraw(); // also when somebody has left the page and come back
  }
}
const backTo = (L, x, seen = Infinity) => { const { when, time = when } = LONG[L.name]; return at(Math.min(seen, x || LONG[L.name].time ? time(x || L.all.at(-1)) : timeOf(L.more))); };
// The end of such a list: how far back it goes, and the way on. some: what the page has to show of it, if not all. Whoever pressed Older
// is at the end when there is no more of it. seen: when the last thing was that it shows, if that is not in some any more.
function restH(L, some = L.all, seen) {
  L.has = some.length;
  const keep = "goon-" + L.name, x = some[L.shown - 1], hides = some.length > L.shown;
  return h("p", { class: "rest" }, hides || L.more ? h("button", { class: "btn sm", type: "button", "data-act": "goon", "data-v": L.name, "data-keep": keep, "aria-disabled": L.busy ? "true" : null }, L.busy ? "Loading…" : "Older") : null,
    L.why ? h("span", { class: "bad" }, `Not loaded: ${L.why}`) : null, hides || L.more ? h("small", {}, "Back to " + backTo(L, hides && x, seen)) : L.all.length ? h("small", { tabindex: "-1", "data-keep": keep }, "That is the end of the list") : null);
}
// The choices of what the server is asked for. In the address they are ?result=failed&to=2026-12-17.
const ENDS = [["", "Any result"], ["failed", "Failed or blocked", "failed,blocked,lost,incomplete,unknown"], ["deferred", "Deferred", "deferred"], ["refused", "Refused", "refused"], ["stopped", "Aborted or stopped", "aborted,stopped"],
  ["succeeded", "Succeeded", "succeeded,nothing to do,reboot pending"]];
const resultOf = (q) => ENDS.find(([k]) => k === q.get("result")) || ENDS[0];
// The end of that day by the browser's clock.
function until(q) {
  const [, y, m, d] = /^(20\d\d)-(\d\d)-(\d\d)$/.exec(q.get("to") || "") || [], t = y && new Date(y, m - 1, d);
  return t && t.getMonth() === m - 1 ? new Date(y, m - 1, +d + 1).getTime() : 0;
}
const chosen = (q) => new Map([["result", resultOf(q)[0]], ["to", until(q) ? q.get("to") : ""], ["q", q.get("q")]]);
const askedOf = (q) => [resultOf(q)[2] ? "result=" + enc(resultOf(q)[2]) : "", until(q) ? "before=" + until(q) : ""].filter(Boolean);
// Refused is what an agent did not start, so no run in a list of runs.
const choicesH = (q, hint, label, feed) => [
  h("select", { class: "f", id: "x-res", "data-keep": "x-res", "aria-label": "Result" }, ENDS.filter(([k]) => feed || k !== "refused" || k === resultOf(q)[0]).map(([k, t]) => h("option", { value: k, selected: k === resultOf(q)[0] }, t))),
  h("label", { class: "to" }, h("small", {}, "Up to"), h("input", { class: "f", type: "date", id: "x-to", "data-keep": "x-to", max: dayKey(Date.now()), value: until(q) ? q.get("to") : "" })),
  h("input", { class: "f", type: "search", id: "x-q", placeholder: hint, "aria-label": label, value: q.get("q") })];
// What the text box leaves of a list, or nothing while the list is still the one of another choice.
const foundIn = (L, asks, q) => { const T = words(q.get("q") || ""); return L.path !== asked(L.base, asks) ? null : T.length ? L.all.filter((x) => T.every((t) => LONG[L.name].text(x).join(" ").toLowerCase().includes(t))) : L.all; };
const farH = (L, q) => (words(q.get("q") || "").length && L.more ? h("p", { class: "mu" }, `The filter looks only at what is loaded, back to ${backTo(L)}.`) : null);

// ---------- activity, and the server ----------
const FEEDS = [["", "All"], ["person", "People"], ["run", "Runs"], ["connection", "Connections"], ["alert", "Alerts"]];
// One change of the schedules may be of many: the first, and how many more.
function shortened(text) {
  const parts = text.split("; ");
  return parts.length < 3 ? parts.map((x, i) => [i ? "; " : null, whatH(x)]) : [whatH(parts[0]), " ", h("a", { href: "#/schedules" }, h("u", {}, `and ${parts.length - 1} more`))];
}
function entryH(e, own) { // own: on the page of its agent
  const what = e.agent && e.run ? [runA(e.agent, e.run), own ? null : [" on ", agentA(e.agent)]] : e.agent && !own ? agentA(e.agent) : null;
  const sched = e.schedule ? (e.n ? h("a", { href: srunHref(e.schedule, e.n) }, srunT(e.schedule, e.n)) : schedA(e.schedule)) : null;
  const small = (...x) => h("small", {}, x);
  let kids;
  if (e.kind === "run" && e.schedule) kids = [S(...res(e.result)), " ", sched, " ", small(e.text)];
  else if (e.kind === "run") kids = [S(...res(e.result)), " ", what, " ", small(byH(e.by)), byHand(jobOf(e.run)) && handEnd(e.text)[1] ? small(", who " + handEnd(e.text)[1]) : null, e.summary ? [" ", `“${e.summary}”`] : null, e.result && !["succeeded", "nothing to do"].includes(e.result) ? [h("br"), small(stoppedH(e.agent, e.run, e.text))] : null];
  else if (e.kind === "person") kids = [h("b", {}, e.by), " ", shortened(e.text), what || sched ? [": ", what, sched] : null, reasonIn(e.text, e.reason) ? null : [h("br"), small(e.reason)]];
  else if (e.kind === "alert") kids = ["Schedule ", schedA(e.schedule), " ", e.text, what ? [", ", what] : null, e.n ? [", in ", sched] : null]; // the schedule is blocked, and not its run
  else kids = [what, " ", what ? e.text : cap(e.text)];
  return h("li", { class: e.kind }, h("small", { title: full(e.at) }, at(e.at)), h("span", {}, kids));
}
// The list of what happened: everywhere, or on one agent (p.agent).
const FEED = {
  kind: (q) => (FEEDS.some(([k]) => k === q.get("kind")) ? q.get("kind") : ""),
  ends: (q) => !["connection", "alert"].includes(FEED.kind(q)),
  asks: (p) => [p.agent ? "agent=" + enc(p.agent) : "", FEED.kind(p.q) ? "kind=" + FEED.kind(p.q) : "", ...askedOf(FEED.ends(p.q) ? p.q : new Map(p.q).set("result", ""))].filter(Boolean),
  load: (p) => listOf(p, "activity", "/activity", FEED.asks(p)),
  choices: (q, kinds) => [kinds ? h("select", { class: "f", id: "x-kind", "data-keep": "x-kind", "aria-label": "What" }, FEEDS.map(([k, t]) => h("option", { value: k, selected: k === FEED.kind(q) }, t))) : null, choicesH(q, kinds ? "Person, job or text" : "Filter by name, person or text", "Filter activity", true)],
  frame: () => [h("div", { id: "x-say" }), h("div", { class: "new", id: "x-new" }), h("ul", { class: "feed", id: "x-feed" }), h("div", { id: "x-rest" })],
  // While somebody reads further down, each entry stays in its place (L.top), as the server has it now: a run that goes on may end.
  // What came since waits (p.wait), wherever its place is: an agent that was cut off tells late. Only Older adds below.
  held: (p, L, some) => {
    const { which, when } = LONG.activity, key = p.q.get("q") || "";
    if ((p.y ?? scrollY) <= 60 || L.top?.key !== key || !L.top.list.length) {
      L.top = { key, list: some };
      return some;
    }
    const { list } = L.top, has = new Set(list.map(which)), now = new Map(L.all.map((e) => [which(e), e])), more = some.filter((e) => !has.has(which(e))), older = more.filter((e) => when(e) <= when(list.at(-1)));
    p.wait = more.length - older.length;
    return (L.top.list = [...list, ...older]).map((e) => now.get(which(e)) || e);
  },
  draw: (p, L) => {
    const line = (text) => h("li", {}, h("span"), h("span", { class: "mu" }, text)), some = foundIn(L, FEED.asks(p), p.q), left = some ? [...L.left].sort() : [], ends = FEED.ends(p.q);
    $("x-res").disabled = !ends;
    $("x-res").title = ends ? "" : "These have no result";
    const [result] = resultOf(p.q), runs = ["", "run"].includes(FEED.kind(p.q)), word = words(p.q.get("q") || "");
    for (const o of $("x-res").options) if (o.value === "refused") o.disabled = FEED.kind(p.q) === "run" && !o.selected; // a run that is refused never was one
    const itsH = (a) => h("a", { href: listHref(new Map([["tab", "activity"], ["kind", FEED.kind(p.q)], ...chosen(p.q)]), "agents/" + enc(a)) }, h("u", {}, nameH(a)));
    put($("x-say"), some ? farH(L, p.q) : null);
    p.wait = 0;
    const shown = some && FEED.held(p, L, some);
    put($("x-new"), p.wait ? h("button", { class: "btn sm", type: "button", "data-act": "fresh" }, `Show ${p.wait} new`) : null);
    put($("x-feed"), !some ? line(p.why ? `Not loaded: ${p.why}` : "Loading…") : shown.length ? shown.map((e) => entryH(e, !!p.agent)) : line(L.all.length || FEED.asks(p).length > (p.agent ? 1 : 0) ? "Nothing matches." : "Nothing yet."));
    // Of these the server had more than it keeps.
    const gone = some ? L.dropped.filter((d) => timeOf(L.more) < d.at) : [], under = some && !p.agent && runs && !result;
    const named = under ? D.agents.filter((a) => word.some((w) => a.name.includes(w))) : []; // their own lists have all of their runs
    put($("x-rest"), some ? restH(L, some, shown.length ? LONG.activity.when(L.top.list.at(-1)) : undefined) : null, left.length ? h("p", { class: "mu" }, "Not all of ", left.slice(0, 4).map((a, i) => [i ? ", " : "", itsH(a)]), left.length > 4 ? ` and ${left.length - 4} more` : "",
      ` is here: ${left.length > 1 ? "they have" : "it has"} more than 50 runs or connections in a day.`) : null,
      some && p.agent && runs ? h("p", { class: "mu" }, "A schedule's turn that was skipped or refused is not here. It is on the schedule's page.") : null,
      some && !p.agent && ends && result === "refused" ? h("p", { class: "mu" }, "A schedule's turn that an agent refused is not here. It is on the page of the schedule's run.") : null,
      under ? h("p", { class: "mu" }, "A run that passed in a schedule's run is not here once that has ended. It is on the page of the schedule's run",
        named.length && named.length < 5 ? [", and in all that there is of ", named.map((a, i) => [i ? (i === named.length - 1 ? " and " : ", ") : "", itsH(a.name)])] : null, ".") : null,
      gone.slice(0, 4).map((d) => h("p", { class: "mu" }, { person: "What people did", run: "Runs of schedules", connection: "Connections", alert: "Alerts" }[d.kind] || cap(d.kind), d.agent && !p.agent ? [" on ", itsH(d.agent)] : null, `: complete since ${at(d.at)}.`, d.agent ? " The server keeps the last 5,000 of each agent." : "")),
      gone.length > 4 ? h("p", { class: "mu" }, "And others that are not complete.") : null);
  },
};
PAGES.activity = {
  nav: "activity",
  title: () => "Activity",
  load: FEED.load,
  frame: (p) => [h("header", { class: "hd" }, h("h1", {}, "Activity"), h("div", { class: "ch" }, FEED.choices(p.q))), h("div", { id: "x-tabs" }), FEED.frame()],
  draw: (p, L) => {
    put($("x-tabs"), tabsH(FEEDS.map(([k, t]) => [k, t, listHref(new Map([["kind", k], ...chosen(p.q)]), "activity")]), FEED.kind(p.q)));
    FEED.draw(p, L);
  },
};
PAGES.server = {
  nav: "",
  title: () => "Upkeep server",
  load: () => api("/server"),
  frame: () => [h("header", { class: "hd" }, h("h1", {}, "Upkeep server")), h("dl", { id: "x-sv" })],
  draw: (p, s) => {
    const V = Object.entries(Object.groupBy(D.agents, versionOf)).sort(([v, a], [w, b]) => b.length - a.length || compare(v, w));
    put($("x-sv"), [["Status", S("ok", "Up", "for ", forH(s.started))], ["Name", s.name], ["Version", s.version], ["Agents", `${s.connected} of ${s.agents} connected`],
      ["Agents' versions", V.length ? V.map(([v, L], i) => [i ? ", " : "", h("a", { href: listHref(new Map([["q", "version " + v]])) }, h("u", {}, v)), " on " + L.length]) : "none"],
      ["Schedules", [h("a", { href: "#/schedules" }, plural(s.schedules, "schedule")), " ", h("small", {}, "revision " + s.revision)]], ["Time zone", s.time_zone],
      s.people_certificate_until ? ["Certificate", [inDays(s.people_certificate_until), " ", h("small", {}, `${on(s.people_certificate_until)}, for people`)]] : null,
      s.list_problem ? ["List of machines", [S("bad", "Cannot be used"), " ", h("small", {}, `${s.list_problem}. ${s.agents ? "The server goes on with the one that it had" : "No agent can connect"}.`)]] : null,
      s.list_lines ? ["List of machines", [S("warn", plural(s.list_lines.length, "line") + " to look at"), s.list_lines.map((l) => [h("br"), h("small", {}, l)])]] : null,
      s.also_quarantined ? ["Quarantined too", s.also_quarantined.map((q, i) => [i ? h("br") : null, q.name, " ", h("small", {}, `not in the list of machines, quarantined by ${q.by} since ${at(q.at)}: ${q.reason}`)])] : null,
      s.refused ? ["Refused", s.refused.map((r, i) => [i ? h("br") : null, r.name || `Somebody at ${r.from}, who refused the server,`, " ", h("small", {}, agoH(r.at), `${r.name ? `, from ${r.from}` : ""}: ${r.why}`)])] : null].filter(Boolean).flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)]));
  },
};

// ---------- the address, and looking again ----------
let cur = { page: null, stops: [] };
let data = null; // what the page on show loaded
function parse() {
  const [path, query] = location.hash.replace(/^#/, "").split("?");
  let seg;
  try { seg = path.split("/").filter(Boolean).map(decodeURIComponent); } catch { seg = ["?"]; }
  const q = new Map(new URLSearchParams(query || "")), [a, b, c, d] = seg, n = seg.length;
  const p = (page, more) => ({ page, q, ...more });
  if (q.has("last")) q.set("ended", endedOf(q.get("last"))).delete("last");
  if (!n || (a === "agents" && n === 1)) return p("agents");
  if (a === "agents" && n === 2) return p("agent", { agent: b });
  if (a === "agents" && n === 4 && c === "jobs") return p("job", { agent: b, job: d });
  if (a === "agents" && n === 4 && c === "runs") return p("run", { agent: b, run: d, job: jobOf(d) });
  if (a === "groups" && n === 2) return p("group", { group: b });
  if (a === "schedules" && n === 2) return p("schedule", { schedule: b });
  if (a === "schedules" && n === 3 && c === "edit") return p("editor", { schedule: b });
  if (a === "new-schedule" && n === 1) return p("editor", { schedule: "" });
  if (a === "schedules" && n === 4 && c === "runs" && /^[1-9]\d*$/.test(d)) return p("srun", { schedule: b, n: d });
  return ["groups", "schedules", "activity", "server"].includes(a) && n === 1 ? p(a) : p("");
}

// Where a person was on each page of the browser's history, for when they come back to it: how far down, and how many runs.
const WAS = new Map();
let visits = 0;
history.scrollRestoration = "manual";

async function route() {
  const to = parse();
  if (cur.page === "editor" && unsaved()) { // back to it first, and there the question
    const there = location.hash;
    history.replaceState({ id: cur.id }, "", cur.hash);
    if (!$("dlg").open) asks("discard", there);
    return;
  }
  if (cur.page === "editor") ED = null;
  if (cur.ready && !cur.failed && cur.page === "run" && to.page === "run" && to.agent === cur.agent && to.run === cur.run) { // its other view
    const find = to.q.get("find") !== cur.q.get("find") && to.q.get("find");
    if (to.q.has("step") && to.q.get("step") !== cur.q.get("step")) RV.want = to.q.get("step");
    Object.assign(cur, { q: to.q, hash: location.hash });
    if (PAGES.run.view(cur)) look(cur); // for the config, or the facts of the job's later runs
    if (!find) return redraw();
    PAGES.run.turn(cur); // the search found something in this very run
    $("o-q").value = find;
    runFind();
    return redraw();
  }
  for (const s of cur.stops) s();
  left.abort();
  left = new AbortController();
  if (cur.ready) WAS.set(cur.id, { y: scrollY, x: $("x-tw")?.scrollLeft, older, lists: cur.lists, open: [...main.querySelectorAll("details[open]")].map((x) => x.firstChild.textContent) });
  const id = history.state?.id || `${Date.now()}-${++visits}`, was = WAS.get(id);
  history.replaceState({ id }, "");
  const p = (cur = { ...parse(), id, hash: location.hash, stops: [], lists: was?.lists || {}, turns: {}, y: was?.y }), P = PAGES[p.page];
  older = was?.older || 12;
  $("stale").hidden = true;
  for (const a of document.querySelectorAll("[data-nav]")) a.toggleAttribute("aria-current", a.dataset.nav === P?.nav);
  document.title = (P ? P.title(p) + " · " : "") + "Upkeep";
  try {
    if (!P) throw new Error("There is no such page.");
    await base();
    if (cur !== p) return;
    const d = P.load ? await P.load(p) : null;
    if (cur !== p) return;
    data = d;
    main.className = P.fit?.(p) ? "fit" : "";
    const keep = document.activeElement?.dataset?.keep;
    main.replaceChildren(...flat(P.frame(p)));
    p.ready = true;
    P.start?.(p, d);
    P.draw(p, d);
    if (keep) main.querySelector(`[data-keep="${keep}"]`)?.focus({ preventScroll: true });
    for (const x of main.querySelectorAll("details")) x.open = was ? was.open.includes(x.firstChild.textContent) : x.open;
    if (was?.x && $("x-tw")) $("x-tw").scrollLeft = was.x;
    scrollTo(0, was?.y || 0);
    p.y = undefined;
    if (!was) P.at?.();
    fresh();
  } catch (e) {
    if (cur !== p) return;
    if (e instanceof SignedOut) return signIn(e.canSignIn);
    cannot(e);
  }
  if (cur === p) again(p);
}
function cannot(e) {
  main.className = "";
  main.replaceChildren(h("h1", {}, "Cannot show this"), note("bad", e.message), h("p", { class: "mt" }, h("a", { href: "#/agents" }, h("u", {}, "All agents"))));
  cur.failed = true;
}
const redraw = () => { if (cur.ready && !cur.failed) PAGES[cur.page].draw(cur, data); };

// again looks again every 15 seconds, and every 5 while something runs. When that fails, the page says since when it
// shows what it shows; when the session is gone, it asks to sign in.
function again(p) {
  const t = setTimeout(async () => {
    if (!document.hidden) await look(p);
    if (cur === p) again(p);
  }, D?.agents.some((a) => a.running) || D?.status.some((s) => s.going) ? 5000 : 15000);
  p.stops.push(() => clearTimeout(t));
}

async function look(p) {
  const turn = (p.turn = (p.turn || 0) + 1); // the one that began last says how it is
  try {
    await base();
    const P = PAGES[p.page];
    if (P && p.failed) return cur === p && route(); // it could not be shown: maybe it can now
    const d = P?.load ? await P.load(p) : null;
    if (cur !== p || p.turn !== turn) return;
    p.why = "";
    if (P) {
      data = d;
      P.draw(p, d);
    }
    fresh();
  } catch (e) {
    if (cur !== p || p.turn !== turn) return;
    if (e instanceof SignedOut) return signIn(e.canSignIn);
    p.why = e.message;
    redraw();
    stale(e);
  }
}

let shownAt = 0;
function fresh() {
  shownAt = Date.now();
  $("stale").hidden = true;
  // A list that cannot be used lets nobody in once the server restarts.
  put($("up"), ...(D.list.list_problem ? [ic("bad"), "List of machines cannot be used"] : D.list.list_lines ? [ic("warn"), "List of machines: ", plural(D.list.list_lines.length, "line"), " to look at"] : [ic("ok"), "Server up"]));
  const badge = (id, n, what) => { $(id).textContent = n || ""; $(id).title = `${n} ${what}`; };
  badge("n-agents", D.agents.filter(needs).length, "need attention");
  badge("n-groups", D.groups.filter(groupNeeds).length, "need attention");
  badge("n-schedules", D.status.filter((s) => s.blocked).length, "blocked");
}
function stale(e) {
  $("stale").textContent = "Not updated since " + hms(shownAt || Date.now());
  $("stale").title = e.message;
  $("stale").hidden = false;
}

// signIn stops the page, and shows how to sign in, or that nobody can.
function signIn(can) {
  // What was being asked for or edited is there again afterwards.
  if (ASK && !ASK.plain) keep({ act: ASK.act, args: ASK.args, reason: $("m-reason").value.trim(), time: timeGiven(), days: daysGiven() });
  else if (cur.page === "editor" && unsaved()) keep();
  for (const s of cur.stops) s();
  cur = { page: null, stops: [], failed: true };
  $("pal").close();
  $("dlg").close();
  for (const id of ["who", "stale", "rail"]) $(id).hidden = true;
  const to = location.hash.replace(/^#/, "") || "/agents";
  main.className = "";
  main.replaceChildren(h("div", { class: "card" }, h("h1", {}, "Upkeep"), can === false
    ? h("p", {}, "Nobody can sign in to this Upkeep server's web interface: its server.yaml has no people.sign_in.")
    : [h("p", {}, "Sign in to see the agents, their groups and their runs."), h("a", { class: "btn key", href: "/sign-in?to=" + enc(to) }, "Sign in")]));
}

// ---------- search: one box for everything ----------
const PAL = { list: [], i: 0, runs: [], latest: {}, num: null, out: null, stop: null, timer: 0, asked: new Set() }; // latest, num and out: how the search went among the latest runs, for a number, and in the output
function palKeep(runs) {
  PAL.runs = [...new Map([...PAL.runs, ...runs].map((r) => [r.agent + "/" + r.run, r])).values()].sort((a, b) => b.started - a.started);
  if ($("pal").open) palDraw();
}
// palNumber gets every run with a number, however old it is.
async function palNumber(n, signal) {
  const num = (PAL.num = { n, busy: true });
  try {
    for (let more = ""; ; ) {
      const got = await (await ask(`/runs?number=${n}${more && "&before=" + enc(more)}`, patient(signal))).json();
      if (PAL.num !== num) return;
      palKeep(got.runs);
      if (!(more = got.more)) break;
    }
    num.all = true;
  } catch (e) {
    if (PAL.num !== num || e.name === "AbortError") return;
    num.why = e.message;
  }
  num.busy = false;
  if ($("pal").open) palDraw();
}
const numberIn = (q) => /(?:^|\s)#(\d+(?:\.\d+)?)(?=\s|$)/.exec(q)?.[1];
// palLook looks for what was typed in the output of the runs, a little after the last key, and for the runs with a number such as #55.
function palLook() {
  const q = $("pal-q").value.trim(), n = numberIn(q), number = n && !(PAL.num?.n === n && PAL.num.all);
  clearTimeout(PAL.timer);
  PAL.stop?.abort();
  PAL.out = null;
  const long = new TextEncoder().encode(q).length >= 3;
  if (!long && !n) return;
  if (long) PAL.out = { q, busy: true };
  if (number) PAL.num = { n, busy: true };
  PAL.timer = setTimeout(async () => {
    const stop = (PAL.stop = new AbortController());
    if (number) palNumber(n, stop.signal);
    if (!long) return;
    const found = await ask("/find?q=" + enc(q), patient(stop.signal)).then((r) => r.json(), (e) => (e.name === "AbortError" ? null : { runs: [], why: e.message }));
    if (!found || PAL.stop !== stop) return;
    PAL.out = { q, ...found };
    if ($("pal").open) palDraw();
  }, 250);
}
// marked is text with what was looked for in it marked.
function marked(text, q) {
  const i = text.toLowerCase().indexOf(q.toLowerCase());
  return i < 0 ? text : [text.slice(0, i), h("mark", {}, text.slice(i, i + q.length)), text.slice(i + q.length)];
}
// palRuns is the first of these jobs, each of an agent, that can be asked for now. That is in the agents' configs, which are
// asked for when somebody looks for a job.
function palRuns(L) {
  const some = L.slice(0, 24), later = [...new Set(some.map(([a]) => a.name))].filter((a) => !CONFIGS.has(a) && !PAL.asked.has(a));
  later.forEach((a) => PAL.asked.add(a)); // once each time the search is opened
  if (later.length) Promise.allSettled(later.map((a) => config(a, stays))).then((all) => { if ($("pal").open && all.some((x) => x.status === "fulfilled")) palDraw(); });
  return some.filter(([a, j]) => CONFIGS.has(a.name) && !runWhy(a, CONFIGS.get(a.name), j)).map(([a, j]) => ({ ask: ["run", a.name, j], href: jobHref(a.name, j), left: ["Run ", h("b", {}, j), ` on ${a.name}…`] }));
}
// palTry is what one can look for, of what this server has: an agent, its job, one run, and a fact.
function palTry() {
  const a = D.agents.find((x) => x.last) || D.agents.find((x) => x.jobs?.length) || D.agents[0], j = (byHand(a?.last?.job) ? "" : a?.last?.job) || a?.jobs?.[0], r = PAL.runs[0];
  wantFacts();
  const all = D.agents.flatMap((x) => factsOn(x.name)), F = all.map((f) => f.text).filter((f) => f.length <= 32 && !/\s/.test(f)), n = all.find((f) => +f.value > 0 && NUMBER.test(f.value) && f.key !== "reboot.required");
  return [[a && [host(a.name), "an agent"], j && [`${host(a.name)} ${j}`, "its job, and the runs"], r && [`${host(r.agent)} ${runT(r.run)}`, "one run, however old"]].filter(Boolean), F.length ? [[F.find((f) => f === "reboot.required=1") || F.find((f) => /^reboot\.required=/.test(f)) || F[0], "the agents with this fact"], n && [n.key + ">0", "those where it is more than 0"]].filter(Boolean) : []];
}
function palFind(q) {
  const T = typedIn(q), hit = (s) => T.every((t) => s.toLowerCase().includes(t)), out = [];
  const add = (title, items, max, hint = "") => { if (items.length) out.push([title + (items.length > max && title !== "Do" ? ` (${max} of ${items.length}${hint})` : ""), items.slice(0, max)]); };
  const agent = (a, facts) => ({ href: agentHref(a.name), left: nameH(a.name), right: facts?.length ? facts.map((f) => h("span", { class: "fs" }, foundS(f))) : statusH(a) });
  if (!T.length) {
    add("Needs attention", D.agents.filter(needs).map((a) => agent(a)), 6);
    const [A, F] = palTry();
    add("Running now", D.agents.filter((a) => a.running).map((a) => ({ href: runHref(a.name, a.running.run), left: [h("b", {}, runT(a.running.run)), " on " + a.name], right: statusH(a) })), 6);
    add("What you can look for", [...A, ...F].map(([fill, right]) => ({ fill, left: h("code", {}, fill), right })), 9);
    return out;
  }
  // What a person can do, which comes first when they type it: run a job, write a schedule, or edit one.
  const doIt = () => {
    if (barred()) return;
    add("Do", [
      ...(T.length > 1 && T.some((t) => "edit".startsWith(t) || "change".startsWith(t)) ? D.doc.filter((s) => hit(`edit change schedule ${s.name}`)).map((s) => ({ href: schedHref(s.name) + "/edit", left: ["Edit schedule ", h("b", {}, s.name), "…"] })) : []),
      ...(hit("new schedule add") ? [{ href: "#/new-schedule", left: "New schedule…" }] : []),
      ...palRuns(D.agents.flatMap((a) => (a.jobs || []).filter((j) => a.connected && hit(`run ${j} on ${a.name}`)).map((j) => [a, j]))),
    ], T.includes("run") ? 8 : 3);
  };
  if (T[0] === "run") doIt();
  const first = (a) => (a.name.startsWith(T[0]) ? 0 : 1);
  const M = matching(T).sort(([a], [b]) => first(a) - first(b)).map(([a, f]) => [agent(a, f), f.length]);
  add("Agents", M.filter(([, facts]) => !facts).map(([a]) => a), 7);
  const onJob = Map.groupBy(D.agents.flatMap((a) => a.jobs || []), (j) => j);
  add("Jobs", [...onJob].filter(([j]) => T.some((t) => j.toLowerCase().includes(t)) && hit("job " + j)).map(([j, on]) => ({ href: listHref(new Map([["job", j]])), left: ["Job ", h("b", {}, j), ", on " + plural(on.length, "agent")] })).concat(D.agents.flatMap((a) => (a.jobs || []).filter((j) => T.some((t) => j.toLowerCase().includes(t)) && hit(`job ${j} ${a.name} ${a.group || ""}`)).map((j) => {
    const n = nextOf(a, j);
    return { href: jobHref(a.name, j), left: [h("b", {}, j), " on " + a.name], right: !n ? "not scheduled" : stuck(a, j, n) ? "not while blocked" : n.waits ? "next now" : offHere(n) ? offHere(n) : n.off ? `schedule ${n.schedule} is ${n.off}` : n.at ? "next " + at(n.at) : "" };
  }))), 6);
  add("Groups", D.groups.filter((g) => hit(`group ${g.name} ${g.members.join(" ")}`)).map((g) => { const k = g.members.map(agentOf).find((a) => a && holds(a)); return { href: groupHref(g.name), left: h("b", {}, g.name), right: k ? host(k.name) + " holds the lease" : plural(g.members.length, "member") }; }), 4);
  add("Schedules", D.doc.filter((s) => hit(`schedule ${s.name} ${s.job} ${s.targets.join(" ")}`)).map((s) => ({ href: schedHref(s.name), left: h("b", {}, s.name), right: whenNext(stateOf(s.name)) })), 4);
  // One run of a schedule, which has its number too.
  const N = numberIn(q), W = T.filter((t) => !t.startsWith("#")).join(" ");
  if (N && !N.includes(".") && W) add("Runs of schedules", D.status.filter((s) => +N && +N <= s.runs && W.split(" ").every((t) => `schedule ${s.name}`.toLowerCase().includes(t))).map((s) => ({ href: srunHref(s.name, +N), left: h("b", {}, cap(srunT(s.name, +N))) })), 4);
  add("Runs, newest first", PAL.runs.filter((r) => { const s = `run ${r.job} ${r.agent} ${agentOf(r.agent)?.group || ""} ${foundBy(r.result)}`.toLowerCase(); return T.every((t) => (/^#\d+(\.\d+)?$/.test(t) ? t === "#" + numberOf(r.run) : s.includes(t))); })
    .map((r) => ({ href: runHref(r.agent, r.run), left: [h("b", {}, runT(r.run)), ` ${r.agent}, ${at(r.started)}`], right: S(...res(r.result)) })), 6, numberIn(q) ? ", add an agent or a job" : ", add a number such as #55");
  if (T[0] !== "run") doIt();
  const F = M.filter(([, facts]) => facts).map(([a]) => a);
  add("Agents, by their facts", F, 7); // after what has the words in its name
  if (F.length > 7) out.at(-1)[1].push({ href: listHref(new Map([["q", q.trim()]])), left: `All ${F.length} in the list of agents`, right: "" });
  const O = PAL.out?.q === q.trim() ? PAL.out : null;
  if (O?.runs) add("In output, newest first", O.runs.map((r) => ({ href: runHref(r.agent, r.run) + "?find=" + enc(O.q), left: [h("b", {}, runT(r.run)), ` ${r.agent}, ${at(r.started)}`], right: h("code", {}, marked(r.text, O.q)) })), 8);
  return out;
}
function palDraw() {
  const q = $("pal-q").value.trim(), found = palFind(q), O = PAL.out?.q === q ? PAL.out : null, N = PAL.num && PAL.num.n === numberIn(q) ? PAL.num : null;
  const chosen = PAL.moved ? PAL.list[PAL.i] : null, same = (x) => x && x.href === chosen.href && x.fill === chosen.fill && !x.ask === !chosen.ask;
  PAL.list = found.flatMap(([, items]) => items);
  if (chosen && !same(PAL.list[PAL.i])) PAL.i = Math.max(PAL.list.findIndex(same), 0); // it moves with what comes and goes above it
  PAL.i = Math.max(0, Math.min(PAL.i, PAL.list.length - 1));
  let i = 0;
  const quiet = !q && !D.agents.some((a) => a.running || needs(a)) && h("p", { class: "none" }, "Nothing runs, and nothing needs attention.");
  put($("pal-r"), quiet, found.length ? found.map(([title, items]) => [h("h3", {}, title), items.map((x) => { const on = i === PAL.i; return h("a", { role: "option", id: "po-" + i++, href: x.href, tabindex: x.href ? null : "0", class: on ? "on" : null, "aria-selected": on }, h("span", {}, x.left), h("small", {}, x.right)); })]) : !q ? null : h("p", { class: "none" }, O?.busy || N?.busy ? "Looking…" : O?.why || N?.why || PAL.latest.why ? "Nothing matches in what was searched." : noneH(typedIn(q), "Nothing matches.")));
  put($("pal-n"), (!q ? ["Words that a script printed are found too, in the output of the runs"] : [N?.busy ? `Looking for #${N.n}…` : N?.why ? `Runs with #${N.n} were not searched: ${N.why}` : "",
    N ? "" : PAL.latest.why ? "Runs were not searched: " + PAL.latest.why : PAL.latest.back ? `Runs searched back to ${at(PAL.latest.back)}. A number such as #55 finds older ones` : "",
    !O ? "" : O.busy ? "Looking in the output…" : O.why ? "The output was not searched: " + O.why : !O.cut ? "" : O.back_to ? `Output searched back to ${at(O.back_to)}` : "There was no time to search all output"]).filter(Boolean).map((x) => h("p", {}, x)));
  $("pal-q").setAttribute("aria-activedescendant", "po-" + PAL.i);
}
function palOpen() {
  if ($("rail").hidden || !D || $("dlg").open) return;
  if (!$("pal").open) {
    $("pal-q").value = "";
    Object.assign(PAL, { i: 0, moved: false, out: null, num: null, runs: [], latest: {} });
    PAL.asked.clear();
    palDraw();
    $("pal").showModal();
    const latest = PAL.latest;
    api("/runs", stays).then(({ runs, more }) => { latest.back = more && timeOf(more); if (PAL.latest === latest) palKeep(runs); }, (e) => { latest.why = e.message; }); // the rest is there without them
  }
  $("pal-q").focus();
}
$("pal-q").addEventListener("input", () => { Object.assign(PAL, { i: 0, moved: false }); palLook(); palDraw(); });
$("pal-q").addEventListener("keydown", (e) => {
  const d = { ArrowDown: 1, ArrowUp: -1 }[e.key];
  if (d) {
    e.preventDefault();
    PAL.i = (PAL.i + d + PAL.list.length) % Math.max(1, PAL.list.length);
    PAL.moved = true;
    palDraw();
    $("po-" + PAL.i)?.scrollIntoView({ block: "nearest" });
  } else if (e.key === "Enter" && PAL.list[PAL.i]) {
    e.preventDefault();
    palGo(PAL.list[PAL.i]);
  }
});
$("pal-r").addEventListener("keydown", (e) => { if (e.key === "Enter" && e.target.id && !e.target.href) e.target.click(); });
function palGo(x) {
  if (x.fill) {
    $("pal-q").value = x.fill;
    $("pal-q").focus();
    return $("pal-q").dispatchEvent(new Event("input"));
  }
  $("pal").close();
  if (x.ask) asks(...x.ask);
  else location.hash = x.href;
}
$("pal").addEventListener("click", (e) => {
  const a = e.target.closest("a"), x = a && PAL.list[+a.id.slice(3)];
  if (x?.ask || x?.fill) { e.preventDefault(); palGo(x); } else if (a || e.target === $("pal") || e.target.closest("#pal-x")) $("pal").close();
});

// ---------- what a person does on the page ----------
// The step that a person chose is in the address, so that Back and a link that was sent open at it. Empty is all output.
function stepAt(name) {
  history.replaceState(history.state, "", runHref(cur.agent, cur.run) + (name === null ? "" : "?step=" + enc(name)));
  Object.assign(cur, { hash: location.hash, q: parse().q });
}
// textOf has folded tries too. What a script printed is set in, so that none of it looks like a command or a line of the agent's.
const textOf = (parts) => parts.flatMap((p) => [...p.el.querySelectorAll("div")]).map((d) => `${d.firstChild.title}  ${d.matches(".cmd") ? "$ " : d.matches(".ag,.bad,.end") ? "==" : "  "} ${d.lastChild.textContent.replaceAll("\n", "\n     ")}\n`);
const ACTS = {
  run: (b) => asks("run", b.dataset.a, b.dataset.j),
  abort: (b) => asks("abort", b.dataset.a, b.dataset.r),
  ...Object.fromEntries(["pause", "resume", "quarantine", "unquarantine"].map((k) => [k, (b) => asks(k, b.dataset.a, b.dataset.j)])),
  ...Object.fromEntries(["spause", "sresume", "sanyway", "srun", "sskip", "sunskip", "suncall", "sremove"].map((k) => [k, (b) => asks(k, b.dataset.s)])),
  freeze: () => asks("freeze"),
  unfreeze: (b) => asks("unfreeze", b.dataset.from, b.dataset.to),
  ...Object.fromEntries(["sstop", "sforget"].map((k) => [k, (b) => asks(k, b.dataset.s, b.dataset.n)])),
  target: (b) => edMove(+b.dataset.i, b.dataset.o),
  everyday: () => { ED.days = [...WEEK]; for (const x of $("e-days").querySelectorAll("input")) x.checked = true; edChanged(); },
  reload: () => { ED = null; route(); },
  find: palOpen,
  cli: () => asks("cli"),
  col: (b) => { const k = b.dataset.k; if (LIST.menu === k) return menuClose(true); LIST.menu = k; LIST.kept = null; redraw(); $("x-menu").focus(); },
  sort: (b) => { const by = (b.dataset.down === "1" ? "-" : "") + LIST.menu; refilter((q) => q.set("sort", by === "name" ? "" : by)); menuClose(true); },
  untick: () => refilter((q) => q.delete(LIST.menu)),
  unchip: (b) => refilter((q) => { const L = ticked(q, b.dataset.k).filter((x) => x !== b.dataset.v); q.set(b.dataset.k, L.join(",")); }),
  unfilter: () => { $("x-q").value = ""; refilter((q) => { for (const k of [...q.keys()]) if (!["sort", "job"].includes(k)) q.delete(k); }); },
  more: () => { older += 24; redraw(); },
  upall: () => { cur.all = true; redraw(); $("x-up").querySelector("a")?.focus({ preventScroll: true }); },
  goon: (b) => {
    const L = cur.lists[b.dataset.v];
    if (L.busy) return;
    L.shown += LONG[L.name].step || 0;
    L.asked = true;
    if (L.has >= L.shown || !L.more) redraw();
    else goOn(cur, L);
  },
  fresh: () => { scrollTo(0, 0); redraw(); $("x-feed").querySelector("a")?.focus({ preventScroll: true }); },
  scale: () => { toScale = !toScale; redraw(); },
  part: (b) => { if ($("o-q").value && b.dataset.v) { $("o-q").value = ""; runFind(); } Object.assign(RV, { sel: b.dataset.v, auto: false, before: null, want: null }); stepAt(b.dataset.v); runDraw(); },
  newest: () => { getSelection().empty(); if ($("o-q").value) { $("o-q").value = ""; runFind(); } RV.auto = true; RV.want = null; stepAt(null); RV.bottom = true; $("o-jump").hidden = true; runDraw(); $("o-log").scrollTop = $("o-log").scrollHeight; },
  hit: (b) => runHit(+b.dataset.v),
  fold: (b) => { const f = foldOf.get(b.parentNode); foldDraw(Object.assign(f, { open: !f.open })); if ((RV.bottom = atEnd())) $("o-jump").hidden = true; },
  copy: async (b) => {
    const cmd = b.dataset.v, text = cmd || textOf(RV.parts.filter((p) => !p.el.hidden)).join("");
    if (!text) return toast("There is no output yet");
    try {
      await navigator.clipboard.writeText(text);
      toast("Copied " + (cmd || (RV?.sel ? "the output of " + RV.sel : "all output")));
    } catch { toast("Not copied: the browser did not allow it"); }
  },
  download: () => {
    const text = textOf(RV.parts), u = URL.createObjectURL(new Blob(text, { type: "text/plain" }));
    h("a", { href: u, download: `${host(cur.agent)}-${cur.run}.txt` }).click();
    setTimeout(() => URL.revokeObjectURL(u), MIN);
  },
};
document.addEventListener("click", (e) => {
  const b = e.target.closest("[data-act]");
  if (b) return b.dataset.act === "find" || cur.ready ? ACTS[b.dataset.act](b) : null;
  if (LIST.menu && !e.target.closest("#x-menu")) menuClose();
  const to = e.target.closest("[data-h]");
  if (to && !e.target.closest("a,button") && !getSelection().toString()) location.hash = to.dataset.h;
});
// A browser leaves what gets the focus where it is if a part of it shows, also beside what x-tw's scroll-padding keeps free.
document.addEventListener("keyup", (e) => { if (e.key === "Tab" && e.target.closest?.(".mx :is(td,th)+*")) e.target.scrollIntoView({ block: "nearest", inline: "nearest" }); });
// A step's name and its piece on the time line light up together.
for (const [type, on] of [["mouseover", true], ["mouseout", false], ["focusin", true], ["focusout", false]]) document.addEventListener(type, (e) => {
  const a = e.target.closest?.("a[data-p]");
  if (a) for (const x of a.closest(".gl,.ln").querySelectorAll(`[data-p="${a.dataset.p}"]`)) x.classList.toggle("on", on);
});
document.addEventListener("input", (e) => {
  if (e.target.id === "x-q" && cur.ready) refilter((q) => q.set("q", e.target.value));
  if (e.target.id === "x-job" && cur.page === "agents") { // a page of its own, so that Back leads to this one; what is chosen stays, but for the columns that only one of them has
    const jobs = e.target.value && jobIs(cur.q);
    const to = listHref(new Map([["job", e.target.value], ...[...cur.q].filter(([k, v]) => k !== "job" && (jobs || !["ended", "success"].includes(k === "sort" ? v.replace("-", "") : k)))]));
    // The arrow keys choose each job on their way: a page that is not there yet gives its place to the next one.
    if (cur.ready && cur.hash === location.hash) location.hash = to;
    else location.replace(to);
  }
  if (["x-kind", "x-only"].includes(e.target.id) && cur.ready) refilter((q) => q.set(e.target.id.slice(2), e.target.value), true);
  if (e.target.id === "x-res" && cur.ready) refilter((q) => q.set("result", e.target.value), true);
  if (e.target.id === "x-to" && cur.ready) refilter((q) => until(q.set("to", e.target.value)) || q.delete("to"), true); // while one types, it is no date yet
});
document.addEventListener("change", (e) => {
  if (e.target.closest("#x-menu") && cur.ready) refilter((q) => { const T = ticked(q, LIST.menu), v = e.target.value; q.set(LIST.menu, (e.target.checked ? [...T, v] : T.filter((x) => x !== v)).join(",")); });
});
document.addEventListener("keydown", (e) => {
  const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName);
  if (e.key === "Escape" && LIST.menu) menuClose(true);
  else if ((e.key === "/" && !typing && !e.ctrlKey && !e.metaKey && !e.altKey) || (e.key.toLowerCase() === "k" && (e.ctrlKey || e.metaKey))) {
    e.preventDefault();
    palOpen();
  }
});
addEventListener("scroll", () => { if (cur.wait && scrollY <= 60) redraw(); }, { passive: true });
let resized = 0;
addEventListener("resize", () => { clearTimeout(resized); resized = setTimeout(() => { if (D && cur.page) redraw(); }, 150); });

async function start() {
  try {
    ME = await api("/me");
    $("who-name").textContent = `${ME.name} (${ME.role})`;
    $("who").hidden = $("rail").hidden = false;
  } catch (e) {
    if (e instanceof SignedOut) return signIn(e.canSignIn);
    main.replaceChildren(h("h1", {}, "Cannot reach the Upkeep server"), note("bad", e.message));
    return;
  }
  const was = kept();
  if (was) history.replaceState(null, "", was.hash);
  if (was?.ed) ED = was.ed;
  addEventListener("hashchange", route);
  addEventListener("beforeunload", (e) => { if (cur.page === "editor" && !leaving && unsaved()) e.preventDefault(); });
  await route();
  if (!was?.act || !cur.ready || cur.failed) return;
  if (was.act === "save") await edTry();
  if (was.act === "run") await config(was.args[0]).catch(() => null); // for the job's steps
  asks(was.act, ...was.args);
  if (was.time && ASK?.when) whenFor(ASK.when, was.time);
  if (was.days && ASK?.days) daysFor(true, was.days);
  $("m-reason").value = was.reason;
  if (was.tick && $("m-tick") && was.tick === ASK.more.key) $("m-tick").checked = true; // the person's word is of the key that they saw
}
start();
