// The page in a browser, on the UI demo, at 02:00 on Wednesday 23 December 2026, when it stands still: make ui-test.
"use strict";
const { chromium } = require("playwright-core"), assert = require("assert"), fs = require("fs"), http = require("http"), path = require("path");
const { test, before, after } = require("node:test"), { answers } = require("./api.json");
const site = path.join(__dirname, "../../website"), M = ".infra.example.com", ZONE = "America/Argentina/Buenos_Aires";
const TYPES = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".woff2": "font/woff2" };

let browser, at;
const server = http.createServer((q, r) => {
  const file = path.join(site, new URL(q.url, "http://x").pathname.replace(/^\/upkeep/, "").replace(/\/$/, "/index.html"));
  fs.readFile(file, (e, data) => r.writeHead(e ? 404 : 200, { "Content-Type": TYPES[path.extname(file)] || "text/plain" }).end(data));
});
before(async () => {
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  at = `http://127.0.0.1:${server.address().port}/upkeep/demo/`;
  browser = await chromium.launch();
});
after(async () => { await browser.close(); server.close(); });

// In the page, before its scripts: each field that they read of an answer and that no answer of the server's has, by api.json, is
// put into the list unknown. Such a one is undefined, and most of the page takes that for "there is none".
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
      const r = await demo(path, more), asked = (more.method ? more.method + " " : "") + path.replace("/api/v1", "").split("?")[0], [form] = forms.find(([, x]) => x.test(asked)) || [];
      if (r.ok && form && !form.endsWith("/messages")) r.json = async () => watched(answers[form], parse(await r.text()), form);
      return r;
    };
  } });
  const messages = "/agents/{agent}/runs/{run}/messages"; // these come a line each
  JSON.parse = (...a) => { const v = parse(...a); return v?.n && "text" in v ? watched(answers[messages], v, messages) : v; };
}

// open gives a new browser's page, on an address of the demo. done fails if anything went wrong meanwhile.
async function open(hash, { width = 1280, zone, clock = "UTC", days = 0 } = {}) {
  const c = await browser.newContext({ timezoneId: clock, viewport: { width, height: 900 }, locale: "en-GB" }), pg = await c.newPage(), wrong = [];
  pg.setDefaultTimeout(10_000);
  pg.on("console", (m) => ["error", "warning"].includes(m.type()) && wrong.push(m.text()));
  pg.on("pageerror", (e) => wrong.push(String(e)));
  pg.on("request", (r) => r.url().startsWith(at) || r.url().startsWith("data:") || wrong.push("it asks for " + r.url()));
  await pg.clock.install({ time: Date.UTC(2026, 11, 23 + days, 12) });
  await pg.clock.pauseAt(Date.UTC(2026, 11, 23 + days, 12, 0, 1));
  await pg.addInitScript(watch, answers);
  await pg.goto(at + (zone ? "?zone=" + zone : "") + hash);
  await pg.waitForFunction(() => cur.ready).catch((e) => { throw new Error([...wrong, e.message].join("\n")); });
  return Object.assign(pg, { done: async () => {
    const unknown = await pg.evaluate("[...new Set(unknown)]");
    await c.close();
    assert.deepEqual(wrong, []);
    assert.deepEqual(unknown, [], "the page reads fields that no answer has");
  } });
}

// ---------- one page of every kind ----------

const app = "#/agents/app01" + M, back = "#/agents/backup01" + M, media = "#/agents/media01" + M, wrk = "#/agents/wrk01" + M;
const KINDS = ["#/agents", back, media, wrk + "?tab=connection", media + "?tab=config", app + "/jobs/patch", media + "/jobs/patch?view=facts&run=11", media + "/runs/patch-11", media + "/runs/patch-11?view=facts",
  back + "/runs/patch-10", "#/groups", "#/groups/worker", "#/groups/cluster", "#/schedules", "#/schedules/apps", "#/schedules/storage", "#/schedules/apps/runs/11", "#/schedules/apps/runs/12", "#/schedules/worker/runs/12?group=worker",
  "#/new-schedule", "#/schedules/apps/edit", "#/activity", "#/activity?kind=person", "#/server", "#/agents/nobody", "#/nothing"];

// tooWide says what is wider than the window, or than the box around it that scrolls.
const tooWide = () => [document.documentElement, ...document.querySelectorAll(".tw")].filter((x) => x.scrollWidth > (x.classList.contains("tw") ? x.clientWidth : innerWidth))
  .map((x) => `${x.className || "the page"} is ${x.scrollWidth} wide, and has ${x.clientWidth}`);
for (const zone of ["", ZONE]) for (const width of [1221, 1280, 1363, 1440]) test(`nothing is cut off at ${width} px${zone && " with the server in " + zone}`, async () => {
  const pg = await open(KINDS[0], { width, zone }), wide = [];
  for (const hash of KINDS) {
    await go(pg, hash);
    wide.push(...(await pg.evaluate(tooWide)).map((x) => `${hash}: ${x}`));
  }
  await pg.done();
  assert.deepEqual(wide, []);
});

// go opens another address in the same page.
async function go(pg, hash) {
  await pg.evaluate((to) => location.hash === to || new Promise((done) => { addEventListener("hashchange", done, { once: true }); location.hash = to; }), hash);
  await pg.waitForFunction(() => cur.ready || cur.failed);
}

// ---------- links ----------

// On this page, click this, and the address is this. What else has to be there then is last.
const step = (name) => (pg) => pg.locator(`#x-steps [data-v="${name}"][aria-current]`).waitFor();
const LINKS = [
  ["#/agents", "text=apps #12 >> nth=0", "#/schedules/apps/runs/12"],
  ["#/agents", "text=/^worker$/ >> nth=0", "#/groups/worker"],
  [back, "main .note >> text=patch #10", back + "/runs/patch-10", step("post-check")],
  [media, "text=5 facts", media + "/jobs/patch?view=facts&run=11"],
  [back + "/runs/patch-10", "text=apps #11", "#/schedules/apps/runs/11"],
  ["#/schedules", "tr:has-text('tools') >> text=Passed", "#/schedules/tools/runs/12"],
  ["#/schedules/apps/runs/11", "text=See the output", back + "/runs/patch-10", step("post-check")],
  ["#/schedules/apps/runs/11", `a[title^="patch"][href*="app01"]`, app + "/runs/patch-11?step=patch", step("patch")],
  ["#/groups/worker", "text=worker #12", "#/schedules/worker/runs/12?group=worker"],
  ["#/groups/worker", `a[title^="patch"][href*="wrk02"] >> nth=0`, "#/agents/wrk02" + M + "/runs/patch-12?step=patch", step("patch")],
  ["#/schedules/lb-ldap/runs/9?group=ldap", "text=All 4 agents", "#/schedules/lb-ldap/runs/9"],
];
for (const [hash, what, to, more] of LINKS) test(`on ${hash}, ${what} leads to ${to}`, async () => {
  const pg = await open(hash);
  await pg.click(what);
  await pg.waitForFunction((x) => location.hash === x && cur.hash === x && cur.ready, to);
  await more?.(pg);
  await pg.done();
});

test("a hit in old output leads to the run, with the same words found in it", async () => {
  const pg = await open("#/agents");
  await pg.keyboard.press("/");
  await pg.keyboard.type("lock.exclusive");
  await pg.clock.runFor(2000);
  await pg.locator("#pal a", { hasText: "patch #10" }).first().click();
  await pg.waitForFunction(() => cur.page === "run" && cur.ready);
  assert.equal(await pg.evaluate("location.hash"), back + "/runs/patch-10?find=lock.exclusive");
  assert.equal(await pg.inputValue("#o-q"), "lock.exclusive");
  assert.match(await pg.innerText("#o-n"), /[1-9]/);
  await pg.done();
});

// ---------- back ----------

test("back has the same runs, as far down", async () => {
  const pg = await open(app + "/jobs/find-updates");
  await pg.click("text=Older runs");
  await pg.locator("a.rr").nth(19).scrollIntoViewIfNeeded();
  const was = await pg.evaluate("[document.querySelectorAll('a.rr').length, scrollY]");
  await pg.locator("a.rr").nth(19).click();
  await pg.waitForFunction(() => cur.page === "run" && cur.ready);
  await pg.goBack();
  await pg.waitForFunction(() => cur.page === "job" && cur.ready);
  assert.deepEqual(await pg.evaluate("[document.querySelectorAll('a.rr').length, scrollY]"), was);
  assert.ok(was[0] > 20 && was[1] > 0, String(was));
  await pg.done();
});

test("back has the same filter in Activity", async () => {
  const pg = await open("#/activity");
  await pg.fill("#x-q", "backup01");
  await pg.clock.runFor(1000);
  const rows = () => pg.evaluate("[...document.querySelectorAll('main a')].map((a) => a.getAttribute('href')).join()"), was = await rows();
  await pg.locator("main a[href*='/runs/']").first().click();
  await pg.waitForFunction(() => cur.page === "run" && cur.ready);
  await pg.goBack();
  await pg.waitForFunction(() => cur.page === "activity" && cur.ready);
  assert.equal(await pg.inputValue("#x-q"), "backup01");
  assert.equal(await rows(), was);
  await pg.done();
});

// ---------- the demo's own controls ----------

test("another role, and a change of somebody else's, leave what was typed into the editor", async () => {
  const pg = await open("#/schedules/storage/edit"), press = async (name) => {
    await pg.click("text=Break something");
    await pg.click(`dialog[open] button:has-text("${name}")`);
    await pg.clock.runFor(2000);
    assert.deepEqual([await pg.inputValue("#e-many"), await pg.evaluate("location.hash"), await pg.evaluate("edValue().at_once")], ["2", "#/schedules/storage/edit", 2], name);
  };
  await pg.fill("#e-many", "2");
  await press("a viewer");
  assert.equal(await pg.innerText("#who-name"), "visitor (viewer)");
  await press("an operator");
  await press("Let alice move");
  assert.match(await pg.innerText("main"), /Somebody changed this schedule while you were editing/);
  await pg.done();
});

test("what the last control does stays in view", async () => {
  const pg = await open("#/agents");
  assert.match(await pg.innerText("#rail"), /This is a demo of Upkeep, with made-up machines\. It is 02:00 there/);
  await pg.click("text=Break something");
  await pg.click('dialog[open] button:has-text("Break chat01")');
  await pg.clock.runFor(10_000);
  assert.equal(await pg.evaluate("location.hash"), "#/schedules/apps/runs/12");
  assert.match(await pg.innerText("#rail [role=status]"), /^In apps #12 chat01's patch fails and blocks it/);
  assert.match(await pg.innerText("#rail"), /It is 02:01 there, and a minute takes 6 seconds/);
  await pg.done();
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
    assert.match(said[0], /reboot\.required\s+0\s+1/);
    for (const x of said) assert.equal(x, said[0]);
  }
});

// It opens each link that it comes to, but one of a kind: a number in an address, or a host's name, makes no other kind.
test("no page has an error, a link in a link, or a value that isn't one", async () => {
  const pg = await open("#/agents"), kind = (x) => x.replace(/\d+/g, "0").replace(/(agents|groups|schedules)\/[^/?]+/, "$1/x"), seen = new Set(KINDS.map(kind)), todo = [...KINDS], bad = [];
  for (const hash of todo) {
    await go(pg, hash);
    const { links, nested, text } = await pg.evaluate(() => ({ links: [...document.querySelectorAll("main a")].map((a) => a.getAttribute("href")), nested: document.querySelectorAll("a a").length, text: document.body.innerText }));
    if (nested) bad.push(`${hash}: a link in a link`);
    for (const x of text.match(/.*(undefined|NaN|\[object|Invalid Date).*/g) || []) bad.push(`${hash}: ${x}`);
    for (const x of links) if (x?.startsWith("#/") && !seen.has(kind(x))) {
      seen.add(kind(x));
      todo.push(x);
    }
  }
  await pg.done();
  assert.deepEqual(bad, []);
  assert.ok(seen.size > 30, `it saw ${seen.size} kinds only`);
});
