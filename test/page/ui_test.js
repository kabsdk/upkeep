// The page in a browser, on the UI demo, ten seconds after 02:00 there, when it stands still and agents run: make ui-test.
"use strict";
const { chromium } = require("playwright-core"), assert = require("assert"), fs = require("fs"), http = require("http"), path = require("path");
const { test, before, after } = require("node:test"), { answers } = require("./api.json");
const site = path.join(__dirname, "../../website"), M = ".infra.example.com", ZONE = "America/Argentina/Buenos_Aires";
const PAGES = [...fs.readFileSync(path.join(site, "all.html"), "utf8").matchAll(/<li><a href="([a-z0-9.-]+\.html)">/g)].map((m) => m[1]), GUIDE = PAGES.map((p) => fs.readFileSync(path.join(site, p), "utf8")).join("\n");
const TYPES = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".woff2": "font/woff2" };

let browser, at;
const held = new Set(); // the connections of /held?…, which get no answer
const server = http.createServer((q, r) => {
  if (q.url.startsWith("/held")) { held.add(r); return void r.on("close", () => held.delete(r)); }
  const file = path.join(site, new URL(q.url, "http://x").pathname.replace(/^\/upkeep/, "").replace(/\/$/, "/index.html"));
  const page = path.extname(file) === ".html"; // GitHub Pages answers with 404.html for a page that is not there
  fs.readFile(file, (e, data) => r.writeHead(e ? 404 : 200, { "Content-Type": TYPES[path.extname(file)] || "text/plain" }).end(e && page ? fs.readFileSync(path.join(site, "404.html")) : data));
});
before(async () => {
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  at = `http://127.0.0.1:${server.address().port}/upkeep/demo/`;
  browser = await chromium.launch();
});
after(async () => { server.close(); await browser?.close(); }); // or it waits for ever when there is no browser

// In the page, before its scripts: each field that they read of an answer and that no answer of the server's has, by api.json, is
// put into the list unknown. Such a one is undefined, and most of the page takes that for "there is none". moved is the
// address that the page was last sent to.
function watch(answers) {
  const unknown = (globalThis.unknown = []), parse = JSON.parse, forms = Object.keys(answers).map((form) => [form, new RegExp(`^${form.replace(/\{\w+\}/g, "[^/]+")}$`)]);
  const watched = (shape, v, at) => {
    if (typeof shape === "string" || v === null || typeof v !== "object") return v;
    for (const k of Object.keys(v)) v[k] = watched(Array.isArray(shape) ? shape[0] : shape["*"] ?? shape[k] ?? shape[k + "?"] ?? "", v[k], Array.isArray(shape) ? at + "[]" : `${at}.${k}`);
    return Array.isArray(shape) || "*" in shape ? v : new Proxy(v, { get(o, k) {
      if (typeof k === "string" && !(k in o) && !(k in shape) && !(k + "?" in shape) && !["then", "toJSON"].includes(k)) unknown.push(`${at}.${k}`);
      return o[k];
    } });
  };
  let real;
  Object.defineProperty(globalThis, "fetch", { get: () => real, set(demo) {
    real = async (path, more) => {
      if (!path.startsWith("/api/v1/")) console.error("it asks for " + path); // the demo takes the place of fetch, so it is no request
      const r = await demo(path, more), asked = (more.method ? more.method + " " : "") + path.replace("/api/v1", "").split("?")[0], [form] = forms.find(([, x]) => x.test(asked)) || [];
      if (r.ok && form && !form.endsWith("/messages")) r.json = async () => watched(answers[form], parse(await r.text()), form);
      return r;
    };
  } });
  globalThis.moved = "";
  addEventListener("hashchange", () => { globalThis.moved = location.hash; }); // before the page's own, which begins to load in the same moment
  const messages = "/agents/{agent}/runs/{run}/messages"; // these come a line each
  JSON.parse = (...a) => { const v = parse(...a); return v?.n && "text" in v ? watched(answers[messages], v, messages) : v; };
}

// amiss says what is wrong with what the page shows now, also in what is folded up: that it cannot show it, a link in a link,
// or a value that is not one.
const amiss = () => {
  const old = document.querySelector("#stale:not([hidden])"), out = old ? [`${old.textContent}: ${old.title}`] : [], none = /undefined|NaN|\[object|Invalid Date/;
  if (cur.failed && !["#/agents/nobody", "#/nothing"].includes(location.hash)) out.push(document.querySelector("main").innerText);
  for (const a of document.querySelectorAll("a a")) out.push("a link in a link: " + a.textContent);
  for (const a of document.querySelectorAll('a[href^="#/schedules/"][href*="/runs/"]:not(.mx th a)')) { // a number says of what it is
    const [, name, n] = /^#\/schedules\/([^/]+)\/runs\/(\d+)/.exec(a.getAttribute("href"));
    if (/#\d/.test(a.textContent) && !a.textContent.toLowerCase().includes(`schedule ${name} #${n}`)) out.push("a schedule's run by another name: " + a.textContent);
  }
  for (const x of document.querySelectorAll("body, body *")) {
    for (const n of x.childNodes) if (n.nodeType === Node.TEXT_NODE && none.test(n.data)) out.push(n.data);
    for (const n of x.attributes) if (none.test(n.value)) out.push(`${n.name}="${n.value}"`);
  }
  return out.map((x) => `${location.hash}: ${x}`);
};

// open gives a new browser's page, on an address of the demo. done fails if anything went wrong meanwhile. The time of day is
// one at which it is tomorrow already in Tokyo.
async function open(hash, { width = 1280, zone, clock = "UTC", days = 0, pace = 10 } = {}) {
  const c = await browser.newContext({ timezoneId: clock, viewport: { width, height: 900 }, locale: "en-GB" }), pg = await c.newPage(), wrong = [];
  pg.setDefaultTimeout(10_000);
  pg.on("console", (m) => ["error", "warning"].includes(m.type()) && wrong.push(m.text()));
  pg.on("pageerror", (e) => wrong.push(String(e)));
  c.on("request", (r) => r.url().startsWith(at) || r.url().startsWith("data:") || wrong.push("it asks for " + r.url()));
  Object.assign(pg, { wrong, done: async () => {
    wrong.push(...(await pg.evaluate(amiss)));
    const unknown = await pg.evaluate("[...new Set(unknown)]");
    await c.close();
    assert.deepEqual([...new Set(wrong)], []);
    assert.deepEqual(unknown, [], "the page reads fields that test/page/api.json does not have");
  } });
  await pg.clock.install({ time: Date.UTC(2026, 11, 23 + days, 19) });
  await pg.clock.pauseAt(Date.UTC(2026, 11, 23 + days, 20));
  await pg.addInitScript(watch, answers);
  await pg.goto(at + (zone ? "?zone=" + zone : "") + hash);
  if (pace) await pg.evaluate((n) => demo.pace(n), pace); // the tests wait for whole patches
  await shown(pg);
  if (wrong.length) throw new Error(wrong.join("\n"));
  assert.equal(await pg.evaluate("D.zone"), zone || "UTC");
  await pg.clock.runFor(1000);
  return pg;
}

// shown waits until the page shows an address, another than from if that is given, and notes what is wrong with it.
async function shown(pg, from) {
  await pg.waitForFunction((from) => (!from || (moved === location.hash && moved !== from)) && (cur.ready || cur.failed), from)
    .catch(async (e) => { throw new Error([...pg.wrong, `It is at ${await pg.evaluate("location.hash")}. ${e.message}`].join("\n")); });
  await pg.clock.runFor(200); // for the output of a run that goes on
  pg.wrong.push(...(await pg.evaluate(amiss)));
}
// go opens another address in the same page.
async function go(pg, hash) {
  const from = await pg.evaluate("location.hash");
  if (from === hash) return;
  await pg.evaluate((to) => { location.hash = to; }, hash);
  await shown(pg, from);
}
// click clicks something that leads to another address, and gives that.
async function click(pg, what) {
  const from = await pg.evaluate("location.hash");
  await (typeof what === "string" ? pg.locator(what).first() : what).click();
  await shown(pg, from);
  return pg.evaluate("location.hash");
}

// ---------- every kind of page ----------

const app = "#/agents/app01" + M, back = "#/agents/backup01" + M, media = "#/agents/media01" + M, wrk = "#/agents/wrk01" + M;
const KINDS = ["#/agents", "#/agents?job=patch&sort=-success", "#/agents?job=nobody-has-it", back, media, back + "?tab=activity", wrk + "?tab=connection", media + "?tab=config", app + "/jobs/patch", media + "/jobs/patch?view=facts&run=11", media + "/jobs/patch?view=facts&key=kernel.running", "#/agents?q=updates.pending>0", media + "/runs/patch-11", media + "/runs/patch-11?view=facts",
  back + "/runs/patch-10?view=config", app + "/runs/patch-12", back + "/runs/patch-10", "#/groups", "#/groups/worker", "#/groups/cluster", "#/schedules", "#/schedules/apps", "#/schedules/storage", "#/schedules/apps/runs/11", "#/schedules/apps/runs/12", "#/schedules/worker/runs/12?group=worker",
  "#/new-schedule", "#/schedules/apps/edit", "#/activity", "#/activity?kind=person", "#/server", "#/agents/nobody", "#/nothing"];

// tooWide says what is wider than the window, or than the box around it that scrolls.
const tooWide = () => [document.documentElement, ...document.querySelectorAll(".tw")].filter((x) => x.scrollWidth > (x.classList.contains("tw") ? x.clientWidth : innerWidth))
  .map((x) => `${x.className || "the page"} is ${x.scrollWidth} wide, and has ${x.clientWidth}`);
// It goes to these, and to where each link that it comes to leads, but one of a kind: a number, or an agent's name, makes no
// other kind.
for (const zone of ["", ZONE]) for (const width of [1221, 1280, 1363, 1440]) test(`no page fails or is cut off at ${width} px${zone && " with the server in " + zone}`, async () => {
  const pg = await open(KINDS[0], { width, zone }), kind = (x) => x.replace(/\/[^/?]+\.infra\.example\.com/g, "/x").replace(/\d+/g, "0"), seen = new Set(KINDS.map(kind)), todo = [...KINDS], pages = new Set();
  for (const hash of todo) {
    await go(pg, hash);
    await pg.evaluate("look(cur)"); // as it does by itself after a while
    const { wide, links, page } = await pg.evaluate(`({ wide: (${tooWide})(), page: cur.page, links: [...document.querySelectorAll('a[href^="#/"]')].map((a) => a.getAttribute("href")) })`);
    pg.wrong.push(...(await pg.evaluate(amiss)), ...wide.map((x) => `${hash}: ${x}`));
    pages.add(page);
    for (const x of links) if (!seen.has(kind(x))) {
      seen.add(kind(x));
      todo.push(x);
    }
  }
  const never = (await pg.evaluate("Object.keys(PAGES)")).filter((x) => !pages.has(x));
  await pg.done();
  assert.deepEqual(never, [], "no link leads to these pages: put an address of each into KINDS");
});

// ---------- links ----------

// On this page, click this, and the address is this. What else has to be there then is last.
const step = (name) => (pg) => pg.locator(`#x-steps [data-v="${name}"][aria-current]`).waitFor();
const cell = (agent, name) => `tr:has-text("${agent}.") td[data-l="${name}"] a`, there = (sel) => (pg) => pg.locator(sel).waitFor();
const LINKS = [
  ["#/agents", "text=apps #12 >> nth=0", "#/schedules/apps/runs/12"],
  ["#/agents", cell("chat01", "Change"), "#/agents/chat01" + M + "/runs/patch-11"],
  ["#/agents", cell("backup01", "Status"), back + "/runs/patch-10", step("post-check")],
  ["#/agents", cell("app01", "Status"), app + "/runs/patch-12"],
  ["#/agents", cell("media01", "Status"), media + "/runs/patch-11"],
  ["#/agents", cell("ci01", "Next"), "#/schedules/tools"],
  ["#/agents", cell("ceph01", "Next"), "#/schedules/storage"],
  ["#/agents?job=patch", cell("backup01", "Success"), back + "/runs/patch-9"],
  ["#/agents?job=reboot", "#x-of a >> nth=1", "#/agents/ceph02" + M],
  ["#/agents?job=patch", "#x-sum a:has-text('attention')", "#/agents?f=needs"],
  ["#/agents", "tr:has-text('ci01.') td[data-l=Group]", "#/agents/ci01" + M],
  [back, "#x-st a", back + "/runs/patch-10"],
  [app, "tr:has(.jn:text-is('patch')) td[data-l=Next] a >> nth=0", "#/schedules/apps"],
  [app, "tr:has(.jn:text-is('patch')) td[data-l=Next] small a", "#/schedules/apps"],
  [app, "tr:has(.jn:text-is('patch')) >> text=All runs", app + "/jobs/patch"],
  [app + "/jobs/patch", "#x-st >> text=/^Wed/", "#/schedules/apps"],
  [back + "/jobs/patch", "#x-st >> text=/^Blocked/", back + "/runs/patch-10", step("post-check")],
  ["#/agents", "text=/^worker$/ >> nth=0", "#/groups/worker"],
  [back, "main .note >> text=patch #10", back + "/runs/patch-10", step("post-check")],
  [media, "text=6 facts", media + "/jobs/patch?view=facts&run=11"],
  [media, "tr:has(.jn:text-is('patch')) .ps a", media + "/runs/patch-10"],
  [media, ".tabs >> text=Config", media + "?tab=config"],
  [media + "/jobs/patch", ".tabs >> text=Facts", media + "/jobs/patch?view=facts"],
  [back + "/runs/patch-10?view=config", "#x-cf >> text=patch #9", back + "/runs/patch-9"],
  [media + "/jobs/patch?view=facts&run=11", "text=kernel.running", media + "/jobs/patch?view=facts&key=kernel.running"],
  [media + "/jobs/patch?view=facts&key=kernel.running", ".fct >> text=patch #11", media + "/runs/patch-11?view=facts"],
  [media + "/jobs/patch?view=facts&key=kernel.running", "text=All facts", media + "/jobs/patch?view=facts"],
  ["#/agents?q=updates.pending>9", ".ff a >> nth=0", app + "/jobs/find-updates?view=facts&run=91"],
  ["#/activity", "main a:has-text('patch #11')", media + "/runs/patch-11"],
  [back + "/runs/patch-10", "text=apps #11", "#/schedules/apps/runs/11"],
  [back + "/runs/patch-10", "h1 a", back],
  [back + "/runs/patch-10", "#x-nx >> text=All runs", back + "/jobs/patch"],
  ["#/schedules", "tr:has-text('tools') >> text=Succeeded", "#/schedules/tools/runs/12"],
  ["#/schedules", "tr:has(b:text-is('worker')) td[data-l=Next] a", "#/schedules/worker/runs/13"],
  ["#/schedules/apps", "#x-d >> text=Running", "#/schedules/apps/runs/12"],
  ["#/schedules/apps", `#x-mx a[href$="?agent=media01${M}"]`, "#/schedules/apps/runs/12?agent=media01" + M, there(".ln.here:has-text('Waiting for its turn')")],
  ["#/schedules/apps/runs/11", ".ln:has-text('game01') a >> nth=0", "#/agents/game01" + M],
  ["#/schedules/apps/runs/11", ".ln:has-text('game01') >> text=patch #12", "#/agents/game01" + M + "/runs/patch-12"],
  ["#/schedules/apps/runs/11", "text=See the output", back + "/runs/patch-10", step("post-check")],
  ["#/schedules/apps/runs/11", `a[title^="patch"][href*="app01"]`, app + "/runs/patch-11?step=patch", step("patch")],
  ["#/groups", ".now:has(a:text-is('ldap')) >> text=/^patch, /", "#/schedules/lb-ldap"],
  ["#/groups/worker", ".gs >> text=Running", "#/schedules/worker/runs/13?group=worker"],
  ["#/groups/cluster", ".gs a >> nth=1", "#/schedules/k3s"],
  ["#/groups/cluster", ".gs a >> nth=2", "#/schedules/storage"],
  ["#/groups/worker", "text=worker #12", "#/schedules/worker/runs/12?group=worker"],
  ["#/groups/worker", `a[title^="patch"][href*="wrk02"] >> nth=0`, "#/agents/wrk02" + M + "/runs/patch-12?step=patch", step("patch")],
  ["#/schedules/lb-ldap/runs/9?group=ldap", "text=All 4 agents", "#/schedules/lb-ldap/runs/9"],
];
for (const [hash, what, to, more] of LINKS) test(`on ${hash}, ${what} leads to ${to}`, async () => {
  const pg = await open(hash);
  if (to instanceof RegExp) assert.match(await click(pg, what), to);
  else assert.equal(await click(pg, what), to);
  await more?.(pg);
  await pg.done();
});

test("what keeps an agent from its work leads to its connection, and a reboot to its run", async () => {
  const pg = await open("#/agents"), status = async (agent, word) => {
    await go(pg, "#/agents");
    const a = pg.locator(cell(agent, "Status"), { hasText: word });
    for (let i = 0; i < 90 && !(await a.count()); i++) await pg.clock.runFor(2000); // 20 s of the demo's
    return click(pg, a);
  };
  await pg.evaluate(`demo.be("admin"), demo.press(demo.controls["Something breaks"].network), quarantine = send("POST", "/agents/ci01${M}/quarantine", { reason: "it is sold" })`);
  assert.equal(await status("ci01", "Quarantined"), "#/agents/ci01" + M + "?tab=connection");
  assert.match(await status("app01", "Down"), /app01.*\/runs\/patch-12$/);
  assert.equal(await status("game01", "Lost"), "#/agents/game01" + M + "?tab=connection");
  await pg.clock.runFor(600_000); // until no other machine reboots
  await go(pg, "#/schedules/find-updates");
  await pg.locator("#x-acts button", { hasText: "Run now" }).click();
  assert.deepEqual(await nowSays(pg), ["As it is now, it runs find-updates on 24 of 26 agents, 4 at a time:", "24 agents", "Not on:", "ci01 quarantined by visitor", "game01 not connected", "Each agent decides at its turn, by what is so then."]);
  await pg.done();
});

test("root's lease by hand is in the log of the group's lease, and on the agent's page while root has it", async () => {
  const pg = await open("#/groups/db", { width: 1280 }), db02 = "#/agents/db02" + M, log = pg.locator("#x-kl tr:has-text('by hand')");
  await pg.click("summary:has-text(\"The lease's log\")");
  assert.deepEqual((await log.locator("td:nth-child(3)").allInnerTexts()).map((x) => x.split("\n")[0]), ["was done, by hand", "took, by hand", "did not get it, by hand"]);
  assert.match(await log.last().innerText(), /The machine does not have the lease: db01\S+ has it since .* UTC, for patch #\d+, asked for by the Upkeep server, for schedule db\s+lease #1, by alice as root$/);
  await log.last().locator("small").first().evaluate((x) => { x.textContent = "http://" + "a".repeat(300); }); // as a check's argument may be
  assert.deepEqual(await pg.evaluate(tooWide), []);
  assert.equal(await click(pg, log.last().getByText("lease #1")), db02 + "/runs/lease-1");
  const tabs = () => pg.locator("main .tabs a").allInnerTexts();
  assert.deepEqual(await tabs(), ["Output", "Config"]);
  await go(pg, db02 + "/jobs/lease");
  assert.deepEqual([await tabs(), await pg.locator("main button", { hasText: /Run|Pause/ }).count()], [[], 0]);

  const note = pg.locator("main .note", { hasText: "Root has the lease" }), press = () => pg.evaluate(`demo.press(demo.controls["Somebody acts"].hand)`);
  await go(pg, db02);
  assert.deepEqual([await note.count(), await pg.locator(".jn", { hasText: "lease" }).count()], [0, 0]);
  const off = () => pg.evaluate(`demo.controls["Somebody acts"].hand.off()`);
  for (let i = 0; i < 90 && (await off()); i++) await pg.clock.runFor(10_000); // until schedule db has ended
  assert.equal(await off(), "");
  await press();
  await pg.clock.runFor(30_000);
  assert.match(await note.innerText(), /: lease #4\. No job that needs the lease starts here, and none gets it on another member, until somebody runs on this machine: sudo upkeep-agent lease release/);
  assert.deepEqual(await pg.evaluate(tooWide), []);
  assert.equal(await click(pg, note.getByText("lease #4")), db02 + "/runs/lease-4");
  await go(pg, "#/groups/db");
  assert.match(await pg.locator(".tl.key").innerText(), /db02[^]*holds the lease by hand for /);
  await go(pg, db02);
  await press();
  await pg.clock.runFor(30_000);
  assert.equal(await note.count(), 0);
  await pg.done();
});

test("the end of a quarantine shows the key that it lets in, and the one from before needs the person's word", async () => {
  const pg = await open("#/agents/ci01" + M + "?tab=connection"), row = async () => pg.evaluate(() => [...document.querySelectorAll("dt")].find((x) => x.textContent === "Key")?.nextSibling.textContent);
  assert.match(await row(), /^sha256\/\/\S{8}… in the server's list of machines since .* 11:00$/);
  await pg.evaluate(`demo.be("admin"), api("/me").then((me) => { ME = me; return send("POST", "/agents/ci01${M}/quarantine", { reason: "a break-in" }); })`);
  await pg.clock.runFor(30_000);
  const ends = async () => { await pg.locator("button", { hasText: "End quarantine" }).first().click(); return pg.locator("#m-body").innerText(); }, no = () => pg.locator("#m-err").innerText();
  assert.match(await ends(), /^It still has the key from before the quarantine: sha256\S+, which the list of machines has had since .+\. If somebody may have taken it, the machine needs another one before this ends\./);
  await pg.fill("#m-reason", "a false alarm");
  await pg.click("#m-ok");
  await pg.waitForFunction(() => document.querySelector("#m-err").textContent);
  assert.match(await no(), /^The list of machines still has the key that ci01\S+ had before the quarantine: sha256\S+, since .+\. Whoever may have taken it would be let in again\. The machine needs another key first, /);
  assert.equal(await pg.inputValue("#m-reason"), "a false alarm");
  assert.deepEqual(await pg.evaluate(tooWide), []);
  await pg.click("text=Nobody else can have this key");
  await pg.click("#m-ok");
  await pg.clock.runFor(60_000);
  assert.equal(await pg.locator("button", { hasText: "End quarantine" }).count(), 0);
  assert.match(await pg.evaluate(`api("/activity").then((x) => x.entries.find((e) => /ended/.test(e.text)).text)`), /^ended the agent's quarantine: it keeps its key, sha256/);

  // Another key, as after the machine was rebuilt, and none.
  const at = "#/agents/ldap02" + M + "?tab=connection", list = () => pg.evaluate(`demo.press(demo.controls["Somebody acts"].key)`);
  await pg.evaluate(`send("POST", "/agents/ldap02${M}/quarantine", { reason: "a break-in" })`);
  await list();
  await go(pg, at);
  await pg.clock.runFor(30_000);
  assert.equal(await row(), "none in the server's list of machines");
  assert.equal(await ends(), "The list of machines has no key for it, so it cannot connect until there is one. The keys that it had stay refused.");
  await list(); // while the dialog is open
  await pg.fill("#m-reason", "rebuilt");
  await pg.click("#m-ok");
  await pg.waitForFunction(() => document.querySelector("#m-err").textContent);
  assert.match(await no(), /^The list of machines has a key for it now: sha256\S+, since .+\. Look again$/);
  assert.match(await pg.locator("#m-body").innerText(), /^It may connect again, with the key sha256\S+, which the list of machines has had since .+\. Those that it had before stay refused\.\s+On the machine, sudo upkeep-agent key prints the one that it really has\.$/);
  assert.equal(await pg.locator("#m-tick").count(), 0);
  assert.deepEqual(await pg.evaluate(tooWide), []);
  await pg.click("#m-ok"); // the reason is still there
  await pg.clock.runFor(60_000);
  assert.equal(await pg.locator("button", { hasText: "End quarantine" }).count(), 0);

  // An old list is put back: the key that was there before is wanted, and no third one. It cannot end, whatever the person says.
  await pg.evaluate(`send("POST", "/agents/ldap02${M}/quarantine", { reason: "a break-in" }), (() => { const m = demo.agents.get("ldap02${M}"), k = { ...m.key, hash: "sha256//" + "b".repeat(43) + "=", out: undefined, gone: demo.now() }; m.key.since = k.gone; m.keys.push(k); m.before = undefined; })()`);
  await pg.clock.runFor(30_000);
  assert.match(await ends(), /^The list of machines has an old key for it: sha256\S+ An old list has been put back: until .+ it had sha256\/\/bbbbbbbb…\. Put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one\.$/);
  assert.equal(await pg.locator("#m-tick").count(), 0);
  await pg.fill("#m-reason", "x");
  await pg.click("#m-ok");
  await pg.waitForFunction(() => document.querySelector("#m-err").textContent);
  assert.match(await no(), /^The list of machines has an old key for ldap02\S+ again, sha256\S+, since .+\. Until .+ it had sha256\/\/bbbbbbbb…: put that line back/);
  assert.deepEqual(await pg.evaluate(tooWide), []);

  // The machine had left the list before its old line came: there is no other one to put back. And a key that came after the quarantine had begun.
  const again = async (set) => { await pg.click("#m-cancel"); await pg.evaluate(`(() => { const m = demo.agents.get("ldap02${M}"); ${set}; })()`); await pg.clock.runFor(30_000); return ends(); };
  assert.match(await again("m.key.since++"), /^The list of machines has an old key for it: sha256\S+ It stays out, so this cannot end before the list has another one, or none\. ?Guide/);
  assert.equal(await pg.locator("#m-tick").count(), 0);
  assert.match(await again("m.before = m.key; m.key.since = m.quarantined.at + 1"), /^The list of machines got this key after the quarantine had begun, and it counts as the one from before: sha256\S+, which .+ If somebody may have taken it, /);
  assert.equal(await pg.locator("#m-tick").count(), 1);
  // The key is out because another agent had it too.
  await pg.evaluate((of) => { const was = (globalThis.apiWas = api); api = async (path, ...more) => { const x = await was(path, ...more); return path === "/agents" ? { ...x, agents: x.agents.map((a) => (a.name.startsWith("ldap02") ? { ...a, key: { ...a.key, before: undefined, of } } : a)) } : x; }; }, "ci01" + M);
  assert.match(await again(""), /^The list of machines has a key for it that a quarantine of ci01\S+ put out: sha256\S+ Put in the line that sudo upkeep-agent key prints on that machine\. If that has the same key, it needs another one\./);
  assert.equal(await pg.locator("#m-tick").count(), 0);
  await pg.evaluate(() => { api = globalThis.apiWas; });
  await again("m.before = undefined; m.key.since = m.keys.at(-1).gone");
  await pg.fill("#m-reason", "x");

  // It has left the list while the dialog is open: that stays, with what the server says.
  await pg.evaluate(() => { const was = api; api = async (path, ...more) => { const x = await was(path, ...more); return path === "/agents" ? { ...x, agents: x.agents.filter((a) => !a.name.startsWith("ldap02")) } : x; }; });
  await pg.click("#m-ok");
  await pg.waitForFunction(() => !document.querySelector("#m-ok").disabled && document.querySelector("#m-err").textContent);
  assert.match(await no(), /^The list of machines has an old key for ldap02/);
  await pg.done();
});

test("the word that nobody else can have the key is still there after the second factor, but not for another key", async () => {
  const pg = await open("#/agents/ci01" + M), script = fs.readFileSync(path.join(site, "demo/page.js"), "utf8");
  let hash = "";
  await pg.route("**/demo/page.js", (r) => r.fulfill({ contentType: "text/javascript", body: `demo.be("admin"); ${hash} fetch("/api/v1/agents/ci01${M}/quarantine", { method: "POST", body: '{"reason":"a try"}' });\n${script}` }));
  const ticked = () => pg.locator("#m-tick").isChecked(), away = async () => {
    await pg.evaluate("ME.second_factor = true");
    await pg.fill("#m-reason", "a false alarm");
    await Promise.all([pg.waitForRequest(/sign-in/), pg.click("#m-ok")]);
    await pg.waitForURL(/sign-in/);
    await pg.goto(at + "#/agents/ci01" + M);
    await pg.locator("#dlg[open]").waitFor();
    assert.equal(await pg.inputValue("#m-reason"), "a false alarm");
  };
  await pg.reload();
  await pg.locator("button", { hasText: "End quarantine" }).first().click();
  await away();
  assert.equal(await ticked(), false);
  await pg.click("text=Nobody else can have this key");
  await away();
  assert.equal(await ticked(), true);
  hash = `demo.agents.get("ci01${M}").key.hash = "sha256//" + "b".repeat(43) + "=";`;
  await away();
  assert.match(await pg.innerText("#m-body"), /^It still has the key from before the quarantine: sha256\/\/bbbbbbbb/);
  assert.equal(await ticked(), false);
  await pg.context().close();
});

test("an agent's job shows each schedule that runs it, also one with the longest name", async () => {
  const pg = await open(app), name = "patch-".repeat(11).slice(0, 63).replace(/-$/, "x");
  await pg.evaluate(`api("/schedules").then((now) => send("PUT", "/schedules", { revision: now.revision, freezes: now.freezes, reason: "another day", schedules: [...now.schedules, { name: "${name}", job: "patch", targets: ["app01${M}"], at: "04:00" }] }))`);
  const next = pg.locator("tr:has(.jn:text-is('patch')) td[data-l=Next]");
  await pg.clock.runFor(30_000);
  await next.getByText(name).waitFor();
  assert.match(await next.innerText(), /apps/);
  for (const width of [1221, 1280, 1440, 900]) {
    await pg.setViewportSize({ width, height: 900 });
    assert.deepEqual(await pg.evaluate(tooWide), [], `at ${width} px`);
  }
  assert.equal(await click(pg, next.getByText(name)), "#/schedules/" + name);
  await pg.done();
});

test("a line of a schedule's run leads to the agent's run", async () => {
  const pg = await open("#/schedules/apps/runs/11"), from = await pg.evaluate("location.hash");
  const box = await pg.locator(".ln", { hasText: "game01" }).boundingBox();
  await pg.mouse.click(box.x + 380, box.y + 6); // beside the name
  await shown(pg, from);
  assert.equal(await pg.evaluate("location.hash"), "#/agents/game01" + M + "/runs/patch-12");
  await pg.done();
});

test("a schedule that is blocked leads to the run that failed", async () => {
  const pg = await open("#/schedules");
  await pg.click('#break button:has-text("Break chat01")');
  await pg.clock.runFor(300_000);
  await go(pg, "#/schedules");
  assert.equal(await click(pg, "tr:has(b:text-is('apps')) td[data-l=Next] a:has-text('Blocked')"), "#/agents/chat01" + M + "/runs/patch-12");
  await go(pg, "#/schedules/apps");
  assert.equal(await click(pg, "#x-d a:has-text('Blocked')"), "#/agents/chat01" + M + "/runs/patch-12");
  await pg.done();
});

test("a turn that has no run leads to its place in the schedule's run, and Back to where one was in it", async () => {
  const pg = await open("#/schedules/apps"), here = () => pg.evaluate(() => { const r = document.querySelector(".ln.here").getBoundingClientRect(); return [document.querySelectorAll(".ln.here").length, r.top >= 0 && r.bottom <= innerHeight, scrollY]; });
  await pg.setViewportSize({ width: 1280, height: 420 });
  const to = "#/schedules/apps/runs/5?agent=backup01" + M;
  assert.equal(await click(pg, `#x-mx a[href="${to}"]`), to);
  assert.match(await pg.innerText(".ln.here"), /^backup01/);
  const [n, seen, y] = await here();
  assert.deepEqual([n, seen, y > 0], [1, true, true]);
  await pg.evaluate(() => scrollTo(0, 40));
  await pg.locator(".ln a", { hasText: "app01" }).first().evaluate((a) => a.click());
  await shown(pg, to);
  const left = await pg.evaluate("location.hash");
  await pg.goBack();
  await shown(pg, left);
  assert.deepEqual([(await here())[0], await pg.evaluate("scrollY")], [1, 40]);
  await pg.done();
});

// ---------- lists that go on ----------
const feed = (pg) => pg.locator("#x-feed li").evaluateAll((L) => L.map((x) => x.querySelector("small").title + " " + x.innerText)), rest = (pg) => pg.innerText("#x-rest");
const more = async (pg) => { // and the next part is there
  const was = await pg.locator("#x-feed li").count();
  await pg.click("text=/^Older$/");
  await pg.waitForFunction((n) => document.querySelectorAll("#x-feed li").length > n && !document.querySelector("#x-rest").innerText.includes("Loading"), was);
};
test("Activity goes on to its first entry, has none twice, and Back brings the older ones back", async () => {
  const pg = await open("#/activity"), all = await pg.evaluate(async () => { let n = 0; for (let m = ""; ; ) { const a = await api("/activity" + (m && "?before=" + encodeURIComponent(m))); n += a.entries.length; if (!(m = a.more)) return n; } });
  assert.match(await rest(pg), /^Older\s*Back to \w+/);
  await more(pg);
  const two = await feed(pg);
  assert.equal(two.length, 400);
  await pg.clock.runFor(60_000); // runs go on, and the page asks for the newest part again
  assert.deepEqual((await feed(pg)).filter((x, i) => x !== two[i] && !/Running/.test(two[i])), [], "something came in between while somebody reads"); // what ran then may have ended
  await pg.click("text=/^Show \\d+ new$/");
  const now = await feed(pg);
  assert.ok(now.length > 400 && now.at(-1) === two.at(-1), `${now.length} entries`);
  assert.deepEqual(two.filter((x) => !now.includes(x) && !/Running/.test(x)), []);
  await pg.locator("#x-feed a", { hasText: "find-updates #" }).last().click();
  await shown(pg, "#/activity");
  const from = await pg.evaluate("location.hash");
  await pg.goBack();
  await shown(pg, from);
  assert.equal((await feed(pg)).at(-1), two.at(-1));
  assert.ok((await pg.evaluate("scrollY")) > 1000);
  while ((await rest(pg)).startsWith("Older")) await more(pg);
  const last = await feed(pg);
  assert.match(await rest(pg), /^That is the end of the list$/m);
  assert.ok(last.length >= all && new Set(last).size === last.length, `${last.length} of ${all}`);
  assert.match(last.at(-1), /Oct|Sep/);
  await pg.done();
});
test("Activity's choices are the server's, and the address has them", async () => {
  const pg = await open("#/activity");
  await pg.selectOption("#x-res", "failed");
  await pg.waitForFunction(() => /That is the end/.test(document.querySelector("#x-rest").innerText));
  const bad = await feed(pg);
  assert.ok(bad.length > 5 && bad.every((x) => /Failed|Blocked|Lost|Not all passed/.test(x)), bad.join("\n"));
  await pg.fill("#x-to", "2026-11-20");
  await pg.waitForFunction((n) => document.querySelectorAll("#x-feed li").length < n && !/Loading/.test(document.querySelector("#x-feed").innerText), bad.length);
  assert.deepEqual(await feed(pg), bad.filter((x) => !/ Dec 2026| 2[1-9] Nov 2026| 30 Nov 2026/.test(x.split("\n")[0])));
  await pg.fill("#x-q", "patch");
  const hash = await pg.evaluate("location.hash"), here = await feed(pg);
  assert.equal(hash, "#/activity?result=failed&to=2026-11-20&q=patch");
  assert.ok(here.length > 0);
  const other = await open(hash);
  assert.deepEqual([await feed(other), await other.inputValue("#x-res"), await other.inputValue("#x-to"), await other.inputValue("#x-q")], [here, "failed", "2026-11-20", "patch"]);
  await click(other, "text=Connections");
  assert.equal(await other.evaluate("location.hash"), "#/activity?kind=connection&result=failed&to=2026-11-20&q=patch");
  assert.ok(await other.isDisabled("#x-res"));
  await other.done();
  await pg.done();
});
test("an answer that comes after a later one changes nothing", async () => {
  const pg = await open("#/server"), shown = () => pg.evaluate("[document.querySelector('#x-sv').innerText.match(/Version\\s+(\\S+)/)[1], document.querySelector('#stale').hidden]");
  for (const late of [{ status: 200, body: '"version":"old"' }, { status: 503, body: '"error":"it is busy"' }]) {
    await pg.evaluate(async (late) => {
      const all = (globalThis.all ??= fetch), real = await (await all("/api/v1/server", {})).text();
      let answer, begun;
      const held = new Promise((done) => { answer = done; }), asks = new Promise((done) => { begun = done; });
      fetch = async (path, o) => {
        if (path !== "/api/v1/server") return all(path, o);
        if (!begun) return new Response(real.replace(/"version":"[^"]*"/, '"version":"new"'));
        begun = begun();
        await held;
        return new Response(late.status === 200 ? real.replace(/"version":"[^"]*"/, late.body) : `{${late.body}}`, { status: late.status });
      };
      const first = look(cur);
      await asks;
      await look(cur);
      answer();
      await first;
    }, late);
    assert.deepEqual(await shown(), ["new", true]);
  }
  await pg.done();
});
test("Activity up to a day goes on before that day", async () => {
  const pg = await open("#/activity?to=2026-12-15"), one = await feed(pg);
  assert.match(one[0], /15 Dec 2026/);
  await more(pg);
  const two = await feed(pg);
  assert.ok(two.length > one.length && new Set(two).size === two.length);
  assert.deepEqual(two.slice(0, one.length), one);
  await pg.done();
});
test("Activity says what it does not have, and why", async () => {
  const pg = await open("#/activity"), say = (more, status = 200) => pg.evaluate(([more, status]) => {
    globalThis.all ??= fetch;
    fetch = async (path, o) => (/^\/api\/v1\/activity/.test(path) ? new Response(JSON.stringify(status === 200 ? { ...(await (await all(path, o)).json()), ...more } : { error: "it is busy" }), { status }) : all(path, o));
  }, [more, status]);
  await say({ left_out: { "b.example.com": 7, "a.example.com": 1 }, dropped: [{ kind: "person", at: 4e12 }, { kind: "connection", agent: "a.example.com", at: 3e12 }, { kind: "connection", agent: "b.example.com", at: 1e12 }] });
  await pg.evaluate("look(cur)");
  const notes = async () => (await rest(pg)).split("\n").filter((x) => x && !/^Older|^Back to/.test(x)), gone = `What people did: complete since ${await pg.evaluate("at(4e12)")}.`, under = "A run that passed in a schedule's run is not here once that has ended. It is on the page of the schedule's run.";
  assert.deepEqual(await notes(), ["Not all of a.example.com, b.example.com is here: they have more than 50 runs or connections in a day.", under, gone, `Connections on a.example.com: complete since ${await pg.evaluate("at(3e12)")}. The server keeps the last 5,000 of each agent.`]); // b's are all here so far
  await say({ dropped: Array.from({ length: 5 }, (_, i) => ({ kind: "alert", agent: `n${i}.example.com`, at: 4e12 - i })) });
  await pg.evaluate("look(cur)");
  assert.deepEqual((await notes()).slice(1).map((x) => x.replace(/: complete.*/, "")), [...[0, 1, 2, 3].map((i) => `Alerts on n${i}.example.com`), "And others that are not complete."]);
  await say({ entries: [], more: undefined, dropped: [{ kind: "person", at: 4e12 }] }); // also when it has dropped all that would be here
  await pg.evaluate("look(cur)");
  assert.deepEqual([(await pg.innerText("#x-feed")).trim(), await notes()], ["Nothing yet.", [under, gone]]);
  await say({}, 503);
  await pg.selectOption("#x-res", "failed");
  await pg.waitForFunction(() => /^\s*Not loaded: it is busy$/.test(document.querySelector("#x-feed").innerText));
  await say({});
  await pg.selectOption("#x-res", "");
  await pg.waitForFunction(() => document.querySelectorAll("#x-feed li").length > 100);
  await say({}, 503);
  const n = (await feed(pg)).length;
  await pg.click("text=/^Older$/");
  await pg.waitForFunction(() => /Not loaded/.test(document.querySelector("#x-rest").innerText));
  assert.match(await rest(pg), /^Older\s*Not loaded: it is busy\s*Back to \w+/);
  assert.equal((await feed(pg)).length, n);
  await say({});
  await more(pg);
  assert.doesNotMatch(await rest(pg), /Not loaded/);
  await pg.done();
});
test("the text filter says how far it looks", async () => {
  const pg = await open("#/activity");
  assert.equal(await pg.innerText("#x-say"), "");
  await pg.fill("#x-q", "backup01");
  assert.match(await pg.innerText("#x-say"), /^The filter looks only at what is loaded, back to \w+/);
  await pg.selectOption("#x-res", "failed");
  await pg.waitForFunction(() => /That is the end/.test(document.querySelector("#x-rest").innerText));
  assert.deepEqual([await pg.innerText("#x-say"), (await feed(pg)).length > 0], ["", true]); // it looked at all
  await go(pg, "#/activity?kind=connection&result=failed"); // these have no result
  assert.ok((await feed(pg)).length > 5);
  await pg.done();
});
test("an agent's Activity has what each of its jobs did, and leads there from where it is not all", async () => {
  const pg = await open(back + "?tab=activity");
  const did = await pg.evaluate(() => api("/agents/" + cur.agent + "/runs").then(({ runs }) => runs.filter((r) => (r.ended || r.started) > Date.now() - 8 * DAY).map((r) => runT(r.run)))), here = (await feed(pg)).join("\n");
  assert.ok(new Set(did.map((x) => x.split(" ")[0])).size > 1, "of one job: " + did);
  for (const x of did) assert.ok(here.includes(x), x + " is not in it");
  await pg.selectOption("#x-kind", "connection");
  await pg.waitForFunction(() => !/Loading|patch/.test(document.querySelector("#x-feed").innerText));
  assert.deepEqual([await pg.evaluate("location.hash"), await pg.isDisabled("#x-res")], [back + "?tab=activity&kind=connection", true]);
  await pg.selectOption("#x-kind", "");
  await pg.selectOption("#x-res", "failed");
  await pg.waitForFunction(() => !/Loading/.test(document.querySelector("#x-feed").innerText));
  assert.ok((await feed(pg)).every((x) => /Failed|Blocked/.test(x) && !/backup01/.test(x)) && (await feed(pg)).length > 0);
  await go(pg, "#/activity?kind=run&q=patch");
  await pg.evaluate("data.left.add('game01.infra.example.com'), redraw()");
  assert.match(await rest(pg), /Not all of game01\.infra\.example\.com is here: it has more than 50 runs or connections in a day\.$/m);
  assert.equal(await click(pg, "#x-rest a"), "#/agents/game01" + M + "?tab=activity&kind=run&q=patch");
  assert.equal(await pg.inputValue("#x-kind"), "run");
  await pg.done();
});
// parts makes the server give a list n at a time, and calls counts how often it was asked for more.
const parts = (pg, path, of, n = 20) => pg.evaluate(([path, of, n]) => {
  const all = fetch;
  globalThis.calls = 0;
  fetch = async (asked, more) => {
    const u = new URL(asked, "http://x"), before = u.searchParams.get("before");
    if (!u.pathname.endsWith(path)) return all(asked, more);
    if (before) calls++;
    u.searchParams.delete("before");
    const got = await (await all(u.pathname + u.search, more)).json(), place = (x) => (asked.includes("/schedules/") ? String(x.n) : `${x.started}.1.${"agent" in x ? x.agent : ""}/${x.run}`), L = got[of], from = before ? L.findIndex((x) => place(x) === before) + 1 : 0;
    return new Response(JSON.stringify({ ...got, [of]: L.slice(from, from + n), more: L.length > from + n ? place(L[from + n - 1]) : undefined }));
  };
}, [path, of, n]);
const lines = (pg) => pg.locator("a.rr").evaluateAll((L) => L.map((x) => x.innerText.replace(/\s+/g, " ")));
test("a job's runs go on, and are found by who asked, the schedule, the step and how they ended", async () => {
  const pg = await open("#/agents"), hash = app + "/jobs/find-updates", all = await pg.evaluate(`api("/agents/app01${M}/runs?job=find-updates").then((x) => x.runs.map((r) => "#" + numberOf(r.run)))`);
  await parts(pg, "/runs", "runs");
  await go(pg, hash);
  const numbers = async () => (await lines(pg)).map((x) => x.split(" ")[0]);
  assert.deepEqual(await numbers(), all.slice(0, 12));
  assert.match(await rest(pg), /^Older\s*Back to \w+/);
  await pg.fill("#x-q", "nobody");
  assert.match(await pg.innerText("#x-say"), /^The filter looks only at what is loaded, back to \w.*\.$/);
  await pg.fill("#x-q", "");
  assert.equal(await pg.innerText("#x-say"), "");
  for (let n = 0; (await rest(pg)).startsWith("Older") && n < 20; n++) {
    await pg.click("text=/^Older$/");
    await pg.waitForFunction((n) => document.querySelectorAll("a.rr").length > n, (await numbers()).length - 1);
    await pg.waitForFunction(() => !/Loading/.test(document.querySelector("#x-rest").innerText));
  }
  assert.ok(all.length > 60);
  assert.deepEqual([await numbers(), await rest(pg), await pg.evaluate("document.activeElement.innerText")], [all, "That is the end of the list", "That is the end of the list"]);
  await pg.clock.runFor(60_000);
  assert.deepEqual((await numbers()).slice(-60), all.slice(-60));
  await go(pg, app + "/jobs/patch");
  const said = await pg.evaluate(`api("/agents/app01${M}/runs?job=patch").then((x) => x.runs.map((r) => [runT(r.run).split(" ")[1], r.by, r.result, r.steps.map((s) => s.name)]))`);
  for (const [typed, is] of [["schedule apps", ([, by]) => /schedule apps/.test(by)], ["reboot pending", ([, , result]) => result === "reboot pending"], ["reboot", ([, , , steps]) => steps.includes("reboot")], ["ann", ([, by]) => /ann/.test(by)]]) {
    await pg.fill("#x-q", typed);
    const want = said.filter(is).map((x) => x[0]);
    assert.deepEqual(await numbers(), want.slice(0, 12), typed);
  }
  await pg.done();
});
test("Older shows what is here before it asks for more", async () => {
  const pg = await open("#/agents");
  await parts(pg, "/runs", "runs", 60);
  await go(pg, app + "/jobs/find-updates");
  for (const want of [[36, 0], [60, 0], [84, 1]]) {
    await pg.evaluate((n) => { while (n--) document.querySelector("[data-act=goon]").click(); }, want[1] + 1); // the last one twice, while it loads
    await pg.waitForFunction((n) => document.querySelectorAll("a.rr").length === n, want[0]);
    assert.equal(await pg.evaluate("calls"), want[1]);
  }
  await pg.done();
});
test("the connection of an agent shows its newest, and leads to all", async () => {
  const pg = await open("#/agents"), [name, n] = await pg.evaluate(async () => (await Promise.all(D.agents.map(async (a) => [a.name, (await api("/activity?kind=connection&agent=" + a.name)).entries.length]))).sort((a, b) => b[1] - a[1])[0]);
  assert.ok(n > 8, `${name} has ${n}`);
  await go(pg, `#/agents/${name}?tab=connection`);
  assert.equal(await pg.locator(".feed li").count(), 8);
  assert.match(await pg.innerText(".rest"), /^All of them\s*Back to \w+/);
  assert.equal(await click(pg, "text=All of them"), `#/agents/${name}?tab=activity&kind=connection`);
  assert.equal((await feed(pg)).length, n);
  await pg.done();
});
test("a page that was left holds up no other, and Older can be pressed again", async () => {
  const pg = await open("#/activity"), hold = (what) => pg.evaluate((what) => {
    globalThis.all ??= fetch;
    globalThis.held = 0;
    fetch = (path, o) => (what && path.includes(what) ? new Promise((_, no) => { held++; o.signal.addEventListener("abort", () => no(o.signal.reason)); }) : all(path, o));
  }, what);
  await hold("before=");
  const was = (await feed(pg)).length;
  await pg.click("text=/^Older$/");
  await pg.waitForFunction("held");
  assert.match(await rest(pg), /^Loading…/);
  await go(pg, "#/schedules");
  await pg.goBack();
  await shown(pg, "#/schedules");
  assert.match(await rest(pg), /^Older\s*Back to/);
  await hold("");
  await more(pg);
  assert.ok((await feed(pg)).length > was);
  // A page that asks for more than may be asked for at once, and has no answer to any of it.
  await hold("/config");
  await pg.evaluate(() => { CONFIGS.clear(); for (const a of D.agents.slice(0, 40)) config(a.name).catch(() => {}); });
  await pg.waitForFunction("held === 12");
  await go(pg, "#/schedules");
  assert.equal(await pg.evaluate("ITS.asking + ITS.wait.length"), 0);
  await pg.done();
});
test("a job that is not there says so, also with a choice, and a schedule that nobody changed lately does", async () => {
  const pg = await open("#/agents");
  await pg.evaluate((to) => { location.hash = to; }, app + "/jobs/nosuch?result=failed");
  await pg.waitForFunction(() => cur.failed && /has no job nosuch, and no runs of it/.test(document.querySelector("main").innerText));
  await pg.context().close();
  const other = await open("#/schedules");
  await other.evaluate(() => { const all = fetch; fetch = (path, o) => (path.endsWith("/schedules/changes") ? new Response(JSON.stringify({ time_zone: "UTC", changes: [{ revision: 9, at: Date.now() - 864e5, by: "ann", reason: "", what: ["added other: patch on x"] }], more: `${Date.now() - 864e5}.2.9` })) : all(path, o)); });
  await go(other, "#/schedules/apps");
  assert.equal((await other.innerText("#x-hi")).trim(), `None since ${await other.evaluate("at(Date.now() - 864e5)")}.`);
  await other.done();
});
test("confirming with a second factor leads back to the page with its choices", async () => {
  const pg = await open(back + "/jobs/patch");
  await pg.selectOption("#x-res", "failed");
  const [to] = await Promise.all([pg.waitForRequest(/sign-in/), pg.evaluate("ASK = { act: 'run', args: [] }, confirmed('a try')")]);
  assert.equal(new URL(to.url()).searchParams.get("to"), back.slice(1) + "/jobs/patch?result=failed");
  await pg.context().close();
});
test("a job's choices are the server's, and its address opens the same page", async () => {
  const pg = await open(back + "/jobs/patch");
  await pg.selectOption("#x-res", "failed");
  await pg.waitForFunction(() => !/Loading/.test(document.querySelector("#x-rl").innerText));
  const bad = await lines(pg);
  assert.ok(bad.length > 0 && bad.every((x) => /Failed|Blocked/.test(x)), bad.join("\n"));
  await pg.fill("#x-q", "post-check");
  const hash = await pg.evaluate("location.hash"), other = await open(hash);
  assert.equal(hash, back + "/jobs/patch?result=failed&q=post-check");
  assert.deepEqual([await lines(other), await other.inputValue("#x-res"), await other.inputValue("#x-q")], [await lines(pg), "failed", "post-check"]);
  await other.fill("#x-to", "2026-01-01");
  await other.waitForFunction(() => /Nothing matches/.test(document.querySelector("#x-rl").innerText));
  await other.evaluate("signIn(true)"); // the session ended: signing in leads back to the same
  assert.equal(new URL(await other.locator("a.key").getAttribute("href"), "http://x").searchParams.get("to"), back.slice(1) + "/jobs/patch?result=failed&q=post-check&to=2026-01-01");
  await other.context().close();
  await pg.done();
});
test("a schedule's runs go on beside its agents' names, and Back is as far", async () => {
  const pg = await open("#/schedules"), [name, all] = await pg.evaluate(async () => { const L = await Promise.all(D.doc.map(async (s) => [s.name, (await srunsOf(s.name)).map((r) => "#" + r.n)])); return L.sort((a, b) => b[1].length - a[1].length)[0]; });
  assert.ok(all.length > 40, name + " has " + all.length);
  await parts(pg, "/runs", "runs");
  await go(pg, "#/schedules/" + name);
  const heads = () => pg.locator("#x-mx th a").evaluateAll((L) => L.map((x) => x.firstChild.data)), left = () => pg.locator("#x-mx tbody td").first().evaluate((x) => x.getBoundingClientRect().x), was = await left();
  assert.deepEqual(await heads(), all.slice(0, 12));
  for (const n of [24, 36]) {
    await pg.click("#x-more >> text=/^Older$/");
    await pg.waitForFunction((n) => document.querySelectorAll("#x-mx th a").length === n, n);
    assert.equal(await pg.evaluate("at(cur.lists.sruns.all[cur.lists.sruns.shown - 1].started)"), (await pg.innerText("#x-more small")).replace("Back to ", ""));
  }
  assert.deepEqual(await heads(), all.slice(0, 36));
  const x = await pg.evaluate("$('x-tw').scrollLeft");
  assert.ok(x > 400 && (await left()) === was, `${x}: the newest are out of sight, and the names are not`);
  await pg.clock.runFor(30_000);
  assert.deepEqual([await pg.evaluate("$('x-tw').scrollLeft"), (await heads()).length], [x, 36]);
  const there = await click(pg, pg.locator("#x-mx tbody tr").first().locator("td a").last());
  await pg.goBack();
  await shown(pg, there);
  assert.deepEqual([await pg.evaluate("$('x-tw').scrollLeft"), (await heads()).length], [x, 36]);
  await pg.done();
});
test("the changes of the schedules go on, and those of one", async () => {
  const pg = await open("#/schedules"), before = await pg.locator("#x-hi li").count();
  assert.match(await rest(pg), before < 8 ? /^That is the end of the list$/ : /^Older/);
  await pg.evaluate(async () => {
    const all = D.doc;
    for (let i = 0; i < 20; i++) await send("PUT", "/schedules", { revision: (await api("/schedules")).revision, freezes: D.freezes, reason: "try " + i, schedules: i % 2 ? all : all.filter((x) => x.name !== (i % 4 ? "apps" : "worker")) });
    await look(cur);
  });
  const says = () => pg.locator("#x-hi li").evaluateAll((L) => L.map((x) => (/try \d+/.exec(x.innerText) || [""])[0]));
  assert.deepEqual(await says(), Array.from({ length: 8 }, (_, i) => "try " + (19 - i)));
  await pg.click("text=/^Older$/");
  assert.deepEqual((await says()).slice(0, 20), Array.from({ length: 20 }, (_, i) => "try " + (19 - i)));
  assert.equal(await rest(pg), "That is the end of the list");
  await go(pg, "#/schedules/apps");
  assert.equal((await says()).length, 8);
  await pg.click("#x-rest >> text=/^Older$/");
  assert.deepEqual((await says()).slice(0, 10), Array.from({ length: 10 }, (_, i) => "try " + (19 - (i >> 1) * 4 - (i % 2))));
  await pg.done();
});
test("with many agents, a choice shows only those that did not pass", async () => {
  const pg = await open("#/schedules/worker");
  assert.equal(await pg.locator("#x-only").count(), 0); // it has few
  await pg.evaluate(() => { // and now 60 more, of which two failed and one was skipped, as if it was larger
    const all = fetch, grow = (r) => r.agents.push(...Array.from({ length: 60 }, (_, i) => ({ agent: `m${i}.example.com`, state: globalThis.fine ? "succeeded" : i === 7 || i === 30 ? "failed" : i === 50 ? "skipped" : i === 40 ? "running" : i === 41 ? "waiting" : "succeeded", started: r.started, ended: r.started + 60e3 })));
    fetch = async (path, more) => {
      const r = await all(path, more);
      if (!/\/schedules\/worker\/runs/.test(path)) return r;
      const got = await r.json();
      for (const x of "run" in got ? [got.run] : got.runs) grow(x);
      return new Response(JSON.stringify(got));
    };
  });
  await pg.evaluate("look(cur)");
  const names = (what) => pg.locator(what).evaluateAll((L) => L.map((x) => x.innerText.split(/[.\s]/)[0])), n = (await names("#x-mx tbody tr")).length;
  assert.ok(n > 60 && (await pg.innerText("#x-only")).startsWith(`All ${n} agents`));
  await pg.selectOption("#x-only", "not-passed");
  const some = await names("#x-mx tbody tr");
  assert.deepEqual(some.filter((x) => /^m\d/.test(x)), ["m7", "m30", "m50"]);
  assert.ok(some.length < 12, some.join());
  assert.equal(await pg.evaluate("location.hash"), "#/schedules/worker?only=not-passed");
  assert.deepEqual(await pg.locator("#x-mx a").evaluateAll((L) => L.map((x) => x.hash).filter((x) => /schedules/.test(x) && !/[?&]only=not-passed$/.test(x))), []);
  await go(pg, "#/schedules/worker/runs/11?only=not-passed");
  const ln = await names(".ln"), head = await pg.innerText("#x-m"), log = await pg.innerText("#x-log");
  assert.deepEqual(ln.filter((x) => /^m\d/.test(x)), ["m7", "m30", "m50"]);
  assert.match(log, /on \d\d agents/);
  assert.ok(/m30/.test(log) && !/m31/.test(log), "the log has the others too");
  await pg.selectOption("#x-only", "");
  await pg.waitForFunction(() => document.querySelectorAll(".ln").length > 60);
  assert.deepEqual([await pg.innerText("#x-m"), /m31/.test(await pg.innerText("#x-log"))], [head, true]);
  await pg.evaluate(() => { // and where all passed
    const all = fetch;
    fetch = async (path, o) => { const r = await all(path, o); if (!/\/schedules\/worker\/runs$/.test(path)) return r; const got = await r.json(); for (const x of got.runs) for (const t of x.agents) t.state = "succeeded"; return new Response(JSON.stringify(got)); };
  });
  await go(pg, "#/schedules/worker?only=not-passed");
  assert.match(await pg.innerText("#x-mx tbody"), /^In these \d+ runs, each that ended has passed\.$/);
  await pg.evaluate(() => { const all = fetch; fetch = async (path, o) => { const r = await all(path, o); if (!/\/schedules\/apps\/runs\/12$/.test(path)) return r; const got = await r.json(); for (const t of got.run.agents) t.state = globalThis.state; return new Response(JSON.stringify(got)); }; });
  for (const [state, says] of [["waiting", "None has ended yet."], ["succeeded", "Each that ended has passed."]]) {
    await pg.evaluate((x) => { globalThis.state = x; }, state);
    await go(pg, "#/schedules/apps/runs/12?only=not-passed");
    assert.equal(await pg.innerText("#x-ls"), says);
    await go(pg, "#/schedules");
  }
  await pg.done();
});
test("in a schedule's runs that scroll, what has the focus is not behind the names", async () => {
  const pg = await open("#/schedules/find-updates");
  while (await pg.locator("#x-more button").count()) { const n = await pg.locator("#x-mh a").count(); await pg.click("#x-more button"); await pg.waitForFunction((n) => document.querySelectorAll("#x-mh a").length > n, n); if (n > 24) break; }
  const n = await pg.locator("#x-mh a").count();
  assert.ok(n >= 36, String(n));
  await pg.locator("#x-mb tr").first().locator("a").last().focus();
  const hidden = [];
  for (let i = 0; i < n - 1; i++) {
    await pg.keyboard.press("Shift+Tab");
    const [from, names] = await pg.evaluate(() => [document.activeElement.getBoundingClientRect().left, document.querySelector("#x-mb td").getBoundingClientRect().right]);
    if (from < names) hidden.push([i, from, names]);
  }
  assert.deepEqual(hidden, []);
  await pg.done();
});
test("the focus stays where it was: on a tab, and at the end of a group's past runs", async () => {
  const pg = await open("#/agents"), on = () => pg.evaluate("document.activeElement.innerText");
  await go(pg, media);
  await pg.locator(".tabs a", { hasText: "Activity" }).focus();
  await pg.keyboard.press("Enter");
  await shown(pg, media);
  assert.equal(await on(), "Activity");
  await go(pg, "#/groups/worker");
  while (await pg.locator("#x-more button").count()) { await pg.focus("#x-more button"); await pg.keyboard.press("Enter"); }
  assert.equal(await on(), "That is the end of the list");
  await pg.done();
});
test("a page that could not be shown is shown once it can", async () => {
  const pg = await open("#/agents");
  await pg.evaluate(() => { const all = fetch; globalThis.down = true; fetch = async (path, o) => (down && /\/activity/.test(path) ? new Response(JSON.stringify({ error: "it is busy" }), { status: 503 }) : all(path, o)); });
  await pg.evaluate(`location.hash = "#/activity"`);
  await pg.locator("h1", { hasText: "Cannot show this" }).waitFor();
  assert.match(await pg.innerText("main"), /it is busy/);
  await pg.clock.runFor(20_000);
  await pg.locator("h1", { hasText: "Cannot show this" }).waitFor();
  await pg.evaluate("down = false");
  await pg.clock.runFor(20_000);
  await pg.locator("#x-feed li").first().waitFor();
  await pg.done();
});
test("a job's runs say why they are not there, and a schedule's changes go by its own", async () => {
  const pg = await open("#/agents");
  await go(pg, app + "/jobs/patch");
  await pg.evaluate(() => {
    const all = fetch;
    globalThis.down = true;
    fetch = async (path, o) => {
      if (down && /\/runs\?.*result=/.test(path)) return new Response(JSON.stringify({ error: "it is busy" }), { status: 503 });
      const r = await all(path, o);
      if (!/\/schedules\/changes/.test(path)) return r;
      const { changes } = await r.json(), own = changes.filter((c) => c.what.some((w) => w.split(" ")[1] === "apps:")).slice(0, 1);
      return new Response(JSON.stringify({ changes: [...own, ...Array.from({ length: 30 }, (_, i) => ({ revision: 900 - i, at: Date.now() - i * 1000, by: "ann", reason: "x", what: ["added other"] }))] }));
    };
  });
  await pg.selectOption("#x-res", "failed");
  await pg.waitForFunction(() => document.querySelector("#x-rl").innerText === "Not loaded: it is busy");
  await go(pg, "#/schedules/apps");
  assert.equal(await pg.innerText("#x-rest"), "That is the end of the list");
  await go(pg, "#/schedules/apps/runs/9"); // that a step reboots is in the config of its agent
  assert.match(await pg.innerText("#x-lg"), /reboot/);
  await pg.done();
});
test("an agent's Activity says that it has no turn that was skipped", async () => {
  const pg = await open(media + "?tab=activity"), says = () => pg.innerText("#x-rest");
  assert.match(await says(), /A schedule's turn that was skipped or refused is not here\. It is on the schedule's page\./);
  await pg.selectOption("#x-kind", "person");
  await pg.waitForFunction(() => !/skipped/.test(document.querySelector("#x-rest").innerText));
  await go(pg, "#/activity");
  assert.doesNotMatch(await says(), /skipped/);
  await pg.done();
});
test("the order of the agents is in the address, also the other way round, and Show all keeps it", async () => {
  const pg = await open("#/agents"), names = (pg) => pg.locator("#x-b tr").evaluateAll((L) => L.map((x) => x.dataset.h));
  let was = await names(pg);
  for (const [down, hash] of [["0", "#/agents?sort=ended"], ["1", "#/agents?sort=-ended"]]) {
    await pg.click("#th-ended button");
    await pg.click(`#x-menu [data-down="${down}"]`);
    assert.equal(await pg.evaluate("location.hash"), hash);
    const other = await open(hash);
    assert.deepEqual(await names(other), await names(pg));
    assert.notDeepEqual(await names(pg), was);
    was = await names(pg);
    await other.done();
  }
  const all = await names(pg);
  await pg.fill("#x-q", "app");
  await pg.click("text=Show all");
  assert.deepEqual([await names(pg), await pg.evaluate("location.hash")], [all, "#/agents?sort=-ended"]);
  await click(pg, "#x-sum a >> nth=-1");
  assert.match(await pg.evaluate("location.hash"), /sort=-ended/);
  await pg.click("#th-name button");
  await pg.click('#x-menu [data-down="0"]');
  assert.doesNotMatch(await pg.evaluate("location.hash"), /sort/);
  await pg.done();
});
test("what one does shows at once, also after a choice", async () => {
  const pg = await open(media + "?tab=activity");
  await pg.selectOption("#x-kind", "person");
  await pg.waitForFunction(() => !/Loading|find-updates/.test(document.querySelector("#x-feed").innerText));
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  await pg.fill("#m-reason", "a new disk");
  await pg.click("#m-ok");
  await pg.locator("#x-feed li", { hasText: "a new disk" }).waitFor();
  await pg.done();
});
test("a group's page has its past runs whatever else its members do, and says since when it has all", async () => {
  const pg = await open("#/groups/worker"), end = async () => {
    while (await pg.locator("#x-more button").count()) await pg.click("#x-more button");
    return [await pg.innerText("#x-more"), await pg.locator("#x-rd > *").evaluateAll((L) => L.map((x) => x.innerText))];
  };
  assert.equal((await pg.evaluate(`api("/agents/wrk01${M}/runs?each=50").then((x) => x.runs.filter((r) => r.job === "find-updates").length)`)), 50); // it has more of these, which need no lease
  const [all, runs] = await end();
  assert.deepEqual([all, await pg.textContent("#x-kn")], ["That is the end of the list", "The latest 40 times."]);
  assert.ok(runs.length > 12);
  // One member has had 50 runs of the job by itself in the last hours, that did not need to do anything.
  await pg.evaluate((M) => {
    const all = fetch;
    globalThis.none = false;
    fetch = async (path, o) => {
      const r = await all(path, o), many = path.includes(`/agents/wrk01${M}/runs?each=`);
      if (!many && !(none && /each=|schedules\/\w+\/runs/.test(path))) return r;
      const got = await r.json();
      if (none) got.runs = got.runs.filter((x) => !x.ended).concat(/schedules/.test(path) ? { ...got.runs.at(-1), agents: [] } : []);
      else for (let i = 0; i < 50; i++) got.runs.push({ agent: "wrk01" + M, run: `patch-${900 - i}`, job: "patch", started: Date.now() - (i + 1) * 36e5, ended: Date.now() - (i + 1) * 36e5 + 6e4, result: "nothing to do", text: "nothing to do after 1m0s", by: "ann" });
      if (/schedules/.test(path)) got.more = "2";
      return new Response(JSON.stringify(got));
    };
  }, M);
  await pg.evaluate("look(cur)");
  const [some, more] = await end(), since = await pg.evaluate("at(Date.now() - 50 * 36e5)");
  assert.equal(some, `Complete since ${since}. What is older and not here is on the pages of its members and schedules.`);
  assert.deepEqual(more.filter((x) => !/ann/.test(x)), runs, "a schedule's runs are all there");
  assert.equal(more.length, runs.length + 50);
  assert.equal(await pg.textContent("#x-kn"), `The latest 40 times, complete since ${since}.`);
  await pg.evaluate("none = true, look(cur)");
  await pg.waitForFunction(() => /^None since /.test(document.querySelector("#x-rd").innerText));
  await pg.done();
});
test("a group's lists count only what they show, and end with since when they have all", async () => {
  const pg = await open("#/groups/worker"), look = async (mode) => {
    await pg.evaluate((m) => { globalThis.mode = m; return look(cur); }, mode);
    while (await pg.locator("#x-more button").count()) await pg.click("#x-more button");
    return [await pg.innerText("#x-more"), await pg.locator("#x-kn").evaluate((e) => (e.hidden ? "no line" : e.textContent)), await pg.locator("#x-kl tr").count()];
  };
  await pg.evaluate((M) => {
    const all = fetch, DAY = 864e5;
    // 50 nights of a job, that needed the lease in one of 25.
    const nights = (agent, job, ever = true) => Array.from({ length: 50 }, (_, i) => {
      const started = Date.now() - (i + 1) * DAY, took = i % 25 || !ever ? {} : { lease_taken: started + 1e4, lease_over: started + 5e4 };
      return { agent, run: `${job}-${900 - i}`, job, started, ended: started + 6e4, result: i % 25 ? "nothing to do" : "succeeded", text: "x", by: "ann", ...took };
    });
    fetch = async (path, o) => {
      const r = await all(path, o), agent = /agents\/([^/]+)\/runs\?each=/.exec(path)?.[1], schedule = /schedules\/([^/]+)\/runs$/.exec(path)?.[1];
      if (!globalThis.mode || !(agent || schedule)) return r;
      const got = await r.json();
      if (mode === "often" && schedule === "find-updates") got.more = "2"; // it needs no lease, and is not here
      if (mode !== "often" && schedule) got.runs = [];
      if (mode === "few" && agent) got.runs = nights(agent, "patch");
      if (mode === "renamed" && agent) got.runs = agent === "wrk01" + M ? nights(agent, "update-os") : [];
      if (mode === "unknown" && agent) got.runs = agent === "wrk01" + M ? nights(agent, "update-os", false) : [];
      if (mode === "before" && agent) got.runs = agent === "wrk01" + M ? nights(agent, "find-updates") : []; // it needs no lease now
      if (mode === "never" && agent) got.runs = agent === "wrk01" + M ? nights(agent, "find-updates", false) : [];
      return new Response(JSON.stringify(got));
    };
  }, M);
  const whole = await look(""), since = await pg.evaluate("at(Date.now() - 50 * 864e5)");
  assert.equal(whole[0], "That is the end of the list");
  assert.deepEqual(await look("often"), whole);
  const members = await pg.evaluate(`D.groups.find((g) => g.name === "worker").members.length`);
  assert.deepEqual(await look("few"), [`Complete since ${since}. What is older and not here is on the pages of its members and schedules.`, `Complete since ${since}.`, members * 4]);
  assert.deepEqual((await look("renamed")).slice(1), [`Complete since ${since}.`, 4], "of a job that no config has now");
  assert.deepEqual((await look("unknown")).slice(1), [`Complete since ${since}.`, 1], "of one that may have needed the lease"); // the line says that there are none
  assert.deepEqual((await look("before")).slice(1), [`Complete since ${since}.`, 4], "of one that needed the lease then");
  assert.deepEqual((await look("never")).slice(1), ["no line", 1]);
  await pg.done();
});
test("what a person asked for goes on when they leave the page", async () => {
  const pg = await open("#/schedules/apps/edit");
  await pg.evaluate(() => { // the server takes its time, once
    const all = fetch;
    globalThis.slow = null;
    fetch = async (path, o) => {
      if (globalThis.wait && path.endsWith("/schedules")) { wait = false; await new Promise((go) => (slow = go)); o?.signal?.throwIfAborted(); }
      return all(path, o);
    };
  });
  await pg.click('[data-act="sremove"]');
  await pg.fill("#m-reason", "not needed");
  await pg.evaluate("wait = true");
  await pg.click("#m-ok");
  await pg.waitForFunction("slow");
  await pg.keyboard.press("Escape");
  await pg.evaluate(`location.hash = "#/agents"`);
  await pg.locator("h1", { hasText: "Agents" }).waitFor();
  await pg.evaluate("slow()");
  await pg.waitForFunction(() => /Deleted/.test(document.querySelector("#toast").textContent));
  assert.equal(await pg.evaluate(`api("/schedules").then((x) => x.schedules.some((s) => s.name === "apps"))`), false);
  // And the search, which stays open over the page.
  await pg.evaluate(() => {
    const all = fetch;
    Object.assign(globalThis, { held: [], hold: true, ended: [] });
    fetch = async (path, o) => { if (hold) await new Promise((go, no) => { held.push([path, go]); o?.signal?.addEventListener("abort", () => { ended.push(path); no(o.signal.reason); }); }); return all(path, o); };
    FACTS.at = 0;
    CONFIGS.clear();
  });
  await pg.keyboard.press("/");
  await pg.fill("#pal-q", "patch");
  await pg.waitForFunction(() => ["/runs", "/facts", "/config"].every((x) => held.some(([path]) => path.endsWith(x))));
  await pg.evaluate(`hold = false, location.hash = "#/groups"`);
  await pg.locator("h1", { hasText: "Groups" }).waitFor();
  await pg.evaluate("held.forEach(([, go]) => go())");
  await pg.clock.runFor(2000);
  assert.doesNotMatch(await pg.innerText("#pal-n"), /were not searched/);
  assert.deepEqual((await pg.evaluate("ended")).filter((x) => /\/(runs|facts|config)$/.test(x)), []);
  await pg.done();
});
test("one thing has one word on every page", async () => {
  const pg = await open("#/schedules/apps/runs/12"), to = async (hash, wait) => { await pg.evaluate((x) => { location.hash = x; }, hash); await pg.locator(wait).first().waitFor(); }, text = async (at) => (await pg.locator(at).first().innerText()).replace(/\s+/g, " ").trim();
  const said = { heading: await text("h1"), title: await pg.title(), job: await text("#x-m > :first-child") };
  said.going = await text("#x-m > :nth-child(2)");
  await to("#/activity?kind=run&q=schedule find-updates #", "#x-feed li > span > a[href^='#/schedules/']");
  said.run = await text("#x-feed li > span:has(> a[href^='#/schedules/'])");
  await to("#/activity?kind=run&result=succeeded&q=find-updates", "#x-feed li small:has(a)");
  said.by = await text("#x-feed li small:has(a)");
  await to("#/activity?kind=alert&q=schedule apps", "#x-feed li a");
  said.alert = await text("#x-feed li > span");
  said.alertLeads = await pg.locator("#x-feed li > span").first().locator("a").evaluateAll((L) => L.map((x) => x.getAttribute("href")));
  await to("#/schedules/find-updates", "#x-mb td");
  said.row = await text("#x-mb td:has-text('lb01')");
  said.after = await text("#x-d > :last-child");
  said.job = [said.job, await text("#x-d > :first-child")];
  said.grid = await text(".hd2 h2");
  await to("#/groups/ldap", ".tl");
  said.tile = await text(".tl");
  said.past = await text("#x-rd .jb");
  await to("#/groups/worker", ".now.run .tl");
  said.now = (await text(".now header .nl > span")).replace(/, for .*/, "");
  await to("#/schedules/apps/runs/11", "#x-log tr");
  said.log = await text("#x-log tr td:last-child");
  await to(app + "/runs/patch-12", "#x-steps [data-v]");
  said.asked = (await text("#x-m")).replace(/^Running \S+ /, "");
  await to(app, "#x-jb tr");
  said.columns = await text(".jbs thead");
  await to("#/agents?q=chat01", "#x-b tr");
  said.next = await text("#x-b [data-l=Next]");
  await to("#/new-schedule", "#e-add");
  await pg.fill("#e-add", "lb01");
  said.suggested = await text("[role=option]");
  said.second = await pg.locator("#m-two").textContent();
  assert.deepEqual(said, {
    heading: "Schedule apps #12", title: "Schedule apps #12 · Upkeep", job: ["job patch", "job find-updates"], going: "Running 0 of 5 finished",
    run: "Succeeded schedule find-updates #91 26 of 26 agents passed",
    alert: "Schedule apps blocked: patch-10 failed, and blocked the agent, patch #10 on backup01.infra.example.com, in schedule apps #11",
    alertLeads: ["#/schedules/apps", back + "/runs/patch-10", "#/agents/backup01" + M, "#/schedules/apps/runs/11"],
    grid: "Last runs by agent", now: "Running schedule worker #13 patch, 0 of 5 finished", past: "Succeeded patch Thu 17 Dec 02:00 schedule lb-ldap #9",
    log: "Schedule apps #11 started, at its time: patch on 5 agents", asked: "today 02:00:00, by schedule apps #12", columns: "Job and steps Last run Reported Earlier runs Next",
    next: "now waiting in schedule apps #12", suggested: "lb01.infra.example.com group lb", second: "You may be asked for your second factor next.",
    row: "lb01.infra.example.com group lb", after: "continues if an agent fails", by: "by schedule find-updates",
    tile: "ldap01.infra.example.com Online last had the lease 6 days ago",
  });
  await pg.done();
});
test("a run leads to the schedule's run that it was a turn of, and to no other schedule's of that number", async () => {
  const pg = await open("#/agents"), by = (turn) => pg.evaluate((turn) => { const x = h("p", {}, byH("the Upkeep server, for schedule apps, run now by ann", turn)), a = x.querySelector("a"); return [x.textContent, a.getAttribute("href")]; }, turn);
  assert.deepEqual(await by({ schedule: "apps", n: 3 }), ["by schedule apps #3, run now by ann", "#/schedules/apps/runs/3"]);
  for (const other of [{ schedule: "lb-ldap", n: 3 }, undefined]) assert.deepEqual(await by(other), ["by schedule apps, run now by ann", "#/schedules/apps"]);
  await pg.done();
});
test("the search finds a run by its number, however old it is", async () => {
  const pg = await open("#/agents");
  assert.equal(await pg.evaluate(`api("/runs").then(({ runs }) => runs.some((r) => r.run === "find-updates-15"))`), false);
  await pg.keyboard.press("/");
  await pg.keyboard.type("backup01 find-updates #15");
  await pg.clock.runFor(2000);
  assert.equal(await click(pg, pg.locator("#pal a", { hasText: "find-updates #15" }).first()), back + "/runs/find-updates-15");
  await pg.done();
});
test("the empty search shows what one can look for, and each finds something", async () => {
  const pg = await open("#/agents"), titles = () => pg.locator("#pal-r h3").allInnerTexts(), tries = pg.locator("#pal-r a:has(> span > code)");
  await pg.keyboard.press("/");
  await pg.clock.runFor(2000);
  assert.deepEqual((await titles()).map((x) => x.toLowerCase()), ["needs attention", "running now", "what you can look for"]);
  assert.match(await pg.innerText("#pal .keys"), /^↑\s*↓\s*to choose, Enter to open, Esc to close$/);
  const all = await tries.allInnerTexts();
  assert.equal(all.length, 5, all.join("\n"));
  assert.match(all[4], /^updates\.\w+>0\s/); // a number: of another fact it would find nothing
  for (const [i, x] of all.entries()) {
    const typed = x.split("\n")[0].trim();
    if (i % 2) await tries.nth(i).click();
    else { // with the keys
      for (let k = 0; k < 20 && !(await pg.innerText("#pal-r a.on")).startsWith(typed); k++) await pg.keyboard.press("ArrowDown");
      await pg.evaluate(() => { const a = D.agents.find((x) => x.running), was = { ...a }; Object.assign(a, { status: "online", running: undefined }); palDraw(); Object.assign(a, was); }); // a run ends meanwhile, above it
      await pg.keyboard.press("Enter");
    }
    assert.deepEqual([await pg.inputValue("#pal-q"), await pg.evaluate("[$('pal').open, document.activeElement.id].join()")], [typed, "true,pal-q"]);
    await pg.clock.runFor(2000);
    assert.ok((await pg.locator("#pal-r a").count()) > 0, typed);
    if (i === 2) assert.match(await pg.innerText("#pal-r"), /runs, newest first/i); // one run by its number
    await pg.fill("#pal-q", "");
    await pg.clock.runFor(2000);
  }
  await pg.click("#pal-x");
  assert.equal(await pg.evaluate("$('pal').open"), false);
  await pg.keyboard.press("/");
  await pg.fill("#pal-q", "schedule apps #11");
  await pg.clock.runFor(2000);
  assert.equal(await click(pg, pg.locator("#pal a", { hasText: "Schedule apps #11" }).first()), "#/schedules/apps/runs/11");
  await pg.keyboard.press("/");
  for (const none of ["schedule apps #99", "apps #0", "#11"]) { // it has had no such run, and a number alone may be of any
    await pg.fill("#pal-q", none);
    await pg.clock.runFor(2000);
    assert.ok(!(await titles()).some((x) => /runs of schedules/i.test(x)), none);
  }
  // With nothing to say, it says so, and what one can look for is still there.
  await pg.evaluate(() => { for (const a of D.agents) Object.assign(a, { status: "online", running: undefined, last: { ...a.last, result: "succeeded" } }); });
  await pg.fill("#pal-q", "");
  assert.match(await pg.innerText("#pal-r"), /^Nothing runs, and nothing needs attention\.\s+What you can look for/i);
  await pg.done();
});
test("a hit in the output is shown whole", async () => {
  for (const width of [1280, 700]) {
    const pg = await open("#/agents", { width });
    await pg.evaluate(() => { // as long a line as the server sends
      const all = fetch;
      fetch = async (path, o) => {
        const r = await all(path, o);
        if (!path.includes("/find?")) return r;
        const found = await r.json(), long = (x) => (typeof x === "string" ? (/lock\.exclusive/.test(x) ? "a long line before it ".repeat(7) + x : x) : Array.isArray(x) ? x.map(long) : x && typeof x === "object" ? Object.fromEntries(Object.entries(x).map(([k, v]) => [k, long(v)])) : x);
        return new Response(JSON.stringify(long(found)));
      };
    });
    await pg.keyboard.press("/");
    await pg.fill("#pal-q", "lock.exclusive");
    await pg.clock.runFor(3000);
    const [text, inside] = await pg.locator("#pal-r mark").first().evaluate((m) => { const box = $("pal-r").getBoundingClientRect(), row = m.closest("a").getBoundingClientRect(), is = m.getBoundingClientRect(); return [m.closest("code").innerText, is.width > 0 && is.right <= Math.min(box.right, row.right) && is.bottom <= row.bottom && is.top >= row.top]; });
    assert.match(text, /a long line before it/);
    assert.ok(inside, `the word is cut off at ${width} px`);
    await pg.done();
  }
});
test("what comes while somebody reads in Activity waits, and pushes nothing away", async () => {
  const pg = await open("#/activity"), button = pg.locator("#x-new button"), first = () => pg.locator("#x-feed li").first().innerText();
  const come = (n) => pg.evaluate((n) => { for (; n; n--) came.unshift({ at: Date.now() + came.length, kind: "connection", agent: D.agents[came.length].name, text: "comes while one reads " + came.length }); look(cur); }, n), ready = () => pg.clock.runFor(500);
  await pg.evaluate(() => {
    const all = fetch;
    Object.assign(globalThis, { came: [], ends: 0 });
    fetch = async (path, o) => {
      const r = await all(path, o);
      if (!path.includes("/activity") || path.includes("before=")) return r;
      const got = await r.json();
      if (ends) Object.assign(got.entries.find((e) => e.kind === "run" && e.agent && e.result) || {}, { at: ends, summary: "it ended late" });
      return new Response(JSON.stringify({ ...got, entries: [...came, ...got.entries].sort((a, b) => b.at - a.at) }));
    };
  });
  await come(1); // at the top it shows at once
  await pg.locator("#x-feed li", { hasText: "comes while one reads 0" }).waitFor();
  await pg.evaluate("scrollTo(0, 700)");
  await ready();
  const at = pg.locator("#x-feed li").nth(await pg.evaluate(() => [...document.querySelectorAll("#x-feed li")].findIndex((x) => / #\d+ on /.test(x.innerText) && !/Running/.test(x.innerText)) + 3)), text = await at.innerText(), y = (await at.boundingBox()).y;
  await pg.evaluate(() => { ends = Date.now(); }); // a run that is in the list, above it, ends: it moves to the top once one looks there
  await come(3);
  await button.waitFor();
  assert.match(await button.innerText(), /^Show [345] new$/); // the demo's own come too
  assert.equal(await at.innerText(), text);
  assert.ok(Math.abs((await at.boundingBox()).y - y) < 1, "it moved");
  assert.ok((await button.boundingBox()).y >= 0, "it is out of sight");
  await button.click();
  await ready();
  assert.match(await first(), /comes while one reads 3/);
  assert.deepEqual([await pg.evaluate("scrollY"), await button.count(), await pg.evaluate("document.activeElement.closest('#x-feed li') === document.querySelector('#x-feed li')")], [0, 0, true]);
  await pg.evaluate("scrollTo(0, 700)");
  await come(2);
  await button.waitFor();
  await pg.evaluate("scrollTo(0, 0)"); // who goes back up by hand needs no button
  await pg.waitForFunction(() => !document.querySelector("#x-new button"));
  assert.match(await first(), /comes while one reads 5/);
  await pg.evaluate("scrollTo(0, 700)");
  await come(1);
  await button.waitFor();
  await pg.locator("#x-tabs a", { hasText: "Connections" }).evaluate((x) => x.click()); // another list has nothing that waits
  await pg.waitForFunction(() => /comes while one reads 6/.test(document.querySelector("#x-feed li")?.innerText));
  assert.equal(await button.count(), 0);
  await pg.done();
});
test("what somebody reads in Activity stays when others come between, when the list loses its end, and when they come back", async () => {
  const pg = await open("#/activity"), rows = () => pg.locator("#x-feed li").allInnerTexts(), button = pg.locator("#x-new button");
  await pg.evaluate(() => { // the server gives the last 200, whatever comes
    const all = fetch;
    globalThis.came = [];
    fetch = async (path, o) => {
      const r = await all(path, o);
      if (!path.includes("/activity") || path.includes("before=")) return r;
      const got = await r.json(), entries = [...came, ...got.entries].sort((a, b) => b.at - a.at).slice(0, 200);
      return new Response(JSON.stringify({ ...got, entries, more: came.length ? String(entries.at(-1).at) : got.more }));
    };
  });
  const come = (n, back) => pg.evaluate(async ([n, back]) => { const at = LONG.activity.when(cur.lists.activity.top.list[3]); for (; n; n--) came.push({ at: back ? at - n : Date.now() + came.length, kind: "connection", agent: D.agents[0].name, text: "comes " + came.length }); await look(cur); }, [n, back]);
  await pg.evaluate("scrollTo(0, 9000)");
  const was = await rows(), end = await pg.innerText("#x-rest"), y = await pg.evaluate("scrollY");
  assert.equal(was.length, 200);
  await come(5, true); // an agent that was cut off tells late
  assert.match(await button.innerText(), /^Show ([5-9]|1\d) new$/);
  assert.deepEqual([await rows(), await pg.evaluate("scrollY")], [was, y]);
  await come(300);
  assert.match(await button.innerText(), /^Show 200 new$/);
  assert.deepEqual([await pg.innerText("#x-rest"), await pg.evaluate("scrollY")], [end, y]);
  assert.deepEqual(await rows(), was);
  const from = pg.locator("#x-feed li a[href*='/runs/']").last();
  await from.scrollIntoViewIfNeeded();
  const left = await pg.evaluate("scrollY");
  await click(pg, from);
  await pg.goBack();
  await shown(pg);
  assert.equal(await pg.evaluate("scrollY"), left);
  assert.deepEqual(await rows(), was);
  assert.match(await button.innerText(), /^Show \d+ new$/);
  await pg.evaluate("came.length = 0; look(cur)");
  await pg.locator("#x-rest button").click(); // what Older adds is below
  await pg.waitForFunction(() => document.querySelectorAll("#x-feed li").length > 300);
  assert.deepEqual((await rows()).slice(0, 200), was);
  await come(1);
  await button.click(); // it still does what it says after Back
  await pg.waitForFunction(() => scrollY === 0 && /comes/.test(document.querySelector("#x-feed li").innerText));
  assert.equal(await button.count(), 0);
  await pg.done();
});
test("a run in sight in Activity ends there, in its place", async () => {
  const pg = await open("#/activity"), rows = () => pg.locator("#x-feed li").evaluateAll((L) => L.slice(0, 12).map((x) => (x.querySelector("a[href*='/runs/']") || x).getAttribute("href")));
  await pg.evaluate(() => {
    const all = fetch;
    globalThis.blocks = false;
    fetch = async (path, o) => {
      const r = await all(path, o);
      if (!blocks || !path.includes("/activity") || path.includes("before=")) return r;
      const got = await r.json(), e = got.entries.find((e) => e.kind === "run" && e.run === "patch-12" && e.agent.startsWith("app01"));
      Object.assign(e, { at: Date.now(), result: "blocked", text: "blocked after 9s: step check: exit code 2" });
      return new Response(JSON.stringify({ ...got, entries: got.entries.sort((a, b) => b.at - a.at) }));
    };
  });
  const run = pg.locator("#x-feed li", { hasText: "patch #12 on app01" });
  assert.match(await run.innerText(), /Running/);
  await pg.evaluate("scrollTo(0, 130)");
  await pg.clock.runFor(500);
  const was = await rows();
  await pg.evaluate(() => { blocks = true; return look(cur); });
  await pg.waitForFunction(() => /Blocked patch #12 on app01[^]*exit code 2/.test(document.querySelector("#x-feed").innerText));
  assert.deepEqual(await rows(), was);
  await pg.done();
});
test("a refusal of many words pushes the agents after it down", async () => {
  const pg = await open("#/schedules/apps/runs/12");
  const [box, text] = await pg.evaluate(() => {
    const x = lanesH([{ agent: D.agents[0].name, note: "it answered: ".repeat(60) }, { agent: D.agents[1].name, note: "short" }]);
    document.querySelector("main").append(x);
    return [x.children[0].getBoundingClientRect(), x.querySelector(".tx").getBoundingClientRect()].map((r) => [r.top, r.bottom]);
  });
  assert.ok(text[1] - text[0] > 60 && text[0] >= box[0] && text[1] <= box[1], `the text is at ${text}, and its row at ${box}`);
  await pg.done();
});
test("what one can look for is reached by the keyboard too, and the search gives up on output", async () => {
  const pg = await open("#/agents");
  await pg.keyboard.press("/");
  await pg.locator("#pal-r a[href]").last().focus();
  await pg.keyboard.press("Tab");
  const text = await pg.evaluate("document.activeElement.querySelector('code').innerText");
  await pg.evaluate(() => {
    const all = fetch;
    AbortSignal.timeout = (ms) => { const c = new AbortController(); setTimeout(() => c.abort(new DOMException("late", "TimeoutError")), ms); return c.signal; }; // by the page's clock
    fetch = (path, o) => (path.includes("/find?") ? new Promise((_, no) => { o.signal.addEventListener("abort", () => no(o.signal.reason)); }) : all(path, o));
  });
  await pg.keyboard.press("Enter");
  assert.deepEqual([await pg.inputValue("#pal-q"), await pg.evaluate("document.activeElement.id")], [text, "pal-q"]);
  await pg.clock.runFor(1000);
  assert.match(await pg.innerText("#pal-n"), /Looking in the output…/);
  await pg.clock.runFor(20_000);
  await pg.waitForFunction(() => /The output was not searched: No answer from the Upkeep server/.test(document.querySelector("#pal-n").innerText));
  await pg.done();
});
test("the schedules are in the order in which somebody looks for them", async () => {
  const pg = await open("#/schedules"), names = () => pg.locator("#x-b td:first-child").allInnerTexts();
  const was = await names(), at = (k) => pg.locator(`#x-b tr:has(b:text-is("${k}"))`);
  assert.deepEqual([was.slice(0, 3).sort(), was.at(-1)], [["apps", "db", "worker"], "storage"]); // those that run, and the one that is paused
  assert.deepEqual((await at("apps").locator("[data-l]").allInnerTexts()).slice(2).map((x) => x.replace(/\s+/g, " ").replace(/ for \d+s$/, "")), ["Wed 02:00–05:00", "Failed backup01, 7 days ago", "Running"]);
  assert.deepEqual([await at("worker").locator(".dy").innerText(), await at("find-updates").locator(".dy").innerText()], ["Wed, Sat", "every day"]);
  await pg.evaluate(() => {
    const st = (name) => D.status.find((s) => s.name === name), f = { at: Date.now(), run: 1, failed: [{ agent: D.agents[0].name, run: "patch-1", why: "it failed" }] };
    Object.assign(st("tools"), { blocked: f }); // before those that run
    Object.assign(st("k3s"), { next: undefined }); // it never starts by itself, but is not paused
    redraw();
  });
  const now = await names();
  assert.deepEqual([now[0], now.slice(1, 4).sort(), now.slice(-2)], ["tools", ["apps", "db", "worker"], ["k3s", "storage"]]);
  const next = await pg.evaluate("D.doc.map((sc) => stateOf(sc.name)).filter((s) => !s.blocked && !s.going && !s.paused && s.next).sort((a, b) => a.next - b.next).map((s) => s.name)");
  assert.deepEqual(now.slice(4, -2), next);
  await pg.done();
});
test("what blocked an agent is on its page, with the check's last words and the way to them", async () => {
  const pg = await open(back), note = pg.locator("#x-ban .note.bad");
  assert.match(await note.locator("pre").innerText(), /^Failed to create\/acquire the lock \S+lock\.exclusive \(timeout\)\.$/);
  assert.equal(await click(pg, note.locator("text=See the output")), back + "/runs/patch-10?step=post-check");
  await step("post-check")(pg);
  await go(pg, back + "/jobs/patch");
  assert.equal(await note.locator("pre").count(), 1);
  // Not of a command of another step, which passed, and not for good while the run's end is not there.
  assert.deepEqual(await pg.evaluate(async (a) => {
    const all = fetch, of = async (...step) => { SAID.clear(); return [(await saidIn(a, "patch-10", ...step)).length, SAID.size]; }, got = [await of("post-check"), await of("reboot"), await of()];
    fetch = async (path, o) => { const r = await all(path, o); return new Response((await r.text()).split("\n").filter((l) => !l.includes('"result":')).join("\n")); };
    got.push(await of("post-check"));
    fetch = all;
    await of("reboot"); // and what it keeps is of that step
    got.push([(await saidIn(a, "patch-10", "post-check")).length, SAID.size]);
    return got;
  }, "backup01" + M), [[1, 1], [0, 1], [0, 0], [1, 0], [1, 2]]);
  await go(pg, "#/schedules/apps/runs/11");
  assert.match(await pg.innerText(".ln .why pre"), /^Failed to create\/acquire the lock/);
  assert.deepEqual([(await pg.innerText("#x-ls")).match(/reboot not (needed|done)/g).sort(), await pg.innerText("#x-lg")], [["reboot not done", ...Array(4).fill("reboot not needed")], ""]); // none is drawn, so the legend has none
  assert.match(await pg.innerText("#x-log"), /reboot was not needed/);
  // However much the check printed, and whatever a hostile agent says: nothing is cut off or pushed out of sight.
  for (const lines of [["x".repeat(3000)], ["a word ".repeat(2000)], ["\n".repeat(20_000), "the end"]]) {
    await pg.evaluate((lines) => {
      globalThis.all ||= fetch;
      SAID.clear();
      fetch = async (path, o) => {
        const r = await all(path, o);
        if (!path.includes("last=40")) return r;
        const L = (await r.text()).split("\n").filter(Boolean).map((l) => JSON.parse(l)), n = L.findLast((m) => m.command)?.command;
        return new Response(L.flatMap((m) => (m.command === n ? lines.map((text) => ({ ...m, text })) : [m])).map((m) => JSON.stringify(m)).join("\n"));
      };
      return look(cur);
    }, lines);
    for (const hash of ["#/schedules/apps/runs/11", back]) {
      await go(pg, hash);
      const [right, high, wide, off] = await pg.locator(".why pre, .note pre").evaluate((x) => [x.closest(".why, .note").getBoundingClientRect().right, x.offsetHeight, innerWidth, x.scrollWidth - x.clientWidth]);
      assert.ok(right <= wide && high <= 180 && !off, `${hash}: ends at ${right} of ${wide}, is ${high} high, and ${off} px of its lines are out of sight`);
    }
  }
  await pg.evaluate("fetch = all; SAID.clear()");
  await go(pg, "#/schedules/apps");
  assert.match(await pg.innerText("#x-d"), /Running\s+for \d+s\s+next Wed 30 Dec 02:00$/);
  await go(pg, back + "?tab=connection");
  assert.match(await pg.innerText("main dl"), /Connected\s+for \d+h/);
  await go(pg, "#/agents/chat01" + M);
  assert.equal(await click(pg, "#x-st >> text=schedule apps #12"), "#/schedules/apps/runs/12");
  await go(pg, app + "/jobs/patch");
  assert.deepEqual([await pg.isVisible("#x-how"), await pg.innerText("#x-how")], [true, "Each bar shows how that run's time was divided. The total is on its right."]);
  await pg.fill("#x-q", "nobody");
  assert.equal(await pg.isVisible("#x-how"), false);
  await go(pg, "#/groups/ldap");
  assert.ok(await pg.isVisible("#x-pc"), "what its members check is folded up");
  assert.match(await pg.innerText("#x-rd"), /reboot\s+not needed/);
  assert.deepEqual(await pg.locator("#x-rd .tk0 [title^='reboot: ']").evaluateAll((L) => L.map((x) => x.title).filter((x) => / [01]s$/.test(x))), []);
  assert.doesNotMatch(await pg.innerText("#x-lg"), /A bar is as long/);
  await go(pg, "#/groups/worker"); // here one run took ten times as long as the others
  assert.match(await pg.innerText("#x-lg"), /^A bar is as long as its run took\. Those of less than \S.* are drawn longer, so that they can be read\.\s+while it holds the lease\s*reboot$/);
  await pg.done();
});
test("what is wrong with the list of machines, who was refused, and keys that differ in a group, are said where somebody looks for them", async () => {
  const pg = await open("#/server"), rows = async () => (await pg.innerText("#x-sv")).replace(/\s+/g, " ");
  const foot = () => pg.innerText("#up");
  assert.match(await rows(), /Refused chat03\.infra\.example\.com just now, from \S+: it is not in the list of machines$/); // a new machine
  assert.doesNotMatch(await rows(), /List of machines (Cannot|\d)/);
  assert.equal(await foot(), "Server up");
  await pg.evaluate(() => {
    const was = api, at = Date.now() - 36e5, evil = '<img src="x">';
    api = async (path, ...more) => {
      const x = await was(path, ...more);
      if (path === "/server") return { ...x, list_problem: "/etc/upkeep/machines has no line that counts", list_lines: ["line 3: a line has 3 parts", "line 7: " + evil],
        also_quarantined: [{ name: "gone01.x", at, by: "ann", reason: "it is sold " + evil }, { name: "gone02.x", at, by: "ann", reason: "lost" }],
        refused: [{ name: "app09.x", from: "192.0.2.44", why: "it is not in the list of machines", at, times: 3 }, { name: evil, from: "2001:db8::7", why: "another", at, times: 1 }, { from: "192.0.2.45", why: "it does not take this server's key", at, times: 1 }] };
      return path === "/groups" ? { ...x, groups: x.groups.map((g) => (g.name === "ldap" ? { ...g, keys_differ: [g.members[1]], differ: g.members.map((agent) => ({ agent, group: g.name, members: g.members, peer_check: ["x"] })) } : g)) } : x;
    };
    return look(cur);
  });
  assert.match(await rows(), /List of machines Cannot be used \/etc\/upkeep\/machines has no line that counts\. The server goes on with the one that it had\. List of machines 2 lines to look at line 3: a line has 3 parts line 7: <img src="x"> Quarantined too gone01\.x not in the list of machines, quarantined by ann since \S+ \S+: it is sold <img src="x"> gone02\.x not in the list of machines, quarantined by ann since \S+ \S+: lost Refused app09\.x 1h ago, from 192\.0\.2\.44: it is not in the list of machines <img src="x"> 1h ago, from 2001:db8::7: another Somebody at 192\.0\.2\.45, who refused the server, 1h ago: it does not take this server's key$/);
  assert.equal(await pg.locator("#x-sv img").count(), 0);
  // At the foot of every page is the worst of it.
  const lists = async (about) => {
    await pg.evaluate((about) => { const was = api; api = async (path, ...more) => { const x = await was(path, ...more); return path === "/agents" ? { ...x, ...about } : x; }; return look(cur); }, about);
    return foot();
  };
  assert.equal(await lists({ list_lines: ["line 3: a line has 3 parts"] }), "List of machines: 1 line to look at");
  assert.equal(await lists({ list_problem: "/etc/upkeep/machines has no line that counts" }), "List of machines cannot be used");
  assert.equal(await pg.getAttribute("#up", "href"), "#/server");
  await pg.evaluate(() => { const was = api; api = async (path, ...more) => { const x = await was(path, ...more); return path === "/server" ? { ...x, agents: 0 } : x; }; return look(cur); });
  assert.match(await rows(), /has no line that counts\. No agent can connect\. List/);
  await go(pg, "#/groups/ldap");
  const note = pg.locator("#x-ban .note.bad");
  assert.equal(await note.count(), 1); // and not that their configs differ
  assert.match(await note.innerText(), /^Its members have different keys for ldap02\.infra\.example\.com\. None of them can take the lease until they are the same\. Each has them from \/etc\/upkeep\/machines, as it was when its agent started\. Guide: When a key has to change$/);
  await pg.done();
});
test("the server's page leads to the agents of each version, and a column says what its menu does", async () => {
  const pg = await open("#/server");
  await pg.evaluate(() => { D.agents[3].version = "10.1.0"; D.agents[4].version = "0.0.9"; redraw(); });
  assert.match(await pg.innerText("#x-sv"), /Agents' versions\s+0\.1\.0 on 24, 0\.0\.9 on 1, 10\.1\.0 on 1/);
  await pg.evaluate(() => { D.agents[4].version = "c7d4ac3"; redraw(); }); // a build's version is its commit
  const link = pg.locator("#x-sv a", { hasText: "c7d4ac3" });
  assert.equal(await link.getAttribute("href"), "#/agents?q=version%20c7d4ac3");
  await pg.locator("#x-sv a", { hasText: /^0\.1\.0$/ }).click();
  await pg.waitForFunction(() => cur.page === "agents" && cur.ready);
  await pg.evaluate(() => { D.agents[3].version = "10.1.0"; D.agents[4].version = "0.0.9"; redraw(); });
  assert.equal(await pg.locator("#x-b tr").count(), 24);
  const tips = await pg.locator("thead button").evaluateAll((L) => L.map((b) => b.title));
  assert.deepEqual(tips.slice(0, 3), ["Sort", "Sort and filter", "Sort and filter"]);
  assert.match(tips[3], /^Sort by the last run that may have changed the machine, and filter\./);
  assert.match(tips[4], /^Sort and filter\. This is the next job that can take the machine down/);
  await pg.done();
});
test("the ways back and the steps are easy to hit and to read", async () => {
  const pg = await open("#/groups/ldap"), css = (sel, ...of) => pg.locator(sel).first().evaluate((x, of) => of.map((k) => getComputedStyle(x)[k]), of);
  const [arrow] = await pg.locator(".stp i").evaluateAll((L) => L.slice(0, 1).map((i) => { const [a, b, c] = [i.previousElementSibling || i.parentElement.children[0], i, i.nextElementSibling].map((x) => x.getBoundingClientRect()); return [b.left - a.right, c.left - b.right]; }));
  assert.ok(arrow.every((px) => px >= 7 && px <= 9), "beside the arrow are " + arrow);
  assert.ok((await pg.locator(".stp a").evaluateAll((L) => Math.min(...L.map((a) => a.getBoundingClientRect().height)))) >= 24);
  assert.deepEqual(await css(".bc a", "fontSize", "color"), ["14.5px", (await css("h1", "color"))[0]]);
  await go(pg, media + "/jobs/patch?view=facts&run=11");
  // The facts of a step stand under its name, which leads to its output.
  assert.deepEqual(await pg.locator(".bystep tbody").evaluateAll((L) => L.map((b) => [b.rows[0].innerText.trim(), b.rows.length > 1])), [["pre-check", true], ["patch", true], ["post-check", true]]);
  assert.equal(await click(pg, pg.locator(".bystep th a", { hasText: "patch" })), media + "/runs/patch-11?step=patch");
  await pg.done();
});
test("the row that somebody chose in the search stays the chosen one, and no other", async () => {
  const pg = await open("#/agents"), on = async () => (await pg.innerText("#pal-r a.on")).split("\n")[0];
  const more = (of, name) => pg.evaluate(([of, name]) => { const a = agentOf(of); CONFIGS.set(name, CONFIGS.get(of)); D.agents.unshift({ ...a, name }); palDraw(); }, [of + M, name + M]);
  await pg.keyboard.press("/");
  await pg.fill("#pal-q", "ceph01");
  assert.match(await on(), /^ceph01/);
  await more("ceph01", "a-ceph01"); // nobody has chosen one yet
  await more("ceph01", "ceph011");
  assert.match(await on(), /^ceph011/);
  await pg.keyboard.press("ArrowDown");
  await pg.keyboard.press("ArrowUp"); // the first one, by hand
  await more("ceph01", "ceph012");
  assert.match(await on(), /^ceph011/);
  await pg.fill("#pal-q", "patch backup01");
  assert.match(await pg.innerText("#pal-r a[href$='/backup01.infra.example.com/jobs/patch']"), /not while blocked$/); // as in the list of agents
  await pg.fill("#pal-q", "patch wrk05"); // the way to the job, and to run it, have one address
  await pg.clock.runFor(2000);
  while (!(await on()).startsWith("Run patch")) await pg.keyboard.press("ArrowDown");
  await more("wrk05", "wrk051");
  assert.match(await on(), /^Run patch on wrk05\./);
  await pg.done();
});
test("the search says how much of what it found it shows, and what it did not search", async () => {
  const pg = await open("#/agents"), found = () => pg.innerText("#pal-r"), notes = () => pg.innerText("#pal-n"), type = async (q) => { await pg.fill("#pal-q", q); await pg.clock.runFor(2000); };
  await pg.evaluate(() => { // the server gives them 20 at a time, and busy makes it give none
    const all = fetch;
    globalThis.busy = "";
    fetch = async (path, o) => {
      if (busy && path.includes(busy)) return new Response(JSON.stringify({ error: "it is busy" }), { status: 503 });
      const u = new URL(path, "http://x"), n = u.searchParams.get("number"), from = +u.searchParams.get("before");
      if (!n) return all(path, o);
      const { runs } = await (await all("/api/v1/runs?number=" + n, o)).json();
      return new Response(JSON.stringify({ runs: runs.slice(from, from + 20), more: runs.length > from + 20 ? String(from + 20) : undefined }));
    };
  });
  await pg.keyboard.press("/");
  assert.equal(await notes(), "Words that a script printed are found too, in the output of the runs");
  await pg.locator("#pal-r a", { hasText: "reboot.required=1" }).waitFor(); // the one worth looking for, once the facts are there
  await type("find-updates");
  assert.match(await found(), /Runs, newest first \(6 of \d+, add a number such as #55\)/i);
  assert.match(await notes(), /^Runs searched back to \w+ .*\. A number such as #55 finds older ones$/m);
  await type("find-updates #15");
  assert.match(await found(), /Runs, newest first \(6 of 26, add an agent or a job\)/i);
  assert.doesNotMatch(await notes(), /Runs/);
  await pg.evaluate("busy = 'number='");
  await pg.fill("#pal-q", "backup01 find-updates #16");
  assert.match(await found(), /^Looking…$/);
  assert.match(await notes(), /^Looking for #16…$/m);
  await pg.clock.runFor(2000);
  assert.match(await found(), /^Nothing matches in what was searched\.$/);
  assert.match(await notes(), /^Runs with #16 were not searched: it is busy$/m);
  await pg.evaluate("busy = ''");
  await type("backup01 find-updates #16 ");
  assert.match(await found(), /find-updates #16/);
  await type("nobody #16");
  assert.match(await found(), /^Nothing matches\./);
  await pg.keyboard.press("Escape");
  await pg.evaluate("busy = '/runs'");
  await pg.keyboard.press("/");
  await type("find-updates");
  assert.match(await notes(), /^Runs were not searched: it is busy$/m);
  await pg.done();
});

// ---------- from run to run ----------

const arrow = (pg, name) => pg.locator(`[data-keep="${name}"]`), isOff = async (pg, name) => (await arrow(pg, name).getAttribute("aria-disabled")) === "true";
test("the arrows of a run lead to the ones beside it, with the step that was chosen and the focus where it was", async () => {
  const pg = await open(app + "/runs/patch-12"), ends = async () => [await isOff(pg, "older"), await isOff(pg, "newer")];
  assert.match(await pg.innerText("h1"), /^patch #12 on app01\.infra\.example\.com$/);
  assert.deepEqual(await ends(), [false, true]); // it goes on
  assert.equal(await click(pg, arrow(pg, "older")), app + "/runs/patch-11"); // nobody chose the step that it shows
  assert.deepEqual(await ends(), [false, false]);
  await pg.click('#x-steps [data-v="reboot"]');
  for (let n = 10; n > 0; n--) {
    const from = await pg.evaluate("location.hash");
    if (n === 10) await arrow(pg, "older").focus();
    await pg.keyboard.press("Enter");
    await shown(pg, from);
    assert.equal(await pg.evaluate("location.hash"), `${app}/runs/patch-${n}?step=reboot`);
    await step("reboot")(pg);
    assert.equal(await pg.evaluate("document.activeElement.dataset.keep"), "older");
  }
  assert.match(await pg.innerText("h1"), /^patch #1 on app01/);
  assert.deepEqual(await ends(), [true, false]);
  await pg.keyboard.press("Enter");
  assert.equal(await pg.evaluate("location.hash"), app + "/runs/patch-1?step=reboot"); // there is none before it
  assert.equal(await click(pg, arrow(pg, "newer")), app + "/runs/patch-2?step=reboot");
  await pg.done();
});
test("an arrow does not move away, and hides no failure", async () => {
  const pg = await open(back + "/runs/patch-9"), top = async () => (await arrow(pg, "newer").boundingBox()).y, was = await top();
  assert.equal(await click(pg, arrow(pg, "newer")), back + "/runs/patch-10");
  await step("post-check")(pg); // the one that failed
  assert.equal(await top(), was); // though what failed is said above the output
  await pg.click('#x-steps [data-v=""]');
  assert.equal(await click(pg, arrow(pg, "older")), back + "/runs/patch-9?step=");
  await step("")(pg);
  await pg.evaluate("location.hash += 'patch'"); // the same run, at another step
  await step("patch")(pg);
  await pg.fill("#o-q", "the");
  await pg.click('#x-steps [data-v="post-check"]'); // that ends the search
  assert.equal(await click(pg, arrow(pg, "newer")), back + "/runs/patch-10?step=post-check");
  await pg.done();
});
test("Back from an arrow is at the step that was chosen last", async () => {
  const pg = await open(back + "/runs/patch-9?step=reboot");
  await step("reboot")(pg);
  await pg.click('#x-steps [data-v="patch"]');
  assert.equal(await pg.evaluate("location.hash"), back + "/runs/patch-9?step=patch");
  await click(pg, arrow(pg, "newer"));
  const from = await pg.evaluate("location.hash");
  await pg.goBack();
  await shown(pg, from);
  assert.equal(await pg.evaluate("location.hash"), back + "/runs/patch-9?step=patch");
  await step("patch")(pg);
  await pg.done();
});
test("the focus stays on the link that has it while runs go on", async () => {
  const pg = await open("#/agents"), at = () => pg.evaluate(() => { const a = document.activeElement; return [a.closest("[data-h]")?.dataset.h, a.closest("td")?.dataset.l, a.textContent.replace(/ for .*/, "")]; });
  for (let i = 0; i < 90 && !(await pg.locator(cell("chat01", "Status"), { hasText: "Running" }).count()); i++) await pg.clock.runFor(2000);
  for (const [hash, what] of [["#/agents", cell("chat01", "Next")], ["#/agents/chat01" + M, "tr:has(.jn:text-is('patch')) >> text=All runs"], ["#/groups/worker", ".gs a:has-text('Running')"]]) {
    await go(pg, hash);
    await pg.locator(what).first().focus();
    const was = await at();
    await pg.evaluate("focused = document.activeElement");
    for (let i = 0; i < 30 && (await pg.evaluate("focused.isConnected")); i++) await pg.clock.runFor(1000);
    assert.ok(!(await pg.evaluate("focused.isConnected")), hash);
    assert.deepEqual(await at(), was, hash);
  }
  await pg.done();
});
test("the arrows of the facts stay with the facts", async () => {
  const pg = await open(media + "/runs/patch-10?view=facts");
  assert.equal(await click(pg, arrow(pg, "newer")), media + "/runs/patch-11?view=facts");
  assert.ok(await isOff(pg, "newer"));
  await go(pg, media + "/jobs/patch?view=facts&run=10");
  await arrow(pg, "newer").press("Enter");
  await shown(pg, media + "/jobs/patch?view=facts&run=10");
  assert.equal(await pg.evaluate("location.hash + document.activeElement.dataset.keep"), media + "/jobs/patch?view=facts&run=11newer");
  await pg.done();
});
test("a run's Config has the one that it began with, and what changed before it and since", async () => {
  const pg = await open(back + "/runs/patch-10?step=post-check"), tab = (name) => pg.click(`.tabs >> text=${name}`), cfg = () => pg.innerText("#x-cf"), diffs = () => pg.locator("#x-cf .df").allInnerTexts();
  await pg.waitForFunction(() => document.querySelector(".tabs").innerText.includes("Config changed"));
  await tab("Config");
  await pg.waitForSelector("#x-cf h2");
  assert.equal(await pg.evaluate("location.hash"), back + "/runs/patch-10?view=config");
  assert.deepEqual(await pg.locator("#x-cf h2").allInnerTexts(), ["What changed since patch #9, the last run that passed before this one", "What has changed since this run began", "The config that this run began with"]);
  const [before, since] = await diffs();
  assert.match(before, /^line \d+, in jobs › patch › steps › post-check\n[\s\S]*\n- +retry: \{every: 30s, for: 2h\}\n\+ +retry: \{every: 30s, for: 1h\}\n/);
  assert.match(since, /\n- +timeout: 1m\n\+ +timeout: 2m\n/);
  assert.match(await pg.innerText("#x-cf pre:last-child"), /^version: 1\nagent_name: backup01[\s\S]*for: 1h/);
  for (const [name, id] of [["Config", "x-cf"], ["Facts", "x-ft"], ["Output", "x-rv"]]) {
    await tab(name);
    await pg.waitForFunction((id) => ["x-rv", "x-ft", "x-cf"].filter((x) => !document.getElementById(x).hidden).join() === id, id);
  }
  await tab("Config");
  await pg.waitForFunction(() => !document.getElementById("x-cf").hidden);
  assert.match(await cfg(), /for: 1h/);
  assert.equal(await click(pg, arrow(pg, "older")), back + "/runs/patch-9?view=config"); // the arrows stay with it
  await pg.waitForFunction(() => document.getElementById("x-cf").innerText.includes("for: 2h"));
  assert.deepEqual(await pg.locator("#x-cf h2").allInnerTexts(), ["What has changed since this run began", "The config that this run began with"]); // it passed
  await pg.done();
});
test("a run's Config says why the file is not known, and what of it is", async () => {
  const pg = await open("#/agents"), cfg = () => pg.innerText("#x-cf");
  await go(pg, back + "/jobs/patch");
  const old = await pg.evaluate("[...document.querySelectorAll('main a[href*=\"/runs/patch-\"]')].map((a) => a.getAttribute('href')).at(-1)");
  await go(pg, old + "?view=config");
  await pg.waitForSelector("#x-cf .none");
  assert.match(await cfg(), /^Not known: nobody noted which config it was/);
  // The server has the hashes, and not each text.
  await pg.evaluate(() => { const all = fetch, why = "the file is longer than 64 KiB, so the agent did not send it"; fetch = async (path, o) => { const r = await all(path, o); if (!path.endsWith("/config") || !path.includes("/runs/")) return r; const c = await r.json(); delete c.file; delete c.passed; return Response.json({ ...c, why, now: { ...c.now, sha256: globalThis.same ? c.sha256 : c.now.sha256 } }); }; });
  await go(pg, back + "/runs/patch-10?view=config");
  await pg.waitForSelector("#x-cf h2");
  assert.equal((await cfg()).replace(/\s+/g, " ").replace(/[0-9a-f]{64}/, "SUM").trim(), "The server has no run of patch before this one that passed. What has changed since this run began It is another file. What changed cannot be shown: the file is longer than 64 KiB, so the agent did not send it. The config that this run began with It cannot be shown: the file is longer than 64 KiB, so the agent did not send it. Its SHA-256 is SUM.");
  await pg.evaluate("same = true");
  await go(pg, back + "/runs/patch-9?view=config");
  await go(pg, back + "/runs/patch-10?view=config");
  await pg.waitForFunction(() => document.getElementById("x-cf").innerText.includes("Nothing: the agent still goes by the same config."));
  await pg.done();
});
test("agents are found by a fact, with its run and its age, once the facts are there", async () => {
  const pg = await open("#/agents"), rows = () => pg.locator("#x-b tr").evaluateAll((L) => L.map((r) => r.querySelector("td").innerText.replace(/\s+/g, " "))), none = () => pg.innerText(".none");
  await pg.evaluate(() => { globalThis.all = fetch; globalThis.answer = []; FACTS.at = 0; fetch = (path, o) => (path.endsWith("/facts") ? new Promise((yes) => answer.push(async (busy) => yes(busy ? new Response('{"error": "it is busy"}', { status: 503 }) : await all(path, o)))) : all(path, o)); });
  await pg.fill("#x-q", "!postgres.role");
  await pg.waitForFunction("answer.length");
  assert.equal(await none(), "Reading the facts…"); // and not every agent, as if none had it
  await pg.evaluate("answer.pop()(true)");
  await pg.waitForFunction("FACTS.why");
  assert.equal(await none(), "No agent matches. The facts cannot be read: it is busy.");
  const asked = async () => { for (let i = 0; i < 100 && !(await pg.evaluate("answer.length")); i++) await pg.clock.runFor(1000); return pg.evaluate("answer.length"); };
  assert.equal(await asked(), 1); // again, by itself
  await pg.evaluate("answer.pop()()");
  await pg.waitForFunction("FACTS.of && document.querySelector('.ff')");
  assert.equal((await rows()).length, 24);
  for (const x of await rows()) assert.match(x, /^\w+\.infra\.example\.com postgres\.role not reported$/);
  assert.equal(await asked(), 1); // and when they are a minute old
  await pg.evaluate("answer.pop()()");
  await pg.fill("#x-q", "updates.pending > 9");
  const found = await rows();
  assert.ok(found.length > 5 && found.length < 26, found.length);
  for (const x of found) assert.match(x, /^\S+( updates\.pending=\d\d \([a-z-]+ #\d+, [^()]+\))+$/);
  await pg.fill("#x-q", "updates.pending>x");
  assert.equal(await none(), "No agent matches. > compares numbers, and x is not one.");
  await pg.fill("#x-q", "updates.pending>99");
  assert.equal(await none(), "No agent matches. No updates.pending is more than 99.");
  await pg.fill("#x-q", "kernel.running=5.14*");
  assert.ok((await rows()).length > 5);

  // The search draws them once they are there, without another key.
  await pg.locator("#x-q").blur();
  await pg.keyboard.press("/");
  await pg.evaluate("[FACTS.of, FACTS.at] = [null, 0]");
  await pg.fill("#pal-q", "updates.pending>9");
  await pg.waitForFunction("answer.length");
  assert.doesNotMatch(await pg.innerText("#pal-r"), /by their facts/i);
  await pg.evaluate("answer.pop()()");
  await pg.locator("#pal-r h3", { hasText: /by their facts/i }).waitFor();
  await pg.keyboard.press("Escape"); // the search finds the same, and leads to the list when there are more than it shows
  await pg.locator("#x-q").blur();
  await pg.keyboard.press("/");
  await pg.fill("#pal-q", "updates.pending>9");
  assert.match(await pg.innerText("#pal-r"), new RegExp(`^Agents, by their facts \\(7 of ${found.length}\\)`, "i"));
  assert.equal(await click(pg, pg.locator("#pal-r a", { hasText: `All ${found.length} in the list of agents` })), "#/agents?q=updates.pending%3E9");
  assert.deepEqual(await rows(), found);
  await pg.locator("#x-q").blur();
  await pg.keyboard.press("/");
  for (const [typed, why] of [["updates.pending > 999", "Nothing matches. No updates.pending is more than 999."], ["pending > 9", "Nothing matches. No agent reports a fact pending. There is updates.pending."]]) {
    await pg.fill("#pal-q", typed);
    await pg.clock.runFor(2000);
    assert.equal(await pg.innerText("#pal-r .none"), why);
  }
  await go(pg, "#/agents?job=reboot&q=updates.pending>8"); // with a job chosen, only its own facts count
  const [one, ...more] = await rows();
  assert.match(one, /^home01\.infra\.example\.com updates\.pending=9 \(reboot #\d+, [^()]+\)$/);
  assert.deepEqual(more, []);
  await go(pg, "#/agents?job=reboot&q=updates.pending>9");
  assert.equal(await none(), "No agent with the job reboot matches. No updates.pending is more than 9.");
  await pg.done();
});
test("one fact of a job goes back run by run, with a column for each step that reported it", async () => {
  const ldap = "#/agents/ldap01" + M, pg = await open("#/agents"), all = await pg.evaluate(`api("/agents/ldap01${M}/jobs/find-updates/facts/updates.pending").then((x) => x.values)`);
  await parts(pg, "/facts/updates.pending", "values");
  await go(pg, ldap + "/jobs/find-updates?view=facts&key=updates.pending");
  const rows = () => pg.locator(".fct tbody tr").evaluateAll((L) => L.map((r) => [r.cells[0].innerText, r.cells[2].innerText]));
  assert.equal((await rows()).length, 20);
  const end = () => pg.innerText(".fct .rest");
  assert.match(await end(), /^Older\s*Back to \w+/);
  for (let n = 40; (await end()).startsWith("Older"); n += 20) {
    await pg.click("text=/^Older$/");
    await pg.waitForFunction((n) => document.querySelectorAll(".fct tbody tr").length === n, Math.min(n, all.length));
  }
  assert.equal(await end(), "That is the end of the list");
  const got = await rows();
  assert.deepEqual(got, all.map((r) => ["find-updates #" + r.run.replace("find-updates-", ""), r.values[0].value]));
  assert.equal(got.at(-1)[0], "find-updates #1");

  await go(pg, ldap + "/jobs/find-updates?view=facts&key=updates.security_for"); // it is not reported without any
  assert.match(await pg.innerText("#x-fs"), /^All facts\s+updates\.security_for/);
  await go(pg, media + "/jobs/patch?view=facts&key=updates.pending");
  assert.deepEqual((await pg.locator(".fct th").allInnerTexts()).slice(2), ["pre-check", "patch", "post-check"]);
  assert.match((await pg.locator(".fct tbody tr", { hasText: "patch #11" }).innerText()).replace(/\s+/g, " "), /^patch #11 .* 13 0 0$/);
  await pg.evaluate(() => [...demo.agents.values()].find((a) => a.name.startsWith("media01")).runs.find((r) => r.run === "patch-11").facts.unshift({ step: "pre-check", key: "summary", value: "13 to install" }));
  await go(pg, media + "/runs/patch-11"); // what came last is its summary
  assert.match(await pg.innerText("main"), /“13 packages installed”/);
  await go(pg, ldap + "/jobs/find-updates?view=facts&key=no.such");
  assert.equal(await pg.innerText(".fct"), "No run of find-updates has reported no.such.");
  await pg.done();
});
test("one fact of many steps with long names fits the window: its table scrolls by itself", async () => {
  const pg = await open("#/agents");
  await pg.evaluate(() => {
    const was = api, values = Array.from({ length: 14 }, (_, i) => ({ step: `a-step-with-a-name-as-long-as-${i + 10}`, value: "12" }));
    api = (path, ...more) => (path.endsWith("/facts/updates.pending") ? Promise.resolve({ values: [{ run: "patch-11", started: Date.now(), values }] }) : was(path, ...more));
  });
  for (const width of [1920, 1280, 1000, 390]) {
    await pg.setViewportSize({ width, height: 900 });
    await go(pg, media + "/jobs/patch?view=facts&key=updates.pending&w=" + width);
    assert.equal(await pg.locator(".fct th").count(), 14); // of the steps, twelve
    assert.match(await pg.innerText(".fct"), /2 more steps reported it, and have no column/);
    assert.ok(await pg.evaluate("document.querySelector('.fct').getBoundingClientRect().right <= innerWidth && document.querySelector('.fct .tw').getBoundingClientRect().right <= innerWidth"), `at ${width}`);
    if (width < 1000) { // each value has its step above it
      assert.ok(await pg.evaluate("document.querySelector('.fct .tw').scrollWidth <= innerWidth"));
      assert.equal(await pg.evaluate("getComputedStyle(document.querySelector('.fct td:last-child'), '::before').display"), "block");
      continue;
    }
    const cell = pg.locator(".fct td").last();
    await cell.evaluate((e) => (e.closest(".tw").scrollLeft = 1e5));
    const { right } = await cell.evaluate((e) => e.getBoundingClientRect());
    assert.ok(right <= width, `the last value ends at ${right} of ${width}`);
  }
  await pg.done();
});
test("the facts of an old run say that a later one reported newer facts, and the latest what it left out", async () => {
  const pg = await open("#/agents"), a = await pg.evaluate(async () => { // one whose latest run of find-updates reported no security updates, and an earlier one did
    const { from } = await api("/facts");
    return Object.keys(from).find((a) => from[a]["find-updates"]?.["updates.security_for"]?.old && !from[a]["find-updates"]["updates.pending"].old);
  }), at = `#/agents/${a}/jobs/find-updates?view=facts`;
  await go(pg, at);
  assert.doesNotMatch(await pg.innerText(".fct"), /reported newer facts/);
  assert.match(await pg.innerText(".fct"), /Not reported by this run\s+Fact\s+Last value\s+Reported by\s+updates\.security_for\s+[\w -]+\s+find-updates #\d+, .+ ago$/);
  const last = await pg.innerText("#x-fs b"), before = await pg.locator(".fct table >> nth=1").locator("a >> nth=1").innerText();
  await click(pg, pg.locator(".fct table >> nth=1").locator("a >> nth=1"));
  assert.match(await pg.innerText(".fct"), new RegExp(`^${last} reported newer facts, .+ ago\\.`));
  assert.doesNotMatch(await pg.innerText(".fct"), /Not reported by this run/);
  assert.match(await pg.innerText("#x-fs"), new RegExp(before));
  assert.equal(await click(pg, ".fct p a"), `${at}&run=${last.split("#")[1]}`);
  // Of one fact, that the job's last run did not report it. Another job's fact of that name is another one.
  await go(pg, at + "&key=updates.security_for");
  assert.match(await pg.innerText("#x-fs"), /updates\.security_for\s+not reported since #\d+$/);
  await pg.evaluate((a) => { const was = api; api = (path, ...more) => (path === `/agents/${a}/facts` ? was(path, ...more).then((x) => ({ facts: [{ ...x.facts[0], job: "patch", key: "updates.pending", run: "patch-1", old: true }, ...x.facts] })) : was(path, ...more)); }, a);
  await go(pg, at + "&key=updates.pending");
  assert.doesNotMatch(await pg.innerText("#x-fs"), /not reported/);
  await pg.done();
});
test("a run's own page says it too when a later run reported newer facts, also if it was open at its output", async () => {
  const pg = await open(app + "/runs/patch-10"), tab = pg.locator("#x-tb a", { hasText: "Facts" });
  await tab.click();
  await pg.locator(".fct, #x-ft, main", { hasText: /patch #1\d reported newer facts/ }).first().waitFor();
  await go(pg, "#/agents");
  await go(pg, app + "/runs/patch-10?view=facts");
  assert.match(await pg.innerText("main"), /patch #1\d reported newer facts, (just now|.+ ago)\./);
  await pg.done();
});
test("a run that begins while the one before it is open is its newer one", async () => {
  const pg = await open("#/agents/wrk02" + M + "/runs/patch-12");
  assert.ok(await isOff(pg, "newer"));
  assert.equal(await arrow(pg, "newer").getAttribute("title"), "This is the job's latest run");
  await arrow(pg, "newer").focus();
  await pg.clock.runFor(120_000);
  assert.deepEqual([await isOff(pg, "newer"), await pg.evaluate("document.activeElement.dataset.keep")], [false, "newer"]);
  assert.match(await click(pg, arrow(pg, "newer")), /wrk02.*\/runs\/patch-13\b/);
  await pg.done();
});

const nowSays = async (pg) => { await pg.locator("#m-first:not(:has(.wait))").waitFor(); return (await pg.innerText("#m-body")).split(/\n+/); };
test("Run now says on how many it can run, and who cannot", async () => {
  const pg = await open("#/schedules/find-updates"), said = async () => {
    await pg.locator("#x-acts button", { hasText: "Run now" }).click();
    const body = await nowSays(pg);
    await pg.keyboard.press("Escape");
    return body;
  };
  const first = await said();
  assert.deepEqual(first.slice(0, 3), ["As it is now, it runs find-updates on 23 of 26 agents, 4 at a time:", "23 agents", "Not on:"]); // a blocked one refuses only what needs the lease
  assert.match(first.slice(3, 6).join(), /^db01 busy with patch #\d+ now,wrk01 busy with patch #\d+ now,app01 busy with patch #\d+ now$/);
  await pg.locator("#x-acts button", { hasText: "Run now" }).click();
  await nowSays(pg);
  await pg.click("#m-first summary");
  assert.match(await pg.innerText("#m-first details"), /media01, .*backup01/);
  await pg.keyboard.press("Escape");
  await go(pg, media);
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  await pg.fill("#m-reason", "a disk is on its way");
  await pg.click("#m-ok");
  await pg.clock.runFor(600_000);
  await go(pg, "#/schedules/apps");
  assert.deepEqual(await said(), ["As it is now, it runs patch on 3 of 5 agents, 1 at a time:", "app01, chat01 and game01", "Not on:", "media01 paused by visitor", "backup01 blocked by patch #10", "Each agent decides at its turn, by what is so then."]);
  await go(pg, media);
  await pg.locator("#x-acts button", { hasText: "Resume" }).click();
  await pg.fill("#m-reason", "it is here");
  await pg.click("#m-ok");
  await go(pg, "#/schedules/apps");
  assert.deepEqual((await said()).slice(0, 4), ["As it is now, it runs patch on 4 of 5 agents, 1 at a time:", "app01, chat01, game01 and media01", "Not on:", "backup01 blocked by patch #10"]);
  // Without the answer one can go on all the same.
  await pg.evaluate(() => { api = (path) => (path.endsWith("/now") ? Promise.reject(new Error("the server has no such thing")) : Promise.reject(new Error("no"))); });
  await pg.locator("#x-acts button", { hasText: "Run now" }).click();
  assert.deepEqual([await nowSays(pg), await pg.isDisabled("#m-ok")], [["The server cannot say what it would do now: the server has no such thing."], false]);  await pg.done();
});

test("Schedules says what is coming up, by day, and what is in the way of what", async () => {
  const pg = await open("#/schedules"), up = pg.locator("#x-up"), rows = (day) => up.locator("tbody", { has: pg.locator("th", { hasText: day }) }).locator("tr[data-h]");
  assert.match(await pg.innerText("#x-ch"), /^Coming up the next 7 days$/);
  const all = await up.locator("tr[data-h]").allInnerTexts();
  assert.ok(all.length >= 12 && all.length <= 40, String(all.length));
  assert.deepEqual((await up.locator("th[scope]").allInnerTexts()).slice(0, 2), ["Today", "Tomorrow"]);
  const line = async (name) => (await up.locator("tr[data-h]", { has: pg.locator(`a:text-is("${name}")`) }).first().innerText()).replace(/\s+/g, " ");
  assert.match(await line("lb-ldap"), /^02:00 until 04:00 lb-ldap patch 4 agents \S+ \S+\s*$/);
  assert.match(await line("storage"), /^03:00 until 07:00 storage patch 4 agents .* Paused it starts nothing\s*$/);
  assert.equal(await click(pg, up.locator("a", { hasText: "lb-ldap" }).first()), "#/schedules/lb-ldap");

  // Two that start at once on the same agents, and one whose window is short. Not asked again while nothing has changed.
  await pg.evaluate((M) => api("/schedules").then((now) => send("PUT", "/schedules", { revision: now.revision, freezes: now.freezes, reason: "a try", schedules: [...now.schedules, { name: "again", job: "patch", targets: ["group:db"], at: "02:00" }, { name: "short", job: "patch", targets: ["ceph01" + M, "ceph02" + M, "ceph03" + M], window: "03:00-03:05" }, ...["late", "later", "last"].map((name) => ({ name, job: "find-updates", targets: ["ci01" + M], window: "23:30-00:30" }))] })), M);
  await go(pg, "#/schedules");
  await pg.locator("#x-up a", { hasText: "short" }).first().waitFor();
  assert.match(await line("short"), /May be too long it has taken up to \S+.*, so the last agents may not get their turn in the window/);
  assert.match(await line("late"), /^23:30 until (?:tomorrow|\S+ \d+ \S+) 00:30 late /);
  assert.equal(await up.locator("tr[data-h]").count(), 40);
  assert.match(await up.locator(".rest").innerText(), /^Show all \d\d starts\s+\d more with a warning$/);
  await up.locator("button").click();
  assert.deepEqual([await up.locator("tr[data-h]").count() > 40, await up.locator("button").count()], [true, 0]);
  assert.match(await up.innerText(), /Overlap (db|again) starts at the same time, also on db01 and db02, which refuse it while that runs there/);
  const asked = await pg.evaluate(async () => { let n = 0; const was = api; api = (path, ...more) => { n += path === "/schedules/coming"; return was(path, ...more); }; for (let i = 0; i < 3; i++) await look(cur); api = was; return n; });
  assert.equal(asked, 0);
  // But when a schedule was paused: then it starts nothing.
  await pg.evaluate(() => send("POST", "/schedules/late/pause", { reason: "a try" }));
  await pg.evaluate(() => look(cur));
  await pg.locator("#x-up tr.off", { hasText: "late" }).first().waitFor();
  // An error there leaves the rest of the page as it is.
  await go(pg, "#/agents");
  await pg.evaluate(() => { const was = api; api = (path, ...more) => (path === "/schedules/coming" ? Promise.reject(new Error("it is busy")) : was(path, ...more)); });
  await go(pg, "#/schedules");
  assert.deepEqual([await up.innerText(), await pg.locator("#x-b tr").count() > 8], ["The server cannot say it now: it is busy.", true]);
  await pg.evaluate(() => { globalThis.asks = []; const was = api; api = (path, ...more) => { if (path === "/schedules/coming") asks.push(Date.now()); return was(path, ...more); }; return look(cur); });
  // It may be too much for the server: so it is not asked at every look, but once a minute, though nothing has changed.
  assert.deepEqual(await pg.evaluate("asks"), []);
  await pg.clock.runFor(60_000);
  const times = await pg.evaluate("asks");
  assert.ok(times.length > 1 && times.every((t, i) => !i || t - times[i - 1] >= 60_000), String(times));
  // Nor does the page wait for it, and what comes for the page before is not put on this one.
  await go(pg, "#/agents");
  await pg.evaluate(() => { const was = api; api = (path, ...more) => (path === "/schedules/coming" ? new Promise((yes) => { globalThis.comes = yes; }) : was(path, ...more)); });
  await go(pg, "#/schedules");
  assert.deepEqual([await up.innerText(), await pg.innerText("#x-ch"), await pg.locator("#x-b tr").count() > 8], ["Asking the server…", "Coming up the next 7 days", true]);
  await pg.evaluate(() => comes({ days: 7, starts: [] }));
  await pg.locator("#x-up", { hasText: "No schedule starts anything." }).waitFor();
  // Of two answers the one to the later question counts, also when it comes first.
  await pg.evaluate(async () => {
    const answers = [];
    api = ((was) => (path, ...more) => (path === "/schedules/coming" ? new Promise((yes) => answers.push(yes)) : was(path, ...more)))(api);
    for (const next of [1, 2]) { D.status[0].next = next; comingIn(cur); }
    answers[1]({ days: 7, starts: [] });
    await new Promise((r) => { queueMicrotask(r); });
    answers[0]({ days: 7, starts: [{ schedule: "db", job: "patch", at: Date.now() + 36e5, agents: 2 }] });
  });
  await pg.clock.runFor(1000);
  assert.equal(await up.innerText(), "No schedule starts anything.");
  await pg.done();
});
test("Coming up says it of a run that goes on now, and of more overlaps than fit", async () => {
  const pg = await open("#/agents"), up = pg.locator("#x-up");
  await pg.evaluate(() => { const was = api, at = Date.now() + 36e5, one = { schedule: "db", job: "patch", at, agents: 2 }; api = (path, ...more) => (path !== "/schedules/coming" ? was(path, ...more) : Promise.resolve({ days: 7, starts: [
    { ...one, overlaps: [{ schedule: "db", at: 1, run: 7 }, { schedule: "apps", at: 1, run: 3, agents: ["a.x", "b.x"], more_agents: 4 }, { schedule: "lb-ldap", at, groups: ["db", "ldap"], more_groups: 2 }], more_overlaps: 5 }] })); });
  await go(pg, "#/schedules");
  await up.locator("tr[data-h]").waitFor();
  assert.deepEqual((await up.locator("td.wy > div").allInnerTexts()).map((x) => x.replace(/\s+/g, " ")), ["May be missed schedule db #7 is running now, and usually still is then", "Overlap schedule apps #3 is running now, and usually still is then, also on a, b and 4 more, which refuse it while that runs there",
    "Overlap lb-ldap starts at the same time, on others of group db, ldap and 2 more: deferred while one of them has the lease", "and 5 more overlaps"]);
  await pg.done();
});
// says is what a dialog about a time says once it has asked the server.
const says = async (pg, text) => { await pg.locator("#m-says", { hasText: text }).waitFor(); return pg.innerText("#m-says"); };
test("a pause has an end only if somebody chooses one, by the server's clock", async () => {
  const pg = await open("#/schedules/lb-ldap"), press = (name) => pg.locator("#x-acts button", { hasText: name }).click(), pick = (n) => pg.selectOption("#m-pick", { index: n });
  await press("Pause");
  assert.deepEqual(await pg.locator("#m-pick option").allInnerTexts(), ["Someone resumes it", "Tomorrow 02:00", "Wed 30 Dec 02:00", "Another time…"]);
  assert.deepEqual([await pg.inputValue("#m-pick"), await pg.isVisible("#m-own"), await pg.isVisible("#m-says"), await pg.evaluate("document.activeElement.id")], ["", false, false, "m-reason"]);
  // Tomorrow it would start just then: a start at the end is made.
  await pick(1);
  assert.equal(await says(pg, "first start"), "Its first start from then on: tomorrow 02:00. No start before that is made up.");
  await pick(2);
  assert.match(await says(pg, "31 Dec"), /^Its first start from then on: Thu 31 Dec 02:00\./);
  await pick(3);
  assert.deepEqual([await pg.isVisible("#m-own"), await pg.innerText("#m-time-l"), await pg.inputValue("#m-time"), await pg.evaluate("document.activeElement.id")], [true, "Day and time", "2026-12-24T02:00", "m-time"]);
  await pg.fill("#m-time", "2026-12-22T08:00");
  assert.equal(await says(pg, "passed"), "2026-12-22 08:00 has passed, by the Upkeep server's clock, UTC.");
  await pg.fill("#m-reason", "a new switch");
  await pg.click("#m-ok"); // which the server says too
  await pg.locator("#m-err", { hasText: "has passed" }).waitFor();
  await pg.fill("#m-time", "");
  assert.equal(await pg.innerText("#m-says"), "");
  await pg.click("#m-ok");
  assert.deepEqual([await pg.innerText("#m-err"), await pg.evaluate("document.activeElement.id")], ["Give a day and a time.", "m-time"]);
  await pg.fill("#m-time", "2026-12-28T12:30");
  await says(pg, "31 Dec");
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: "Paused" }).waitFor();
  assert.match((await pg.innerText("#x-ban")).replace(/\s+/g, " "), /^Paused since today 02:00, until Mon 28 Dec 12:30, by visitor: a new switch By itself it starts again Thu 31 Dec 02:00\.$/);
  assert.match(await pg.innerText("#x-d"), /Paused until Mon 28 Dec 12:30/);
  // The one that has no end says so in the same place, and nothing is left of the last answer.
  await press("Resume");
  assert.ok(!(await pg.isVisible("#m-when")));
  assert.match(await pg.innerText("#m-body"), /^It goes on with its next start\. No start before that is made up\.$/);
  await pg.fill("#m-reason", "it is there");
  await pg.click("#m-ok");
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  assert.deepEqual([await pg.inputValue("#m-pick"), await pg.isVisible("#m-own"), await pg.isVisible("#m-says"), await pg.innerText("#m-ok")], ["", false, false, "Pause"]);
  await pg.keyboard.press("Escape");

  // An agent's.
  await go(pg, "#/agents/ci01" + M);
  await press("Pause");
  await pick(1);
  assert.equal(await says(pg, "Schedules"), "Schedules include it again from tomorrow 02:00.");
  await pg.fill("#m-reason", "a new disk");
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: "Schedules skip it" }).waitFor();
  assert.match(await pg.innerText("#x-ban"), /Schedules skip it since today 02:00, until tomorrow 02:00, by visitor: a new disk/);
  await go(pg, "#/agents");
  assert.match(await pg.locator("#x-b tr", { hasText: "ci01" }).innerText(), /Paused\s+until tomorrow 02:00/);
  // In the editor, of one that is paused until a time.
  await go(pg, "#/schedules/storage/edit");
  await pg.locator(".note.warn", { hasText: "It is paused until Tue 29 Dec 08:00, and starts none of these before that." }).waitFor();
  await pg.done();
});
test("the dialog says what the server answers of the time that is chosen now, and not of the one before", async () => {
  const pg = await open("#/schedules/lb-ldap");
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  await pg.evaluate(() => { globalThis.L = []; api = () => new Promise((yes) => L.push(yes)); });
  await pg.selectOption("#m-pick", { index: 1 });
  await pg.selectOption("#m-pick", { index: 2 });
  await pg.evaluate(() => L[1]({ first: Date.UTC(2026, 11, 31, 2) }));
  await says(pg, "31 Dec");
  await pg.evaluate(async () => { L[0]({ first: Date.UTC(2026, 11, 24, 2) }); for (let i = 0; i < 20; i++) await null; });
  assert.match(await pg.innerText("#m-says"), /31 Dec/);
  await pg.context().close();
});
test("the end of a pause that somebody chose is still there after the second factor", async () => {
  const pg = await open("#/schedules/lb-ldap");
  await pg.evaluate("ME.second_factor = true");
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  await pg.selectOption("#m-pick", { index: 2 });
  await pg.fill("#m-reason", "a new switch");
  await Promise.all([pg.waitForRequest(/sign-in/), pg.click("#m-ok")]);
  await pg.waitForURL(/sign-in/);
  await pg.goto(at + "#/schedules/lb-ldap");
  await pg.locator("#dlg[open]").waitFor();
  assert.deepEqual([await pg.inputValue("#m-pick"), await pg.inputValue("#m-time"), await pg.inputValue("#m-reason")], ["own", "2026-12-30T02:00", "a new switch"]);
  await says(pg, "31 Dec");
  await pg.context().close();
});
test("a time that somebody chooses is one of the server's clock, also abroad", async () => {
  const pg = await open("#/schedules/lb-ldap", { zone: "Asia/Tokyo" });
  await pg.locator("#x-acts button", { hasText: "Run now" }).click();
  await pg.selectOption("#m-pick", "own");
  assert.deepEqual([await pg.innerText("#m-time-l"), await pg.inputValue("#m-time")], ["Day and time, by the server's clock, Asia/Tokyo", "2026-12-23T12:00"]); // it is 11:00 there
  assert.match(await says(pg, "It starts"), /^It starts today 03:00, your time, whatever its days and window are/);
  await pg.keyboard.press("Escape");
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  assert.equal((await pg.locator("#m-pick option").allInnerTexts())[1], "Tomorrow 02:00");
  await pg.selectOption("#m-pick", { index: 1 });
  assert.match(await says(pg, "first start"), /: tomorrow 02:00, your time\./);
  await pg.fill("#m-reason", "a try");
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: "Paused" }).waitFor();
  assert.equal(await pg.evaluate("stateOf('lb-ldap').paused.until"), Date.UTC(2026, 11, 24, 2));
  assert.match((await pg.innerText("#x-ban")).replace(/\s+/g, " "), /, until tomorrow 02:00, your time, by visitor: a try By itself it starts again \S+( \S+)* \d\d:\d\d, your time\./);
  assert.match((await pg.innerText("#x-d")).replace(/\s+/g, " "), /Paused until tomorrow 02:00, your time/);
  await go(pg, "#/agents/ci01.infra.example.com");
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  await pg.selectOption("#m-pick", "own");
  await pg.fill("#m-time", "2026-12-24T09:00");
  assert.equal(await says(pg, "Schedules"), "Schedules include it again from tomorrow 00:00, your time.");
  await pg.fill("#m-time", "2026-12-20T09:00");
  assert.match(await says(pg, "has passed"), /^At: 2026-12-20 09:00 has passed, by the Upkeep server's clock, Asia\/Tokyo\.$/);
  await pg.done();
});
test("a schedule skips its next start, and only that, until somebody undoes that", async () => {
  const pg = await open("#/schedules/lb-ldap"), acts = pg.locator("#x-acts button"), skip = acts.filter({ hasText: "Skip next" }), ok = async (why) => { await pg.fill("#m-reason", why); await pg.click("#m-ok"); await pg.locator("#dlg[open]").waitFor({ state: "detached" }); };
  assert.deepEqual((await acts.allInnerTexts()).slice(0, 3), ["Pause", "Skip next…", "Run now…"]);
  await skip.click();
  assert.equal(await pg.innerText("#m-title"), "Skip the start tomorrow 02:00?");
  assert.ok(!(await pg.isVisible("#m-when")));
  await ok("the switch is replaced");
  await pg.locator("#x-ban .note").waitFor();
  assert.match((await pg.innerText("#x-ban")).replace(/\s+/g, " "), /^It skips its start tomorrow 02:00, by visitor: the switch is replaced Undo$/);
  assert.match(await pg.innerText("#x-d"), /next Thu 31 Dec 02:00/);
  assert.deepEqual([await skip.isDisabled(), await skip.getAttribute("title")], [true, "It skips its start tomorrow 02:00 already. For more than one, pause it until a time"]);
  await go(pg, "#/schedules");
  const line = pg.locator("#x-up tr", { has: pg.locator('a:text-is("lb-ldap")') });
  await line.first().waitFor();
  assert.match((await line.first().innerText()).replace(/\s+/g, " "), /^02:00 until 04:00 lb-ldap .* Skipped it starts nothing\s*$/);
  await go(pg, "#/schedules/lb-ldap");
  await pg.locator("#x-ban button").click();
  assert.match(await pg.innerText("#dlg"), /^Undo the skip of tomorrow 02:00\?\s+visitor had schedule lb-ldap skip that start: the switch is replaced\s+It starts then after all\./);
  await ok("it comes later");
  await pg.waitForFunction(() => !document.querySelector("#x-ban .note"));
  assert.match(await pg.innerText("#x-d"), /next tomorrow 02:00/);
  assert.ok(await skip.isEnabled());
  // With a pause over it, the undo does not say that it starts then.
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/skip", { reason: "a try", start: stateOf("lb-ldap").next }).then(() => send("POST", "/schedules/lb-ldap/pause", { reason: "a try" })).then(() => look(cur)));
  await pg.locator("#x-ban button", { hasText: "Undo" }).click();
  assert.match(await pg.innerText("#m-body"), /a try\s+It is paused, and stays so\.$/);
  await ok("a try");
  // Where it starts nothing by itself there is nothing to skip.
  await go(pg, "#/schedules/storage");
  assert.ok(await skip.isEnabled()); // its pause has an end, and its next start is after that
  await pg.locator("#x-acts button", { hasText: "Resume" }).click();
  await ok("the disks are in");
  await acts.filter({ hasText: "Pause" }).click();
  await ok("no, they are not");
  await acts.filter({ hasText: "Resume" }).waitFor();
  assert.equal(await skip.getAttribute("title"), "It is paused, so it starts nothing by itself");
  await pg.done();
});
test("a run is asked for at a time that somebody chooses, and says who asked for it", async () => {
  const pg = await open("#/schedules/lb-ldap"), acts = pg.locator("#x-acts button"), run = acts.filter({ hasText: "Run now" }), ban = async () => (await pg.innerText("#x-ban")).replace(/\s+/g, " ");
  const ask = async (time, why) => { await run.click(); await pg.selectOption("#m-pick", "own"); await pg.fill("#m-time", time); await says(pg, "It starts"); await pg.fill("#m-reason", why); await pg.click("#m-ok"); await pg.locator("#x-ban .note", { hasText: "It runs once" }).waitFor(); };
  await run.click();
  assert.deepEqual([await pg.innerText("#m-title"), await pg.innerText("#m-ok"), ...(await pg.locator("#m-pick option").allInnerTexts())], ["Run lb-ldap?", "Run now", "Now", "Once, at another time…"]);
  await pg.locator("#m-first", { hasText: "As it is now" }).waitFor();
  await pg.selectOption("#m-pick", "own");
  assert.deepEqual([await pg.isVisible("#m-first"), await pg.innerText("#m-ok"), await pg.inputValue("#m-time")], [false, "Run it then", "2026-12-23T03:00"]);
  assert.equal(await says(pg, "It starts"), "It starts today 03:00, whatever its days and window are: but not if somebody pauses it, freezes that day or a failure blocks it before that, or while a run of it still goes on.");
  await pg.selectOption("#m-pick", "");
  assert.deepEqual([await pg.isVisible("#m-first"), await pg.innerText("#m-ok"), await pg.isVisible("#m-says")], [true, "Run now", false]);
  await pg.keyboard.press("Escape");

  await ask("2026-12-23T02:30", "bob is there then");
  assert.equal(await pg.evaluate("location.hash"), "#/schedules/lb-ldap");
  assert.match(await pg.innerText("#toast"), /^It runs today 02:30$/);
  assert.match(await ban(), /^It runs once today 02:30, asked for by visitor: bob is there then Undo$/);
  assert.match(await pg.innerText("#x-d"), /next today 02:30/);
  await go(pg, "#/schedules");
  await pg.locator("#x-up small", { hasText: "asked for by visitor" }).waitFor();
  await go(pg, "#/schedules/lb-ldap");
  await pg.locator("#x-ban button", { hasText: "Undo" }).click();
  assert.match(await pg.innerText("#dlg"), /^Undo the run today 02:30\?\s+visitor asked for it: bob is there then\. The schedule's own starts stay as they are\./);
  await pg.fill("#m-reason", "bob is ill");
  await pg.click("#m-ok");
  await pg.waitForFunction(() => !document.querySelector("#x-ban .note"));

  // A pause that comes after it stops it, and one that ends before it does not.
  await ask("2026-12-23T02:30", "carol is there then");
  await pg.clock.runFor(1000);
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/pause", { reason: "a try" }).then(() => look(cur)));
  await pg.locator("#x-ban .warn").waitFor();
  assert.match((await pg.innerText("#x-ban .warn")).replace(/\s+/g, " "), /^It does not run today 02:30, as it was paused after visitor asked for that: carol is there then Undo$/);
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/resume", { reason: "a try" }).then(() => look(cur)));
  await pg.locator("#x-ban .note", { hasText: "It runs once today 02:30" }).waitFor();
  const n = await pg.evaluate("stateOf('lb-ldap').runs + 1");
  await pg.clock.runFor(181_000);
  await go(pg, `#/schedules/lb-ldap/runs/${n}`);
  assert.match(await pg.innerText("#x-m"), /today 02:30, asked for today 02:00 by visitor: carol is there then/);
  const [first] = await pg.evaluate((n) => api(`/schedules/lb-ldap/runs/${n}`).then(({ run }) => run.agents.filter((t) => t.run).map((t) => `#/agents/${t.agent}/runs/${t.run}`)), n);
  await go(pg, first);
  assert.match((await pg.innerText("main")).replace(/\s+/g, " "), /by schedule lb-ldap #\d+, asked for by visitor/);
  await pg.done();
});
test("Coming up has a run at a chosen time as soon as somebody asks for it, and until they undo that", async () => {
  const pg = await open("#/schedules"), its = pg.locator("#x-up tr", { hasText: "asked for by visitor" });
  await pg.locator("#x-up tr", { hasText: "lb-ldap" }).first().waitFor();
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/run", { reason: "a try", at: "2026-12-23 12:00" }).then(() => look(cur)));
  await its.waitFor();
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/run/undo", { reason: "a try", start: stateOf("lb-ldap").once.start }).then(() => look(cur)));
  await its.waitFor({ state: "detached" });
  await pg.done();
});
// frozen freezes days in the dialog on Schedules, whatever is on the page.
async function frozen(pg, from, to, reason) {
  await go(pg, "#/schedules");
  await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
  await pg.fill("#m-from", from);
  await pg.fill("#m-to", to);
  await pg.fill("#m-reason", reason);
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: reason }).waitFor();
}
test("days can be frozen, on which no schedule starts anything, until somebody removes that", async () => {
  const pg = await open("#/schedules"), err = () => pg.innerText("#m-err"), focus = () => pg.evaluate("document.activeElement.id"), office = "Freeze from Tue 12 Jan to Thu 14 Jan: the office moves.";
  const note = pg.locator("#x-ban .note"), next = (name) => pg.locator("#x-b tr", { hasText: name }).first().locator("td").last().innerText();
  assert.deepEqual([(await note.allInnerTexts()).map((t) => t.replace(/\s+/g, " ")), await next("lb-ldap")], [[office + " Remove…"], "tomorrow 02:00"]);
  await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
  assert.deepEqual([await focus(), await pg.isVisible("#m-when"), await pg.isVisible("#m-says"), await pg.getAttribute("#m-from", "min")], ["m-from", false, false, "2026-12-23"]);
  await pg.click("#m-ok");
  assert.deepEqual([await err(), await focus()], ["Give the first and the last day.", "m-from"]);
  await pg.fill("#m-from", "2026-12-24"); // the last day comes along, and is still to be chosen
  assert.equal(await pg.inputValue("#m-to"), "2026-12-24");
  assert.equal(await says(pg, "1 day"), "1 day.");
  await pg.fill("#m-to", "2027-12-25");
  assert.equal(await says(pg, "longer"), "It is longer than 366 days.");
  await pg.fill("#m-to", "");
  await pg.click("#m-ok");
  assert.deepEqual([await err(), await focus(), await pg.innerText("#m-says")], ["Give the first and the last day.", "m-to", ""]);
  await pg.fill("#m-to", "2027-01-03");
  assert.equal(await says(pg, "11 days"), "11 days.");
  await pg.click("#m-ok");
  assert.deepEqual([await err(), await focus()], ["Give a reason. It goes into the log.", "m-reason"]);
  await pg.fill("#m-reason", "Christmas");
  await pg.click("#m-ok");
  await note.nth(1).waitFor();
  assert.deepEqual((await note.allInnerTexts()).map((t) => t.replace(/\s+/g, " ")), ["Freeze from Thu 24 Dec to Sun 3 Jan: Christmas. Remove…", office + " Remove…"]);
  assert.deepEqual([await next("lb-ldap"), await next("find-updates")], ["Thu 7 Jan 02:00,\nafter a freeze", "today 06:00"]);
  await pg.locator("#x-up tr.off", { hasText: "lb-ldap" }).filter({ hasText: /Frozen\s+it starts nothing/ }).waitFor();
  const change = pg.locator("#x-hi li").first();
  assert.match(await change.innerText(), /visitor froze 2026-12-24 to 2027-01-03: Christmas$/);
  assert.equal(await change.locator("a").count(), 0);

  // A schedule's own page, and its editor, which leaves the freezes as they are.
  await go(pg, "#/schedules/lb-ldap");
  assert.equal(await note.innerText(), "Freeze from Thu 24 Dec to Sun 3 Jan: Christmas. By itself it starts again Thu 7 Jan 02:00.");
  assert.deepEqual((await pg.locator("#x-hi li").allInnerTexts()).map((t) => /froze|added/.exec(t)?.[0]), ["froze", "froze", "added"]); // why it does not run is there too
  await go(pg, "#/schedules/lb-ldap/edit");
  await pg.locator("#e-pv li", { hasText: "Thu 7 Jan 02:00" }).waitFor();
  assert.match(await pg.locator("#e-pv li").first().innerText(), /^Thu 7 Jan 02:00/);
  assert.deepEqual(await pg.locator("#e-pv p", { hasText: "freeze" }).allInnerTexts(), ["None in the freeze from Thu 24 Dec to Sun 3 Jan: Christmas.", "None in the freeze from Tue 12 Jan to Thu 14 Jan: the office moves."]);
  await pg.fill("#e-many", "1");
  await pg.click("#e-f button[type=submit]");
  await pg.fill("#m-reason", "one at a time");
  await pg.click("#m-ok");
  await pg.locator("#x-hi li", { hasText: "one at a time" }).waitFor();
  assert.equal(await pg.evaluate("D.freezes.length"), 2);

  // What somebody else froze meanwhile stays.
  await go(pg, "#/schedules");
  await pg.locator("#x-ban button").first().click();
  assert.match(await pg.innerText("#dlg"), /^Remove the freeze\?\s+It is from Thu 24 Dec to Sun 3 Jan: Christmas\.\s+No start that it has held back is made up\./);
  assert.equal(await says(pg, "again"), "The schedules start again on these days.");
  await pg.evaluate(() => api("/schedules").then((n) => send("PUT", "/schedules", { revision: n.revision, schedules: n.schedules, freezes: [...n.freezes, { from: "2027-02-01", to: "2027-02-01", reason: "an audit" }], reason: "an audit" })));
  await pg.fill("#m-reason", "we work after all");
  await pg.click("#m-ok");
  await note.filter({ hasText: "an audit" }).waitFor();
  assert.deepEqual((await note.allInnerTexts()).map((t) => t.replace(/\s+/g, " ")), [office + " Remove…", "Freeze on Mon 1 Feb: an audit. Remove…"]);
  assert.equal(await next("lb-ldap"), "tomorrow 02:00");
  assert.match(await change.innerText(), /visitor unfroze 2026-12-24 to 2027-01-03: Christmas\s+we work after all$/);

  // Nor does one go that somebody has made longer meanwhile.
  await pg.locator("#x-ban button").first().click();
  await pg.evaluate(() => api("/schedules").then((n) => send("PUT", "/schedules", { revision: n.revision, schedules: n.schedules, freezes: n.freezes.map((f) => (f.from === "2027-01-12" ? { ...f, to: "2027-01-20" } : f)), reason: "longer" })));
  await pg.fill("#m-reason", "x");
  await pg.click("#m-ok");
  await pg.waitForFunction(() => document.getElementById("m-err").textContent);
  assert.equal(await err(), "Not done: somebody has changed or removed it meanwhile. Cancel to see what");
  await pg.keyboard.press("Escape");

  // Coming up follows a freeze that moves no schedule's next start.
  await pg.evaluate(() => api("/schedules").then((n) => send("PUT", "/schedules", { revision: n.revision, schedules: n.schedules, freezes: [...n.freezes, { from: "2026-12-28", to: "2026-12-28", reason: "x" }], reason: "x" })).then(() => look(cur)));
  await pg.locator("#x-up tbody", { hasText: "Mon 28 Dec" }).locator("tr.off", { hasText: "find-updates" }).first().waitFor();
  await pg.done();
});
// slowly holds back the page's next GET of the schedules until go() is called.
const slowly = (pg) => pg.evaluate(() => { const all = fetch; globalThis.held = null; fetch = (path, o) => (path === "/api/v1/schedules" && !o?.method && !held ? new Promise((yes) => (held = () => yes(all(path, o)))) : all(path, o)); });
test("a freeze is of the days that somebody confirmed, whatever the dialog has while the server answers", async () => {
  const pg = await open("#/schedules"), ask = async (from, to, reason) => {
    await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
    for (const [id, v] of [["#m-from", from], ["#m-to", to], ["#m-reason", reason]]) await pg.fill(id, v);
  };
  await ask("2026-12-24", "2027-01-03", "Christmas");
  await slowly(pg);
  await pg.click("#m-ok");
  await pg.waitForFunction("held");
  await pg.fill("#m-to", "2026-12-24");
  await pg.keyboard.press("Escape");
  await ask("2027-02-01", "2027-02-02", "an audit");
  await pg.evaluate("held()");
  await pg.locator("#x-ban .note", { hasText: "Christmas" }).waitFor();
  assert.deepEqual(await pg.evaluate("D.freezes.map((f) => [f.from, f.to, f.reason].join())"), ["2026-12-24,2027-01-03,Christmas", "2027-01-12,2027-01-14,the office moves"]);
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: "an audit" }).waitFor();
  assert.equal(await pg.locator("#x-ban > .note").count(), 3);
  await ask("2027-03-01", "2027-03-02", "a test"); // of more than three only two are there at once
  await pg.click("#m-ok");
  await pg.locator("#x-ban summary", { hasText: "2 more freezes" }).click();
  assert.deepEqual([await pg.locator("#x-ban > .note").count(), await pg.locator("#x-fr .note").allInnerTexts().then((L) => L.map((t) => t.replace(/\s+/g, " ")))], [2, ["Freeze from Mon 1 Feb to Tue 2 Feb: an audit. Remove…", "Freeze from Mon 1 Mar to Tue 2 Mar: a test. Remove…"]]);
  await pg.evaluate("look(cur)");
  assert.ok(await pg.locator("#x-fr .note").last().isVisible());
  await pg.done();
});
test("a change of a schedule leaves alone what somebody freezes or removes while its editor or its dialog is open", async () => {
  const pg = await open("#/schedules/lb-ldap/edit"), other = (change) => pg.evaluate(`api("/schedules").then((n) => send("PUT", "/schedules", { revision: n.revision, schedules: n.schedules, freezes: ${change}, reason: "by somebody else" }))`), is = async () => (await pg.evaluate("api('/schedules')")).freezes.map((f) => f.reason);
  await pg.locator("#e-pv li").first().waitFor();
  await other(`[{ from: "2027-02-01", to: "2027-02-01", reason: "an audit" }]`); // the one that was there is gone
  await pg.fill("#e-many", "1");
  await pg.click("#e-f button[type=submit]");
  await pg.locator("#dlg[open]").waitFor();
  assert.deepEqual(await pg.locator("#m-body li").allInnerTexts(), ["at_once 2 → 1"]);
  await other(`[...n.freezes, { from: "2027-02-08", to: "2027-02-08", reason: "a fair" }]`);
  await pg.fill("#m-reason", "one at a time");
  await pg.click("#m-ok");
  await pg.locator("#x-hi li", { hasText: "one at a time" }).waitFor();
  assert.deepEqual(await is(), ["an audit", "a fair"]);
  await pg.done();
});
test("wherever a start is later because of a freeze, that is said", async () => {
  const pg = await open("#/agents");
  await frozen(pg, "2026-12-24", "2027-01-03", "Christmas");
  const [lb] = await pg.evaluate("D.agents.filter((a) => a.next?.some((n) => n.schedule === 'lb-ldap')).map((a) => a.name)");
  await go(pg, "#/agents");
  assert.match(await pg.locator("#x-b tr", { hasText: lb }).locator("td[data-l=Next]").innerText(), /^Thu 7 Jan 02:00 patch, after a freeze$/);
  await go(pg, "#/agents/" + lb);
  assert.match(await pg.locator("tr:has(.jn:text-is('patch')) td[data-l=Next]").innerText(), /^Thu 7 Jan 02:00 after a freeze\s+lb-ldap$/);
  await go(pg, "#/schedules/lb-ldap");
  await pg.locator("#x-acts button", { hasText: "Pause" }).click();
  await pg.selectOption("#m-pick", "own");
  await pg.fill("#m-time", "2026-12-23T12:00");
  assert.equal(await says(pg, "freeze"), "Its first start from then on: Thu 7 Jan 02:00, as there is a freeze from Thu 24 Dec to Sun 3 Jan. No start before that is made up.");
  await pg.fill("#m-reason", "new disks");
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: "Paused" }).waitFor();
  assert.equal((await pg.innerText("#x-ban")).match(/By itself it starts again Thu 7 Jan 02:00/g).length, 1);
  await pg.locator("#x-acts button", { hasText: "Resume" }).click();
  await pg.fill("#m-reason", "x");
  await pg.click("#m-ok");
  await pg.locator("#x-acts button", { hasText: "Pause" }).click(); // without an end it starts nothing by itself
  await pg.selectOption("#m-pick", "");
  await pg.fill("#m-reason", "x");
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: "Paused" }).waitFor();
  assert.ok(!(await pg.innerText("#x-ban")).includes("By itself"), await pg.innerText("#x-ban"));
  await pg.done();
});
test("whoever asks for a run hears of a freeze, and whoever freezes days hears of a run that somebody asked for", async () => {
  const pg = await open("#/schedules/lb-ldap"), note = pg.locator("#x-ban .note"), press = (name) => pg.locator("#x-acts button", { hasText: name }).click();
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/run", { reason: "a try", at: "2026-12-24 21:00" }).then(() => send("POST", "/schedules/lb-ldap/skip", { reason: "a try", start: stateOf("lb-ldap").next })));
  await go(pg, "#/schedules");
  await press("Freeze…");
  await pg.fill("#m-from", "2026-12-23");
  await pg.fill("#m-to", "2026-12-24");
  assert.match(await says(pg, "lb-ldap"), /^2 days\.\s[^]*\nSchedule lb-ldap does not make the run on 2026-12-24 21:00, which visitor had asked for\.\n/);
  await pg.keyboard.press("Escape");
  await frozen(pg, "2026-12-23", "2026-12-24", "stocktaking");
  assert.match(await note.first().innerText(), /^Freeze from Wed 23 Dec to Thu 24 Dec: stocktaking\. No schedule starts anything by itself now\./);
  await go(pg, "#/schedules/lb-ldap");
  await note.filter({ hasText: "It does not run tomorrow 21:00, as that day was frozen after visitor asked for that: a try" }).waitFor();
  await note.filter({ hasText: "It skips its start" }).locator("button").click();
  assert.match(await pg.innerText("#m-body"), /It does not start then all the same, as there is a freeze from Wed 23 Dec to Thu 24 Dec\.$/);
  await pg.keyboard.press("Escape");
  await go(pg, "#/schedules");
  await pg.locator("#x-ban button").first().click();
  assert.equal((await says(pg, "after all")).trim().replace(/\s+/g, " "), "The schedules start again on these days. Schedule lb-ldap makes the run on 2026-12-24 21:00 after all, which visitor had asked for");
  await pg.keyboard.press("Escape");
  await go(pg, "#/schedules/lb-ldap");
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/run/undo", { reason: "a try", start: stateOf("lb-ldap").once.start }).then(() => look(cur)));
  await press("Run now");
  const way = () => pg.innerText("#m-way"), ok = () => pg.innerText("#m-ok"), stock = "There is a freeze from Wed 23 Dec to Thu 24 Dec: stocktaking.";
  assert.deepEqual([await way(), await ok()], [stock, "Run anyway"]);
  await pg.selectOption("#m-pick", "own");
  assert.match(await says(pg, "It starts"), /^It starts today 03:00, whatever its days and window are: but not if somebody pauses it or a failure blocks it before that/);
  assert.deepEqual([await way(), await ok()], [stock, "Run anyway"]);
  await pg.fill("#m-time", "2026-12-25T03:00");
  assert.match(await says(pg, "25 Dec"), /^It starts Fri 25 Dec 03:00, whatever its days and window are: but not if somebody pauses it, freezes that day or a failure blocks it before that/);
  assert.deepEqual([await way(), await ok()], ["", "Run it then"]);
  // Somebody pauses it while the dialog is open: nothing starts, and it says so, with the time and the reason that it had.
  await pg.fill("#m-time", "2026-12-24T03:00");
  await says(pg, "tomorrow");
  await pg.fill("#m-reason", "it cannot wait");
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/pause", { reason: "a new switch" }));
  await pg.click("#m-ok");
  await pg.locator("#m-err", { hasText: "Not started: it is paused, by visitor on" }).waitFor();
  await pg.locator("#m-way", { hasText: "stocktaking" }).waitFor();
  assert.match(await way(), /^The schedule is paused since today 02:\d\d, by visitor: a new switch\. It stays paused\.\s+There is a freeze from Wed 23 Dec to Thu 24 Dec: stocktaking\.$/);
  assert.deepEqual([await pg.inputValue("#m-time"), await pg.inputValue("#m-reason"), await ok()], ["2026-12-24T03:00", "it cannot wait", "Run anyway"]);
  await pg.click("#m-ok");
  await note.filter({ hasText: "It runs once tomorrow 03:00, asked for by visitor: it cannot wait" }).waitFor();
  assert.equal(await pg.evaluate(() => api("/activity").then((x) => x.entries[0].text)), "asked for a run of the schedule on 2026-12-24 03:00, despite the pause by visitor and the freeze from 2026-12-23 to 2026-12-24");
  await go(pg, "#/agents/ci01" + M);
  await pg.locator('button[data-act="run"]').first().click();
  assert.deepEqual([await way(), await ok()], [stock, "Run anyway"]);
  await pg.fill("#m-reason", "it cannot wait");
  await pg.click("#m-ok");
  await pg.waitForURL(/#\/agents\/ci01\S*\/runs\//);
  await pg.done();
});
test("in a freeze each page says so until it is over, and why nothing runs", async () => {
  const pg = await open("#/schedules"), note = pg.locator("#x-ban .note"), text = async (l) => (await l.innerText()).replace(/\s+/g, " ");
  const [apps, waits] = await pg.evaluate(() => [stateOf("apps").going, D.agents.filter((a) => (a.next || []).some((n) => n.schedule === "apps" && n.waits)).map((a) => host(a.name))]);
  assert.ok(waits.length > 1);
  await pg.evaluate(() => send("POST", "/schedules/apps/pause", { reason: "a try" }));
  await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
  assert.match(await pg.innerText("#m-body"), /A schedule's run that goes on when the freeze begins finishes on the agents where it has started, and skips those that wait\. A person can still run something then, despite the freeze\.$/);
  await pg.fill("#m-from", "2026-12-23");
  await says(pg, "schedule apps");
  const cut = /Schedule apps #(\d+) goes on now, and skips (.+)\./.exec(await pg.innerText("#m-says"));
  assert.deepEqual([+cut[1], cut[2].split(/, | and /).sort()], [apps, waits.sort()]);
  await pg.keyboard.press("Escape");
  await frozen(pg, "2026-12-23", "2026-12-23", "Is this the day?");
  assert.equal(await text(note.first()), "Freeze on Wed 23 Dec: Is this the day? No schedule starts anything by itself now. Remove…");
  // Its next start is after the freeze, which holds none of them back.
  await go(pg, "#/schedules/lb-ldap");
  assert.equal(await text(note), "Freeze on Wed 23 Dec: Is this the day? By itself it starts again tomorrow 02:00.");
  await go(pg, "#/groups/lb");
  assert.match(await text(pg.locator(".now")), /next: patch, tomorrow 02:00, after a freeze/);
  assert.match(await text(pg.locator(".now")), /lb-ldappatch, tomorrow 02:00, after a freeze/);
  await pg.keyboard.press("/");
  await pg.fill("#pal-q", "lb-ldap");
  assert.match(await text(pg.locator("#pal-r a", { hasText: "lb-ldap" }).first()), /tomorrow 02:00, after a freeze$/);
  await pg.keyboard.press("Escape");
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/pause", { reason: "a try" }));
  await go(pg, "#/schedules/lb-ldap");
  await pg.locator("#x-acts button", { hasText: "Resume" }).click();
  assert.equal(await pg.innerText("#m-body"), "Next run: tomorrow 02:00, after a freeze. No start before that is made up.");
  await pg.keyboard.press("Escape");
  // One that is there only since then has no more of the freezes than that.
  await pg.evaluate(() => api("/schedules").then((n) => send("PUT", "/schedules", { revision: n.revision, freezes: n.freezes, reason: "new", schedules: [...n.schedules, { name: "new", job: "patch", targets: ["ci01.example.com"].map(() => D.agents.at(-1).name), window: "23:58-04:00" }] })));
  await frozen(pg, "2026-12-24", "2026-12-24", "one more");
  await go(pg, "#/schedules/new");
  assert.deepEqual((await pg.locator("#x-hi li").allInnerTexts()).map((t) => /froze [\d-]+|added/.exec(t)[0]), ["froze 2026-12-24", "added"]);
  await pg.done();
});
test("Coming up says when a freeze ends a run", async () => {
  const pg = await open("#/schedules"), row = (name) => pg.locator("#x-up tr", { hasText: name }).first().innerText().then((t) => t.replace(/\s+/g, " "));
  await pg.evaluate(() => api("/schedules").then((n) => send("PUT", "/schedules", { revision: n.revision, freezes: [...n.freezes, { from: "2026-12-24", to: "2026-12-24", reason: "x" }], reason: "x",
    schedules: [...n.schedules, { name: "early", job: "patch", targets: ["group:lb"], window: "20:00-04:00" }, { name: "tight", job: "patch", targets: ["group:lb"], window: "23:58-04:00" }] })).then(() => look(cur)));
  await pg.locator("#x-up tr", { hasText: "tight" }).first().waitFor();
  assert.match(await row("early"), /^20:00 until tomorrow 00:00 early .*a freeze begins then: agents that still wait are skipped$/);
  assert.match(await row("tight"), /^23:58 until tomorrow 00:00 tight .*May be too long it has taken up to .*, so the last agents may not get their turn before the freeze begins$/);
  await pg.done();
});
test("whoever removes a freeze hears which of its days stay frozen", async () => {
  const pg = await open("#/schedules"), remove = async (which) => {
    await pg.locator("#x-ban .note", { hasText: which }).locator("button").click();
    const said = (await says(pg, "days")).replace(/\s+/g, " ").trim();
    await pg.keyboard.press("Escape");
    return said;
  };
  await pg.evaluate(() => api("/schedules").then((n) => send("PUT", "/schedules", { revision: n.revision, schedules: n.schedules, freezes: [], reason: "x" })));
  await frozen(pg, "2026-12-24", "2027-01-03", "Christmas");
  await frozen(pg, "2026-12-24", "2027-01-10", "longer");
  assert.equal(await remove("Christmas"), "Its days stay frozen, as another freeze has them too.");
  assert.equal(await remove("longer"), "The schedules start again on these days, but not from Thu 24 Dec to Sun 3 Jan: another freeze has them too.");
  await frozen(pg, "2027-01-10", "2027-01-12", "a fair");
  assert.equal(await remove("longer"), "The schedules start again on these days, but not from Thu 24 Dec to Sun 3 Jan, nor on Sun 10 Jan: another freeze has them too.");
  assert.equal(await remove("a fair"), "The schedules start again on these days, but not on Sun 10 Jan: another freeze has them too.");
  await pg.done();
});
test("the page says that nothing was frozen if the server's clock is past those days", async () => {
  const pg = await open("#/schedules"), over = "the freeze from 2026-12-24 to 2027-01-03 is over, as it is 2027-01-24 by the Upkeep server's clock, so it is left out";
  await pg.evaluate((over) => { const all = fetch; fetch = (path, o) => (o?.body?.includes("2026-12-24") && /\/schedules(\/check)?$/.test(path) ? Promise.resolve(new Response(JSON.stringify({ revision: 5, what: [], warnings: ["schedule x: y", over] }))) : all(path, o)); }, over);
  await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
  await pg.fill("#m-from", "2026-12-24");
  await pg.fill("#m-to", "2027-01-03");
  assert.equal(await says(pg, "over"), "T" + over.slice(1) + ".");
  await pg.fill("#m-reason", "Christmas");
  await pg.click("#m-ok");
  await pg.waitForFunction(() => document.getElementById("m-err").textContent);
  assert.deepEqual([await pg.innerText("#m-err"), await pg.innerText("#toast"), await pg.isVisible("#dlg")], ["Not done: " + over, "", true]);
  await pg.done();
});
test("the days of a freeze are there again after signing in, and its dialogs do without the server's zone", async () => {
  const pg = await open("#/schedules/lb-ldap");
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/skip", { reason: "a try", start: stateOf("lb-ldap").next }));
  await frozen(pg, "2026-12-23", "2026-12-24", "stocktaking");
  await pg.evaluate("D.zone = 'CEST'"); // which no browser knows
  await go(pg, "#/schedules/lb-ldap");
  await pg.evaluate("D.zone = 'CEST'; asks('sunskip', 'lb-ldap')");
  assert.match(await pg.innerText("#m-body"), /It starts then after all, unless that day is frozen\.$/);
  await pg.evaluate("asks('run', D.agents[0].name, 'patch')");
  assert.match(await pg.innerText("#m-body"), /There is a freeze from Wed 23 Dec to Thu 24 Dec, CEST: stocktaking\./);
  await pg.keyboard.press("Escape");
  await go(pg, "#/schedules");
  await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
  for (const [id, v] of [["#m-from", "2026-12-30"], ["#m-to", "2026-12-31"], ["#m-reason", "a move"]]) await pg.fill(id, v);
  await pg.evaluate("signIn(true)");
  await pg.goto(at + "#/schedules");
  await pg.reload();
  await pg.locator("#dlg[open]").waitFor();
  assert.deepEqual(await pg.evaluate(() => ["m-from", "m-to", "m-reason"].map((id) => $(id).value)), ["2026-12-30", "2026-12-31", "a move"]);
  await pg.done();
});
test("the days of a freeze are the server's, also abroad, and are still there after the second factor", async () => {
  const pg = await open("#/schedules", { zone: "Asia/Tokyo" }), days = () => pg.evaluate(() => ["m-from", "m-to", "m-reason"].map((id) => $(id).value));
  assert.match(await pg.locator("#x-ban .note").first().innerText(), /^Freeze from Tue 12 Jan to Thu 14 Jan, Asia\/Tokyo: the office moves\./);
  assert.deepEqual(await pg.evaluate("[Date.UTC(2027, 0, 11, 14, 59), Date.UTC(2027, 0, 11, 15)].map((t) => !!freezeAt(t))"), [false, true]);
  await pg.evaluate("ME.second_factor = true");
  await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
  assert.equal(await pg.innerText("#m-says"), "By the server's clock, Asia/Tokyo.");
  // Only what the server says of the days that are chosen now counts.
  await pg.evaluate(() => { globalThis.L = []; globalThis.real = fetch; fetch = (url, how) => (url.endsWith("/schedules/check") ? new Promise((yes) => L.push((v) => yes(new Response(JSON.stringify(v))))) : real(url, how)); });
  await pg.fill("#m-from", "2026-12-30");
  await pg.fill("#m-to", "2026-12-31");
  await pg.evaluate(() => L[1]({ what: ["froze"], warnings: [] }));
  assert.equal(await says(pg, "2 days"), "By the server's clock, Asia/Tokyo. 2 days.");
  await pg.evaluate(() => { L[0]({ what: ["froze", "changed late: is late"], warnings: [] }); return new Promise((go) => { const c = new MessageChannel(); let n = 0; c.port1.onmessage = () => (++n < 20 ? c.port2.postMessage(0) : go()); c.port2.postMessage(0); }); });
  assert.equal(await pg.innerText("#m-says"), "By the server's clock, Asia/Tokyo. 2 days.");
  await pg.evaluate("fetch = real");
  await pg.fill("#m-reason", "a move");
  await Promise.all([pg.waitForRequest(/sign-in/), pg.click("#m-ok")]);
  await pg.waitForURL(/sign-in/);
  await pg.goto(at + "#/schedules");
  await pg.locator("#dlg[open]").waitFor();
  assert.deepEqual(await days(), ["2026-12-30", "2026-12-31", "a move"]);
  await says(pg, "2 days");
  await pg.keyboard.press("Escape");
  await pg.locator("#x-acts button", { hasText: "Freeze…" }).click();
  assert.deepEqual(await days(), ["", "", ""]);
  await pg.context().close();
});
test("while a run goes on, the next one can be asked for, and not now", async () => {
  const pg = await open("#/schedules/lb-ldap"), run = pg.locator("#x-acts button", { hasText: "Run now" });
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/run", { reason: "a try" }).then(() => look(cur)));
  await pg.locator("#x-d", { hasText: "Running" }).waitFor();
  await run.click();
  assert.deepEqual([await pg.locator("#m-pick option").allInnerTexts(), await pg.isVisible("#m-own"), await pg.innerText("#m-ok"), await pg.locator("#m-first").count()], [["Once, at another time…"], true, "Run it then", 0]);
  assert.match(await pg.innerText("#m-body"), /^Schedule \S+ #\d+ is running now\. Another run can start once that has ended\.$/);
  await pg.fill("#m-time", "2026-12-23T12:00");
  await pg.fill("#m-reason", "and once more");
  await pg.click("#m-ok");
  await pg.locator("#x-ban .note", { hasText: "It runs once today 12:00" }).waitFor();
  await pg.done();
});
test("a run that a person asked for is told from the schedule's own starts, wherever the next one stands", async () => {
  const pg = await open("#/schedules/lb-ldap"), acts = pg.locator("#x-acts button"), flat = async (sel) => (await pg.innerText(sel)).replace(/\s+/g, " ");
  const post = (path, body) => pg.evaluate(([path, body]) => send("POST", path, { reason: "a try", ...body }).then(() => look(cur)), [path, body]);
  const dialog = async (name) => { await acts.filter({ hasText: name }).click(); const text = await flat("#dlg"); await pg.keyboard.press("Escape"); return text; };
  await post("/schedules/lb-ldap/run", { at: "2026-12-23 22:00" });
  await pg.locator("#x-ban .note").waitFor();
  assert.match(await flat("#x-d"), /next today 22:00, asked for by visitor/);
  assert.match(await dialog("Skip next"), /^Skip the start tomorrow 02:00\?.* It still makes the run today 22:00 that visitor asked for\./);
  assert.match(await dialog("Pause"), /If the pause goes past today 22:00 that visitor asked for, that run is not made\./);
  await acts.filter({ hasText: "Run now" }).click();
  const more = pg.locator("#m-pick option").nth(1);
  assert.deepEqual([await more.innerText(), await more.isDisabled()], ["Once more: only when the run today 22:00 that visitor asked for is over or undone", true]);
  await pg.keyboard.press("Escape");
  await post("/agents/lb01.infra.example.com/pause", { until: "2026-12-23 23:00" }); // over that run, and not over the start after it
  await go(pg, "#/groups/lb");
  assert.match(await flat(".gs"), /lb-ldap ?patch, today 22:00, asked for by visitor, skips lb01 \(paused\)/);
  await post("/schedules/lb-ldap/pause", { until: "2026-12-23 12:00" });
  await go(pg, "#/schedules");
  assert.match(await flat("#x-b tr:has(b:text-is('lb-ldap'))"), /Paused until today 12:00 ?, runs once today 22:00/);
  await go(pg, "#/groups/lb"); // the pause is over by then, and lb01's is not
  assert.match(await flat(".gs"), /lb-ldap ?patch, Paused until today 12:00 ?, runs once today 22:00, skips lb01 \(paused\)/);
  await go(pg, "#/schedules/lb-ldap");
  assert.match(await flat("#x-ban"), /By itself it starts again tomorrow 02:00\./);
  await post("/schedules/lb-ldap/resume");
  await post("/schedules/lb-ldap/run");
  await pg.locator("#x-d", { hasText: "Running" }).waitFor();
  assert.match(await flat("#x-d"), /next today 22:00, asked for by visitor/);
  assert.deepEqual([await acts.filter({ hasText: "Run now" }).isDisabled(), await acts.filter({ hasText: "Run now" }).getAttribute("title")], [true, "It is running now, and takes one run at another time: today 22:00 that visitor asked for"]);
  await pg.done();
});
test("a run that a person asked for and that was not made leaves a note, also on a schedule that is paused", async () => {
  const pg = await open("#/schedules/storage"), post = (what, body) => pg.evaluate(([what, body]) => send("POST", "/schedules/storage/" + what, { reason: "a try", ...body }).then(() => look(cur)), [what, body]);
  await pg.locator("#x-ban .note", { hasText: "Paused" }).waitFor();
  await post("run", { despite: ["pause"] });
  await post("run", { at: "2026-12-23 02:03", despite: ["pause"] });
  await pg.locator("#x-ban .note", { hasText: "It runs once" }).waitFor();
  await pg.clock.runFor(20_000);
  const note = pg.locator("#x-ban .note.warn", { hasText: "It did not make" });
  await note.waitFor();
  assert.match((await note.innerText()).replace(/\s+/g, " "), /^It did not make the run that visitor had asked for, today 02:03: schedule storage #\d+ still went on$/);
  await pg.done();
});
test("what an agent refused can be chosen in Activity, and not among a job's runs, where it is none", async () => {
  const pg = await open("#/activity"), choices = () => pg.locator("#x-res option").allInnerTexts();
  assert.deepEqual((await choices()).filter((t) => /Deferred|Refused/.test(t)), ["Deferred", "Refused"]);
  await pg.selectOption("#x-res", "refused");
  await pg.waitForFunction(() => /A schedule's turn that an agent refused is not here\. It is on the page of the schedule's run\./.test(document.querySelector("#x-rest").innerText));
  await go(pg, "#/activity?kind=run");
  assert.equal(await pg.locator("#x-res option", { hasText: "Refused" }).isDisabled(), true); // what is refused was no run
  assert.doesNotMatch(await rest(pg), /refused/);
  await go(pg, media + "/jobs/patch");
  assert.deepEqual((await choices()).filter((t) => /Deferred|Refused/.test(t)), ["Deferred"]);
  await pg.done();
});
test("a text in Activity's filter keeps what Older has loaded, and leads to all the runs of the agents that it names", async () => {
  const pg = await open("#/activity"), under = "A run that passed in a schedule's run is not here once that has ended. It is on the page of the schedule's run";
  while ((await rest(pg)).startsWith("Older")) await more(pg);
  const all = await feed(pg);
  await pg.fill("#x-q", "bob");
  assert.deepEqual([await feed(pg), await pg.innerText("#x-say")], [all.filter((x) => /bob/.test(x)), ""]);
  await pg.fill("#x-q", "");
  assert.deepEqual(await feed(pg), all);
  assert.ok((await rest(pg)).includes(under + "."));
  await pg.fill("#x-q", "ldap");
  assert.ok((await rest(pg)).includes(under + ", and in all that there is of ldap01.infra.example.com and ldap02.infra.example.com."));
  assert.equal(await click(pg, "#x-rest a >> text=ldap02"), "#/agents/ldap02.infra.example.com?tab=activity&q=ldap");
  assert.ok((await feed(pg)).some((x) => /find-updates #\d+.*by schedule find-updates/.test(x)));
  await go(pg, "#/activity?q=example.com"); // too many to name
  assert.ok((await rest(pg)).includes(under + "."));
  await pg.done();
});
test("a run's page keeps the address of the view that is open", async () => {
  const pg = await open(media + "/runs/patch-11");
  assert.equal(await click(pg, ".tabs >> text=Facts"), media + "/runs/patch-11?view=facts");
  assert.equal(await pg.evaluate("cur.hash"), media + "/runs/patch-11?view=facts"); // it is where a person comes back to who signs in again
  await pg.done();
});
test("who resumes a blocked schedule that is paused too reads by whom, until when and why", async () => {
  const pg = await open("#/schedules/apps");
  await pg.click('#break button:has-text("Break chat01")');
  await pg.clock.runFor(300_000);
  await pg.evaluate(() => send("POST", "/schedules/apps/pause", { reason: "ann is away", until: "2026-12-30 09:00" }));
  await go(pg, "#/schedules/apps");
  await pg.click("text=Resume anyway…");
  assert.match(await pg.innerText("#m-body"), /since it failed\. The schedule is also paused since today 02:\d\d, until Wed 30 Dec 09:00, by visitor: ann is away\. It stays so\./);
  await pg.keyboard.press("Escape");
  // Nobody starts a run of it. An agent that is blocked itself takes no job either, and its page says what to do.
  const run = pg.locator("#x-acts button", { hasText: "Run now" });
  assert.deepEqual([await run.isDisabled(), await run.getAttribute("title")], [true, "The schedule is blocked by chat01. The note below says what to do"]);
  assert.match((await pg.locator("#x-ban .bad").innerText()).replace(/\s+/g, " "), /^Blocked since .* chat01\S*: .*\. The agent's page says what to run there Nobody can start a run of the schedule until patch succeeds on chat01/);
  // Once root has ended that, the job is asked for from here.
  await pg.evaluate(() => { const x = agentOf("chat01.infra.example.com"); Object.assign(x, { status: "online", blocked: undefined }); PAGES.schedule.draw(cur, cur.data ?? data); });
  await pg.locator("#x-ban .bad button", { hasText: "Run patch…" }).click();
  assert.equal(await pg.innerText("#m-title"), "Run patch on chat01?");
  await pg.done();
});
test("the editor says that the next runs are not known while a schedule cannot be saved", async () => {
  const pg = await open("#/schedules/apps/edit");
  await pg.locator("#e-pv li").first().waitFor();
  await pg.fill("#e-wait", "soon");
  await pg.clock.runFor(2000);
  assert.match(await pg.innerText("#e-pv"), /^Next runs\s+Not known, as this cannot be saved:\s+\S/);
  await pg.done();
});
test("a reboot step that rebooted nothing says so on its run's page, as a schedule's run does", async () => {
  const pg = await open("#/agents"), found = await pg.evaluate(async () => {
    for (const a of D.agents) {
      const c = await config(a.name), of = {};
      for (const r of (await api(`/agents/${enc(a.name)}/runs`)).runs) for (const p of pieces(r, c)) if (p.stayed) of[p.stayed] ??= [runHref(a.name, r.run), p.name];
      if (of["not needed"]) return of;
    }
  });
  for (const [word, [href, step]] of Object.entries(found)) {
    await go(pg, href);
    assert.equal((await pg.locator("#x-steps button", { hasText: step }).innerText()).replace(/\s+/g, " "), `${step} ${word}`);
  }
  await pg.done();
});
test("a run that a person asked for and that a later failure stopped leaves its note beside the block", async () => {
  const pg = await open("#/schedules/apps");
  await pg.evaluate(() => send("POST", "/schedules/apps/run", { reason: "a try", at: "2026-12-23 02:55" }).then(() => look(cur)));
  await pg.click('#break button:has-text("Break chat01")');
  await pg.clock.runFor(300_000);
  await go(pg, "#/schedules/apps");
  assert.match((await pg.locator("#x-ban .note.warn", { hasText: "It does not run" }).innerText()).replace(/\s+/g, " "), /^It does not run today 02:55, as it was blocked after visitor asked for that: a try Undo$/);
  await pg.clock.runFor(60_000);
  const note = pg.locator("#x-ban .note.warn", { hasText: "It did not make" });
  await note.waitFor();
  assert.match((await note.innerText()).replace(/\s+/g, " "), /^It did not make the run that visitor had asked for, today 02:55: the schedule was blocked after visitor had asked for it$/);
  await pg.done();
});
test("Coming up says it of a run that a person asked for, and the schedule's own start that it is in the way of", async () => {
  const pg = await open("#/schedules/lb-ldap");
  await pg.evaluate(() => send("POST", "/schedules/lb-ldap/run", { reason: "a try", at: "2026-12-24 01:59" }));
  await go(pg, "#/schedules");
  const line = pg.locator("#x-up tr", { has: pg.locator('a:text-is("lb-ldap")') });
  await line.first().waitFor();
  assert.match((await line.nth(1).innerText()).replace(/\s+/g, " "), / May be missed its run at 01:59 usually still goes on then/);
  await pg.done();
});
test("the dialog of Run now folds the many that each have a reason of their own, and keeps to the window", async () => {
  const pg = await open("#/schedules/find-updates");
  await pg.evaluate(() => { const was = api; api = (path, ...more) => (!path.endsWith("/now") ? was(path, ...more) : Promise.resolve({ job: "patch", at_once: 1, runs: 0, agents: Array.from({ length: 40 }, (_, i) => ({ agent: `m${i}.x`, turn: "refused",
    ...(i < 25 ? { why: "too soon", text: `too soon after patch #${i}`, from: Date.now() + i * 6e4 } : { why: ["busy", "blocked"][i % 2], text: "by patch #" + i }) })) })); });
  await pg.locator("#x-acts button", { hasText: "Run now" }).click();
  const folds = pg.locator("#m-first > ul > li > details");
  await folds.first().waitFor();
  assert.deepEqual([await folds.locator("> summary").allInnerTexts(), await pg.locator("#m-first > ul > li").count()], [["25 agents too soon"], 16]);
  assert.ok(await pg.locator("#m-ok").evaluate((b) => b.getBoundingClientRect().bottom < innerHeight));
  await folds.locator("summary").click();
  assert.match(await folds.innerText(), /m3 too soon after patch #3, until /);
  assert.ok(await pg.locator("#m-ok").evaluate((b) => b.getBoundingClientRect().bottom < innerHeight)); // also with the 25 unfolded
  // An answer for a dialog that was closed does not come into the next one.
  await pg.keyboard.press("Escape");
  await pg.evaluate(() => { api = (path) => (path.endsWith("/now") ? new Promise((yes) => { (globalThis.L ??= []).push(yes); }) : new Promise(() => {})); });
  await pg.locator("#x-acts button", { hasText: "Run now" }).click();
  await pg.keyboard.press("Escape");
  await pg.locator("#x-acts button", { hasText: "Run now" }).click();
  await pg.evaluate(() => { L[1]({ job: "patch", at_once: 1, runs: 1, agents: [{ agent: "new.x", turn: "runs" }] }); L[0]({ job: "patch", at_once: 1, runs: 1, agents: [{ agent: "old.x", turn: "runs" }] }); });
  await pg.locator("#m-first b", { hasText: "new" }).waitFor();
  assert.doesNotMatch(await pg.innerText("#m-first"), /old/);
  await pg.done();
});
test("the editor does not say when a schedule runs if the server cannot be asked", async () => {
  const pg = await open("#/schedules/lb-ldap/edit");
  await pg.locator("#e-pv li").first().waitFor();
  await pg.evaluate(() => { globalThis.fetch = () => Promise.reject(new TypeError("no answer")); edTry(); });
  await pg.locator("#e-pv .mu", { hasText: "Not known now." }).waitFor();
  await pg.done();
});
test("two agents with the same first label have their whole names where others have that label alone", async () => {
  const pg = await open("#/agents"), title = async (a) => { await go(pg, "#/agents/" + a); return pg.title(); };
  await pg.evaluate(() => { const was = api; api = async (path, ...more) => { const got = await was(path, ...more); if (path === "/agents") got.agents = [...got.agents, { ...got.agents.find((a) => a.name.startsWith("app01.")), name: "app01.other.example.com" }]; return got; }; return look(cur); });
  assert.match(await title("app01" + M), /app01\.infra\.example\.com/);
  assert.doesNotMatch(await title("db01" + M), /infra/);
  await pg.done();
});
test("a schedule is duplicated: all but its name", async () => {
  const pg = await open("#/schedules/lb-ldap");
  assert.equal(await click(pg, pg.locator("#x-acts a", { hasText: "Duplicate" })), "#/new-schedule?of=lb-ldap");
  await pg.locator("#e-name, [name=name]").first().waitFor();
  await pg.fill("#e-name", "lb-ldap-2");
  await pg.waitForFunction(() => ED.name === "lb-ldap-2" && edValue().name === "lb-ldap-2");
  assert.deepEqual(await pg.evaluate(() => { const L = edWith(D.doc, edValue()).map((s) => s.name); return [L.includes("lb-ldap"), L.includes("lb-ldap-2")]; }), [true, true]); // a new one beside it
  await pg.fill("#e-name", "");
  await pg.waitForFunction(() => ED.name === "");
  const [was, now] = await pg.evaluate(() => [edOf(D.doc.find((s) => s.name === "lb-ldap")), ED]);
  assert.deepEqual([now.name, await pg.evaluate("ED.old === null")], ["", true]);
  for (const k of ["job", "targets", "days", "window", "at_once"]) assert.deepEqual(now[k], was[k], k);
  await pg.done();
});

test("a hit in old output leads to the run, with the same words found in it", async () => {
  const pg = await open("#/agents");
  await pg.keyboard.press("/");
  await pg.keyboard.type("lock.exclusive");
  await pg.clock.runFor(2000);
  assert.equal(await click(pg, pg.locator("#pal a", { hasText: "patch #10" }).first()), back + "/runs/patch-10?find=lock.exclusive");
  assert.equal(await pg.inputValue("#o-q"), "lock.exclusive");
  assert.match(await pg.innerText("#o-n"), /[1-9]/);
  await pg.done();
});

test("a check that failed 117 times fits on two screens, and unfolded has every try", async () => {
  const pg = await open(back + "/runs/patch-10"), log = pg.locator("#o-log"), fold = log.locator("p button"), now = () => log.evaluate((e) => {
    const L = [...e.querySelectorAll("div")].filter((d) => d.offsetHeight), n = (d) => +/# try (\d+)/.exec(d.textContent)?.[1] || 1;
    return { screens: Math.ceil(e.scrollHeight / innerHeight), tries: [...new Set(L.filter((d) => /borg-repo-ok .*# try|command 0?7, .*next try/.test(d.textContent)).map(n))] };
  });
  await step("post-check")(pg); // the one that failed, at which the run opens
  assert.equal(await log.locator("p").innerText(), "115 more tries with the same output and the same end. Show them");
  let is = await now();
  assert.ok(is.screens <= 2, is.screens + " screens");
  assert.deepEqual(is.tries, [1, 117]);
  await fold.click();
  assert.deepEqual([await fold.innerText(), await fold.getAttribute("aria-expanded")], ["Fold them", "true"]);
  assert.deepEqual((await now()).tries, Array.from({ length: 117 }, (_, i) => i + 1));
  await fold.click();
  assert.deepEqual((await now()).tries, [1, 117]);
  await pg.done();
});
test("Find in output has two arrows, and opens the fold that a hit is in until the search is over", async () => {
  const pg = await open(back + "/runs/patch-10"), n = () => pg.innerText("#o-n"), here = () => pg.locator("#o-log .here").innerText(), folded = () => pg.locator("#o-log div[hidden]").count();
  const all = await folded();
  assert.ok(all > 400);
  assert.ok(await pg.locator("#o-go").isHidden());
  await pg.fill("#o-q", "borgmatic.timer is active");
  assert.deepEqual([await n(), await folded()], ["1 of 118", all]); // the first hit is on show
  assert.deepEqual(await pg.locator("#o-go button").evaluateAll((L) => L.map((b) => b.title)), ["Previous match (Shift+Enter)", "Next match (Enter)"]);
  await pg.click("#o-go [aria-label^=Next]");
  await pg.click("#o-go [aria-label^=Next]");
  assert.deepEqual([await n(), await folded()], ["3 of 118", 0]);
  await pg.click("#o-go [aria-label^=Previous]");
  assert.equal(await n(), "2 of 118");
  await pg.fill("#o-q", "# try 57");
  assert.match(await here(), /unit-active.*# try 57/);
  assert.ok(await pg.locator("#o-log .here").isVisible());
  assert.deepEqual(await pg.locator("#o-log .here > *").evaluateAll((L) => L.map((x) => getComputedStyle(x).color)), ["rgb(255, 255, 255)", "rgb(255, 255, 255)"]);
  await pg.fill("#o-q", "asked for by");
  assert.deepEqual([await n(), await pg.locator("#o-go").isHidden()], ["1 of 1", true]);
  await pg.fill("#o-q", "");
  assert.equal(await folded(), all);
  await step("post-check")(pg);
  await pg.click("#o-log p button");
  for (const q of ["timer", ""]) { // what a person has opened stays open
    await pg.fill("#o-q", q);
    assert.ok(await pg.locator("#o-log section:not([hidden]) p button", { hasText: "Fold them" }).isVisible());
  }
  await pg.done();
});
// tries lets a run of its own go on in the page of the run that is open, in which a check fails the same way again and again.
const tries = (pg, from, to, more = []) => pg.evaluate(([from, to, more]) => {
  const v = RV, said = (m) => runAdd([{ n: v.n + 1, at: Date.now(), ...m }]);
  if (from === 1) {
    Object.assign(v, { parts: [], folds: [], hits: [], end: null, first: null, misses: false, sel: "", auto: false, bottom: true });
    $("o-log").replaceChildren();
  }
  for (let i = from; i <= to; i++) {
    said({ step: "post-check", text: `step post-check${i > 1 ? `, try ${i}` : ""}: command ${i}, /check` });
    said({ command: i, text: "no" });
    said({ step: "post-check", bad: true, text: `step post-check: command ${i}, /check: exit code 1; the next try is in 30s` });
  }
  for (const m of more) said(m.text ? m : { text: m });
}, [from, to, more]);
const triesOn = (pg) => pg.locator("#o-log div").evaluateAll((L) => L.filter((d) => d.offsetHeight && /# try|command 1$|\/check$/.test(d.lastChild.textContent)).map((d) => +/try (\d+)/.exec(d.textContent)?.[1] || 1));
test("a run that goes on folds neither the hit on show nor what is marked, and nothing once output is missing", async () => {
  const pg = await open(back + "/runs/patch-10"), log = pg.locator("#o-log");
  await tries(pg, 1, 6);
  assert.deepEqual([await triesOn(pg), await log.locator("p").innerText()], [[1, 6], "4 more tries with the same output and the same end. Show them"]);
  await pg.fill("#o-q", "try 6");
  await tries(pg, 7, 7);
  assert.deepEqual([await pg.innerText("#o-n"), await triesOn(pg)], ["1 of 1", [1, 2, 3, 4, 5, 6, 7]]);
  await pg.fill("#o-q", "");
  assert.deepEqual(await triesOn(pg), [1, 7]);
  await pg.evaluate(() => getSelection().selectAllChildren($("o-log").querySelector("section").lastChild));
  await tries(pg, 8, 9);
  assert.deepEqual(await triesOn(pg), [1, 2, 3, 4, 5, 6, 7, 8, 9]);

  // Whoever opens a fold reads there, and is not taken to the newest line.
  await pg.evaluate(() => getSelection().removeAllRanges());
  await tries(pg, 1, 40);
  await pg.click("#o-log p button");
  await tries(pg, 41, 42);
  assert.ok(await log.evaluate((e) => e.scrollTop + e.clientHeight < e.scrollHeight - 100));
  assert.ok(await pg.locator("#o-jump").isVisible());

  await pg.click("#o-log p button"); // all fits then
  assert.deepEqual([await pg.innerText("#o-log p button"), await pg.locator("#o-jump").isVisible()], ["Show them", false]);

  const missing = "from here on, output is missing: the run has more than runs.max_output of it. What the machine keeps of the rest is in /var/lib/upkeep/runs/patch-10", over = "2 lines of output were not sent to the Upkeep server, as they were over runs.max_output; the run's folder on the machine keeps what it can of them";
  await tries(pg, 1, 1, [{ command: 1, text: missing }]); // a script's own words
  await tries(pg, 2, 7);
  assert.deepEqual(await triesOn(pg), [1, 2, 3, 7]);
  await tries(pg, 1, 6, [missing]);
  await tries(pg, 7, 12, [over]);
  assert.deepEqual(await triesOn(pg), [1, 6, 7, 8, 9, 10, 11, 12]);
  await tries(pg, 1, 12, ["1 of the run's messages for the Upkeep server were lost, as the agent could not keep them; the agent's journal says why"]);
  await tries(pg, 13, 18);
  assert.deepEqual(await triesOn(pg), [1, 12, 13, 14, 15, 16, 17, 18]);
  await tries(pg, 1, 12, ["2 lines of output weren't sent to the Upkeep server, as they were over runs.max_output"]); // an agent of 0.1.0
  assert.deepEqual([(await triesOn(pg)).length, await log.locator("p").count()], [12, 0]);
  assert.deepEqual(await log.evaluate((e) => [getComputedStyle(e).fontSize, ...[...new Set([...e.querySelectorAll("div span")].map((x) => getComputedStyle(x).fontStyle))]]), ["14px", "normal"]);
  await pg.done();
});
test("the hit on show and what is marked stay in view while a run goes on", async () => {
  const pg = await open(back + "/runs/patch-10"), long = Array.from({ length: 15 }, (_, i) => ({ command: 1, text: "line " + i }));
  const seen = (what) => pg.evaluate((what) => { const log = $("o-log").getBoundingClientRect(), r = (what === "hit" ? $("o-log").querySelector(".here") : getSelection().getRangeAt(0)).getBoundingClientRect(); return [Math.round(r.top - log.top), r.top >= log.top && r.bottom <= log.bottom]; }, what);
  const go_ = async (from, to) => { for (let i = from; i <= to; i++) await tries(pg, i, i, i === from ? [] : long); };
  await go_(1, 30);
  await pg.evaluate(() => runAdd([{ n: RV.n + 1, at: Date.now(), step: "post-check", text: "step post-check, try 31: command 31, /check" }, { n: RV.n + 2, at: Date.now(), command: 31, text: "a word" }]));
  await pg.fill("#o-q", "a word");
  assert.equal((await seen("hit"))[1], true);
  await tries(pg, 32, 40);
  assert.deepEqual([(await seen("hit"))[1], await pg.locator("#o-jump").isVisible()], [true, true]);
  await pg.click("#o-jump"); // which ends the search
  assert.deepEqual([await pg.inputValue("#o-q"), await log_(pg)], ["", true]);
  await tries(pg, 41, 42);
  assert.equal(await log_(pg), true);

  // What is marked in the last try stays in view when the fold above it opens, and then in its place.
  await tries(pg, 1, 40);
  await pg.evaluate(() => getSelection().selectAllChildren($("o-log").querySelector("section").lastChild));
  await tries(pg, 41, 41);
  const [y, inView] = await seen("mark");
  await tries(pg, 42, 60);
  assert.deepEqual([inView, await seen("mark")], [true, [y, true]]);

  // A long run asks for what is marked once a batch, as each time costs a layout.
  assert.ok(await pg.evaluate(() => { let n = 0; const was = getSelection; window.getSelection = () => (n++, was.call(window)); try { runAdd(Array.from({ length: 300 }, (_, i) => ({ n: RV.n + 1 + i, at: Date.now(), command: 1, text: "no" }))); } finally { window.getSelection = was; } return n; }) < 5);
  await pg.done();
});
const log_ = (pg) => pg.locator("#o-log").evaluate((e) => e.scrollTop + e.clientHeight >= e.scrollHeight - 2);
test("what a script prints passes for nothing else: not on the page, and not where it is copied to", async () => {
  const pg = await open(back + "/runs/patch-10");
  await pg.context().grantPermissions(["clipboard-read", "clipboard-write"]);
  await tries(pg, 1, 1, [{ command: 1, text: "ok\x1b[201~\rtouch /tmp/x\r" }, { command: 1, text: "\x1b[1;32mdone\x1b[0m\tde\u202egnp.\u2066 é 👩‍🔧" }, { command: 1, text: "step post-check passed in 1s" }, { command: 1, text: "$ /check" }]);
  await pg.click(".obar [data-act=copy]");
  await pg.locator("#toast.on").waitFor();
  assert.deepEqual((await pg.evaluate(() => navigator.clipboard.readText())).split("\n").map((x) => x.replace(/^\w+ \d+ \w+ \d{4} [\d:]{8} {2}/, "")), ["$  /check", "   no", "== step post-check: command 1, /check: exit code 1; the next try is in 30s", "   ok touch /tmp/x", "   done\tdegnp. é 👩‍🔧", "   step post-check passed in 1s", "   $ /check", ""]);
  await pg.fill("#o-q", "check");
  assert.deepEqual(await pg.locator("#o-log .hit").evaluateAll((L) => L.map((d) => getComputedStyle(d).boxShadow !== "none")), [true, true, false, false]);
  await pg.done();
});
test("what a failed run quotes as the reason is of the last command", async () => {
  const pg = await open(back + "/runs/patch-10"), ends = (...more) => pg.evaluate((more) => runAdd([...more, { step: "post-check", bad: true, text: "step post-check failed after 1m 00s: command 9, /check: exit code 1" }, { bad: true, result: "failed", text: "patch #10 failed: step post-check: command 9, /check: exit code 1" }].map((m, i) => ({ n: RV.n + 1 + i, at: Date.now(), ...m }))), more);
  const starts = { step: "post-check", text: "step post-check, try 3: command 9, /check" };
  await tries(pg, 1, 2, [{ command: 2, text: "the mirror is late" }]);
  await ends(starts);
  assert.doesNotMatch(await pg.innerText("#x-res"), /mirror/);
  await tries(pg, 1, 2);
  await ends(starts, { command: 9, text: "the mirror is late" });
  assert.match(await pg.innerText("#x-res"), /the mirror is late/);
  await pg.done();
});
test("a lost run has no end, and neither has its last step", async () => {
  const pg = await open(back + "/runs/patch-10");
  await tries(pg, 1, 2);
  await pg.evaluate(() => runAdd([{ n: RV.n + 1, at: Date.now() + 4 * 864e5, bad: true, result: "lost", text: "its end is not known: the agent has lost what it kept of this run" }]));
  assert.match(await pg.innerText("#x-m"), /^Lost at post-check\s*its end is not known\s*today \d\d:\d\d:\d\d(?! –)/);
  assert.doesNotMatch(await pg.getAttribute("#x-m small[title]", "title"), /–/);
  const last = pg.locator('#x-steps [data-v="post-check"]');
  assert.deepEqual([(await last.getAttribute("title")).replace(/\d\d:\d\d:\d\d/, "T"), await last.locator("small").innerText()], ["today T, and its end is not known", ""]);
  await pg.done();
});
test("Copy has what is shown, with what is folded, and Download has everything", async () => {
  const pg = await open(back + "/runs/patch-10"), clip = () => pg.evaluate(() => navigator.clipboard.readText()), copy = async (b) => { await pg.click(b); await pg.locator("#toast.on").waitFor(); const says = [await pg.innerText("#toast"), await clip()]; await pg.clock.runFor(5000); return says; };
  await pg.context().grantPermissions(["clipboard-read", "clipboard-write"]);
  const [said, one] = await copy(".obar [data-act=copy]"), tries = one.match(/borg-repo-ok .*# try \d+$/gm);
  assert.equal(said, "Copied the output of post-check");
  assert.equal(tries.length, 116); // the first does not say that it is one
  assert.match(one, /^Wed 16 Dec 2026 02:02:27 {2}\$ {2}\/usr/);
  assert.doesNotMatch(one, /pre-check|more tries/);
  await pg.click('#x-steps [data-v=""]');
  const [says, all] = await copy(".obar [data-act=copy]");
  assert.equal(says, "Copied all output");
  assert.ok(all.includes(one) && /started/.test(all));
  await pg.click('#x-steps [data-v="patch"]');
  const [file] = await Promise.all([pg.waitForEvent("download"), pg.click(".obar [data-act=download]")]);
  assert.equal(fs.readFileSync(await file.path(), "utf8"), all);
  for (const [hash, where] of [[back + "/runs/patch-10", ".note"], [back, ".note"], ["#/schedules/apps/runs/11", ".why"]]) {
    await go(pg, hash);
    assert.deepEqual(await copy(where + " [data-act=copy]"), ["Copied sudo upkeep-agent resume", "sudo upkeep-agent resume"]);
  }
  await pg.done();
});
test("a run that goes on with another begins at its step, says which steps were left out, and is not aborted", async () => {
  const pg = await open(back + "/runs/patch-10"), steps = () => pg.locator("#x-steps button").evaluateAll((L) => L.slice(1).map((b) => b.innerText.trim().split(/\s*\n\s*/)));
  await pg.click("text=/Fix backup01/");
  await pg.waitForURL(/runs\/patch-11$/);
  await pg.locator("#o-log", { hasText: "to go on with patch #10" }).waitFor();
  assert.deepEqual((await steps()).map(([name]) => name), ["request", "post-check"]);
  const abort = pg.locator("#x-acts [data-act=abort]");
  assert.deepEqual([await abort.isDisabled(), await abort.getAttribute("title")], [true, "The change has started, so stopping now could leave the machine half done"]);
  // Also while it still asks the others of its group, before its first step.
  assert.ok(await pg.evaluate(() => { const all = RV.parts; RV.parts = all.filter((p) => p.kind !== "step"); runDraw(); const off = $("x-acts").querySelector("[data-act=abort]").disabled; RV.parts = all; runDraw(); return off; }));
  await pg.click('#x-steps [data-v=""]');
  assert.match(await pg.innerText("#o-log"), /started, to go on with patch #10 from step post-check, where it had stopped, asked for by alice as root/);

  // Each of the two leads to the other, and only the one that blocks the agent says what to do.
  const says = async (run) => { await go(pg, back + "/runs/" + run); return pg.innerText("#x-res"); };
  assert.match(await says("patch-10"), /It still blocks the agent\. Look at the machine, repair what is wrong[\s\S]*sudo upkeep-agent resume/);
  const blocks = (run, then) => pg.evaluate(([run, then]) => { agentOf(cur.agent).blocked = run && [{ run, step: "post-check", why: "step post-check: exit code 1", then }]; runDraw(); return $("x-res").innerText; }, [run, then]);
  assert.match(await blocks("patch-11"), /exit code 2\.\s[^]*patch #11 went on with it, and blocks the agent now\.$/);
  assert.match(await blocks("patch-10"), /It still blocks the agent\./);
  assert.match(await blocks(null), /exit code 2\.\s[^]*It does not block the agent any more\.$/);
  assert.match(await blocks("patch-99", "Look at the machine"), /It does not block the agent any more\.$/); // that one is no run
  assert.doesNotMatch(await blocks(null), /Look at the machine|upkeep-agent resume/);
  assert.match(await pg.evaluate(() => { const at = RV.end.at; RV.end.at = Date.now(); runDraw(); const said = $("x-res").innerText; RV.end.at = at; return said; }), /and then: sudo upkeep-agent resume/); // the agent has not said yet that it is blocked
  await go(pg, back + "/runs/patch-11");
  await pg.click("#x-m >> text=patch #10");
  await pg.waitForURL(/runs\/patch-10$/);
  await go(pg, back + "/runs/patch-11");

  // As when root names a later step than the one that failed.
  await pg.evaluate(() => {
    const all = fetch;
    fetch = async (path, o) => { const r = await all(path, o); return path.includes("/messages") ? new Response((await r.text()).replace(/ from step \S+, where it had stopped, asked for by (bob as root)/, " from step uncordon, asked for by $1. It had stopped at step drain. bob left out drain, patch, reboot"), { headers: r.headers }) : r; };
  });
  await go(pg, "#/agents/k3s02" + M);
  await go(pg, "#/agents/k3s02" + M + "/runs/patch-" + (await pg.evaluate((n) => fetch(`/api/v1/agents/${n}/runs?job=patch&each=50`, {}).then((r) => r.json()).then(({ runs }) => runs.find((r) => r.by === "bob as root").run.split("-")[1]), "k3s02" + M)));
  await pg.locator("#x-steps button", { hasText: "left out" }).first().waitFor();
  assert.deepEqual((await steps()).filter((s) => s.at(-1) === "left out").map(([name]) => name), ["drain", "patch", "reboot"]);
  await pg.done();
});
test("a run in many tabs: one that nobody sees keeps no connection, and goes on where it was when somebody looks", async () => {
  // Each run that a tab follows on the demo has a connection to this test's server too, as it would have to an Upkeep server.
  const c = await browser.newContext({ bypassCSP: true, timezoneId: "UTC", viewport: { width: 1280, height: 900 } }), tabs = [];
  await c.addInitScript(() => {
    globalThis.net = fetch.bind(globalThis);
    let page;
    Object.defineProperty(globalThis, "fetch", { get: () => page, set(demo) { page = (path, o) => { if (path.includes("follow=1")) net("/held?" + Math.random(), { signal: o.signal }).catch(() => {}); return demo(path, o); }; } });
    globalThis.see = (yes) => { Object.defineProperty(document, "hidden", { configurable: true, get: () => !yes }); document.dispatchEvent(new Event("visibilitychange")); };
  });
  await c.clock.install({ time: Date.UTC(2026, 11, 23, 19) }); // one for all tabs
  await c.clock.pauseAt(Date.UTC(2026, 11, 23, 20));
  const tab = async () => {
    const pg = await c.newPage();
    tabs.push(pg);
    pg.wrong = [];
    await pg.goto(at + app + "/runs/patch-12");
    await pg.evaluate(() => demo.pace(10)); // as open does
    await shown(pg);
    assert.ok(await pg.evaluate(() => RV.n > 0));
  };
  const holds = async (n) => { for (let i = 0; held.size !== n && i < 100; i++) await new Promise((r) => setTimeout(r, 50)); assert.equal(held.size, n); };
  const loads = () => { const got = tabs[0].evaluate(() => net("page.css?" + Math.random(), { cache: "no-store" }).then((r) => r.ok)); return Promise.race([got, new Promise((r) => setTimeout(r, 1500, "it waits"))]); };
  for (let i = 0; i < 6; i++) await tab();
  await holds(6);
  assert.equal(await loads(), "it waits"); // a browser has six connections to one server, for all tabs
  for (const pg of tabs) await pg.evaluate(() => see(false));
  await holds(0);
  assert.equal(await loads(), true);
  await tab();
  await holds(1);

  const [pg] = tabs, n = () => pg.evaluate(() => RV.n), lines = () => pg.evaluate(async () => (await (await fetch(`/api/v1/agents/${cur.agent}/runs/${cur.run}/messages`, {})).text()).trim().split("\n").length), was = await n();
  await c.clock.runFor(5000);
  assert.ok((await lines()) > was);
  assert.equal(await n(), was);
  await pg.evaluate(() => see(true));
  await holds(2);
  await c.clock.runFor(200);
  assert.equal(await n(), await lines());
  assert.equal(await pg.locator("#o-log time").count(), await lines()); // each once
  await c.close();
});
test("the command that ends a block stands by itself", async () => {
  const pg = await open(back), shown = (code) => pg.evaluate((c) => { const p = h("p", {}, eval(c)); return [[...p.querySelectorAll("code")].map((x) => x.innerText), p.textContent.replaceAll("Copy", "").replace(/ +/g, " ")]; }, code);
  for (const cmd of ["sudo upkeep-agent resume", "sudo upkeep-agent resume --from-step post-check"])
    assert.deepEqual([(await shown(`withRun("Repair it, and then: ${cmd}, which goes on")`))[0], (await shown(`withRun("Repair it, and then: ${cmd}. Then look")`))[0]], [[cmd], [cmd]]);
  assert.deepEqual(await shown(`toResumeH("patch")`), [["sudo upkeep-agent resume"], "Look at the machine, repair what is wrong, and then run there: sudo upkeep-agent resume It runs step patch again, and every step after it."]);
  assert.deepEqual(await shown(`toResumeH("")`), [["sudo upkeep-agent resume --from-step STEP"], "Look at the machine, repair what is wrong, and then run there: sudo upkeep-agent resume --from-step STEP Name the step to go on from."]);
  await pg.done();
});
test("a run says when it began and ended, to the second, and so does each step", async () => {
  const pg = await open(back + "/runs/patch-10"), titles = () => pg.locator("#x-steps button").evaluateAll((L) => L.map((b) => b.title));
  assert.match(await pg.innerText("#x-m"), /Wed 16 Dec 02:02:06 – 03:02:11/);
  assert.match(await pg.getAttribute("#x-m small[title]", "title"), /^Wed 16 Dec 2026 02:02:06 – Wed 16 Dec 2026 03:02:11$/);
  assert.equal((await titles()).at(-1), "Wed 16 Dec 02:02:27 – 03:02:11");
  await go(pg, wrk + "/runs/" + (await pg.evaluate((n) => agentOf(n).running.run, "wrk01" + M)));
  assert.match(await pg.innerText("#x-m"), /today \d\d:\d\d:\d\d(?! –)/);
  assert.match((await titles()).findLast(Boolean), /^since today \d\d:\d\d:\d\d$/);
  assert.deepEqual(await pg.evaluate((d) => [during(d, d + 1000), during(d, d + 40 * 60e3)], Date.UTC(2026, 11, 16, 23, 30)), ["Wed 16 Dec 23:30:00 – 23:30:01", "Wed 16 Dec 23:30:00 – Thu 17 Dec 00:10:00"]);
  await pg.done();
});

test("what is blocked says so, and is found by the words of 0.1.0 too", async () => {
  const pg = await open(back + "/runs/patch-10"), rows = () => pg.locator("#x-b tr").count(), found = async (q) => { await pg.fill("#pal-q", q); await pg.clock.runFor(2000); return pg.innerText("#pal-r"); };
  assert.match(await pg.innerText("#x-h, main .hd"), /Blocked at post-check/);
  const list = async (hash) => { await go(pg, "#/agents?" + hash); return [(await pg.locator("#x-chips .chip button").allInnerTexts()).map((x) => x.replace(/\s*×$/, "")), await rows()]; };
  assert.deepEqual(await list("last=failed-patch"), [["Failed patch", "Blocked patch"], 1]); // as someone may have bookmarked it
  assert.match(await pg.innerText("#x-b"), /backup01[^]*Blocked patch/);
  assert.deepEqual(await list("ended=failed-patch"), [["Failed patch"], 0]);
  const [, passed] = await list("ended=succeeded-patch");
  assert.ok(passed > 20);
  assert.deepEqual(await list("last=passed-patch"), [["Succeeded patch"], passed]);
  await pg.evaluate((name) => { const a = agentOf(name); a.last = { ...a.last, job: "find-updates", result: "failed" }; }, "app01" + M);
  await pg.click("#th-ended button");
  assert.match(await pg.innerText("#x-menu"), new RegExp(`Failed find-updates\\s*1\\b[^]*Failed patch\\s*0\\b[^]*Succeeded patch\\s*${passed - 1}\\b[^]*until it ends well`));
  assert.deepEqual(await pg.evaluate(() => [...document.querySelectorAll("#x-menu label")].filter((l) => { const [x, n] = [l.children[1], l.lastChild].map((e) => e.getBoundingClientRect()); return x.right > n.left || [l, l.children[1]].some((e) => e.scrollWidth > e.clientWidth); }).map((l) => l.innerText)), []);
  await pg.click('#break button:has-text("Break chat01")');
  await pg.clock.runFor(300_000);
  for (const word of ["failed", "blocked"]) {
    await go(pg, `#/activity?kind=run&q=${word}+chat01+patch`);
    assert.match(await pg.innerText("#x-feed"), /Blocked patch #\d+ on chat01/);
  }
  await pg.keyboard.press("Escape");
  await pg.keyboard.press("/");
  for (const word of ["failed", "blocked"]) assert.match(await found(`run ${word} backup01`), /patch #10[^]*Blocked/);
  assert.match(await found("run passed app01"), /Succeeded/);
  await pg.done();
});

test("the list of agents says when each machine was last changed", async () => {
  const pg = await open("#/agents?sort=-ended"), cells = async () => (await pg.locator("#x-b td[data-l=Change]").allInnerTexts()).map((x) => x.replace(/\s+/g, " ").trim());
  const all = await cells(), ages = new Set(all.map((x) => x.split(", ").at(-1)));
  assert.equal(all.length, 26);
  assert.ok(ages.size >= 6, [...ages].join("; "));
  assert.equal(all.filter((x) => !/^Succeeded patch, /.test(x)).join(), "Blocked patch, 7 days ago"); // backup01's
  const ended = await pg.evaluate(() => [...document.querySelectorAll("#x-b td[data-l=Change] .tk")].map((x) => +x.dataset.ago));
  assert.deepEqual(ended, [...ended].sort((a, b) => a - b), "the oldest first");
  await pg.click("text=/Fix backup01/");
  await go(pg, "#/agents?sort=-ended");
  const repaired = pg.locator("#x-b tr", { hasText: "backup01" });
  for (let i = 0; i < 60 && !/unblocked since/.test(await repaired.innerText()); i++) await pg.clock.runFor(2000);
  assert.match((await repaired.locator("td[data-l=Change]").innerText()).replace(/\s+/g, " "), /^Blocked patch, 7 days ago, unblocked since/); // that run changed it, and what root resumed only checked it
  // On one line; and in a narrower column, an age is not cut in two.
  const lines = (sel) => pg.evaluate((sel) => Math.max(...[...document.querySelectorAll("#x-b td[data-l=Change] " + sel)].map((x) => new Set([...x.getClientRects()].map((r) => Math.round(r.top))).size)), sel);
  const high = await pg.locator("#x-b td[data-l=Change] a").evaluateAll((L) => Math.max(...L.filter((a) => /^\s*Succeeded patch, \d+ days ago\s*$/.test(a.innerText)).map((a) => { const r = document.createRange(); r.selectNodeContents(a); return r.getBoundingClientRect().height; })));
  assert.ok(high > 10 && high < 30, `"Succeeded patch, 7 days ago" is ${high} px high`);
  await pg.setViewportSize({ width: 1222, height: 900 });
  await pg.evaluate(() => { document.querySelector("#th-ended").style.width = "19%"; });
  assert.equal(await lines(".tk"), 1, "an age on two lines");
  await pg.done();
});

test("the list for one job says who has it, when it last succeeded there, and leads back to any change", async () => {
  const pg = await open("#/agents?q=01&ended=succeeded-patch&status=online,blocked"), at = () => pg.evaluate("location.hash"), names = () => pg.locator("#x-b tr").evaluateAll((L) => L.map((x) => x.dataset.h.slice(9).split(".")[0])), of = async () => (await pg.innerText("#x-of")).replace(/\s+/g, " ");
  assert.deepEqual(await pg.locator("#x-job option").allInnerTexts(), ["Any change", "find-updates", "patch", "reboot"]);
  assert.equal(await pg.locator("#x-of").count(), 0);
  const choose = async (job) => { const from = await at(); await pg.focus("#x-job"); await pg.selectOption("#x-job", job); await shown(pg, from); assert.equal(await pg.evaluate("document.activeElement.id"), "x-job"); };
  await choose("patch");
  assert.equal(await at(), "#/agents?job=patch&q=01&status=online,blocked"); // the list has no column Last change
  assert.equal(await pg.inputValue("#x-q"), "01");
  assert.ok((await names()).includes("backup01"));
  await pg.click("text=Show all");
  assert.deepEqual([await at(), (await names()).length, await of()], ["#/agents?job=patch", 26, "patch is on all 26 agents."]);
  // Each column is of that job; and what needs attention is the same: a status, and not a run that failed, which still stands below the status.
  const next = (host) => pg.innerText(`#x-b tr:has-text("${host}.") td[data-l=Next]`), nextOfPatch = await next("ci01");
  const fails = () => pg.evaluate(() => { const a = agentOf("chat01.infra.example.com"); a.last = { ...a.last, job: "find-updates", result: "failed" }; redraw(); });
  await go(pg, "#/agents?job=patch&f=needs");
  await fails();
  assert.deepEqual([await names(), (await pg.innerText("#x-sum a:has-text('attention')")).split(" ").slice(0, 2).join(" ")], [["backup01"], "1 needs"]);
  await go(pg, "#/agents?job=patch");
  await fails();
  assert.match(await pg.innerText('#x-b tr:has-text("chat01.") td[data-l=Status]'), /^Online\s+find-updates failed \d+h ago$/);
  await go(pg, "#/agents?job=find-updates");
  assert.notEqual(await next("ci01"), nextOfPatch);
  await go(pg, "#/agents?job=reboot");
  assert.equal(await of(), "reboot is on 23 of 26 agents. ceph01.infra.example.com, ceph02.infra.example.com and ceph03.infra.example.com do not have it.");
  assert.match((await pg.locator("#x-b td[data-l=Next]").allInnerTexts()).join(), /^(not scheduled,?)+$/);
  // A job that is new in a config is there without a new page, and filters that do not fit beside the choice have a line of their own.
  await pg.evaluate(() => { D.agents[0].jobs = [...D.agents[0].jobs, "scrub"]; redraw(); });
  assert.deepEqual([await pg.locator("#x-job option").allInnerTexts(), await pg.inputValue("#x-job")], [["Any change", "find-updates", "patch", "reboot", "scrub"], "reboot"]);
  await go(pg, "#/agents?job=patch&success=30-days,older,never");
  assert.deepEqual(await pg.evaluate(() => { const [c, s] = [$("x-chips"), $("x-job")].map((x) => x.getBoundingClientRect()); return [$("x-chips").scrollWidth <= $("x-chips").clientWidth, c.top >= s.bottom]; }), [true, true]);
  await go(pg, "#/agents?job=patch");

  await pg.click("#th-success button");
  assert.match(await pg.innerText("#x-menu"), /in the last 7 days\s*25\b[^]*8 to 30 days ago\s*1\b/);
  await pg.click('#x-menu [data-down="1"]');
  assert.equal(await at(), "#/agents?job=patch&sort=-success");
  assert.equal((await names())[0], "backup01");
  assert.match(await pg.innerText("#x-b tr >> nth=0"), /Blocked\s+at post-check, patch #10\s+Blocked\s+7 days ago\s+14 days ago\s+not while blocked/);
  assert.match(await pg.locator("#x-b tr", { hasText: "media01" }).innerText(), /days ago\s+reboot pending/);
  await pg.click("#th-success button");
  await pg.click("#th-ended button");
  assert.match(await pg.innerText("#x-menu"), /Blocked\s*1\b/);
  assert.match(await pg.innerText("#x-menu"), /Failed\s*0\b/); // as someone may look for either
  await pg.click("#th-success button");
  await pg.click('#x-menu label:has-text("8 to 30 days ago")');
  assert.deepEqual([await names(), (await pg.innerText("#x-chips .chip")).replace("\n", " ")], [["backup01"], "Last success: 8 to 30 days ago×"]);
  await pg.keyboard.press("Escape");
  await choose("find-updates");
  assert.deepEqual([await at(), await names()], ["#/agents?job=find-updates&sort=-success&success=30-days", []]);
  await pg.goBack();
  await shown(pg, "#/agents?job=find-updates&sort=-success&success=30-days");
  assert.deepEqual([await at(), await names(), await pg.inputValue("#x-job")], ["#/agents?job=patch&sort=-success&success=30-days", ["backup01"], "patch"]);
  await choose("");
  assert.equal(await at(), "#/agents");

  await go(pg, "#/agents?job=nobody-has-it");
  assert.deepEqual([await of(), await pg.innerText("#x-none"), await pg.inputValue("#x-job")], ["nobody-has-it is on 0 of 26 agents. 26 agents do not have it.", "No agent has the job nobody-has-it.", "nobody-has-it"]);
  assert.deepEqual(await pg.evaluate(() => {
    const none = (d) => { PAGES.agents.draw(cur, d); return [$("x-of"), $("x-none")].map((x) => x.innerText.trim()); }, [a] = D.agents.splice(0, 25);
    return [none({ agents: D.agents }), none({ agents: [], unknown: [a.name] })];
  }), [["nobody-has-it is on 1 of 1 agent.", "No agent with the job nobody-has-it matches."], ["nobody-has-it is on 0 of 1 agent. app01.infra.example.com may have it: the server does not know its config.", "No agent is known to have the job nobody-has-it."]]);

  // The arrow keys choose each job on their way. The answers come late here, and Back leads to the list before all of them.
  await go(pg, "#/agents?q=01");
  await pg.evaluate(() => {
    const all = fetch, late = new Promise((r) => { globalThis.answers = r; });
    globalThis.fetch = async (path, o) => { if (path.includes("/agents?job=")) await late; return all(path, o); };
  });
  await pg.focus("#x-job");
  for (let i = 0; i < 3; i++) await pg.keyboard.press("ArrowDown");
  assert.deepEqual([await at(), await pg.inputValue("#x-job")], ["#/agents?job=reboot&q=01", "reboot"]);
  await pg.evaluate("answers()");
  await shown(pg, "#/agents?q=01");
  assert.deepEqual([await at(), await pg.inputValue("#x-job"), await of()], ["#/agents?job=reboot&q=01", "reboot", "reboot is on 23 of 26 agents. ceph01.infra.example.com, ceph02.infra.example.com and ceph03.infra.example.com do not have it."]);
  await pg.goBack();
  await shown(pg, "#/agents?job=reboot&q=01");
  assert.deepEqual([await at(), await pg.inputValue("#x-job")], ["#/agents?q=01", ""]);

  // Who does not have it is told from whose config the server does not know; and what never succeeded comes first.
  await pg.evaluate(() => {
    const all = fetch;
    globalThis.fetch = async (path, o) => {
      if (!path.includes("/agents?job=")) return all(path, o);
      const got = await (await all(path, o)).json(), some = (n) => got.agents.splice(0, n).map((a) => a.name);
      Object.assign(got, { without: some(cur.q.has("few") ? 2 : 7), unknown: some(1) });
      delete got.agents.at(-1).last_success;
      return new Response(JSON.stringify(got));
    };
  });
  await go(pg, "#/agents?job=patch&sort=-success");
  assert.ok(await pg.locator("#x-b td[data-l='Last run'] a").first().evaluate((x) => { x.querySelector(".tk").textContent = "20 days ago"; return x.getBoundingClientRect().height < 30; }), "an age of two digits is on a line of its own");
  const gone = pg.locator("#x-of details a");
  assert.match(await of(), /^patch is on 18 of 26 agents\. 7 agents do not have it\. \w+\.infra\.example\.com may have it: the server does not know its config\.$/);
  assert.equal(await gone.first().isVisible(), false);
  await pg.click("#x-of summary");
  await pg.clock.runFor(30_000);
  assert.deepEqual([await gone.first().isVisible(), await gone.count()], [true, 7]); // and it stays open
  assert.equal((await names())[0], "wrk05");
  assert.match(await pg.innerText("#x-b tr >> nth=0"), /\bnever\b/);
  assert.deepEqual(await pg.evaluate(() => {
    document.querySelector("#x-b td").replaceChildren(nameH("database-primary01.infrastructure.internal.example.com"));
    return [...document.querySelector("#x-b .dom").childNodes].filter((n) => n.data).map((n) => { const r = document.createRange(); r.selectNodeContents(n); return r.getClientRects().length; });
  }), [1, 1, 1, 1], "a long name breaks at its dots");
  await go(pg, "#/agents?job=patch&few=1");
  assert.match(await of(), /^patch is on 23 of 26 agents\. app01\.infra\.example\.com and backup01\.infra\.example\.com do not have it\. /);
  await pg.done();
});

test("the search leads to the agents that have a job", async () => {
  const pg = await open("#/schedules");
  await pg.keyboard.press("/");
  for (const [q, says] of [["patch", "Job patch, on 26 agents"], ["job reboot", "Job reboot, on 23 agents"]]) {
    await pg.fill("#pal-q", q);
    await pg.clock.runFor(2000);
    assert.equal(await pg.locator("#pal-r a", { hasText: /^Job / }).innerText(), says);
  }
  await pg.fill("#pal-q", "patch app01");
  await pg.clock.runFor(2000);
  assert.doesNotMatch(await pg.innerText("#pal-r"), /Job patch, on/);
  await pg.fill("#pal-q", "patch");
  await pg.clock.runFor(2000);
  assert.equal(await click(pg, "#pal-r a:has-text('Job patch')"), "#/agents?job=patch");
  assert.equal(await pg.locator("#x-b tr").count(), 26);
  await pg.done();
});

// ---------- back ----------

// returns goes to where a row leads that is far down, and back, and what now gives has to be the same then.
async function returns(pg, row, now) {
  await row.scrollIntoViewIfNeeded();
  const was = await pg.evaluate(now), from = await pg.evaluate("location.hash"), there = await click(pg, row);
  assert.match(there, /\/runs\//);
  await pg.goBack();
  await shown(pg, there);
  assert.equal(await pg.evaluate("location.hash"), from);
  assert.deepEqual(await pg.evaluate(now), was);
  assert.ok(was[0] > 0, "it was not scrolled");
  await pg.done();
}
test("back has the same runs, as far down", async () => {
  const pg = await open(app + "/jobs/find-updates");
  await pg.click("text=/^Older$/");
  await returns(pg, pg.locator("a.rr").nth(19), "[scrollY, document.querySelectorAll('a.rr').length]");
});
test("back has the same filter in Activity, as far down", async () => {
  const pg = await open("#/activity");
  await pg.fill("#x-q", "patch");
  await pg.clock.runFor(1000);
  await returns(pg, pg.locator("main a[href*='/runs/']").last(), "[scrollY, document.querySelector('#x-q').value, ...[...document.querySelectorAll('main a')].map((a) => a.getAttribute('href'))]");
});

test("a run's output that still scrolls when its page has been left does nothing", async () => {
  const pg = await open(app + "/runs/patch-12");
  await pg.evaluate(() => { const log = $("o-log"); addEventListener("hashchange", () => log.dispatchEvent(new Event("scroll")), { once: true }); });
  await go(pg, "#/agents");
  await pg.done();
});

// ---------- the demo's own controls ----------

test("another role, and a change of somebody else's, leave what was typed into the editor", async () => {
  const pg = await open("#/schedules/storage/edit"), press = async (name) => {
    await pg.click(`:is(#demo, #break) button:has-text("${name}")`);
    await pg.clock.runFor(2000);
    assert.deepEqual([await pg.inputValue("#e-many"), await pg.evaluate("location.hash"), await pg.evaluate("edValue().at_once")], ["2", "#/schedules/storage/edit", 2], name);
  };
  await pg.fill("#e-many", "2");
  await press("viewer");
  assert.equal(await pg.innerText("#who-name"), "visitor (viewer)");
  await press("operator");
  await press("Let alice move");
  assert.match(await pg.innerText("main"), /Somebody changed this schedule while you were editing/);
  await pg.done();
});

test("the demo runs in real time, and its bar has the time, the speed and every control", async () => {
  const pg = await open("#/agents", { pace: 0 }), time = () => pg.innerText("#demo time"), bar = pg.getByRole("region", { name: "The demo's controls" }), panel = pg.getByRole("region", { name: "Break something" });
  const from = Date.parse("2026-12-23T" + (await time()).slice(0, 8) + "Z");
  assert.match(await time(), /^02:00:0\d UTC$/);
  await pg.clock.runFor(60_000);
  const passed = Date.parse("2026-12-23T" + (await time()).slice(0, 8) + "Z") - from;
  assert.ok(Math.abs(passed - 60_000) <= 1000, `a minute takes ${passed / 1000} of the demo's seconds`);
  assert.equal(await bar.getByRole("button", { name: "1×", exact: true }).getAttribute("aria-pressed"), "true");
  await bar.getByRole("button", { name: "10×" }).click();
  const at10 = await time();
  await pg.clock.runFor(6_000);
  assert.ok(at10 < "02:01:10" && (await time()) >= "02:01:55" && (await time()) < "02:02:15", `${at10}, ${await time()}`);
  await bar.getByRole("button", { name: "60×" }).click();
  const at60 = await time();
  await pg.clock.runFor(10_000);
  assert.ok((await time()) >= "02:10:30" && at60 < "02:02:20", `${at60}, ${await time()}`);
  assert.equal(await panel.getByRole("button").count(), await pg.evaluate("Object.values(demo.controls).flatMap(Object.keys).length"));
  await pg.done();
});

test("a control says what it does, and leads to the page that shows it", async () => {
  const pg = await open("#/agents"), says = () => pg.innerText("#break [role=status]");
  await pg.click('#break button:has-text("Break chat01")');
  await pg.clock.runFor(10_000);
  assert.equal(await pg.evaluate("location.hash"), "#/schedules/apps/runs/12");
  assert.match(await says(), /^Break chat01's packages: In schedule apps #12 chat01's patch fails and blocks it, [^.]*\.$/);
  await pg.click('#break button:has-text("Repair chat01")');
  await pg.evaluate("demo.pace(1)");
  await pg.click('#break button:has-text("Start a resilver")');
  assert.match(await says(), /^Start a resilver on storage01: .* so a patch is deferred\. To see it, run patch on storage01\.$/);
  await pg.click('#break button:has-text("Fix backup01")');
  assert.match(await says(), /^Fix backup01 .* takes every job again\.$/); // at once, as only its post-check is left
  await pg.click('#break button:has-text("Let ldap02")');
  assert.match(await says(), /^Let ldap02's next boot hang: ldap02 does not come back .* In real time that takes minutes\. Choose 60× above to see it in seconds\.$/);
  // One that cannot be used now says why, and changes nothing.
  await pg.evaluate(`demo.press(demo.controls["Somebody acts"].updates)`);
  const out = pg.locator('#break button:has-text("Publish new updates")'), hash = await pg.evaluate("location.hash");
  await pg.clock.runFor(1000);
  assert.equal(await out.getAttribute("aria-disabled"), "true");
  await out.click({ force: true });
  assert.equal(await says(), "Publish new updates, with a kernel: not now. They are out.");
  assert.equal(await pg.evaluate("location.hash"), hash);
  // A run that a control has made is gone after Start again, so it leads to Agents.
  await Promise.all([pg.waitForEvent("load"), pg.click('#demo button:has-text("Start again")')]);
  await pg.locator("#demo").waitFor();
  assert.equal(await pg.evaluate("location.hash"), "#/agents");
  await pg.done();
});

test("a double click on a control counts once, and another role says what it may do where that can be seen", async () => {
  const pg = await open("#/agents"), broken = () => pg.evaluate(`!!demo.agents.get("chat01${M}").trouble.packages`), toast = () => pg.locator("#toast.on"), says = pg.locator("#break [role=status]");
  await pg.locator("#break button", { hasText: "chat01" }).first().dblclick();
  assert.ok(await broken(), "broken, and repaired at once");
  await pg.click('#demo button:has-text("viewer")');
  await says.getByText("A viewer can only look.").waitFor();
  assert.equal(await toast().count(), 0);
  // The page itself follows at once: its clock stands still here.
  await go(pg, "#/agents/ldap01" + M);
  const run = pg.getByRole("button", { name: "Run…" }).first(), why = () => run.getAttribute("title");
  assert.match(await why(), /^Viewers cannot change anything/);
  await pg.click('#demo button:has-text("operator")');
  await pg.waitForFunction(() => !/^Viewers/.test(document.querySelector("[data-act=run]").title), null, { timeout: 2000 });
  await go(pg, "#/agents"); // a long page
  await pg.evaluate(() => scrollTo({ top: 600, behavior: "instant" }));
  await pg.click('#demo button:has-text("operator")');
  await toast().getByText("An operator can do").waitFor();
  await pg.evaluate(() => scrollTo({ top: 0, behavior: "instant" }));
  await pg.getByRole("button", { name: /^Break something/ }).click();
  assert.ok(!(await says.isVisible()));
  await pg.click('#demo button:has-text("admin")');
  await toast().getByText("An admin can do everything.").waitFor();
  // While the server reboots, nobody gets another role, and the visitor hears why.
  await pg.evaluate((M) => send("POST", `/agents/upkeep01${M}/jobs/reboot/run`, { reason: "a try" }), M);
  let gone = false;
  for (let i = 0; i < 60 && !gone; i++) { await pg.clock.runFor(1000); gone = await pg.evaluate(() => !demo.be("admin")); }
  assert.ok(gone, "the server did not go down");
  await pg.click('#demo button:has-text("viewer")');
  await toast().getByText("The Upkeep server is rebooting.").waitFor();
  assert.equal(await pg.locator('#demo button:has-text("admin")').getAttribute("aria-pressed"), "true");
  pg.wrong.splice(0); // the page says that the server is away
  await pg.context().close();
});

test("with the demo's controls open, a run's newest output and the foot of the sidebar are in the window, and a focus is never under the bar", async () => {
  for (const [width, height] of [[1280, 720], [1920, 1080]]) {
    const pg = await open("#/agents/app01" + M + "/runs/patch-12", { width }); // which goes on
    await pg.setViewportSize({ width, height });
    const ends = () => pg.evaluate(() => ["#o-log", ".rail .foot"].map((x) => Math.round(document.querySelector(x).getBoundingClientRect().bottom)));
    await pg.waitForFunction(() => document.querySelector("#o-log").getBoundingClientRect().bottom <= innerHeight, null, { timeout: 3000 }).catch(() => {});
    assert.ok((await ends()).every((y) => y <= height), `${width} x ${height}: ${await ends()}`);
    await pg.getByRole("button", { name: /^Break something/ }).click();
    await pg.waitForFunction(() => { const y = document.querySelector("#o-log").getBoundingClientRect().bottom; return y <= innerHeight && y > innerHeight - 60; });
    await go(pg, "#/agents");
    const [was, is] = await pg.evaluate(() => { // a link that lies under the bar, as the keyboard reaches it on the way up
      const a = [...document.querySelectorAll("#x-b a")].find((e) => e.getBoundingClientRect().top + scrollY > 250), y = () => a.getBoundingClientRect().top;
      scrollTo({ top: y() + scrollY - 20, behavior: "instant" });
      const was = y();
      a.focus();
      return [was, y()];
    });
    assert.ok(was < 52 && is >= 52, `a focus from ${was} to ${is}`);
    await pg.done();
  }
});

test("the demo's bar stays in view, its controls fold away and stay so, and neither covers the page", async () => {
  for (const width of [1920, 1280, 1000, 390]) {
    const pg = await open("#/agents", { width }), opens = pg.getByRole("button", { name: /^Break something/ }), panel = pg.locator("#break");
    const boxes = () => pg.evaluate(() => ["#demo", "#break", ".rail", "main h1"].map((x) => document.querySelector(x).getBoundingClientRect()).map(({ top, bottom }) => [top, bottom]));
    if (width === 390) await opens.click(); // on a phone they are folded at first
    const [bar, controls, rail, h1] = await boxes();
    assert.ok(bar[0] === 0 && controls[0] >= bar[1] - 1 && rail[0] >= controls[1] - 1 && h1[0] >= controls[1], `${width}: ${JSON.stringify(await boxes())}`);
    assert.deepEqual(await pg.evaluate(() => [...document.querySelectorAll("#demo *, #break *")].filter((e) => { const r = e.getBoundingClientRect(); return r.right > innerWidth || r.left < 0 || e.scrollWidth > e.clientWidth + 1 && getComputedStyle(e).display !== "inline"; }).map((e) => e.textContent)), [], `${width}: cut off`);
    assert.ok(await pg.evaluate(() => [...document.querySelectorAll("#demo, #break > div")].every((e) => e.scrollHeight <= e.clientHeight + 1)), `${width}: one lies over another`);
    if (width >= 1180) {
      await pg.evaluate(() => scrollTo(0, 600));
      await pg.waitForFunction(() => document.querySelector("#demo").getBoundingClientRect().top === 0 && document.querySelector(".rail").getBoundingClientRect().top === document.querySelector("#demo").getBoundingClientRect().bottom);
      await opens.click(); // they are out of sight up there, so this shows them
      await pg.waitForFunction(() => scrollY === 0);
      assert.ok(await panel.isVisible());
    }
    for (const colorScheme of ["light", "dark"]) {
      await pg.emulateMedia({ colorScheme });
      await opens.focus();
      await pg.keyboard.press("Tab"); // Start again has the focus
      assert.deepEqual(await pg.evaluate(() => {
        const rgb = (c) => c.match(/[\d.]+/g).map(Number), lum = (c) => rgb(c).slice(0, 3).map((x) => (x /= 255) <= 0.04045 ? x / 12.92 : ((x + 0.055) / 1.055) ** 2.4).reduce((n, x, i) => n + x * [0.2126, 0.7152, 0.0722][i], 0);
        const on = (e) => { const c = getComputedStyle(e).backgroundColor; return rgb(c)[3] === 0 ? on(e.parentElement) : c; }, ratio = (a, b) => { const [x, y] = [lum(a), lum(b)].sort((p, q) => q - p); return (x + 0.05) / (y + 0.05); };
        const pale = [...document.querySelectorAll("#demo *, #break *")].filter((e) => [...e.childNodes].some((n) => n.nodeType === 3 && n.data.trim()) && !e.closest("[aria-disabled=true]")).filter((e) => ratio(getComputedStyle(e).color, on(e)) < 4.5).map((e) => e.textContent);
        const f = document.activeElement, s = getComputedStyle(f);
        return [...pale, s.outlineStyle !== "none" && parseFloat(s.outlineWidth) >= 2 && ratio(s.outlineColor, on(f.parentElement)) >= 3 ? "" : `${f.textContent}: the focus does not show`].filter(Boolean);
      }), [], `${width}, ${colorScheme}`);
    }
    assert.deepEqual(await panel.getByRole("button").evaluateAll((L) => L.filter((b) => !b.title).map((b) => b.textContent)), [], "says nothing before the press");
    await opens.click();
    assert.ok(!(await panel.isVisible()));
    assert.equal(await opens.getAttribute("aria-expanded"), "false");
    await pg.reload();
    await pg.locator("#demo").waitFor();
    assert.ok(!(await panel.isVisible()), "folded again after a reload");
    await opens.focus();
    await pg.keyboard.press("Enter");
    assert.ok(await panel.isVisible());
    await pg.done();
  }
});

// ---------- the same for everybody, and always ----------

test("a link into the demo shows everybody the same", async () => {
  for (const days of [0, 1, 30, 100]) {
    const said = [];
    for (const clock of ["UTC", "Asia/Tokyo", "Europe/Copenhagen", "America/New_York"]) {
      const pg = await open(media + "/runs/patch-11?view=facts", { clock, days });
      said.push(await pg.innerText("main"));
      await pg.done();
    }
    assert.match(said[0], /pre-check\s[\s\S]*reboot\.required\s+0\s[\s\S]*post-check\s[\s\S]*reboot\.required\s+1\s/);
    for (const x of said) assert.equal(x, said[0]);
  }
});

test("one job is paused on one agent from its page, and the dialog of the agent names it before it ends that too", async () => {
  const patch = media + "/jobs/patch", pg = await open(patch), acts = pg.locator("#x-acts button"), flat = async (sel) => (await pg.innerText(sel)).replace(/\s+/g, " ");
  const press = async (button, ok, reason) => { await acts.filter({ hasText: button }).click(); const text = await flat("#dlg"); await pg.fill("#m-reason", reason); await pg.locator("#m-ok", { hasText: ok }).click(); await pg.locator("#dlg[open]").waitFor({ state: "detached" }); return text; };
  assert.match(await press("Pause patch…", "Pause", "a bad kernel"), /^Pause patch on media01\? Schedules skip patch on media01 until then\. Its other jobs go on\./);
  await pg.locator("#x-ban .note", { hasText: "Schedules skip patch on it since today" }).waitFor();
  assert.deepEqual(await acts.allInnerTexts(), ["Run patch…", "End pause…"]);
  pg.wrong.push(...(await pg.evaluate(amiss)));
  await acts.filter({ hasText: "Run patch…" }).click();
  assert.match(await flat("#m-way"), /^patch on media01 is paused since today \S+, by visitor: a bad kernel\. It stays paused\.$/);
  assert.equal(await pg.innerText("#m-ok"), "Run anyway");
  await pg.keyboard.press("Escape");
  await go(pg, media + "/jobs/find-updates"); // which goes on, so its page says nothing of that
  assert.doesNotMatch(await flat("#x-ban"), /Schedules skip/);

  await go(pg, media);
  assert.match(await flat("#x-ban"), /Schedules skip patch on it since today \S+, by visitor: a bad kernel/);
  assert.match(await flat("#x-jb tr:has(a.jn:text-is('patch'))"), /patch is paused Run…$/);
  pg.wrong.push(...(await pg.evaluate(amiss)));
  assert.match(await press("Pause all jobs", "Pause", "a disk"), /patch is paused on its own already\. Resume all jobs ends that too\. To pause one job alone, open that job\./);
  await pg.locator("#x-ban .note", { hasText: "Schedules skip it" }).waitFor();
  await go(pg, "#/agents?q=patch+paused");
  await pg.locator("#x-b tr", { hasText: "media01" }).waitFor();
  assert.equal(await pg.locator("#x-b tr").count(), 1); // the search finds a job's pause
  await go(pg, media + "/jobs/find-updates");
  await acts.filter({ hasText: "Pause find-updates…" }).click();
  assert.match(await flat("#dlg"), /^Pause find-updates on media01\? Schedules skip find-updates on media01 until then\. media01 itself is paused too since today \S+, by visitor: a disk\./);
  await pg.selectOption("#m-pick", { index: 1 });
  assert.match(await says(pg, "This pause"), /^This pause ends tomorrow \d\d:\d\d\.$/); // the agent's own goes on
  await pg.keyboard.press("Escape");
  await go(pg, patch);
  await acts.filter({ hasText: "End pause…" }).click();
  assert.match(await flat("#dlg"), /^End the pause of patch on media01\? media01 itself stays paused since today \S+, by visitor: a disk\./);
  await pg.keyboard.press("Escape");
  await go(pg, media);
  assert.match(await press("Resume all jobs", "Resume", "it is in"), /^Resume all jobs on media01\? Schedules include it again\. patch is also paused on its own since today \S+, by visitor: a bad kernel\. That ends too\./);
  await pg.locator("#x-ban .note", { hasText: "Schedules skip" }).first().waitFor({ state: "detached" });
  assert.match(await flat("body"), /Resumed, and patch with it/);
  await pg.done();
});

test("nothing is wrong in the search, or in what asks for a reason", async () => {
  const pg = await open("#/agents"), look = async () => pg.wrong.push(...(await pg.evaluate(amiss)));
  for (const [hash, name] of [[wrk + "/runs/patch-13", "Abort"], [media + "/jobs/patch", "Run patch"], [media, "Pause"], ["#/schedules/tools", "Run now"], ["#/schedules/tools", "Pause"], ["#/schedules/lb-ldap", "Skip next"]]) {
    await go(pg, hash);
    await pg.locator("#x-acts button", { hasText: name }).click();
    await pg.locator("#dlg[open]").waitFor();
    await look();
    await pg.keyboard.press("Escape");
  }
  await pg.keyboard.press("/");
  for (const words of ["", "app", "patch", "run patch", "kernel", "edit storage", "reboot pending", "worker", "lock.exclusive"]) {
    await pg.fill("#pal-q", words);
    await pg.clock.runFor(2000);
    assert.ok(await pg.locator("#pal-r a").count(), words + " finds nothing");
    await look();
  }
  await pg.done();
});

test("each link of the guide into the demo leads to what it is about", async () => {
  const links = [...new Set([...GUIDE.matchAll(/href="demo\/(#\/[^"]+)"/g)].map((m) => m[1].replaceAll("&amp;", "&")))];
  const shows = { // what the text at the link says is there
    [back + "/runs/patch-10?view=config"]: ["#x-cf", /What changed since patch #9, the last run that passed before this one[\s\S]*What has changed since this run began[\s\S]*The config that this run began with/],
    "#/agents": ["#x-b", /app01[\s\S]*wrk05/],
    "#/agents?job=patch&sort=-success": ["main", /Last success ↓[\s\S]*?backup01/],
    [back + "/runs/patch-10?step=post-check"]: ["main", /post-check[\s\S]*step post-check failed after/],
    "#/groups": ["main", /Holds the lease, [\s\S]*Waiting for its turn/],
    "#/schedules": ["main", /Last run[\s\S]*Coming up[\s\S]*Changes/],
    "#/activity": ["main", /All\s+People\s+Runs\s+Connections\s+Alerts/],
    "#/server": ["main", /Agents' versions[\s\S]*Time zone[\s\S]*Certificate/],
    [back + "/runs/patch-10?find=lock.exclusive"]: ["#o-log", /lock\.exclusive/],
    "#/new-schedule": ["main", /Runs on, in this order[\s\S]*Next runs/],
  };
  assert.deepEqual(links.toSorted(), Object.keys(shows).sort());
  const pg = await open(links[0]); // done() fails when a page cannot show something
  for (const to of links) {
    await go(pg, to);
    await pg.clock.runFor(1500);
    const [where, what] = shows[to];
    assert.match(await pg.locator(where).first().innerText(), what, to);
  }
  await pg.done();
});
test("what the guide names on the page is there", async () => {
  const section = [...GUIDE.matchAll(/<div class="sub" id="page(?:-[a-z-]+)?"[^>]*>[\s\S]*?\n  <\/div>/g)].join("").replaceAll("&amp;", "&");
  const pg = await open("#/agents"), all = new Set(), named = (x) => [...x.matchAll(/<em>(.*?)<\/em>/g)].map((m) => m[1]);
  const look = async () => {
    const seen = await pg.evaluate(() => [...document.querySelectorAll("body *")].filter((e) => e.checkVisibility()).flatMap((e) => [e.placeholder, ...[...e.childNodes].filter((n) => n.nodeType === 3).map((n) => n.data)]).filter(Boolean).map((x) => x.replace(/[↑↓✓]/g, "").trim()));
    for (const x of seen) all.add(x);
    return seen;
  };
  for (const [, to, text] of section.matchAll(/href="demo\/(#\/[^"]+)">([\s\S]*?)<\/a>/g)) {
    await go(pg, to);
    await pg.clock.runFor(1500);
    const seen = await look();
    for (const x of named(text)) assert.ok(seen.includes(x), `${to} has no ${x}`);
    if (/tab=|view=/.test(to)) assert.deepEqual(named(text), [await pg.locator(".tabs [aria-current]").first().evaluate((e) => e.firstChild.textContent.trim())]);
    if (to === "#/agents?job=patch&sort=-success") {
      await pg.locator("th button", { hasText: "Last success" }).first().click();
      await look();
    }
  }
  await pg.keyboard.press("/");
  await pg.fill("#pal-q", "run patch");
  await pg.clock.runFor(1500);
  assert.match(await pg.innerText("#pal-r"), /Run patch/i);
  const names = new Set(named(section)), js = fs.readFileSync(path.join(site, "demo", "page.js"), "utf8"), rare = ["more than 30 days ago", "never"]; // which none of the demo's machines has
  assert.ok(names.size > 6, [...names].join());
  assert.deepEqual([...names].filter((x) => !all.has(x)), rare);
  for (const x of rare) assert.ok(js.includes(`"${x}"`), x);
  await pg.done();
});

test("a press lands where it was aimed at after a group was chosen or typed for a schedule", async () => {
  const pg = await open("#/new-schedule"), press = async (l) => { const b = await l.boundingBox(); await pg.mouse.click(b.x + b.width / 2, b.y + b.height / 2); };
  const monday = pg.locator("#e-days label", { hasText: "Mon" }), add = pg.locator("#e-add"), list = pg.locator("#e-sug"), stops = pg.locator("#e-stop");
  await pg.setViewportSize({ width: 1280, height: 1600 }); // at the end of a scrolled page nothing jumps
  await press(add);
  await list.waitFor();
  await press(list.locator("[role=option]", { hasText: "group, 2 agents" }).first());
  assert.ok(await list.isHidden(), "the list is still open");
  assert.equal(await monday.locator("input").isChecked(), true);
  await press(monday);
  assert.equal(await monday.locator("input").isChecked(), false);
  await add.fill("app"); // and nothing is chosen
  assert.ok(await list.isVisible());
  const was = await stops.isChecked();
  await press(stops);
  assert.equal(await stops.isChecked(), !was);
  assert.ok(await list.isHidden());
  await press(add);
  await add.press("Enter");
  assert.ok(await list.isHidden());
  await press(add); // it has the focus still
  assert.ok(await list.isVisible());
  await pg.done();
});

test("the guide's steps make a schedule on the page", async () => {
  const steps = /id="new-schedule"[\s\S]*?\n  <\/div>/.exec(GUIDE)[0];
  const pg = await open("#/schedules");
  assert.equal(await click(pg, pg.locator("main a", { hasText: /^New schedule$/ })), "#/new-schedule");
  const editor = (await pg.innerText("main")).toLowerCase();
  for (const [, word] of steps.matchAll(/<em>(.*?)<\/em>/g)) assert.ok(word === "Schedules" || editor.includes(word.toLowerCase()), "the editor has no " + word);
  assert.deepEqual([await pg.inputValue("#e-many"), await pg.inputValue("#e-wait"), await pg.isChecked("#e-stop")], ["1", "", true]);
  await pg.fill("#e-name", "ldap-nightly");
  await pg.selectOption("#e-job", "patch");
  await pg.fill("#e-add", "ldap");
  await pg.locator("#e-sug [role=option]", { hasText: "group, 2 agents" }).click();
  await pg.getByLabel("In a time window").check();
  await pg.fill("#e-from", "01:00");
  await pg.fill("#e-to", "05:00");
  await pg.fill("#e-wait", "10m");
  await pg.clock.runFor(2000);
  assert.match(await pg.innerText("#e-pv"), /Next runs[\s\S]*01:00[\s\S]*Usually takes/);
  await pg.locator("#e-f button[type=submit]").click();
  await pg.clock.runFor(500);
  const asks = pg.locator("dialog[open]");
  assert.match(await asks.innerText(), /ldap-nightly[\s\S]*Reason/);
  await asks.getByLabel("Reason").fill("patch ldap every night");
  await asks.locator("button", { hasText: /^(Save|Add)/ }).click();
  await pg.clock.runFor(2000);
  await go(pg, "#/schedules/ldap-nightly");
  assert.match(await pg.innerText("main"), /patch[\s\S]*01:00–05:00[\s\S]*patch ldap every night/);
  await pg.done();
});

test("the guide begins with what Upkeep is, the warning in view", async () => {
  for (const width of [1440, 1221, 1100]) {
    const c = await browser.newContext({ viewport: { width, height: 800 } }), pg = await c.newPage();
    await pg.goto(new URL("..", at).href);
    assert.deepEqual((await pg.getByRole("heading").allInnerTexts()).slice(0, 2), ["What Upkeep is and how it works", "A night when all goes well"]);
    const early = pg.locator("#what .warn");
    assert.match(await early.innerText(), /^Upkeep is early\. Nobody outside the project has reviewed its security yet/);
    const { y, height } = await early.boundingBox();
    assert.ok(y + height <= 800, `the warning ends at ${y + height}, ${width} wide`);
    assert.match(await pg.innerText("#what"), /runs maintenance on Linux machines with systemd[^]*takes down only one at a time/);
    await c.close();
  }
});

test("each page of the guide fits, an old address leads to the page that has the place now, and all.html has every page", async () => {
  const c = await browser.newContext(), pg = await c.newPage(), errors = [], site = new URL("..", at).href;
  pg.on("pageerror", (e) => errors.push(String(e)));
  pg.on("console", (m) => { if (m.type() === "error") errors.push(m.text()); });
  for (const width of [1280, 390]) {
    await pg.setViewportSize({ width, height: 900 });
    for (const p of [...PAGES, "all.html", "404.html"]) {
      await pg.goto(site + p);
      if (p === "all.html") await pg.locator("#api").waitFor();
      assert.deepEqual(await pg.evaluate(() => [document.documentElement.scrollWidth > innerWidth, [...document.querySelectorAll("main *")].filter((e) => !e.closest("pre, .tw, svg") && e.getBoundingClientRect().right > innerWidth).map((e) => e.textContent)]), [false, []], `${p}, ${width}`);
    }
  }
  for (const [old, now] of [["#recover", "trouble.html#recover"], ["#config", "reference.html#config"], ["#what", "#what"], ["trouble.html#sign-in", "access.html#sign-in"], ["#nothing-has-this", "#nothing-has-this"]]) {
    await pg.goto("about:blank");
    await pg.goto(site + old);
    await pg.waitForURL(site + now);
    if (!old.includes("nothing")) await pg.waitForFunction(() => { const y = document.getElementById(location.hash.slice(1))?.getBoundingClientRect().y; return y >= -1 && y < innerHeight; });
  }
  await pg.evaluate(() => { location.hash = "config"; }); // an address typed on a page that is open
  await pg.waitForURL(site + "reference.html#config");
  await pg.goto(site + "all.html#recover");
  await pg.waitForFunction(() => Math.abs(document.getElementById("recover")?.getBoundingClientRect().y) < 90);
  const want = [...GUIDE.matchAll(/<h[123][^>]*>([^]*?)<\/h[123]>/g)].length;
  assert.equal(await pg.locator("main h1, main h2, main h3").count(), want);
  assert.deepEqual(await pg.evaluate(() => [...document.querySelectorAll("main a[href^='#']")].filter((a) => !document.getElementById(a.hash.slice(1))).map((a) => a.outerHTML)), []);
  assert.deepEqual(errors, []);
  await pg.route("**/access.html", (r) => r.fulfill({ status: 404, contentType: "text/html", body: "<main><h1>Not found</h1></main>" }));
  await pg.goto(site + "all.html");
  await pg.getByText("The pages could not be read: access.html: 404. Each of them is in the list of contents.").waitFor();
  await c.close();
});

test("an address of a page that the guide had once leads to its section, or to the contents", async () => {
  const c = await browser.newContext(), pg = await c.newPage(), site = new URL("..", at).href;
  for (const [old, now] of [["using.html#upkeepctl", "access.html#upkeepctl"], ["using.html#page", "schedules.html#page"]]) {
    await pg.goto(site + old);
    await pg.waitForURL(site + now);
  }
  assert.equal((await pg.goto(site + "using.html")).status(), 404);
  assert.equal(await pg.innerText("h1"), "There is no such page");
  await pg.locator(".toc nav").getByRole("link", { name: "Running and scheduling" }).click();
  await pg.waitForURL(site + "schedules.html");
  await c.close();
});

test("the guide's contents stand beside the text, or fold into a bar at the top of a narrow window, and paper cuts nothing off", async () => {
  const c = await browser.newContext({ viewport: { width: 1280, height: 900 } }), pg = await c.newPage(), site = new URL("..", at).href;
  const list = pg.getByRole("navigation", { name: "Contents" }), bar = pg.locator(".toc summary"), section = list.getByRole("link", { name: "What ends a block" });
  await pg.goto(site + "trouble.html");
  assert.ok(await section.isVisible() && !(await bar.isVisible()));
  await pg.keyboard.press("Tab"); // past the contents
  await pg.keyboard.press("Enter");
  await pg.keyboard.press("Tab");
  assert.ok(await pg.evaluate(() => document.activeElement.closest("main")));
  for (const width of [1920, 1280, 1000]) { // the header has the edges of the page below it
    await pg.setViewportSize({ width, height: 900 });
    const [brand, find, source, main] = await pg.evaluate(() => [".brand", "#find", ".top nav a:last-child", "main"].map((q) => document.querySelector(q).getBoundingClientRect()));
    assert.deepEqual([brand.left, source.right - 10], [find.left, main.right], width + " px");
  }
  await pg.setViewportSize({ width: 1280, height: 900 });
  assert.deepEqual(await list.locator(":scope > ol > li > a").evaluateAll((l) => l.map((a) => [a.getAttribute("href"), a.getAttribute("aria-current")])), PAGES.map((p) => [p, p === "trouble.html" ? "page" : null]));
  for (const width of [900, 390]) {
    await pg.setViewportSize({ width, height: 900 });
    await list.waitFor({ state: "hidden" }); // folded
    assert.match(await bar.innerText(), /When something fails/);
    await pg.evaluate(() => scrollTo(0, 5000));
    await pg.waitForFunction(() => document.querySelector(".toc").getBoundingClientRect().y === 0);
    await bar.focus();
    await pg.keyboard.press("Enter");
    await section.scrollIntoViewIfNeeded();
    assert.equal(await list.locator("[aria-current=page]").innerText(), "When something fails");
    await section.click();
    await pg.waitForFunction(() => { const y = document.getElementById("ends-a-block").getBoundingClientRect().y; return y >= document.querySelector(".toc").getBoundingClientRect().bottom && y < 90; });
    await list.waitFor({ state: "hidden" }); // folded again, once a section is chosen
  }
  await pg.setViewportSize({ width: 1280, height: 900 });
  await section.waitFor();
  await pg.goto(site + "all.html");
  await pg.locator("#api").waitFor();
  await section.click();
  await pg.waitForFunction(() => Math.abs(document.getElementById("ends-a-block").getBoundingClientRect().y) < 40);
  assert.ok(pg.url().endsWith("all.html#ends-a-block"));
  assert.deepEqual(await pg.evaluate(() => [...document.querySelectorAll(".toc a")].filter((a) => !document.getElementById(a.hash.slice(1))).map((a) => a.outerHTML)), []);
  assert.deepEqual(await pg.evaluate((P) => [...document.querySelectorAll("main a")].filter((a) => P.includes(a.getAttribute("href").split("#")[0])).map((a) => a.outerHTML), PAGES), []); // none leads out of it
  await pg.emulateMedia({ media: "print" });
  await pg.setViewportSize({ width: 718, height: 1000 }); // A4 without its margins
  assert.deepEqual(await pg.evaluate(() => [...document.querySelectorAll("main pre, main .tw")].filter((e) => !e.querySelector("svg") && e.scrollWidth > e.clientWidth + 1).map((e) => e.textContent.slice(0, 60))), []);
  assert.ok(!(await list.isVisible()));
  await c.close();
});

test("the contents have the sections of every page, mark the one that is read, and each page leads to the next", async () => {
  const c = await browser.newContext({ viewport: { width: 1280, height: 900 } }), pg = await c.newPage(), site = new URL("..", at).href, order = [];
  const list = pg.getByRole("navigation", { name: "Contents" });
  await pg.goto(site);
  for (let p = "index.html"; p; ) {
    order.push(p);
    const next = pg.locator("main .next a");
    p = (await next.count()) && (await next.getAttribute("href"));
    if (p) { await next.click(); await pg.waitForURL(site + p); }
  }
  assert.deepEqual(order, PAGES);
  await pg.goto(site + "jobs.html");
  const opens = list.getByRole("button", { name: "Sections of Keys" }), section = list.getByRole("link", { name: "Renaming a machine" });
  await opens.waitFor();
  assert.equal(await list.getByRole("button", { name: /^Sections of / }).count(), PAGES.length - 1);
  assert.ok(!(await section.isVisible()));
  await opens.focus();
  await pg.keyboard.press("Enter");
  assert.equal(await opens.getAttribute("aria-expanded"), "true");
  await section.click();
  await pg.waitForURL(site + "keys.html#rename");
  const marked = list.locator("[aria-current=location]");
  await pg.waitForFunction(() => document.querySelector(".toc [aria-current=location]")?.getAttribute("href") === "#rename");
  const [here, other] = await list.locator("ol ol a[href='#rename'], ol ol a[href='#machines']").evaluateAll((L) => L.sort((a) => (a.hash === "#rename" ? -1 : 1)).map((a) => getComputedStyle(a)).map((s) => s.fontWeight + s.borderLeftColor));
  assert.notEqual(here, other);
  await pg.evaluate(() => document.getElementById("machines").scrollIntoView({ behavior: "instant" }));
  await pg.waitForFunction(() => document.querySelector(".toc [aria-current=location]")?.getAttribute("href") === "#machines");
  assert.equal(await marked.count(), 1);
  await pg.goto(site + "reference.html"); // whose contents are longer than the window
  await pg.evaluate(() => scrollTo({ top: document.body.scrollHeight, behavior: "instant" }));
  await pg.waitForFunction(() => { const a = document.querySelector(".toc [aria-current=location]")?.getBoundingClientRect(); return a && a.top > 0 && a.bottom < innerHeight; });
  await c.close();
});

test("the guide's search finds what people look for, with the keyboard alone, and says when it cannot", async () => {
  const c = await browser.newContext({ viewport: { width: 1280, height: 900 } }), pg = await c.newPage(), site = new URL("..", at).href;
  const box = pg.getByRole("combobox", { name: "Search the guide" }), found = pg.locator("#found a"), says = pg.locator(".found [role=status]");
  const look = async (q) => { await box.fill(q); await pg.waitForFunction((q) => document.querySelector("#find").value === q && !document.querySelector(".found").hidden, q); await pg.waitForTimeout(80); return found.evaluateAll((L) => L.map((a) => a.getAttribute("href"))); };
  await pg.goto(site + "schedules.html");
  await pg.keyboard.press("/");
  assert.ok(await box.evaluate((e) => e === document.activeElement));
  const lacks = [];
  // Words of the text, words that the text does not use, and commands. What is named has to be among the first three.
  for (const [q, to] of [["lease", "reference.html#words"], ["rename", "keys.html#rename"], ["boot_timeout", "jobs.html#reboots"], ["read-only", "access.html#roles"], ["cron", "schedules.html#schedules"], ["rollback", "running.html#older"], ["uninstall", "running.html#removing"],
    ["exit code 12", "jobs.html#exit-codes"], ["resume --from-step", "trouble.html#recover"], ["stolen", "break-in.html"], ["christmas", "schedules.html#pause-until"], ["ubuntu", "jobs.html#other-system"], ["prometheus", "alerts.html#metrics"], ["ansible", "running.html#by-program"], ["vault", "keys.html#keys-from-a-store"], ["same key after a rebuild", "keys.html#keys-from-a-store"],
    // As people type it: in words of their own, some of which no page has.
    ["what happens when a maintenance window ends", "schedules.html#schedules"], ["databases before web servers", "schedules.html#schedules"], ["alert when patching fails", "alerts.html#metrics"], ["laptop stolen", "break-in.html#token-stolen"], ["colleague left", "access.html#leaves"],
    ["job stuck", "trouble.html#stuck"], ["nothing ran last night", "trouble.html#not-started"], ["always deferred", "trouble.html#deferred"], ["both servers down", "trouble.html#both-down"], ["bad update broke the website", "trouble.html#recover"], ["restore vm", "alerts.html#restored"],
    ["password in output", "alerts.html#kept"], ["third web server", "groups.html#group-changes"], ["output of an old run", "schedules.html#page-runs"], ["config change has no effect", "jobs.html#apply"], ["UpkeepAgentNotConnected", "alerts.html#alerts"],
    ["firewall", "running.html#need"], ["agent blocked", "trouble.html#recover"], ["group is blocked", "trouble.html#recover"], ["unblock", "trouble.html#recover"], ["agent offline", "trouble.html#not-connected"], ["add a server", "running.html#install"], ["once a month", "schedules.html#schedules"],
    ["site is down after update", "trouble.html#recover"], ["both nodes down", "trouble.html#both-down"], ["machine did not come back after reboot", "trouble.html#reboot-trouble"], ["ui is down", "trouble.html#server-down"], ["agent will not start", "trouble.html#agent-trouble"], ["unfreeze", "schedules.html#pause-until"], ["release the lock", "groups.html#by-hand"],
    ["move server", "alerts.html#move-server"], ["make a schedule", "schedules.html#new-schedule"], ["lost, never connected", "trouble.html#not-connected"], ["run a job now", "schedules.html#start-a-job"], ["start a job by hand", "schedules.html#start-a-job"], ["patch one machine now", "schedules.html#start-a-job"],
    ["pre-check failed", "trouble.html#failed-unblocked"], ["schedule blocked but agent is not", "trouble.html#failed-unblocked"], ["nothing to resume", "trouble.html#failed-unblocked"], ['"boot_timeout"', "jobs.html#reboots"]]) {
    const L = await look(q);
    if (!L.slice(0, 3).some((x) => x.startsWith(to))) lacks.push(`${q}: ${L.slice(0, 5).join(" ")}`);
  }
  assert.deepEqual(lacks, []);
  assert.equal((await look("three servers"))[0], "groups.html#group-changes"); // a rare word counts for more than a common one
  // A plain question leads to the key that a machine makes, and not to the keys from a store.
  for (const [q, to] of [["key", "keys.html#keys"], ["rebuild", "alerts.html#restored"]]) assert.equal((await look(q))[0], to, q);
  await look("when is the lease free");
  for (const m of await found.first().locator("mark").allInnerTexts()) assert.match(m, /^(lease|free)/i); // and small ones for nothing
  const first = await look("renaming");
  assert.equal(first[0], "keys.html#rename");
  assert.match(await found.first().innerText(), /Renaming a machine[^]*Keys/);
  assert.equal(await found.first().locator("mark").first().innerText(), "Renaming");
  await pg.keyboard.press("ArrowDown");
  assert.equal(await box.getAttribute("aria-activedescendant"), first.length > 1 ? "found-1" : "found-0");
  await pg.keyboard.press("ArrowUp");
  await pg.keyboard.press("Enter");
  await pg.waitForURL(site + "keys.html#rename");
  await pg.waitForFunction(() => scrollY > 0);
  const lands = await pg.evaluate(() => document.getElementById("rename").getBoundingClientRect().y);
  assert.ok(Math.abs(lands) < 90, `the section is ${lands} px away, so the page is still scrolling`);
  assert.equal((await look("renaming xyzzy"))[0], first[0]); // a word that no page has takes nothing away
  assert.deepEqual(await look("xyzzy"), []);
  assert.equal(await says.innerText(), "Nothing in the guide has this word.");
  await look("machine (");
  assert.deepEqual(await look("a(b[c"), []);
  assert.equal(await says.innerText(), "Nothing in the guide has this word.");
  await pg.keyboard.press("Escape");
  assert.ok(await says.isHidden());
  // What is not looked for any more is not opened, and the results cover nothing that has the focus.
  await look("rename");
  const chosen = await found.evaluateAll((L) => L.slice(0, 2).map((a) => getComputedStyle(a).backgroundColor));
  assert.notEqual(chosen[0], chosen[1]);
  for (const width of [390, 1280]) {
    await pg.setViewportSize({ width, height: 900 });
    await look("rename");
    const b = await pg.locator(".found").boundingBox();
    assert.ok(b.x >= 0 && b.x + b.width <= width, `at ${width} px the results go from ${b.x} to ${b.x + b.width}`);
  }
  await box.fill("");
  assert.equal(await found.count(), 0);
  await pg.keyboard.press("Enter");
  assert.ok(pg.url().endsWith("keys.html#rename") && await says.isHidden());
  await look("schedule");
  await pg.keyboard.press("Tab");
  assert.ok(await says.isHidden());
  await look("schedule");
  await pg.locator("h1").click();
  assert.ok(await says.isHidden());
  await look("rename");
  await found.first().click();
  assert.ok(await says.isHidden());
  await box.fill("a".repeat(5000));
  assert.equal((await box.inputValue()).length, 100);
  // A page that cannot be read: it says so, and the next try reads it again.
  await pg.route("**/access.html", (r) => r.abort());
  await pg.goto(site + "jobs.html");
  await box.fill("token");
  await pg.getByText(/^The pages could not be read: /).waitFor();
  await pg.unroute("**/access.html");
  assert.ok((await look("token of a script")).length);
  // Somebody has left the box before the pages are read, or cannot be: nothing opens over the text.
  for (const reads of [true, false]) {
    let go;
    const wait = new Promise((done) => (go = done));
    await pg.route("**/access.html", async (r) => { await wait; await (reads ? r.continue() : r.abort()); });
    await pg.goto(site + "jobs.html");
    await box.fill("token");
    await pg.keyboard.press("Tab");
    const done = pg.waitForEvent(reads ? "requestfinished" : "requestfailed", (r) => r.url().endsWith("access.html"));
    go();
    await done;
    await pg.waitForTimeout(150);
    assert.ok(await says.isHidden());
    await pg.unroute("**/access.html");
  }
  await pg.goto(site + "all.html"); // where everything is on this page
  await pg.locator("#api").waitFor();
  assert.ok((await look("rename")).includes("#rename"));
  await found.locator("b", { hasText: "Renaming a machine" }).click();
  await pg.waitForFunction(() => Math.abs(document.getElementById("rename").getBoundingClientRect().y) < 90);
  await c.close();
});

test("the guide's pictures can be read at any width, in light and dark, and by a screen reader", async () => {
  for (const [width, colorScheme] of [[1280, "light"], [1280, "dark"], [1110, "light"], [390, "light"], [390, "dark"]]) {
    const c = await browser.newContext({ viewport: { width, height: 900 }, colorScheme }), pg = await c.newPage();
    for (const [where, name, says] of [["", "The parts of Upkeep", /server has the schedules[^]*Every agent opens a connection to the Upkeep server[^]*agent runs the scripts/], ["", "app01 and app02 patch one after the other", /app02 serves the website all that time[^]*while app01 serves the website/], ["", "app01 fails its post-check, and app02 is not touched", /keeps the lease while you repair it[^]*app02 serves the website all the time/], ["groups.html", "A normal night, in the order in which it happens", /asks app02 for the lease[^]*lease is over/]]) {
      await pg.goto(new URL("../" + where, at).href);
      const svg = pg.getByRole("img", { name, exact: true });
      assert.match(await svg.locator("desc").textContent(), says);
      if (name === "The parts of Upkeep") assert.match((await svg.locator("text").allTextContents()).join(" "), /each agent opens a connection, and keeps it open/);
      const seen = await svg.evaluate((svg) => {
        const box = svg.parentElement, R = [...svg.querySelectorAll("rect")], T = [...svg.querySelectorAll("text")].map((e) => [e.textContent, e.getBBox(), e]);
        const inside = (b, r, by) => b.x >= r.x + by && b.y >= r.y && b.x + b.width <= r.x + r.width - by && b.y + b.height <= r.y + r.height;
        const lit = (x) => { const [r, g, b] = x.match(/[\d.]+/g).map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4)); return 0.2126 * r + 0.7152 * g + 0.0722 * b; };
        const contrast = (a, b) => { const [x, y] = [lit(a), lit(b)].sort((p, q) => q - p); return (x + 0.05) / (y + 0.05); };
        const rgb = (x) => x.match(/[\d.]+/g).slice(0, 3).map(Number), paper = getComputedStyle(document.body).backgroundColor, Y = R.filter((e) => e.classList.contains("l")), yellow = Y[0] && getComputedStyle(Y[0]);
        const mixed = Y[0] && `rgb(${rgb(yellow.fill).map((v, i) => v * yellow.fillOpacity + rgb(paper)[i] * (1 - yellow.fillOpacity)).join(", ")})`; // the yellow lets the page through
        const on = ({ x, y }) => (Y.some((e) => { const q = e.getBBox(); return x >= q.x && x < q.x + q.width && y >= q.y && y < q.y + q.height; }) ? mixed : paper), whole = { x: 0, y: 0, width: svg.width.baseVal.value, height: svg.height.baseVal.value };
        const lines = [...svg.querySelectorAll("path:not(.h)")].map((e) => { const n = e.getTotalLength(); return { from: e.getPointAtLength(0), to: e.getPointAtLength(n), at: Array.from({ length: n / 4 }, (_, i) => e.getPointAtLength(i * 4)) }; });
        const tips = [...svg.querySelectorAll("path.h")].map((e) => e.getPointAtLength(0)), apart = (a, b) => Math.hypot(a.x - b.x, a.y - b.y);
        // How many arrows end at the edge of a box that has this text at its top.
        const into = (t) => tips.filter((p) => R.some((r) => { const q = r.getBBox(); return T.some(([u, b]) => u === t && inside(b, q, 0) && b.y < q.y + 32) && inside({ x: p.x, y: p.y, width: 0, height: 0 }, q, 0) && !inside({ x: p.x, y: p.y - 1, width: 0, height: 2 }, q, 1); })).length;
        return {
          loose: tips.filter((p) => !lines.some((l) => Math.abs(apart(p, l.to) - 9) < 0.5)).length, crossed: T.filter(([, b]) => !R.some((r) => !Y.includes(r) && inside(b, r.getBBox(), 0)) && lines.some((l) => l.at.some((p) => p.x > b.x && p.x < b.x + b.width && p.y > b.y + 3 && p.y < b.y + b.height - 3))).map(([t]) => t),
          arrows: [into("Upkeep server"), into("scripts and checks")], yellow: Y.length > 0,
          wide: box.scrollWidth > box.clientWidth, page: document.documentElement.scrollWidth > innerWidth, tab: box.tabIndex,
          cut: T.filter(([, b]) => !inside(b, whole, 4) || R.some((r) => { const q = r.getBBox(), mid = b.x + b.width / 2; return b.y + b.height > q.y && b.y < q.y + q.height && mid > q.x && mid < q.x + q.width && !inside(b, q, 4); })).map(([t]) => t),
          over: T.flatMap(([t, a], i) => T.slice(i + 1).filter(([, b]) => a.x < b.x + b.width && b.x < a.x + a.width && a.y + 3 < b.y + b.height && b.y + 3 < a.y + a.height).map(([u]) => t + " / " + u)),
          pale: T.filter(([, b, e]) => Math.min(contrast(getComputedStyle(e).fill, paper), contrast(getComputedStyle(e).fill, on(b))) < 7).map(([t]) => t),
          faint: [...svg.querySelectorAll("path.c, path.m")].filter((e) => [paper, mixed].some((x) => x && contrast(getComputedStyle(e).stroke, x) < 3)).length,
          hint: [...box.parentElement.querySelectorAll(".swipe")].map((e) => e.checkVisibility()),
        };
      });
      const parts = name === "The parts of Upkeep";
      assert.deepEqual(seen, { loose: 0, crossed: [], arrows: parts ? [3, 3] : [0, 0], yellow: !parts, wide: width < 1152, page: false, tab: 0, cut: [], over: [], pale: [], faint: 0, hint: [width < 1152] }, `${name}, ${width}, ${colorScheme}`);
    }
    await c.close();
  }
});
