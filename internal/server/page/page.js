"use strict";
// The Upkeep server's page (decision 46). It reads what it shows from the API, as upkeepctl does, changes nothing, and
// writes what agents and their scripts say as text, never as HTML.

const main = document.getElementById("main");
let current = 0; // the view on show; a view that is no longer shown writes nothing
let stops = []; // what the view on show runs: timers and streams, stopped when it goes

// SignedOut is the server's answer without a session that is good; canSignIn is false when nobody can sign in to it.
class SignedOut extends Error {
  constructor(canSignIn) {
    super("not signed in");
    this.canSignIn = canSignIn !== false;
  }
}

// h makes an element: h("a", {href: "#/agents", class: "s ok"}, "text", child, [more]).
function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? "" : String(v));
  }
  for (const k of kids.flat(Infinity)) {
    if (k !== null && k !== undefined && k !== false) e.append(k instanceof Node ? k : String(k));
  }
  return e;
}

const enc = encodeURIComponent;

async function api(path, signal) {
  const r = await fetch("/api/v1" + path, { credentials: "same-origin", headers: { Accept: "application/json" }, signal });
  const body = await r.json().catch(() => ({}));
  if (r.status === 401) throw new SignedOut(body.sign_in);
  if (!r.ok) throw new Error(body.error || r.status + " " + r.statusText);
  return body;
}

// stream calls each with each of the messages that a path gives, one JSON object a line, until it ends.
async function stream(path, each, signal) {
  const r = await fetch("/api/v1" + path, { credentials: "same-origin", signal });
  if (r.status === 401) throw new SignedOut((await r.json().catch(() => ({}))).sign_in);
  if (!r.ok) {
    const body = await r.json().catch(() => ({}));
    throw new Error(body.error || r.status + " " + r.statusText);
  }
  const reader = r.body.pipeThrough(new TextDecoderStream()).getReader();
  let buf = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += value;
    let i;
    const batch = [];
    while ((i = buf.indexOf("\n")) >= 0) {
      const line = buf.slice(0, i);
      buf = buf.slice(i + 1);
      if (line) batch.push(JSON.parse(line));
    }
    if (batch.length) each(batch);
  }
}

// Words and colours.
const resultClass = { succeeded: "ok", "nothing to do": "ok", "reboot pending": "warn", deferred: "warn", aborted: "idle", failed: "bad", blocked: "bad" };
const statusClass = {
  online: "ok",
  running: "run",
  down: "run",
  lost: "bad",
  blocked: "bad",
  "config differs": "bad",
  "certificate expires": "warn",
  "reboot pending": "warn",
};

function ago(ms) {
  const s = Math.round((Date.now() - ms) / 1000);
  if (s < 60) return "just now";
  if (s < 3600) return Math.floor(s / 60) + " min ago";
  if (s < 86400) return Math.floor(s / 3600) + " h ago";
  return Math.floor(s / 86400) + " d ago";
}

function took(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return s + "s";
  const m = Math.floor(s / 60);
  if (m < 60) return m + "m" + (s % 60 ? " " + (s % 60) + "s" : "");
  return Math.floor(m / 60) + "h " + (m % 60) + "m";
}

const clock = (ms) => new Date(ms).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });
const full = (ms) => new Date(ms).toLocaleString();

// name shows a full name with its first label first: lbint01 .infra.example.com
function name(n) {
  const i = n.indexOf(".");
  return i < 0 ? h("b", {}, n) : h("span", { class: "nw" }, h("b", {}, n.slice(0, i)), h("span", { class: "dom" }, n.slice(i)));
}

// runTitle is patch #15 for patch-15.
function runTitle(run) {
  const i = run.lastIndexOf("-");
  return i < 0 ? run : run.slice(0, i) + " #" + run.slice(i + 1);
}

function result(r) {
  if (!r) return h("span", { class: "mu" }, "none yet");
  if (!r.result) return h("span", { class: "s run" }, "running");
  return h("span", { class: "s " + (resultClass[r.result] || "idle") }, r.result);
}

// statusSince is since when an agent has its status, when the server knows.
function statusSince(a) {
  if (a.status === "lost") return a.lost_since;
  if (a.status === "down") return a.down_since;
  if (a.status === "blocked" && a.blocked) return a.blocked[0].since;
  if (a.status === "reboot pending" && a.reboot) return a.reboot.since;
  return 0;
}

function status(a) {
  const t = statusSince(a);
  return h("span", { class: "s " + (statusClass[a.status] || "idle"), title: t ? a.status + " since " + full(t) : null }, a.status);
}

// unknown marks an agent whose own state the server doesn't know, so that its status is only what the server knows.
const unknown = (a) => (a.state_unknown ? h("small", { class: "unk", title: a.state_unknown }, " own state unknown") : null);

// since says since when an agent has its status, or for a certificate near its end, when that is.
function since(a) {
  if (a.status === "certificate expires" && a.expires) return h("small", { title: full(a.expires.until) }, " " + until(a.expires.until));
  const t = statusSince(a);
  return t ? h("small", { title: full(t) }, " " + ago(t)) : null;
}

// until says when a time to come is: in 20 d, or expired.
function until(ms) {
  const d = Math.ceil((ms - Date.now()) / 86400000);
  return d <= 0 ? "expired" : d === 1 ? "in 1 d" : "in " + d + " d";
}

// certWord names an agent's certificate by its use.
const certWord = { connection: "Its connection certificate", lease: "Its certificate for lease messages", ca: "The CA's certificate" };

// when is ", 3 h ago", with the time in full on hover, or nothing for a time that the agent didn't know.
const when = (ms) => (ms ? [", ", h("span", { title: full(ms) }, ago(ms))] : null);

// said is what an agent says of itself: what blocked it, the reboot it needs, its lease, and a certificate near its end;
// for one that isn't connected, as it said last.
function said(a, info) {
  const run = (r) => h("a", { href: runHref(a, r) }, runTitle(r));
  const out = (info.blocked || []).map((b) =>
    h("p", { class: "note bad" }, h("b", {}, "Blocked"), " by ", run(b.run), when(b.since), ": ", b.why, h("br"), h("small", {}, "Look at the machine, do what is left, and then: sudo upkeep unblock")),
  );
  if (info.more_blocked) out.push(h("p", { class: "note bad" }, info.more_blocked + " more runs blocked it"));
  if (info.reboot) out.push(h("p", { class: "note warn" }, h("b", {}, "Reboot pending"), " for step " + info.reboot.step + " of ", run(info.reboot.run), when(info.reboot.since)));
  if (info.lease)
    out.push(
      h(
        "p",
        { class: "note" },
        info.lease.held
          ? ["Has the group's lease for ", run(info.lease.run), when(info.lease.since)]
          : ["Asks for the group's lease for ", run(info.lease.run), info.lease.waits ? ": " + info.lease.waits : ""],
      ),
    );
  if (info.expires)
    out.push(
      h(
        "p",
        { class: "note warn" },
        (certWord[info.expires.use] || info.expires.use) + (info.expires.until > Date.now() ? " expires " + until(info.expires.until) : " has expired") + ", " + full(info.expires.until),
      ),
    );
  if (info.said_at && out.length) out.unshift(h("p", { class: "mu" }, "As it said ", h("span", { title: full(info.said_at) }, ago(info.said_at)), ", before its connection ended:"));
  if (info.state_unknown) out.push(h("p", { class: "note warn" }, "Its own state is unknown, so its status is only what the server knows: " + info.state_unknown));
  return out;
}

const agentHref = (a) => "#/agents/" + enc(a);
const runHref = (a, run) => "#/agents/" + enc(a) + "/runs/" + enc(run);

// show puts a view's elements on the page, if it is still the one on show.
function show(view, ...nodes) {
  if (view !== current) return false;
  main.className = "";
  main.replaceChildren(...nodes.flat(Infinity).filter((n) => n !== null && n !== undefined && n !== false));
  return true;
}

function nav(which) {
  for (const a of document.querySelectorAll("[data-nav]")) {
    if (a.dataset.nav === which) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
}

// every calls fn every so often while the view is on show, once for each view however often the view draws itself
// again. When fn fails, the page says since when it shows what it shows; when the session is gone, it asks to sign in.
let ticking = 0; // the view that has its timer
function every(view, ms, fn) {
  if (ticking === view) return;
  ticking = view;
  const t = setInterval(async () => {
    if (view !== current || document.hidden) return;
    try {
      if ((await fn()) !== false && view === current) fresh(); // false: it didn't look
    } catch (e) {
      if (view !== current) return;
      if (e instanceof SignedOut) return signIn(e.canSignIn);
      stale(e);
    }
  }, ms);
  stops.push(() => clearInterval(t));
}

// fresh says that the view on show is as the server has it now; stale that it isn't, since when, and why.
let shownAt = 0;
function fresh() {
  shownAt = Date.now();
  document.getElementById("stale").hidden = true;
}
function stale(e) {
  const el = document.getElementById("stale");
  el.textContent = "Not updated since " + clock(shownAt || Date.now());
  el.title = e.message;
  el.hidden = false;
}

// stopAll stops what the view on show runs, and keeps any view that is on its way from drawing.
function stopAll() {
  for (const s of stops) s();
  stops = [];
  current++;
}

// rowLink makes a table row open href, while its links and buttons do their own.
function rowLink(tr, href) {
  tr.dataset.href = href;
  tr.addEventListener("click", (e) => {
    if (!e.target.closest("a,button") && !getSelection().toString()) location.hash = href;
  });
  return tr;
}

// The agents, the landing page: one table, sorted by name, filtered by ticking values in a column's menu.
const agentColumns = [
  { key: "status", title: "Status", value: (a) => a.status },
  { key: "group", title: "Group", value: (a) => a.group || "none" },
  { key: "last", title: "Last run", value: (a) => (a.last ? a.last.result : "none yet") },
  { key: "version", title: "Version", value: (a) => a.version || "unknown" },
];

async function agents(view, q) {
  let list = (await api("/agents")).agents;
  const ticked = {};
  for (const c of agentColumns) ticked[c.key] = new Set(q.getAll(c.key));
  let search = q.get("q") || "";
  const body = h("tbody");
  const counts = h("div", { class: "sub" });
  const chips = h("span", { class: "fb" });
  let menu = null;

  const keep = () => {
    const p = new URLSearchParams();
    if (search) p.set("q", search);
    for (const c of agentColumns) for (const v of ticked[c.key]) p.append(c.key, v);
    const s = p.toString();
    history.replaceState(null, "", "#/agents" + (s ? "?" + s : ""));
  };
  const shown = () =>
    list.filter(
      (a) =>
        (!search || a.name.toLowerCase().includes(search.toLowerCase())) &&
        agentColumns.every((c) => !ticked[c.key].size || ticked[c.key].has(c.value(a))),
    );
  const closeMenu = () => {
    if (menu) {
      menu.button.setAttribute("aria-expanded", "false");
      menu.el.remove();
      menu = null;
    }
  };
  const draw = () => {
    const rows = shown();
    body.replaceChildren(
      ...rows.map((a) =>
        rowLink(
          h(
            "tr",
            {},
            h("td", {}, h("a", { href: agentHref(a.name) }, name(a.name))),
            h("td", {}, status(a), a.running ? h("small", {}, " " + runTitle(a.running.run)) : null, since(a), unknown(a)),
            h("td", {}, a.group ? h("a", { href: "#/groups/" + enc(a.group) }, a.group) : h("span", { class: "mu" }, "none")),
            h(
              "td",
              {},
              a.last
                ? [h("a", { href: runHref(a.name, a.last.run) }, runTitle(a.last.run)), " ", result(a.last), h("small", { title: full(a.last.ended) }, " " + ago(a.last.ended))]
                : h("span", { class: "mu" }, "none yet"),
            ),
            h("td", { class: "mu" }, a.version || "unknown"),
          ),
          agentHref(a.name),
        ),
      ),
    );
    if (!rows.length) body.append(h("tr", {}, h("td", { colspan: 5, class: "none" }, list.length ? "No agent matches." : "The server's list of agents is empty.")));
    const lost = list.filter((a) => a.status === "lost").length;
    const down = list.filter((a) => a.status === "down").length;
    const blocked = list.filter((a) => a.status === "blocked").length;
    const differs = list.filter((a) => a.status === "config differs").length;
    counts.replaceChildren(
      ...[
        h("span", {}, list.length + " agents"),
        h("span", { class: "s ok" }, list.length - lost - down + " connected"),
        down && h("span", { class: "s run" }, down + " down"),
        lost && h("span", { class: "s bad" }, lost + " lost"),
        blocked && h("span", { class: "s bad" }, blocked + " blocked"),
        differs && h("span", { class: "s bad" }, differs + " config differs"),
      ].filter(Boolean), // replaceChildren would write a null as "null"
    );
    const n = document.getElementById("n-agents");
    const bad = lost + blocked + differs;
    n.textContent = bad || list.length;
    n.className = bad ? "bad" : "";
    chips.replaceChildren(
      ...agentColumns.flatMap((c) =>
        [...ticked[c.key]].map((v) =>
          h("span", { class: "chip" }, c.title + ": ", h("button", { type: "button", "aria-label": "Untick " + v, onclick: () => { ticked[c.key].delete(v); keep(); draw(); } }, v + " ✕")),
        ),
      ),
    );
    for (const th of head.querySelectorAll("th[data-key]")) th.classList.toggle("on", ticked[th.dataset.key].size > 0);
  };
  const open = (c, button, th) => {
    const was = menu && menu.button === button;
    closeMenu();
    if (was) return;
    const values = new Map();
    for (const a of list) values.set(c.value(a), (values.get(c.value(a)) || 0) + 1);
    const el = h(
      "div",
      { class: "menu", role: "dialog", "aria-label": c.title },
      h(
        "div",
        { class: "mv" },
        [...values.keys()].sort().map((v) =>
          h(
            "label",
            {},
            h("input", { type: "checkbox", checked: ticked[c.key].has(v), onchange: (e) => { e.target.checked ? ticked[c.key].add(v) : ticked[c.key].delete(v); keep(); draw(); } }),
            v,
            h("small", {}, values.get(v)),
          ),
        ),
      ),
    );
    th.append(el);
    button.setAttribute("aria-expanded", "true");
    menu = { el, button };
  };
  const head = h(
    "tr",
    {},
    h("th", {}, "Agent"),
    agentColumns.map((c) => {
      const th = h("th", { "data-key": c.key, style: null });
      const b = h("button", { type: "button", "aria-expanded": "false", onclick: () => open(c, b, th) }, c.title, h("i", {}, "▾"));
      th.style.position = "relative";
      th.append(b);
      return th;
    }),
  );
  const outside = (e) => { if (menu && !e.target.closest(".menu, th button")) closeMenu(); };
  const escape = (e) => { if (e.key === "Escape") closeMenu(); };
  document.addEventListener("click", outside);
  document.addEventListener("keydown", escape);
  stops.push(() => {
    document.removeEventListener("click", outside);
    document.removeEventListener("keydown", escape);
  });
  const input = h("input", { class: "f", type: "search", placeholder: "Search by name", value: search, "aria-label": "Search agents by name", oninput: (e) => { search = e.target.value.trim(); keep(); draw(); } });
  draw();
  if (!show(view, h("div", { class: "hd" }, h("div", {}, h("h1", {}, "Agents"), counts)), h("div", { class: "fb" }, input, chips), h("div", { class: "tw" }, h("table", {}, h("thead", {}, head), body)))) return;
  fresh();
  every(view, 15000, async () => {
    if (menu) return false; // nothing moves while a menu is open
    list = (await api("/agents")).agents;
    draw();
  });
}

// An agent: its jobs, each with its last run and the runs before it, then all its runs.
async function agent(view, a) {
  const [all, { runs }, config] = await Promise.all([
    api("/agents"),
    api("/agents/" + enc(a) + "/runs"),
    api("/agents/" + enc(a) + "/config").catch((e) => {
      if (e instanceof SignedOut) throw e;
      return { error: e.message };
    }),
  ]);
  const info = all.agents.find((x) => x.name === a);
  if (!info) throw new Error(a + " isn't in the Upkeep server's list of agents");
  const jobs = config.jobs ? config.jobs.map((j) => j.name) : [...new Set(runs.map((r) => r.job))].sort();
  const byJob = (j) => runs.filter((r) => r.job === j);
  const flags = (j) => {
    const f = [];
    if (j.lease) f.push("needs the lease");
    if (j.reboot) f.push("reboots");
    f.push(j.remote ? "the server may start it" + (j.remote_window ? ", in " + j.remote_window : "") : "only root starts it");
    return f.join(" · ");
  };
  const jobRows = jobs.map((name) => {
    const j = (config.jobs || []).find((x) => x.name === name);
    const its = byJob(name);
    return h(
      "tr",
      {},
      h("td", {}, h("span", { class: "jn" }, name), j ? h("span", { class: "fl" }, flags(j)) : null),
      h("td", {}, its.length ? [h("a", { href: runHref(a, its[0].run) }, runTitle(its[0].run)), " ", result(its[0]), h("small", { title: full(its[0].started) }, " " + ago(its[0].ended || its[0].started))] : h("span", { class: "mu" }, "none yet")),
      h(
        "td",
        { class: "ps" },
        its
          .slice(1, 13)
          .reverse()
          .map((r) => h("a", { href: runHref(a, r.run), class: r.result ? resultClass[r.result] || "" : "run", title: runTitle(r.run) + ": " + (r.result || "running") + ", " + full(r.started) })),
      ),
    );
  });
  show(
    view,
    h("p", { class: "bc" }, h("a", { href: "#/agents" }, "Agents")),
    h(
      "div",
      { class: "hd" },
      h(
        "div",
        {},
        h("h1", {}, name(a)),
        h(
          "div",
          { class: "sub" },
          h("span", {}, status(info), since(info), unknown(info)),
          info.group ? h("span", {}, "group ", h("a", { href: "#/groups/" + enc(info.group) }, info.group)) : h("span", { class: "mu" }, "in no group"),
          info.version ? h("span", { class: "mu" }, "version " + info.version) : null,
          config.time_zone ? h("span", { class: "mu" }, "time zone " + config.time_zone) : null,
        ),
      ),
    ),
    said(a, info),
    config.error ? h("p", { class: "note" }, config.error) : null,
    h("h2", {}, "Jobs"),
    jobs.length
      ? h("div", { class: "tw" }, h("table", {}, h("thead", {}, h("tr", {}, h("th", {}, "Job"), h("th", {}, "Last run"), h("th", {}, "Runs before"))), h("tbody", {}, jobRows)))
      : h("p", { class: "none" }, "The server knows of no job of this agent yet."),
    h("h2", {}, "Runs"),
    runs.length ? h("div", {}, runs.map((r) => runRow(a, r))) : h("p", { class: "none" }, "No runs yet."),
  );
  fresh();
  every(view, 15000, () => route(true));
}

function runRow(a, r, who) {
  return h(
    "a",
    { class: who ? "rr gr" : "rr", href: runHref(a, r.run) },
    who ? name(who) : h("b", {}, runTitle(r.run)),
    who ? h("b", {}, runTitle(r.run)) : result(r),
    who ? result(r) : h("small", { title: full(r.started) }, ago(r.started)),
    h("small", { title: full(r.started) }, who ? ago(r.started) : r.ended ? took(r.ended - r.started) : "running"),
  );
}

// A run: its parts on the left, with their time, and its output on the right, live while it runs. It opens at the first
// part that went wrong.
async function run(view, a, runName) {
  const parts = []; // {title, meta, from, to, bad, button, heading}
  const partsEl = h("nav", { class: "parts", "aria-label": "Steps" });
  const log = h("div", { class: "log", tabindex: "0" });
  const summary = h("div", { class: "sub" }, h("span", { class: "s run" }, "reading"));
  let end = null; // the last message, once it has the run's result
  let first = null;
  let atBottom = true;
  log.addEventListener("scroll", () => { atBottom = log.scrollTop + log.clientHeight >= log.scrollHeight - 30; });
  const find = h("input", { type: "search", placeholder: "Find in the output", "aria-label": "Find in the output" });
  const found = h("span", { class: "mu" });
  const wrap = h("input", { type: "checkbox" });
  wrap.addEventListener("change", () => log.classList.toggle("wrap", wrap.checked));
  let hits = [];
  let hit = -1;
  const mark = () => {
    const s = find.value.toLowerCase();
    hits = [];
    for (const d of log.querySelectorAll("div")) {
      const on = s !== "" && d.textContent.toLowerCase().includes(s);
      d.classList.toggle("hit", on);
      if (on) hits.push(d);
    }
    hit = -1;
    found.textContent = s ? hits.length + " found" : "";
  };
  find.addEventListener("input", mark);
  find.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && hits.length) {
      hit = (hit + (e.shiftKey ? hits.length - 1 : 1)) % hits.length;
      hits[hit].scrollIntoView({ block: "center" });
    }
  });
  const pick = (p) => {
    for (const q of parts) q.button.removeAttribute("aria-current");
    p.button.setAttribute("aria-current", "true");
    p.heading.scrollIntoView({ block: "start" });
  };
  const draw = () => {
    const now = Date.now();
    parts.forEach((p, i) => {
      const to = i + 1 < parts.length ? parts[i + 1].from : end ? end.at : now;
      p.time.textContent = took(to - p.from);
      p.button.className = (p.meta ? "meta " : "") + (p.bad ? "bad" : !end && i === parts.length - 1 ? "run" : "");
    });
    const items = [];
    if (end) items.push(h("span", { class: "s " + (resultClass[end.result] || "idle") }, end.result));
    else items.push(h("span", { class: "s run" }, "running"));
    if (first) {
      items.push(h("span", { title: full(first.at) }, "started " + ago(first.at)));
      items.push(h("span", {}, end ? "took " + took(end.at - first.at) : "for " + took(now - first.at)));
      if (first.by) items.push(h("span", { class: "mu" }, "asked for by " + first.by));
    }
    summary.replaceChildren(...items);
  };
  const add = (batch) => {
    for (const m of batch) {
      if (!first) first = m;
      const isEvent = !m.command;
      const key = isEvent ? (m.step ? "step " + m.step : m.result ? null : "agent") : null;
      const last = parts[parts.length - 1];
      if (!last || (key && key !== last.key && !(key === "agent" && last.key === "agent"))) {
        const step = key && key.startsWith("step ");
        const title = step ? m.step : parts.length ? "between steps" : "start";
        const p = { key: key || "agent", title, meta: !step, from: m.at, bad: false };
        p.time = h("small");
        p.button = h("button", { type: "button", title: step ? null : m.text, onclick: () => pick(p) }, h("span", {}, p.title), p.time);
        p.heading = h("h3", {}, p.title);
        partsEl.append(p.button);
        log.append(p.heading);
        parts.push(p);
      }
      const p = parts[parts.length - 1];
      if (m.bad && !m.result) p.bad = true; // the run's last message says how it ended, which isn't this part's doing
      const cls = m.result ? (m.bad ? "end bad" : "end") : m.bad ? "bad" : isEvent ? (/: command \d+, /.test(m.text) ? "cmd" : "ev") : "";
      const line = h("div", { class: cls }, h("time", { datetime: new Date(m.at).toISOString(), title: full(m.at) }, clock(m.at)), h("span", {}, m.text));
      if (find.value && m.text.toLowerCase().includes(find.value.toLowerCase())) {
        line.classList.add("hit");
        hits.push(line);
      }
      log.append(line);
      if (m.result) end = m;
    }
    draw();
    if (!end && atBottom) log.scrollTop = log.scrollHeight;
  };
  if (
    !show(
      view,
      h("p", { class: "bc" }, h("a", { href: "#/agents" }, "Agents"), " / ", h("a", { href: agentHref(a) }, name(a))),
      h("div", { class: "hd" }, h("div", {}, h("h1", {}, runTitle(runName)), summary)),
      h(
        "div",
        { class: "runv" },
        partsEl,
        h("section", { class: "out", "aria-label": "Output" }, h("div", { class: "obar" }, find, found, h("label", { class: "r" }, wrap, "Wrap lines")), log),
      ),
    )
  )
    return;
  main.className = "fit";
  const stop = new AbortController();
  stops.push(() => stop.abort());
  const tick = setInterval(() => { if (!end) draw(); }, 1000);
  stops.push(() => clearInterval(tick));
  try {
    await stream("/agents/" + enc(a) + "/runs/" + enc(runName) + "/messages?follow=1", add, stop.signal);
  } catch (e) {
    if (e.name === "AbortError" || view !== current) return;
    if (e instanceof SignedOut || !first) throw e;
    summary.append(h("span", { class: "s bad", title: e.message }, "lost the connection at " + clock(Date.now()) + "; open the page again to go on"));
    return;
  }
  if (view !== current) return;
  if (!end) {
    summary.append(h("span", { class: "mu" }, "the server stopped following it; open the page again to go on"));
    return;
  }
  const bad = parts.find((p) => p.bad);
  if (bad) pick(bad);
}

// The groups, as their members say in their configs.
async function groups(view) {
  const [{ groups }, { agents }] = await Promise.all([api("/groups"), api("/agents")]);
  const byName = new Map(agents.map((a) => [a.name, a]));
  document.getElementById("n-groups").textContent = groups.length || "";
  const rows = groups.map((g) => {
    const running = g.members.map((m) => byName.get(m)).filter((a) => a && a.running);
    return rowLink(
      h(
        "tr",
        {},
        h("td", {}, h("a", { href: "#/groups/" + enc(g.name) }, h("b", {}, g.name))),
        h(
          "td",
          {},
          running.length
            ? running.map((a) => h("div", {}, h("span", { class: "s run" }, name(a.name), " runs " + runTitle(a.running.run))))
            : h("span", { class: "s idle" }, "nothing runs"),
        ),
        h(
          "td",
          {},
          g.members.map((m) => {
            const a = byName.get(m);
            return h("div", {}, h("span", { class: "s " + (a ? statusClass[a.status] || "idle" : "idle"), title: a ? a.status : "not in the server's list" }, name(m)));
          }),
        ),
        h("td", {}, g.differ ? h("span", { class: "s bad" }, "configs differ") : h("span", { class: "mu" }, "members agree")),
      ),
      "#/groups/" + enc(g.name),
    );
  });
  show(
    view,
    h("div", { class: "hd" }, h("h1", {}, "Groups")),
    groups.length
      ? h("div", { class: "tw" }, h("table", {}, h("thead", {}, h("tr", {}, h("th", {}, "Group"), h("th", {}, "Now"), h("th", {}, "Members"), h("th", {}, "Their configs"))), h("tbody", {}, rows)))
      : h("p", { class: "none" }, "No agent has said that it is in a group."),
  );
  fresh();
  every(view, 15000, () => route(true));
}

// A group: whether something runs now, each member, and their runs in time order.
async function group(view, g) {
  const [{ groups }, { agents }] = await Promise.all([api("/groups"), api("/agents")]);
  const info = groups.find((x) => x.name === g);
  if (!info) throw new Error("No agent says that it is in the group " + g);
  const byName = new Map(agents.map((a) => [a.name, a]));
  const members = info.members.map((m) => byName.get(m) || { name: m, status: "unknown" });
  const runs = (
    await Promise.all(
      members.filter((m) => byName.has(m.name)).map((m) => api("/agents/" + enc(m.name) + "/runs").then((r) => r.runs.slice(0, 30).map((x) => ({ ...x, agent: m.name })))),
    )
  )
    .flat()
    .sort((x, y) => y.started - x.started)
    .slice(0, 60);
  const running = members.filter((m) => m.running);
  // One that has it now, before one that had it when its connection ended, which may be old.
  const holder = members.find((m) => m.lease && m.lease.held && !m.said_at) || members.find((m) => m.lease && m.lease.held);
  const asking = members.filter((m) => m.lease && !m.lease.held && !m.said_at);
  // Those that may have the lease without the server knowing: not connected, or with a state that it doesn't know.
  const unsure = members.filter((m) => !m.connected || m.state_unknown);
  show(
    view,
    h("p", { class: "bc" }, h("a", { href: "#/groups" }, "Groups")),
    h("div", { class: "hd" }, h("div", {}, h("h1", {}, g), h("div", { class: "sub" }, h("span", {}, members.length + " members")))),
    info.differ
      ? h(
          "div",
          { class: "note bad" },
          h("p", {}, "Its members' configs don't agree, so they refuse each other the lease until they do. Each says:"),
          h(
            "ul",
            {},
            info.differ.map((d) =>
              h(
                "li",
                {},
                name(d.agent),
                ": ",
                d.group !== g
                  ? h("b", {}, d.group ? "it is in the group " + d.group : "it is in no group")
                  : d.members.join(",") === info.members.join(",")
                    ? h("span", { class: "mu" }, "as most say: " + d.members.join(", "))
                    : [h("b", {}, "otherwise: "), d.members.join(", ")],
              ),
            ),
          ),
        )
      : null,
    h(
      "section",
      { class: "now" + (running.length ? " run" : "") },
      h("h2", {}, running.length ? running.map((m, i) => [i ? ", " : "", name(m.name), " runs " + runTitle(m.running.run)]) : "Nothing runs now"),
      holder || asking.length
        ? h(
            "p",
            { class: "mu" },
            holder
              ? holder.said_at
                ? [name(holder.name), " had the lease for " + runTitle(holder.lease.run), when(holder.lease.since), ", as it said ", h("span", { title: full(holder.said_at) }, ago(holder.said_at))]
                : [name(holder.name), " has the lease for " + runTitle(holder.lease.run), when(holder.lease.since)]
              : unsure.length
                ? ["Whether ", unsure.map((m, i) => [i ? " or " : "", name(m.name)]), " has the lease isn't known"]
                : "Nobody has the lease",
            asking.length ? ["; ", asking.map((m, i) => [i ? ", " : "", name(m.name)]), " asks for it"] : null,
          )
        : null,
      h(
        "div",
        { class: "brd" },
        members.map((m) =>
          h(
            "a",
            { class: "tl " + (m.status === "online" ? "" : statusClass[m.status] || "idle"), href: agentHref(m.name) },
            h("span", { class: "nm" }, name(m.name)),
            h("span", { class: "w" }, m.status === "running" ? runTitle(m.running.run) : m.status, since(m)),
            h(
              "p",
              {},
              (m.status === "lost" || m.status === "down") && m.running ? ["was running ", runTitle(m.running.run), "; "] : null,
              m.state_unknown ? [h("span", { class: "unk", title: m.state_unknown }, "own state unknown"), "; "] : null,
              m.last ? ["last ", runTitle(m.last.run), " ", m.last.result, ", ", ago(m.last.ended)] : "no run yet",
            ),
          ),
        ),
      ),
    ),
    h("h2", {}, "Runs of its members"),
    runs.length ? h("div", {}, runs.map((r) => runRow(r.agent, r, r.agent))) : h("p", { class: "none" }, "No runs yet."),
  );
  fresh();
  every(view, 15000, () => route(true));
}

// signIn stops the view, and shows how to sign in, or that nobody can.
function signIn(can) {
  stopAll();
  document.getElementById("who").hidden = true;
  document.getElementById("stale").hidden = true;
  const to = location.hash.replace(/^#/, "").split("?")[0] || "/agents";
  main.className = "";
  main.replaceChildren(
    h(
      "div",
      { class: "card" },
      h("h1", {}, "Upkeep"),
      can === false
        ? h("p", {}, "Nobody can sign in to this Upkeep server's page: its server.yaml has no people.sign_in.")
        : [h("p", {}, "Sign in to see the agents, their groups and their runs."), h("a", { class: "btn key", href: "/sign-in?to=" + enc(to) }, "Sign in")],
    ),
  );
}

// route shows the view that the address names. again is true when the same view looks again, as every so often.
async function route(again) {
  if (again !== true) {
    for (const s of stops) s();
    stops = [];
    document.getElementById("stale").hidden = true;
  }
  const view = again === true ? current : ++current;
  const [path, query] = location.hash.replace(/^#/, "").split("?");
  const parts = (path || "/agents").split("/").filter(Boolean).map(decodeURIComponent);
  const q = new URLSearchParams(query || "");
  nav(parts[0]);
  try {
    if (parts[0] === "agents" && parts.length === 1) return await agents(view, q);
    if (parts[0] === "agents" && parts.length === 2) return await agent(view, parts[1]);
    if (parts[0] === "agents" && parts.length === 4 && parts[2] === "runs") return await run(view, parts[1], parts[3]);
    if (parts[0] === "groups" && parts.length === 1) return await groups(view);
    if (parts[0] === "groups" && parts.length === 2) return await group(view, parts[1]);
    show(view, h("h1", {}, "Nothing here"), h("p", {}, h("a", { href: "#/agents" }, "The agents")));
  } catch (e) {
    if (view !== current) return;
    if (again === true) throw e; // every says that the view stays as it was, and the next look may work
    if (e instanceof SignedOut) return signIn(e.canSignIn);
    show(view, h("h1", {}, "Can't show this"), h("p", { class: "note bad" }, e.message));
  }
}

async function start() {
  try {
    const me = await api("/me");
    document.getElementById("who-name").textContent = me.name + " · " + me.role;
    document.getElementById("who").hidden = false;
  } catch (e) {
    if (e instanceof SignedOut) return signIn(e.canSignIn);
    main.replaceChildren(h("h1", {}, "Can't reach the Upkeep server"), h("p", { class: "note bad" }, e.message));
    return;
  }
  window.addEventListener("hashchange", () => route());
  route();
}

start();
