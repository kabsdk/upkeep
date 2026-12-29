// The UI demo's made-up API against what the server's own API answers, test/page/api.json, and what its buttons and controls
// do: make page-test. It opens nothing.
"use strict";
const fs = require("fs"), vm = require("vm"), assert = require("assert"), { test } = require("node:test");
const { answers, roles, limits } = require("./api.json");
const SEC = 1000, MIN = 60 * SEC, HOUR = 60 * MIN, DAY = 24 * HOUR;
const root = __dirname + "/../../", long = (name) => name + ".infra.example.com";

const seen = new Set(); // the fields that the demo has sent, of all answers
const forms = Object.keys(answers).map((form) => [form, new RegExp(`^${form.replace(/\{\w+\}/g, "[^/]+")}$`)]);

// differs says where v is not of a shape, as api.json has them, and puts the fields that are there into seen.
function differs(shape, v, at) {
  if (typeof shape === "string") return (shape === "int" ? Number.isSafeInteger(v) : typeof v === { bool: "boolean", string: "string" }[shape]) ? [] : [`${at} is ${JSON.stringify(v)}, and not of type ${shape}`];
  if (Array.isArray(shape)) return Array.isArray(v) ? v.flatMap((x) => differs(shape[0], x, at + "[]")) : [`${at} is no list`];
  if (typeof v !== "object" || v === null || Array.isArray(v)) return [`${at} is no object`];
  if ("*" in shape) return Object.values(v).flatMap((x) => differs(shape["*"], x, at + ".*"));
  const has = Object.keys(v), out = Object.keys(shape).filter((k) => !k.endsWith("?") && !has.includes(k)).map((k) => `${at}.${k} is missing`);
  for (const k of has) {
    const of = shape[k] ?? shape[k + "?"];
    seen.add(`${at}.${k}`);
    out.push(...(of ? differs(of, v[k], `${at}.${k}`) : [`${at}.${k} is no field of the server's`]));
  }
  return out;
}

// demo is demo.js in a browser of its own, six hours after it was opened, when no schedule runs. Its clock stands until on puts it forward.
function demo(first = 6 * HOUR) {
  let t = 0;
  const ctx = vm.createContext({ cur: {}, console, URLSearchParams, TextEncoder, TextEncoderStream, ReadableStream, Response, AbortController, DOMException, clearTimeout, setTimeout: (f, ms) => setTimeout(f, ms).unref(), performance: { now: () => t } });
  vm.runInContext(fs.readFileSync(root + "website/demo/demo.js", "utf8"), ctx);
  const { controls, press, pace, now, be, agents } = ctx.demo, all = Object.assign({}, ...Object.values(controls));
  pace(10);
  const ask = (path, more) => ctx.fetch("/api/v1" + path, more);
  const d = {
    ask, now, be, controls: all, on: (ms) => { t += ms / 10; pace(10); }, press: (k) => press(all[k]), machine: (host) => agents.get(long(host)),
    async get(path) {
      const r = await ask(path), text = await r.text(), form = forms.find(([, x]) => x.test(path.split("?")[0]))?.[0], lines = path.endsWith("/messages") ? text.trim().split("\n").map((l) => JSON.parse(l)) : null;
      assert.equal(r.status, 200, `${path}: ${text}`);
      assert.deepEqual((lines || [JSON.parse(text)]).flatMap((v) => differs(answers[form], v, form)), []);
      return lines || JSON.parse(text);
    },
    async does(path, body, method = "POST") {
      if (body?.schedules && !("freezes" in body)) body = { ...body, freezes: (await d.get("/schedules")).freezes }; // as every change has them
      const r = await ask(path, { method, body: JSON.stringify(body) }), text = await r.text();
      return [r.status, text.startsWith("{") ? JSON.parse(text) : text];
    },
    asks: (path) => d.does(path, { reason: "a try" }),
    // outOfDate gives machines something to install, or their runs of patch would end before they need the lease.
    outOfDate: (...hosts) => { for (const { pending } of hosts.map(d.machine)) if (!pending.length) pending.push({ name: "tzdata", version: "2024b-2.el9", size: 0.8 }); },
    patch: async (host) => { d.outOfDate(host); return d.run(host, "patch"); },
    run: async (host, job) => { const [status, { run, error }] = await d.asks(`/agents/${long(host)}/jobs/${job}/run`); return run ? { host, run } : { status, error }; },
    says: async ({ host, run }) => (await d.get(`/agents/${long(host)}/runs/${run}/messages`)).filter((m) => !m.command).map((m) => m.text),
    ends: async (r) => { await d.until(async () => (await d.agent(r.host)).last.run === r.run, 5 * HOUR); return (await d.says(r)).at(-1); },
    agent: async (host) => (await d.get("/agents")).agents.find((a) => a.name === long(host)),
    schedule: async (name) => (await d.get("/schedules")).status.find((s) => s.name === name),
    sched: async (name, n) => (await d.get(`/schedules/${name}/runs/${n}`)).run,
    turn: async (name, n, host) => (await d.sched(name, n)).agents.find((x) => x.agent === long(host)),
    feed: async (n = 1) => (await d.get("/activity")).entries.slice(0, n).map((e) => e.text),
    async until(what, most) { for (const by = now() + most; !(await what()); d.on(2 * SEC)) assert.ok(now() < by, "it does not come: " + what); },
  };
  d.on(first);
  return d;
}

test("the last change of a machine stays while patches have nothing to do", async () => {
  const d = demo(), of = async () => { const { last_change: c, nothing_to_do: n } = await d.agent("home01"); return [c.run, n?.run]; };
  await d.ends(await d.run("home01", "patch"));
  const [patched] = await of(), idle = [];
  for (let i = 0; i < 2; i++) {
    idle.push(await d.run("home01", "patch"));
    assert.match(await d.ends(idle[i]), /^nothing to do/);
  }
  assert.deepEqual(await of(), [patched, idle[1].run]);
  // The machine has just booted, so another reboot is skipped. Until it comes, what had nothing to do ends as "reboot pending" too.
  const up = await d.run("home01", "reboot");
  assert.match(await d.ends(up), /^succeeded/);
  const skipped = await d.run("home01", "reboot"), still = `a reboot is still needed: step reboot of ${skipped.run.replace("-", " #")} asked for it`;
  assert.match(await d.ends(skipped), /^reboot pending .*; not rebooted: the machine has been up for /);
  assert.deepEqual(await of(), [up.run, skipped.run]);
  const r = await d.run("home01", "patch"), says = await d.ends(r);
  assert.match(says, /^reboot pending after .*exit code 11 \(nothing to do\); a reboot is still needed/);
  assert.ok(says.endsWith(`${still}, and the run ended before its reboot step`), says);
  assert.deepEqual(await of(), [up.run, r.run]);
  assert.equal((await d.agent("home01")).status, "reboot pending");
  d.on(3 * HOUR);
  const boots = await d.run("home01", "reboot");
  assert.match(await d.ends(boots), /^succeeded/);
  assert.deepEqual([(await d.agent("home01")).status, ...(await of())], ["online", boots.run, undefined]);
  // A patch that needs no reboot itself does the one that waits, or says why not.
  const e = demo();
  for (let i = 0; i < 2; i++) await e.ends(await e.run("home01", "reboot"));
  assert.match(await e.ends(await e.run("home01", "patch")), /^reboot pending after [^:]*: a reboot is still needed: step reboot of reboot #\d+ asked for it; not rebooted: the machine has been up for /);
});

const text = (t) => new Date(t).toISOString().slice(0, 16).replace("T", " "); // by the demo's clock, UTC
test("the demo answers each GET as the server does", async () => {
  const d = demo(0), asked = new Set(), get = (form, path = form) => { asked.add(form); return d.get(path); };
  const most = (list, n, what) => assert.ok(list.length <= n, `${what} has ${list.length}, and the server gives ${n} at most`);
  const all = async () => {
    for (const p of ["/me", "/server", "/facts", "/groups"]) await get(p);
    for (const job of ["patch", "nobody-has-it"]) await get("/agents", "/agents?job=" + job);
    const { agents } = await get("/agents"), { schedules } = await get("/schedules"), feed = (await get("/activity")).entries, of = {};
    for (const kind of ["person", "run", "connection", "alert"]) most((await get("/activity", "/activity?kind=" + kind)).entries, limits.feedLimit, kind);
    most((await get("/runs")).runs, limits.allRunsLimit, "/runs");
    most(feed, limits.feedLimit, "/activity");
    for (const e of feed) if (e.agent && ["run", "connection"].includes(e.kind)) { const day = [e.agent, e.kind, Math.floor(e.at / (24 * HOUR))]; assert.ok((of[day] = (of[day] || 0) + 1) <= limits.feedOfOne, `more than ${limits.feedOfOne} a day of ${day}`); }
    most((await get("/schedules/changes")).changes, limits.changesLimit, "/schedules/changes");
    const { runs } = await get("/find", "/find?q=openssl");
    most(runs, limits.foundLimit, "/find");
    for (const { agent } of runs) most(runs.filter((r) => r.agent === agent), limits.foundOfOne, "/find of " + agent);
    for (const { name } of agents) {
      const at = `/agents/${name}`;
      const { text: shown } = await get("/agents/{agent}/config", at + "/config"), says = (what) => shown?.match(what)?.length;
      assert.equal(says(/^ {8}lease: (true|false)$/gm), says(/^ {6}- name: /gm), `${name}: check-config refuses a step that does not say lease`);
      const { facts } = await get("/agents/{agent}/facts", at + "/facts");
      for (const { job, key } of facts.filter((f, i) => !i || f.key === "updates.pending")) most((await get("/agents/{agent}/jobs/{job}/facts/{key}", `${at}/jobs/${job}/facts/${key}`)).values, limits.factRunsLimit, key);
      const { runs } = await get("/agents/{agent}/runs", at + "/runs");
      most(runs, limits.runsLimit, at + "/runs");
      for (const { run } of runs.filter((r, i) => r.job !== "find-updates" || i < 3)) for (const what of ["", "/facts", "/config", "/messages"]) await get("/agents/{agent}/runs/{run}" + what, `${at}/runs/${run}${what}`);
    }
    await get("/schedules/coming");
    for (const { name } of schedules) {
      await get("/schedules/{name}/now", `/schedules/${name}/now`);
      await get("/time", `/time?at=${text(d.now() + DAY).replace(" ", "+")}`);
      await get("/schedules/{name}/first", `/schedules/${name}/first?from=${text(d.now() + DAY).replace(" ", "+")}`);
      const { runs } = await get("/schedules/{name}/runs", `/schedules/${name}/runs`);
      most(runs, limits.schedRuns, `/schedules/${name}/runs`);
      for (const { n } of runs.slice(0, 20)) await get("/schedules/{name}/runs/{n}", `/schedules/${name}/runs/${n}`);
    }
  };
  await all();
  d.on(180 * DAY);
  await all();
  d.press("network");
  const { schedules } = await d.get("/schedules"), check = async (name, change) => {
    asked.add("POST /schedules/check");
    const [status, got] = await d.does("/schedules/check", { name, schedules: schedules.map((x) => (x.name === name ? { ...x, ...change } : x)) });
    assert.deepEqual([status, ...differs(answers["POST /schedules/check"], got, "POST /schedules/check")], [200]);
    return got;
  };
  assert.ok((await check("apps", { window: "01:00-05:00" })).at_most);
  assert.equal((await check("worker", { wait: "5m" })).schedule.at, "02:00");
  assert.ok((await check("apps", { window: "01:00" })).problems);
  d.machine("chat01").trouble.packages = true;
  const [, { run: n }] = await d.asks("/schedules/apps/run");
  await d.until(async () => (await d.sched("apps", n)).ended, 3 * HOUR);
  assert.equal((await check("apps", { stop_on_failure: false })).unblocks, "it is set to continue if an agent fails");
  assert.deepEqual(Object.keys(answers).filter((a) => !asked.has(a)), [], "the demo is not asked for these");
});

test("the demo says what a run would do now, and what is coming up, as the server does", async () => {
  const d = demo(), now = async (name) => { const n = await d.get(`/schedules/${name}/now`); return { ...n, of: Object.fromEntries(n.agents.map((t) => [t.agent.split(".")[0], t.turn === "runs" ? "runs" : t.text])) }; };
  const apps = await now("apps");
  assert.deepEqual([apps.runs, apps.of.media01, apps.of.backup01, apps.outside], [4, "runs", "blocked by patch #10", "window"]);
  await d.asks(`/agents/${long("app01")}/pause`);
  d.press("network"); // game01 is cut off
  d.on(5 * MIN);
  await d.run("media01", "find-updates");
  assert.deepEqual((await now("apps")).of, { app01: "paused by visitor", game01: "not connected", media01: "busy with find-updates #" + (await d.agent("media01")).running.run.split("-").at(-1) + " now", chat01: "runs", backup01: "blocked by patch #10" });
  d.press("config"); // of ldap02
  d.on(MIN);
  const differ = "no lease: the members of group ldap have different configs", { of } = await now("lb-ldap");
  assert.deepEqual([of.ldap01, of.ldap02], [differ, differ]);
  d.on(HOUR);
  for (let i = 0; i < 10; i++) await d.ends(await d.run("home01", "find-updates"));
  const many = (await now("find-updates")).agents.find((t) => t.agent === long("home01"));
  assert.deepEqual([many.turn, many.why, many.from > d.now()], ["refused", "many starts", true]);
  assert.match((await d.run("home01", "find-updates")).error, /takes no more than 10 an hour/);

  const { schedules: was, revision } = await d.get("/schedules"), base = was.find((sc) => sc.name === "worker"), sc = (name, more) => ({ ...base, name, targets: ["group:db"], days: undefined, window: undefined, at: "02:00", wait: undefined, ...more });
  const [status, said] = await d.does("/schedules", { revision, reason: "a try", schedules: [...was.filter((x) => ["find-updates", "storage", "apps"].includes(x.name)),
    sc("one", { targets: [long("db01")] }), sc("two", { targets: [long("db02")] }), sc("look", { job: "find-updates", targets: [long("db02")], at: "02:01" }), sc("then", { targets: [long("db01")], at: "02:01" }), sc("short", { targets: ["group:cluster", long("ceph01")], window: "02:00-02:10", at: undefined }), sc("both")] }, "PUT");
  assert.equal(status, 200, JSON.stringify(said));
  const { starts } = await d.get("/schedules/coming"), day = starts.filter((s) => s.at < d.now() + 24 * HOUR), by = (name) => day.find((s) => s.schedule === name);
  assert.deepEqual(starts.map((s) => s.at), starts.map((s) => s.at).sort((a, b) => a - b));
  assert.deepEqual(by("two").overlaps.map((o) => [o.schedule, o.at === by("two").at, o.agents, o.groups]), [["one", true, undefined, ["db"]]]);
  assert.deepEqual(by("both").overlaps.map((o) => [o.schedule, o.agents, o.groups]), [["one", [long("db01")], ["db"]], ["two", [long("db02")], ["db"]]]);
  assert.deepEqual(by("look").overlaps.map((o) => [o.schedule, o.agents, o.groups]), [["two", [long("db02")], undefined], ["both", [long("db02")], undefined]]); // it needs no lease, so nothing of one
  assert.deepEqual(by("then").overlaps.map((o) => o.schedule), ["one", "two", "both"]);
  assert.deepEqual([by("short").late, by("short").most > 10 * MIN, by("one").late, by("one").most], [true, true, undefined, undefined]);
  assert.ok(starts.filter((s) => s.schedule === "storage").every((s) => s.off === "paused" && !s.overlaps));
  // One that goes on now, and more than a start says.
  assert.deepEqual([(await now("both")).off, (await now("storage")).off, (await now("both")).days, (await now("short")).window], [undefined, "paused", undefined, "02:00-02:10"]);
  d.outOfDate("db01", "db02");
  await d.asks("/schedules/both/run");
  d.on(2 * SEC);
  const first = await now("one"), other = await now("two"), [holds] = [await d.agent("db01"), await d.agent("db02")].filter((a) => a.running);
  assert.deepEqual([first.agents[0], other.agents[0]].map((t) => t.why).sort(), ["busy", holds.lease?.held ? "member" : undefined].sort());
  for (let i = 0; i < 60 && !(await d.agent(holds.name.split(".")[0])).lease?.held; i++) d.on(SEC);
  const { run } = (await d.agent(holds.name.split(".")[0])).running, waits = [...(await now("one")).agents, ...(await now("two")).agents].find((t) => t.agent !== holds.name);
  assert.deepEqual([waits.turn, waits.why, waits.text], ["no lease", "member", `no lease while ${holds.name} has it for ${run.replace(/-(?=[\d.]+$)/, " #")}`]);
  const { schedules, revision: now2 } = await d.get("/schedules"), soon = new Date(d.now() + 2 * MIN).toISOString().slice(11, 16);
  assert.equal((await d.does("/schedules", { revision: now2, reason: "a try", schedules: [...schedules, ...[1, 2, 3, 4, 5, 6, 7].map((n) => sc("n" + n, { targets: was.find((x) => x.name === "find-updates").targets, at: soon }))] }, "PUT"))[0], 200);
  const n7 = (await d.get("/schedules/coming")).starts.find((s) => s.schedule === "n7");
  assert.deepEqual([n7.overlaps[0].schedule, n7.overlaps[0].run, n7.overlaps[0].agents.length, n7.overlaps.length, n7.more_overlaps, n7.overlaps[1].agents.length, n7.overlaps[1].more_agents], ["both", 1, 2, 4, 3, 4, 22]);
});

// As in TestOldFacts of the server.
test("a fact of the demo is old once a later run of its job passed without it", async () => {
  const d = demo(), check = async () => {
    const { from } = await d.get("/facts"), seen = { old: 0, open: 0 };
    for (const [a, jobs] of Object.entries(from)) for (const [job, F] of Object.entries(jobs)) {
      const { runs } = await d.get(`/agents/${a}/runs?job=${job}&each=200`);
      for (const [key, f] of Object.entries(F)) {
        const later = runs.filter((r) => r.started > runs.find((x) => x.run === f.run).started), passed = later.some((r) => ["succeeded", "nothing to do", "reboot pending"].includes(r.result));
        assert.equal(!!f.old, passed, `${a} ${job} ${key}`);
        seen.old += passed;
        seen.open += later.length > 0 && !passed;
      }
    }
    return seen;
  };
  const { old } = await check();
  assert.ok(old > 0);
  await d.run("home01", "patch");
  d.on(SEC);
  assert.ok((await check()).open > 0); // a run that goes on has nothing to say of it yet
});

test("the demo stops where the server does", async () => {
  const d = demo(), { schedules } = await d.get("/schedules"), text = (list, what) => list.filter((x) => x.agent === long("game01")).length + " " + what;
  for (let i = 0; i <= limits.changesLimit; i++) {
    const { revision } = await d.get("/schedules");
    assert.equal((await d.does("/schedules", { revision, reason: "a try", schedules: i % 2 ? schedules : schedules.slice(1) }, "PUT"))[0], 200);
  }
  assert.equal((await d.get("/schedules/changes")).changes.length, limits.changesLimit);
  for (let i = 0; i < 2 * limits.feedOfOne + 4; i++) {
    d.press("network");
    d.on(MIN);
  }
  assert.equal(text((await d.get("/activity")).entries, "entries"), limits.feedOfOne + " entries");
  let last;
  for (let i = 0; i <= 10; i++) {
    last = await d.run("game01", "find-updates");
    if (last.run) await d.ends(last);
  }
  const { runs } = await d.get("/find?q=core libraries");
  assert.deepEqual([runs.length, text(runs, "of game01")], [limits.foundLimit, limits.foundOfOne + " of game01"]);
  assert.match(last.error, /^find-updates is not started: the Upkeep server started it 10 times in the last hour, and the agent takes no more than 10 an hour from it, so not before .* UTC by this machine's clock\./);
  d.on(HOUR);
  assert.ok((await d.run("game01", "find-updates")).run);
});

test("the demo's lists go on to the end, as the server's do", async () => {
  const d = demo();
  for (let i = 0; i < limits.feedOfOne + 20; i++) {
    d.press("network");
    d.on(MIN);
  }
  const walk = async (path, of, name) => {
    const seen = new Map(), left = {};
    let last = Infinity, parts = 0;
    for (let more = ""; ; parts++) {
      const got = await d.get(path + (more && (path.includes("?") ? "&" : "?") + "before=" + encodeURIComponent(more)));
      for (const x of of(got)) {
        const when = x.at ?? x.started;
        assert.ok(!seen.has(name(x)), `${path} has ${name(x)} twice`);
        assert.ok(when <= last, `${path}: ${name(x)} is newer than the one before it`);
        seen.set(name(x), x);
        last = when;
      }
      for (const [a, n] of Object.entries(got.left_out || {})) left[a] = (left[a] || 0) + n;
      if (!(more = got.more)) return { seen, left, parts: parts + 1 };
    }
  };
  const run = (r) => r.agent + "/" + r.run, { agents } = await d.get("/agents"), own = new Map();
  for (const { name } of agents) for (const [k, r] of (await walk(`/agents/${name}/runs`, (x) => x.runs, run)).seen) own.set(k, r);
  const entry = (e) => (e.kind === "run" && e.agent ? run(e) : JSON.stringify(e)), feed = await walk("/activity", (x) => x.entries, entry), all = await walk("/runs", (x) => x.runs, run);
  assert.ok(feed.parts > 1 && all.parts > 5 && own.size > 2000);
  // Those that passed in a schedule's run which has ended are not in the activity, and that one is.
  const under = new Set();
  for (const { name } of (await d.get("/schedules")).schedules) for (const { seen } of [await walk(`/schedules/${name}/runs`, (x) => x.runs.map((r) => ({ ...r, at: r.started })), (r) => r.n)]) for (const r of seen.values()) {
    if (!r.ended) continue;
    assert.ok([...feed.seen.values()].some((e) => e.kind === "run" && e.schedule === name && e.n === r.n), `${name} #${r.n} is not in the activity`);
    for (const t of r.agents) if (["succeeded", "nothing to do", "reboot pending"].includes(t.state)) under.add(run(t));
  }
  assert.ok(under.size > 1500);
  assert.ok(![...feed.seen.keys()].some((k) => under.has(k)));
  assert.deepEqual([...all.seen.keys()].sort(), [...own.keys()].sort());
  const missing = [...own.keys()].filter((k) => !feed.seen.has(k) && !under.has(k)), left = Object.values(feed.left).reduce((a, b) => a + b, 0);
  assert.ok(missing.every((k) => k.startsWith(long("game01"))) && left >= missing.length, `${missing.length} missing, ${left} left out`);
  assert.deepEqual(Object.keys(feed.left), [long("game01")]);
  const L = [...(await walk(`/agents/${long("app01")}/runs?job=find-updates`, (x) => x.runs, (r) => r.run)).seen.keys()];
  for (const [i, run] of L.entries()) {
    const is = await d.get(`/agents/${long("app01")}/runs/${run}`);
    assert.deepEqual([is.run.run, is.older, is.newer], [run, L[i + 1], L[i - 1]]);
  }
  const bad = [...own.values()].filter((r) => ["failed", "blocked", "lost"].includes(r.result));
  assert.deepEqual([...(await walk("/runs?result=failed,blocked,lost", (x) => x.runs, run)).seen.keys()].sort(), bad.map(run).sort());
  assert.deepEqual([...(await walk("/runs?number=5", (x) => x.runs, run)).seen.keys()].sort(), [...own.keys()].filter((k) => /-5(\.\d+)?$/.test(k)).sort());
  for (const p of ["/runs?before=x", "/activity?before=5.1.x", "/activity?result=good", "/runs?number=x", "/schedules/apps/runs?before=x", `/agents/${long("app01")}/runs?each=2&number=5`, `/agents/${long("app01")}/runs?number=x`, "/activity?before=9223372036854775807", "/activity?before=0", "/activity?before=0.0.0", "/activity?before=17.02.2026", "/runs?before=1797465600"]) assert.equal((await d.ask(p)).status, 400, p);
});

test("the demo answers everything that the page asks for", async () => {
  const src = fs.readFileSync(root + "internal/server/page/page.js", "utf8"), d = demo(0), read = [], passed = [];
  assert.deepEqual(src.match(/\b(fetch\(|XMLHttpRequest|EventSource|WebSocket|sendBeacon|import\().*/g), ['fetch("/api/v1" + path, { credentials: "same-origin", headers: { Accept: "application/json" }, signal, ...more }).catch((e) => {'],
    "the page asks in another way than with ask()");
  for (const m of src.matchAll(/\b(api|ask|stream|agentDo|schedDo|listOf)\((?:p, "\w+", )?|\bsend\("(\w+)", |\bpath: /g)) {
    const [call, , verb] = m, what = m[1], line = src.slice(0, m.index).split("\n").length, rest = src.slice(m.index + call.length);
    if (/^(path\b|q\.path\b|beforeOf\(|p, name, base\b|a, what\)|s, what\))/.test(rest) || (call === "path: " && /^(agentDo|schedDo)\(/.test(rest))) { // it is passed on, and read where it comes from
      if (call !== "path: ") passed.push(src.slice(src.lastIndexOf("\n", m.index) + 1, m.index + call.length));
      continue;
    }
    const [, own, , text, more] = /^(\w+, )?(["`])(\/?(?:(?!\2).)*)\2([^\n]?[^\n]?[^\n]?)/.exec(rest) || [], base = { agentDo: "/agents/x-1/", schedDo: "/schedules/x-1/" }[what];
    assert.ok(text && !!own === !!base && (!more.startsWith(" + ") || text.includes("?")), `page.js:${line}: this test cannot read which path it asks for`);
    const path = (base || "") + text.replace(/\$\{which\}$/, "").replace(/\$\{[^}]*\}/g, "x-1"); // which is a query
    assert.ok(!path.includes("${"), `page.js:${line}: this test cannot read ${path}`);
    const method = verb || (base || call === "path: " ? "POST" : "GET"), r = await d.ask(path, method === "GET" ? {} : { method, body: "{}" });
    assert.notEqual(await r.text(), "404 page not found\n", `page.js:${line} asks for ${method} ${path}, and the demo does not answer it`);
    read.push(method + " " + path);
  }
  assert.ok(new Set(read).size > 25, read.join("\n"));
  assert.deepEqual(passed, ["async function ask(", "async function api(", "    return await read(await ask(", "const send = async (method, path, body, signal) => (await ask(", "async function stream(", "  const reader = (await ask(",
    '    const answer = q.send ? await q.send(reason, days) : await send("POST", ',
    "async function listOf(", "  const next = async (more) => { const part = await api(", "  const first = await api(", "    fill(L, await api("], "these pass a path on: what is given to a new one of them has to be read here too");
});

test("who may do what, and what a change needs", async () => {
  const level = ["viewer", "operator", "admin"], fill = { agent: long("app01"), job: "patch", run: "patch-1", name: "db", n: "1" };
  for (const [i, who] of level.entries()) {
    const d = demo(0);
    d.be(who);
    for (const [e, role] of Object.entries(roles).filter(([e, role]) => !e.startsWith("GET") && role !== "code" && e !== "POST /sign-out")) { // which the page asks for with a form
      const [method, path] = e.split(" "), [status, said] = await d.does(path.replace(/\{(\w+)\}/g, (_, k) => fill[k]), { reason: "a try" }, method);
      assert.notEqual(said, "404 page not found\n", `the demo has no ${e}`);
      assert.equal(status === 403, i < level.indexOf(role), `${e} as ${who}: ${status}, and it needs ${role}`);
    }
  }
  const d = demo(), a = `/agents/${long("wrk01")}`, is = async (path, status, error) => assert.deepEqual(await d.asks(path), [status, { error }]);
  await is(a + "/quarantine", 403, "visitor is an operator, and this needs an admin");
  await is(a + "/quarantine/end", 403, "visitor is an operator, and this needs an admin");
  d.be("viewer");
  assert.equal((await d.get("/me")).changes, false);
  for (const p of [a + "/pause", a + "/jobs/patch/run", "/schedules/worker/run"]) await is(p, 403, "visitor is a viewer, and this needs an operator or more");
  assert.equal((await d.does("/schedules/check", { schedules: [] }))[0], 200);
  assert.equal((await d.does("/schedules", {}, "PUT"))[0], 403);
  assert.deepEqual(await d.does("/sign-in/code"), [501, { error: "the demo has no sign-in, so there is no code for upkeepctl" }]); // without a body, as the page asks
  d.be("operator");
  assert.deepEqual(await d.does(a + "/pause", { reason: " " }), [400, { error: "every action needs a reason, for the audit log, of at most 1024 bytes" }]);
  assert.deepEqual(await d.does(a + "/pause", { reason: "å".repeat(513) }), [400, { error: "every action needs a reason, for the audit log, of at most 1024 bytes" }]);
  for (const [why, error] of [["now\u202eton", 'a character that cannot be shown, U+202E, after "now"; leave it out'], ["one\ntwo", 'a line break after "one"'], ["\ufeffx", 'a character that cannot be shown, U+FEFF, after ""; leave it out']]) {
    assert.deepEqual(await d.does(a + "/pause", { reason: why }), [400, { error: "a reason is one line of text, and this one has " + error }]);
  }
  await is("/agents/nobody/pause", 404, "nobody is not in the Upkeep server's list of machines");
  await is("/schedules/none/pause", 404, "there is no schedule none");
  await is(a + "/runs/patch/abort", 404, "patch is not a run's name, such as patch-15");
  await is(a + "/jobs/Wipe/run", 404, "Wipe is not a job's name, such as patch");
});

test("an agent is paused, quarantined, and refuses", async () => {
  const d = demo(), a = `/agents/${long("wrk01")}`;
  assert.deepEqual(await d.asks(a + "/resume"), [409, { error: "it is not paused" }]);
  assert.deepEqual(await d.asks(a + "/pause"), [200, { paused: true }]);
  assert.match((await d.asks(a + "/pause"))[1].error, /^visitor paused it already, on \d{4}-\d\d-\d\d 08:00: a try; resume it first to change that$/);
  assert.equal((await d.agent("wrk01")).status, "paused");
  assert.equal((await d.agent("wrk01")).next[0].off, "agent paused");
  const [, { run: n }] = await d.asks("/schedules/worker/run");
  assert.equal((await d.turn("worker", n, "wrk01")).note, "it is paused, by visitor");
  assert.deepEqual(await d.asks("/schedules/worker/run"), [409, { error: `schedule worker #${n} still goes on` }]);
  await d.until(async () => (await d.sched("worker", n)).ended, 3 * HOUR);
  assert.match((await d.sched("worker", n)).summary, /^4 of 5 agents passed; wrk01\S* skipped$/);
  assert.deepEqual(await d.asks(a + "/resume"), [200, { paused: false }]);

  d.on(SEC);
  d.be("admin");
  assert.deepEqual(await d.asks(a + "/quarantine"), [200, { quarantined: true }]);
  const q = await d.agent("wrk01");
  assert.deepEqual([q.status, q.connected, d.now() - q.said_at < 30 * SEC, q.lost_since, q.next[0].off], ["quarantined", false, true, undefined, "agent quarantined"]);
  assert.deepEqual((await d.feed(2)).sort(), ["disconnected: quarantined", "quarantined the agent"]);
  assert.match((await d.run("wrk01", "patch")).error, /^wrk01\S+ is quarantined, by visitor on .*: a try\. The Upkeep server refuses it until an admin ends that$/);
  assert.match(await d.ends(await d.patch("wrk02")), /needs the lease, and wrk01\S+ did not answer\. Nobody gets the lease until every member answers/);
  const { key } = await d.agent("wrk01"), short = key.hash.slice(0, 16) + "…";
  assert.match(key.hash, /^sha256\/\/[A-Za-z0-9+/]{42}A=$/);
  assert.ok(key.out && key.since < key.out);
  assert.match((await d.asks(a + "/quarantine/end"))[1].error, /^the list of machines still has the key that wrk01\S+ had before the quarantine: sha256\/\/\S{8}…, since [\d-]+ 11:00\. Whoever may have taken it/);
  assert.match((await d.does(a + "/quarantine/end", { reason: "a try", key: "none" }))[1].error, /^the list of machines has a key for it now: sha256\S+, since .+\. Look again$/);
  assert.match((await d.does(a + "/quarantine/end", { reason: "a try", key: "sha256//another" }))[1].error, /^the list of machines has another key for it now than the one that you were shown: sha256/);
  assert.deepEqual(await d.does(a + "/quarantine/end", { reason: "a try", key: key.hash, same_key: true }), [200, { quarantined: false, key: key.hash, since: key.since }]);
  assert.equal((await d.feed())[0], "ended the agent's quarantine: it keeps its key, " + short);
  assert.equal((await d.agent("wrk01")).key.out, undefined);
  d.on(MIN);
  assert.match((await d.feed())[0], /^reconnected after 1m\d+s, version/);

  const r = await d.run("wrk01", "find-updates");
  assert.deepEqual(await d.run("wrk01", "patch"), { status: 409, error: `it is running ${r.run.replace("updates-", "updates #")}, and runs one job at a time` });
  assert.match((await d.run("backup01", "patch")).error, /^it is blocked since .* UTC, and patch needs the lease\. The reason is patch #\d+, step post-check, .*\. Look at the machine, then run upkeep-agent resume on it, as root$/);
});

test("a run is aborted until its first step with the lease has begun", async () => {
  const d = demo(), abort = ({ host, run }) => d.asks(`/agents/${long(host)}/runs/${run}/abort`), at = (r, step) => d.until(async () => (await d.agent(r.host)).running?.steps.at(-1)?.name === step, HOUR);
  const by = "aborted by the Upkeep server, for visitor";
  let r = await d.run("k3s01", "find-updates");
  d.on(SEC);
  assert.deepEqual(await abort(r), [202, { asked: "the run's messages say whether it was aborted" }]);
  assert.deepEqual((await d.says(r)).slice(-2), [by, `aborted after 1s: ${by}`]);
  await abort(r); // it has ended
  assert.equal((await d.says(r)).at(-1), `aborted after 1s: ${by}`);

  r = await d.patch("k3s01");
  await d.until(async () => (await d.agent("k3s01")).lease?.held, 5 * MIN);
  await abort(r); // a check of the other members
  assert.deepEqual((await d.says(r)).slice(-3, -1), [by, "the lease is over, and another member can have it"]);

  r = await d.patch("k3s01");
  await at(r, "drain");
  await abort(r);
  assert.match((await d.says(r)).at(-1), /^an abort is refused: patch #\d+ has begun its first step with the lease, drain: the machine may be half changed, so the run goes on to its end$/);
  assert.match(await d.ends(r), /^(succeeded|reboot pending)/);
});

test("a failure with the lease blocks at its step, and a resumed run goes on from there", async () => {
  const d = demo(), abort = ({ host, run }) => d.asks(`/agents/${long(host)}/runs/${run}/abort`), steps = async (r) => (await d.get(`/agents/${long(r.host)}/runs`)).runs.find((x) => x.run === r.run).steps.map((s) => s.name);
  d.press("resume"); // backup01 is well again
  d.on(HOUR);
  const { trouble } = d.machine("k3s02"), broken = await d.patch("k3s02"), nr = (r) => r.run.replace("-", " #");
  await d.until(async () => (await d.agent("k3s02")).running.steps.at(-1).name === "drain", 10 * MIN); // the pre-check has passed
  trouble.unit = "k3s.service";
  const said = await d.ends(broken), { blocked: [b], lease } = await d.agent("k3s02");
  assert.match(said, new RegExp(`^blocked after .*Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step ${b.step} again and every step after it$`));
  assert.ok(lease.held, "it keeps the lease");
  assert.match(await d.ends(await d.patch("k3s01")), new RegExp(`needs the lease, and k3s02\\S+ has it since .*, for ${nr(broken)}`));

  d.press("resume");
  const r = { host: "k3s02", run: (await d.agent("k3s02")).running.run };
  assert.match((await d.says(r))[0], new RegExp(`^started, to go on with ${nr(broken)} from step ${b.step}, where it had stopped, asked for by alice as root$`));
  await abort(r);
  assert.ok((await d.says(r)).includes(`an abort is refused: ${nr(r)} goes on with ${nr(broken)}, which had blocked the agent: it gets to its end, or leaves the agent blocked again`));
  assert.match(await d.ends(r), /^succeeded/);
  assert.equal((await steps(r))[0], b.step);
  const { blocked, lease: over, last } = await d.agent("k3s02");
  assert.deepEqual([blocked, over, last.run], [undefined, undefined, r.run]);
});

// As in internal/server/pause_test.go.
test("a pause ends by itself, a start is skipped, and one is made at a time that a person chose", async () => {
  const d = demo(), s = (name, what, more) => d.does(`/schedules/${name}/${what}`, { reason: "a try", ...more }), of = d.schedule, day0 = Math.floor(d.now() / DAY) * DAY;
  const coming = async (name) => (await d.get("/schedules/coming")).starts.filter((x) => x.schedule === name), at = (days, h) => day0 + days * DAY + h * HOUR;

  // storage is paused for some days, over a start of its own, and goes on by itself.
  const was = await of("storage");
  assert.deepEqual([was.paused.until, was.next > was.paused.until, was.once_off], [at(6, 8), true, undefined]);
  assert.deepEqual((await coming("storage")).map((x) => x.off), ["paused"]);
  assert.match((await s("storage", "pause", { until: text(at(9, 8)) }))[1].error, /^alice paused it already, on \S+ 15:12 until \S+ 08:00: new disks in ceph02 this week; resume it first to change that$/);
  d.on(6 * DAY);
  const then = await of("storage");
  assert.deepEqual([then.paused, then.next, then.missed], [undefined, was.next, undefined]); // a person had it so
  const ended = (await d.get("/activity?kind=person")).entries.find((e) => e.schedule === "storage");
  assert.deepEqual([ended.text, ended.by, ended.at], ["had paused the schedule until now", "alice", was.paused.until]);

  // What is not a time, or not one that is still to come.
  const e = demo(), S = (name, what, more) => e.does(`/schedules/${name}/${what}`, { reason: "a try", ...more });
  for (const [until, why] of [["tomorrow", /^until: tomorrow is not a time such as \S+ 08:00, by the Upkeep server's clock, UTC$/], ["2026-02-30 08:00", /is not a time/], ["2026-12-01 8:00", /is not a time/], [text(at(0, 1)), /has passed, by the Upkeep server's clock, UTC$/], [text(at(400, 1)), /is more than a year from now$/]]) {
    const [status, { error }] = await S("db", "pause", { until });
    assert.equal(status, 400, until);
    assert.match(error, why);
  }

  // The next start is skipped, and only that one.
  const { next } = await e.schedule("worker"), start = next;
  assert.deepEqual(await S("worker", "skip"), [400, { error: "start is needed: which start is meant, in Unix milliseconds, as GET /api/v1/schedules says it" }]);
  assert.match((await S("worker", "skip", { start: start + DAY }))[1].error, /^its next start is on \S+ 02:00, and not on \S+ 02:00$/);
  assert.deepEqual(await S("worker", "skip", { start }), [200, { start }]);
  assert.match((await S("worker", "skip", { start: (await e.schedule("worker")).next }))[1].error, /^visitor had it skip its start on \S+ 02:00 already: a try\. It skips one at a time; for more, pause it until a time$/);
  assert.deepEqual([(await e.schedule("worker")).next > start, (await e.get("/schedules/coming")).starts.find((x) => x.schedule === "worker").off, (await e.agent("wrk01")).next.find((n) => n.schedule === "worker").at > start], [true, "skipped", true]);
  assert.deepEqual(await S("worker", "skip/undo", { start }), [200, { start }]);
  assert.deepEqual([(await e.schedule("worker")).next, await S("worker", "skip/undo", { start })], [start, [409, { error: `it does not skip its start on ${text(start)}` }]]);
  await S("worker", "skip", { start });
  const { revision, schedules } = await e.get("/schedules"), later = schedules.map((x) => (x.name === "worker" ? { ...x, at: "02:30" } : x));
  const [, tried] = await e.does("/schedules/check", { schedules: later, name: "worker" });
  assert.equal(tried.what[1], `changed worker: skips no start any more, as it has none on ${text(start)} now, which visitor had it skip`);
  assert.equal(tried.warnings[0], `visitor had it skip the start on ${text(start)}, which it does not have any more, so it skips none`);
  const { runs } = await e.schedule("worker");
  e.on(start - e.now() + HOUR);
  const passed = await e.schedule("worker");
  assert.deepEqual([passed.runs, passed.missed?.start === start, passed.skipped], [runs, false, undefined]);
  e.on(4 * DAY); // and the one after it is made
  assert.deepEqual([(await e.schedule("worker")).runs, (await e.schedule("worker")).skipped], [runs + 1, undefined]);
  assert.equal((await e.does("/schedules", { revision, schedules: later, reason: "a try" }, "PUT"))[0], 200);
  const again = (await e.schedule("worker")).next;
  await S("worker", "skip", { start: again });
  await e.does("/schedules", { revision: revision + 1, schedules, reason: "a try" }, "PUT");
  assert.equal((await e.schedule("worker")).skipped, undefined, "02:30 is not a start of it any more");

  // A run at a chosen time, one at a time, and taken back.
  const f = demo(), F = (name, what, more) => f.does(`/schedules/${name}/${what}`, { reason: "a try", ...more }), t = at(0, 11);
  assert.deepEqual(await F("k3s", "run", { at: text(t) }), [202, { start: t }]);
  assert.match((await F("k3s", "run", { at: text(t + HOUR) }))[1].error, /^visitor asked for a run of it on \S+ 11:00 already: a try\. It takes one at a time; undo that first$/);
  assert.deepEqual([(await f.schedule("k3s")).once.start, (await f.agent("k3s01")).next.find((n) => n.schedule === "k3s").at, (await f.get("/schedules/coming")).starts.find((x) => x.schedule === "k3s").by], [t, t, "visitor"]);
  assert.match((await F("k3s", "run/undo", { start: t + HOUR }))[1].error, /^nobody asked for a run of it on \S+ 12:00, or somebody undid that$/);
  assert.deepEqual([await F("k3s", "run/undo", { start: t }), (await f.schedule("k3s")).once], [[200, { start: t }], undefined]);
  await F("k3s", "run", { at: text(t) });
  const n = (await f.schedule("k3s")).runs + 1;
  f.on(t - f.now() + 10 * SEC);
  const { by, asked, from, agents } = await f.sched("k3s", n);
  assert.deepEqual([by, asked < t, from, (await f.schedule("k3s")).once], ["visitor", true, undefined, undefined]);
  assert.equal((await f.get("/schedules/k3s/runs")).runs[0].asked, asked);
  assert.equal((await f.get(`/agents/${long("k3s01")}/runs/${agents[0].run}`)).run.by, "the Upkeep server, for schedule k3s, asked for by visitor");
  assert.ok((await f.get("/activity?kind=person")).entries.some((x) => x.text === "had asked for this run at this time" && x.n === n));

  // A pause that comes after it stops it, and one that was there does not. A run that still goes on is in its way.
  await F("tools", "pause");
  const no = await F("tools", "run", { at: text(f.now() + 10 * MIN) });
  assert.deepEqual([no[0], no[1].despite, await F("tools", "run", { despite: ["freeze"] })], [409, ["pause"], no]);
  assert.match(no[1].error, /^it is paused, by visitor on \S+ \d\d:\d\d: a try$/);
  assert.equal((await F("tools", "run", { at: text(f.now() + 10 * MIN), despite: ["pause"] }))[0], 202);
  assert.match((await f.feed())[0], /^asked for a run of the schedule on \S+ \d\d:\d\d, despite the pause by visitor$/);
  await F("lb-ldap", "run", { at: text(f.now() + 10 * MIN) });
  f.on(SEC);
  await F("lb-ldap", "pause");
  await F("k3s", "run", { at: text(f.now() + 2 * MIN) });
  const sinceThen = f.now();
  assert.deepEqual([(await f.schedule("tools")).once_off, (await f.schedule("lb-ldap")).once_off, (await f.agent("lb01")).next.find((x) => x.schedule === "lb-ldap").at], [undefined, "paused", undefined]);
  assert.equal((await f.get("/schedules/coming")).starts.find((x) => x.schedule === "k3s").overlaps[0].schedule, "k3s");
  f.on(12 * MIN);
  assert.deepEqual([(await f.schedule("tools")).last_start >= sinceThen, (await f.schedule("lb-ldap")).missed.why, (await f.schedule("k3s")).missed.why], [true, "the schedule was paused after visitor had asked for it", `schedule k3s #${n} still went on`]);
  assert.ok((await f.get("/activity?kind=alert")).entries.some((x) => x.text === "did not make the run that visitor had asked for: the schedule was paused after visitor had asked for it"));

  // At the time of its own start that one is made, and Coming up says so of the other.
  const h = demo(), its = (await h.schedule("worker")).next;
  await h.does("/schedules/worker/run", { reason: "a try", at: text(its) });
  const [own, chosen] = (await h.get("/schedules/coming")).starts.filter((x) => x.schedule === "worker");
  assert.deepEqual([own.by, own.at, (own.overlaps || []).some((o) => o.schedule === "worker"), chosen.by, chosen.at, chosen.overlaps.some((o) => o.schedule === "worker")], [undefined, its, false, "visitor", its, true]);

  // An agent's pause with an end: the schedules have it again from then on.
  const g = demo(), a = `/agents/${long("wrk01")}`, end = at(0, 9);
  assert.deepEqual(await g.does(a + "/pause", { reason: "a try", until: text(end) }), [200, { paused: true }]);
  assert.deepEqual([(await g.agent("wrk01")).paused.until, (await g.agent("wrk01")).next.find((x) => x.schedule === "worker").at], [end, (await g.schedule("worker")).next]);
  assert.match((await g.does("/schedules/check", { schedules, name: "worker" }))[1].warnings.join(), /wrk01\S+ is paused, by visitor, and is skipped until \S+ 09:00/);
  await g.asks("/schedules/worker/run"); // in which wrk03 waits, and has its turn if that comes after the pause
  g.on(SEC);
  assert.ok((await g.agent("wrk03")).next.find((x) => x.schedule === "worker").waits);
  assert.deepEqual(await g.does(`/agents/${long("wrk03")}/pause`, { reason: "a try", until: text(end) }), [200, { paused: true }]);
  assert.ok((await g.agent("wrk03")).next.find((x) => x.schedule === "worker").waits);
  g.on(end - g.now() + SEC);
  assert.deepEqual([(await g.agent("wrk01")).status, (await g.feed(1))[0]], ["online", "had paused the agent until now"]);
  // Until then whoever runs a job on it has to say so.
  await g.does(a + "/pause", { reason: "a try" });
  const refused = await g.asks(a + "/jobs/find-updates/run");
  assert.deepEqual([refused[0], refused[1].despite, (await g.does(a + "/jobs/find-updates/run", { reason: "a try", despite: ["pause"] }))[0], (await g.feed())[0]], [409, ["pause"], 201, "asked for a run, despite the pause by visitor"]);
});

// As in internal/server/job_pause_test.go.
test("one job is paused on one agent, and only whoever resumes the agent resumes it too", async () => {
  const d = demo(), a = `/agents/${long("wrk01")}`, job = a + "/jobs/patch", at = d.now() + DAY, of = async (job) => (await d.agent("wrk01")).next.find((x) => x.job === job), schedules = (await d.get("/schedules")).schedules;
  assert.deepEqual(await d.asks(job + "/resume"), [409, { error: "patch is not paused on it" }]);
  assert.deepEqual(await d.asks(a + "/jobs/none/pause"), [404, { error: `${long("wrk01")} has no job none` }]);
  assert.deepEqual(await d.asks(job + "/pause"), [200, { paused: true }]);
  assert.match((await d.asks(job + "/pause"))[1].error, /^visitor paused it already, on .*; resume it first to change that$/);
  assert.deepEqual(await d.asks(a + "/resume"), [409, { error: `it is not paused itself, only patch (paused by visitor). To end that: upkeepctl agent resume ${long("wrk01")} --job patch` }]);
  assert.deepEqual([(await of("patch")).off, (await of("find-updates")).off, (await d.agent("wrk01")).status], ["job paused", undefined, "online"]);
  assert.match((await d.does("/schedules/check", { schedules, name: "worker" }))[1].warnings.join(), /wrk01\S+ skips patch until somebody ends that: visitor paused it there/);
  const turn = (await d.get("/schedules/worker/now")).agents.find((x) => x.agent === long("wrk01"));
  assert.deepEqual([turn.turn, turn.why, turn.text], ["skipped", "job paused", "patch paused by visitor"]);
  const [, { run: n }] = await d.asks("/schedules/worker/run");
  await d.until(async () => (await d.turn("worker", n, "wrk01")).state === "skipped", HOUR);
  assert.equal((await d.turn("worker", n, "wrk01")).note, "patch is paused on it, by visitor");
  const [status, no] = await d.asks(job + "/run");
  assert.deepEqual([status, no.despite, /^patch is paused on it, by visitor on /.test(no.error)], [409, ["pause"], true]);

  // The agent's pause and the job's stand beside each other: the end of one is not the end of the other.
  const [, { jobs }] = await d.does(a + "/pause", { reason: "a disk", until: text(at) });
  assert.deepEqual([Object.keys(jobs), (await of("patch")).off, (await of("find-updates")).off], [["patch"], "job paused", undefined]);
  assert.match((await d.asks(a + "/pause"))[1].error, /; resume it first to change that\. That resumes patch \(paused by visitor\) too$/);
  const both = (await d.asks(job + "/run"))[1];
  assert.deepEqual([both.despite, both.error.split("; ").map((x) => x.split(", by")[0])], [["pause"], ["it is paused", "patch is paused on it"]]);
  d.on(at - d.now() + SEC);
  assert.deepEqual([(await d.agent("wrk01")).paused, Object.keys((await d.agent("wrk01")).paused_jobs)], [undefined, ["patch"]]);
  await d.asks(a + "/pause");
  assert.deepEqual((({ paused, agent }) => [paused, agent.by])((await d.asks(job + "/resume"))[1]), [false, "visitor"]); // the agent's own stays
  assert.match((await d.asks(job + "/resume"))[1].error, /^patch is not paused on it: the whole agent is, by visitor on /);
  // But whoever resumes the agent resumes all of it.
  await d.asks(job + "/pause");
  const [ok, resumed] = await d.asks(a + "/resume");
  assert.deepEqual([ok, resumed.paused, Object.keys(resumed.jobs), (await d.feed())[0]], [200, false, ["patch"], "resumed the agent, and with it patch (paused by visitor)"]);
  assert.deepEqual([(await d.agent("wrk01")).paused_jobs, (await of("patch")).off], [undefined, undefined]);
  // One with an end ends by itself.
  await d.does(job + "/pause", { reason: "a try", until: text(d.now() + DAY) });
  assert.ok((await of("patch")).at);
  d.on(DAY + SEC);
  assert.ok((await d.get("/activity?kind=person")).entries.some((x) => x.text === "had paused patch on the agent until now"));
  assert.equal((await d.agent("wrk01")).paused_jobs, undefined);
});

// As in internal/server/freeze_test.go.
test("no schedule starts anything in a freeze, and each goes on after it", async () => {
  const d = demo(), of = d.schedule, day0 = Math.floor(d.now() / DAY) * DAY, at = (days, h) => day0 + days * DAY + h * HOUR, day = (n) => text(at(n, 0)).slice(0, 10), days = (from, to) => ({ from: day(from), to: day(to), reason: "a try" });
  const put = async (change, what = "/schedules", method = "PUT") => { const { revision, schedules, freezes } = await d.get("/schedules"); return d.does(what, { ...(method === "PUT" && { revision, reason: "a try" }), schedules, freezes: change?.(freezes) }, method); };
  const { freezes } = await d.get("/schedules");
  assert.deepEqual(freezes, [{ from: day(20), to: day(22), reason: "the office moves" }]);
  assert.match((await put(null))[1].error, /^the schedules were not changed: the change says nothing of the freezes, and there is one from \S+ to \S+ \(the office moves\)/);
  for (const [f, why] of [[days(3, 2), /^freeze 2: its last day, \S+, is before its first, /], [days(1, 367), /^freeze 2: it is longer than 366 days$/], [{ ...days(1, 1), to: "2027-02-30" }, /^freeze 2: to is "2027-02-30", and has to be its last day, /], [{ ...days(1, 1), reason: " " }, /^freeze 2: it needs a reason/], [freezes[0], /^freeze 2: another freeze has the same days$/]])
    assert.match((await put((F) => [...F, f], "/schedules/check", "POST"))[1].problems[0], why);
  assert.deepEqual((await put((F) => [days(-3, -1), ...F]))[1], { revision: (await d.get("/schedules")).revision, what: [], warnings: [`the freeze from ${day(-3)} to ${day(-1)} is over, as it is ${day(0)} by the Upkeep server's clock, so it is left out`] });

  // worker has a start in it, and a run that somebody asked for before.
  const { next, runs } = await of("worker");
  assert.equal(next, at(3, 2));
  await d.does("/schedules/worker/run", { reason: "a try", at: text(at(3, 12)) });
  const what = [`froze ${day(2)} to ${day(5)}: a try`, `changed worker: does not make the run on ${text(at(3, 12))}, which visitor had asked for, because of the freeze`];
  assert.deepEqual((await put((F) => [...F, days(2, 5)], "/schedules/check", "POST"))[1].what, what);
  assert.equal((await of("worker")).once_off, undefined);
  assert.deepEqual((await put((F) => [...F, days(2, 5)]))[1].what, what);
  const w = await of("worker"), coming = (await d.get("/schedules/coming")).starts.filter((x) => x.schedule === "worker");
  assert.deepEqual([w.frozen, w.next, w.once_off, ...coming.map((x) => x.off)], [days(2, 5), at(7, 2), "frozen", "frozen", "frozen", undefined]);
  const its = (await d.get("/agents")).agents.map((a) => (a.next || []).find((n) => n.schedule === "worker")).filter(Boolean);
  assert.ok(its.length && its.every((n) => n.at === at(7, 2) && n.frozen), JSON.stringify(its));
  assert.deepEqual((await put((F) => F.filter((f) => f.reason !== "a try"), "/schedules/check", "POST"))[1].what, [`unfroze ${day(2)} to ${day(5)}: a try`, `changed worker: makes the run on ${text(at(3, 12))} after all, which visitor had asked for`]);
  assert.deepEqual((await d.does("/schedules/check", { ...(await d.get("/schedules")), revision: undefined, name: "worker" }))[1].next[0], at(7, 2));
  const first = async (h) => { const { first: t, past, frozen } = await d.get("/schedules/worker/first?from=" + encodeURIComponent(text(at(3, h)))); return [t, past, frozen]; };
  assert.deepEqual([await first(1), await first(-47), (await d.get("/schedules/worker/now")).frozen], [[at(7, 2), days(2, 5), days(2, 5)], [at(7, 2), days(2, 5), undefined], undefined]);

  // In it nothing starts by itself, which is no missed start, and what a person asks for then does if they say so.
  d.on(at(3, 13) - d.now());
  const then = await of("worker");
  assert.deepEqual([then.runs, then.missed], [runs, { start: at(3, 12), why: "that day was frozen after visitor had asked for it", by: "visitor" }]);
  assert.deepEqual((await d.get("/activity?kind=alert")).entries.filter((e) => e.schedule === "worker" && e.at > at(2, 0)).map((e) => e.text), ["did not make the run that visitor had asked for: that day was frozen after visitor had asked for it"]);
  assert.deepEqual((await d.get("/schedules/worker/now")).frozen, days(2, 5));
  const no = [409, { error: `there is a freeze from ${day(2)} to ${day(5)}: a try`, despite: ["freeze"] }], despite = ["freeze"], job = `/agents/${long("app01")}/jobs/find-updates/run`;
  for (const [path, more] of [["/schedules/worker/run", { at: text(at(3, 14)) }], ["/schedules/db/run"], ["/schedules/db/run", { despite: ["pause"] }], [job]]) assert.deepEqual(await d.does(path, { reason: "a try", ...more }), no, path);
  assert.deepEqual(await d.does("/schedules/db/run", { reason: "a try", despite: ["block"] }), [400, { error: "despite: block is neither pause nor freeze" }]);
  assert.deepEqual(await d.does("/schedules/worker/run", { reason: "a try", at: text(at(3, 14)), despite }), [202, { start: at(3, 14), frozen: days(2, 5) }]);
  assert.equal((await of("worker")).once_off, undefined);
  assert.deepEqual(await d.does("/schedules/db/run", { reason: "a try", despite }), [201, { run: (await of("db")).runs, frozen: days(2, 5) }]);
  assert.equal((await d.does(job, { reason: "a try", despite }))[0], 201);
  assert.deepEqual(await d.feed(3), ["asked for a run", "ran the schedule now", `asked for a run of the schedule on ${text(at(3, 14))}`].map((x) => `${x}, despite the freeze from ${day(2)} to ${day(5)}`));
  assert.deepEqual([(await d.sched("db", (await of("db")).runs)).frozen, (await d.get("/schedules/db/runs")).runs[0].frozen], [true, true]);
  d.on(HOUR + SEC);
  assert.equal((await of("worker")).runs, runs + 1);
  d.on(at(7, 3) - d.now());
  assert.deepEqual([(await d.get("/schedules")).freezes, (await of("worker")).frozen, (await of("worker")).runs], [freezes, undefined, runs + 2]);
  assert.deepEqual((await d.get("/activity?kind=person")).entries.filter((x) => /^had frozen/.test(x.text)), [{ at: at(6, 0), kind: "person", by: "visitor", text: `had frozen ${day(2)} to ${day(5)}, until now`, reason: "a try" }]);

  // Another freeze keeps some of the days of one that goes.
  await put((F) => [...F, days(8, 12), days(11, 13), days(14, 15)]);
  const without = async (...f) => (await put((F) => F.filter((x) => !f.includes(x.from)), "/schedules/check", "POST"))[1].what;
  assert.deepEqual([await without(day(8)), await without(day(14)), await without(day(8), day(14))], [[`unfroze ${day(8)} to ${day(12)}: a try`, `kept ${day(11)} to ${day(12)} frozen, as another freeze has these days`],
    [`unfroze ${day(14)} to ${day(15)}: a try`], [`unfroze ${day(8)} to ${day(12)}: a try`, `unfroze ${day(14)} to ${day(15)}: a try`, `kept ${day(11)} to ${day(12)} frozen, as another freeze has these days`]]);
  assert.deepEqual((await put((F) => [...F.filter((x) => x.from !== day(8)), days(6, 9), days(10, 10)], "/schedules/check", "POST"))[1].what.at(-1), `kept ${day(8)} to ${day(12)} frozen, as another freeze has these days`);

  // A run on the evening before one ends with that, and Coming up says so.
  const g = demo(), evening = async (o) => {
    const { revision, schedules } = await g.get("/schedules"), [status, x] = await g.does("/schedules", { revision, schedules: [...schedules.filter((s) => s.name !== "over"), { name: "over", job: "patch", targets: [long("wrk01"), long("wrk02")], at_once: 1, ...o }], freezes: [days(1, 1), days(2, 2)], reason: "a try" }, "PUT");
    assert.equal(status, 200, x.error);
    return (await g.get("/schedules/coming")).starts.filter((s) => s.schedule === "over").map((s) => [s.at, s.until, s.freeze, s.late, s.off]).slice(0, 2);
  };
  assert.deepEqual(await evening({ window: "20:00-04:00" }), [[at(0, 20), at(1, 0), true, undefined, undefined], [at(1, 20), at(2, 0), true, undefined, "frozen"]]);
  assert.deepEqual((await evening({ window: "23:58-04:00" }))[0], [at(1, 0) - 2 * MIN, at(1, 0), true, true, undefined]);
  assert.deepEqual((await evening({ window: "20:00-23:00" }))[0], [at(0, 20), at(0, 23), undefined, undefined, undefined]);
  assert.deepEqual((await evening({ at: "20:00" }))[0], [at(0, 20), undefined, undefined, undefined, undefined]);
  assert.deepEqual((await evening({ at: "23:58" }))[0], [at(1, 0) - 2 * MIN, at(1, 0), true, true, undefined]);

  // One that begins while a schedule's own run goes on ends that, as the end of its window does, and not a person's.
  const e = demo(0), own = Object.fromEntries((await e.get("/schedules")).status.filter((x) => x.going).map((x) => [x.name, x.going]));
  assert.ok(own.apps);
  await e.asks("/schedules/k3s/run");
  const { revision, schedules } = await e.get("/schedules"), waits = (await e.sched("apps", own.apps)).agents.filter((t) => t.state === "waiting").map((t) => t.agent);
  const [, cuts] = await e.does("/schedules", { revision, schedules, freezes: [days(0, 0)], reason: "a try" }, "PUT");
  assert.ok(waits.length > 1);
  assert.deepEqual(cuts.what.filter((x) => /apps|k3s/.test(x)), [`changed apps: schedule apps #${own.apps} skips ${waits.slice(0, -1).join(", ")} and ${waits.at(-1)}, because of the freeze`,
    `changed k3s: schedule k3s #${(await e.schedule("k3s")).runs} skips ${long("k3s02")} and ${long("k3s03")}, because of the freeze`]);
  assert.deepEqual([(await e.get("/schedules")).frozen, (await e.does(`/agents/${long("wrk04")}/jobs/find-updates/run`, { reason: "a try", despite: ["freeze"] }))[1].frozen], [days(0, 0), days(0, 0)]);
  assert.deepEqual([...new Set((await e.sched("apps", own.apps)).agents.filter((t) => t.state === "skipped").map((t) => t.note))], [`a freeze began, on ${day(0)}: a try`]);
  assert.ok(!(await e.sched("k3s", (await e.schedule("k3s")).runs)).agents.some((t) => t.state === "waiting"));
});

test("a schedule is paused, run, stopped and changed", async () => {
  const d = demo(), s = (what) => d.asks("/schedules/" + what), put = async (change, reason = "a try") => { const { revision, schedules } = await d.get("/schedules"); return d.does("/schedules", { revision, schedules: change(schedules), reason }, "PUT"); };
  assert.deepEqual(await s("db/resume"), [409, { error: "it is not paused" }]);
  assert.deepEqual(await s("db/resume-anyway"), [409, { error: "it is not blocked" }]);
  assert.deepEqual(await s("storage/resume-anyway"), [409, { error: "it is not blocked; it is paused, which resume without --anyway ends" }]);
  assert.deepEqual(await s("storage/resume"), [200, { paused: false }]);
  assert.deepEqual(await s("db/pause"), [200, { paused: true }]);
  assert.match((await s("db/pause"))[1].error, /^visitor paused it already, on .*: a try; resume it first to change that$/);

  const [, { run: n }] = await s("k3s/run"), run = `k3s/runs/${n}`;
  assert.deepEqual(await s(run + "/stop-waiting"), [409, { error: `schedule k3s #${n} is not stopped, so more of its agents may still start; stop it first` }]);
  d.on(10 * SEC);
  assert.deepEqual(await s(run + "/stop"), [202, { stopped: "the agents that run finish, and no other starts" }]);
  assert.match((await s(run + "/stop"))[1].error, /^visitor stopped it already, on .* To count those as lost now, stop waiting for them$/);
  assert.match((await s(run + "/stop-waiting"))[1].stopped, /^the Upkeep server no longer waits for k3s01\S+: each is lost/);
  assert.deepEqual(await s(run + "/stop"), [409, { error: `schedule k3s #${n} does not go on` }]);
  const { agents: turns, result, by } = await d.sched("k3s", n);
  assert.deepEqual([result, by, ...turns.map((x) => x.state)], ["failed", "visitor", "lost", "skipped", "skipped"]);
  assert.equal(turns[1].note, "stopped by visitor");
  assert.equal((await d.get("/schedules/k3s/runs")).runs[0].stopped.reason, "a try");
  assert.match((await d.schedule("k3s")).blocked.failed[0].why, /^visitor stopped waiting for it: its run goes on on the machine/);
  await d.until(async () => !(await d.schedule("k3s")).blocked, HOUR); // its run went on, and succeeded
  assert.ok((await d.feed(3)).includes("no longer blocked: the job succeeded"));

  const list = (await d.get("/schedules")).schedules, was = (await d.get("/schedules")).revision;
  assert.deepEqual(await d.does("/schedules", { revision: was - 1, schedules: [], reason: "x" }, "PUT"), [409, { error: `the schedules are at revision ${was}, and the change was made from ${was - 1}; read them again`, revision: was }]);
  const nightly = { name: "nightly", job: "patch", targets: ["group:lb", long("ci01")], window: "23:00-01:00", wait: "1h" };
  const [, trial] = await d.does("/schedules/check", { schedules: [...list, nightly], name: "nightly" });
  assert.deepEqual(trial.what, [`added nightly: patch on group:lb, ${long("ci01")}, every day in 23:00-01:00, waiting 1h between two`]);
  assert.deepEqual([trial.schedule.at_once, trial.schedule.stop_on_failure, trial.next.length, trial.next[1] - trial.next[0]], [1, true, 4, DAY]);
  assert.deepEqual(trial.warnings, [`${long("lb01")}, ${long("lb02")}, ${long("ci01")} are in schedule lb-ldap, tools too, of the same job`, "going by past runs, it can last longer than the window, and the last agents may not get their turn"]);
  assert.ok(trial.usually > 2 * HOUR && trial.at_most >= trial.usually);
  const wrong = (await d.does("/schedules/check", { schedules: [...list, { name: "X", job: "", targets: ["group:none", "nobody"], days: ["mon", "mon"], at: "2:00", at_once: 101, wait: "x" }], name: "X" }))[1].problems;
  assert.equal(wrong.length, 8, wrong.join("\n"));
  assert.equal(wrong[2], `schedule ${list.length + 1} (X): targets has group none, and no agent has said that it is in group none`);

  for (const [wait, ok] of Object.entries({ "90000ms": 1, ".5h": 1, "1h30m": 1, "+5.m": 1, 0: 1, "24h": 1, "1500us": 1, "24h1ns": 0, "-1m": 0, 5: 0, ".m": 0, "1h ": 0, "5d": 0 })) {
    assert.equal((await d.does("/schedules/check", { schedules: [{ ...nightly, wait }], name: "nightly" }))[1].problems?.length ?? 0, ok ? 0 : 1, wait);
  }

  assert.deepEqual((await put((L) => L))[1].what, []);
  assert.equal((await put((L) => [...L, nightly]))[1].revision, was + 1);
  assert.equal((await put((L) => [...L, nightly]))[0], 400);
  assert.match((await put((L) => L.map((x) => (x.name === "nightly" ? { ...x, at_once: 2, wait: undefined } : x))))[1].what[0], /^changed nightly: at_once 1 → 2; wait 1h → none$/);
  const [, { run: one }] = await s("nightly/run");
  d.on(10 * SEC);
  assert.deepEqual((await put((L) => L.filter((x) => x.name !== "nightly"), "not needed"))[1].what, ["removed nightly"]);
  assert.deepEqual((await d.get("/schedules")).status.at(-1), { name: "nightly", removed: true, going: one, going_since: (await d.sched("nightly", one)).started, runs: one });
  await d.until(async () => (await d.sched("nightly", one)).ended, 3 * HOUR);
  const gone = await d.sched("nightly", one);
  assert.deepEqual([gone.result, gone.stopped.reason, gone.agents[1].note], ["stopped", "the schedule was removed: not needed", "the schedule was removed"]);

  // A name and a job that every object of JavaScript has too.
  assert.equal((await put((L) => [...L, { ...nightly, name: "constructor", job: "constructor", window: undefined, wait: undefined, at: new Date(d.now() + MIN).toISOString().slice(11, 16) }]))[0], 200);
  await d.until(async () => (await d.schedule("constructor")).last?.ended, HOUR);
  assert.match((await d.schedule("constructor")).last.summary, /^0 of 3 agents passed; lb01\S+ refused, /);
  assert.deepEqual((await put((L) => L.filter((x) => x.name !== "constructor")))[1].what, ["removed constructor"]);

  await put((L) => [...L, { ...nightly, wait: undefined, at_once: 1, window: `${new Date(d.now() + MIN).toISOString().slice(11, 16)}-${new Date(d.now() + 2 * MIN).toISOString().slice(11, 16)}` }]);
  await d.until(async () => (await d.sched("nightly", one + 1).catch(() => ({}))).ended, 3 * HOUR);
  assert.match((await d.turn("nightly", one + 1, "ci01")).note, /^the schedule's window closed at \d\d:\d\d$/);
});

test("each control does what it says", async () => {
  const pressed = new Set();
  const on = async (key, f) => { const d = demo(); pressed.add(key); await f(d, () => { const [was] = d.controls[key].is(), got = d.press(key); return { ...got, was, is: d.controls[key].is()[0] }; }); };
  await Promise.all([
    on("network", async (d, press) => {
      const [, { run: n }] = await d.asks("/schedules/apps/run");
      await d.until(async () => (await d.turn("apps", n, "game01")).state === "running", 2 * HOUR);
      assert.deepEqual(press(), { to: "#/agents/" + long("game01"), says: `What runs on game01 goes on, and its output comes later. After 15 minutes schedule apps #${n} counts game01 as lost.`, was: "Cut game01's network", is: "Restore game01's network" });
      const before = (await d.agent("game01")).running.run, r = { host: "game01", run: before }, said = (await d.says(r)).length;
      assert.equal((await d.agent("game01")).status, "lost");
      d.on(14 * MIN);
      assert.equal((await d.turn("apps", n, "game01")).state, "running");
      assert.equal((await d.says(r)).length, said, "what it says meanwhile comes later");
      d.on(2 * MIN);
      assert.match((await d.turn("apps", n, "game01")).note, /^it has not been connected to the Upkeep server since \d\d:\d\d:\d\d, longer than its boot_timeout of 15m0s, while it ran patch-\d+: /);
      assert.ok((await d.schedule("apps")).blocked);
      assert.equal(press().says, "game01 connects again, and sends what it kept.");
      d.on(MIN);
      assert.match((await d.says(r)).at(-1), /^(succeeded|reboot pending|nothing to do) after/);
      assert.match((await d.feed(5)).join("\n"), /^reconnected after 16m\d+s, version/m);
    }),
    on("boot", async (d, press) => {
      assert.equal(press().is, "Let ldap02 boot again");
      press();
      assert.match(await d.ends(await d.run("ldap02", "reboot")), /^succeeded after \S+$/);
      d.on(2 * HOUR); // or it is too soon after the last boot
      press();
      const r = await d.run("ldap02", "reboot");
      d.on(5 * MIN);
      assert.deepEqual([(await d.agent("ldap02")).status, (await d.agent("ldap02")).lease.held], ["down", true]);
      assert.match(await d.ends(await d.run("ldap01", "patch")), /ldap02\S* did not answer; this machine noted that ldap02\S* has the lease since .* UTC, for reboot #2, asked for by the Upkeep server, for visitor, and has not heard that it is over/);
      d.on(10 * MIN);
      assert.equal((await d.agent("ldap02")).status, "lost");
      assert.deepEqual(press().was, "Fix ldap02 at the console");
      assert.match(await d.ends(r), /^succeeded after \S+, with a warning at step reboot$/);
      assert.ok((await d.says(r)).some((x) => /^step reboot: warning: the machine was away for 1\dm\S*, and reboot_limit\.boot_timeout is 15m$/.test(x)));
    }),
    on("behind", async (d, press) => {
      press();
      const r = await d.run("db01", "patch");
      assert.match(await d.ends(r), /^blocked after \S+: step post-failover-check: command \d+, \S+pg-cluster-ok: exit code 1\. Look at the machine/);
      assert.equal((await d.agent("db01")).blocked[0].step, "post-failover-check");
      assert.equal(d.machine("db01").moved, true, "nothing is reverted");
      press();
      for (const one of ["db01", "backup01"]) { // both are blocked, and the control takes the first
        assert.match(d.press("resume").to, new RegExp(`^#/agents/${one}`));
        d.on(HOUR);
      }
      assert.match((await d.agent("db01")).last.result, /^(succeeded|reboot pending)$/);
      assert.equal(d.machine("db01").moved, false);
    }),
    on("config", async (d, press) => {
      press();
      d.on(3 * SEC);
      const { differ } = (await d.get("/groups")).groups.find((g) => g.name === "ldap");
      assert.deepEqual(differ.map((x) => x.peer_check.length), [2, 1]);
      assert.deepEqual([(await d.agent("ldap01")).status, (await d.agent("ldap01")).differs_in], ["config differs", "ldap"]);
      assert.match(await d.ends(await d.run("ldap01", "patch")), /needs the lease, and the group block in the config of ldap02\S*, or the key of a member in its list of machines, is not the same as here\./);
      const { file } = await d.get(`/agents/${long("ldap02")}/config`);
      press();
      d.on(3 * SEC);
      assert.notEqual((await d.get(`/agents/${long("ldap02")}/config`)).file, file);
      assert.equal((await d.get("/groups")).groups.find((g) => g.name === "ldap").differ, undefined);
    }),
    on("resilver", async (d, press) => {
      press();
      assert.match(await d.ends(await d.run("storage01", "patch")), /^deferred after \S+: step pre-check: .*zfs-pool-ok tank: exit code 12 \(not now\)$/);
      press();
      assert.match(await d.ends(await d.run("storage01", "patch")), /^(succeeded|reboot pending|nothing to do)/);
    }),
    on("packages", async (d, press) => {
      press();
      const [, { run: n }] = await d.asks("/schedules/apps/run");
      await d.until(async () => (await d.sched("apps", n)).ended, 3 * HOUR);
      const { agents } = await d.sched("apps", n), { blocked } = await d.schedule("apps");
      assert.deepEqual(agents.slice(1).map((x) => [x.state, x.note]), [["blocked", undefined], ...Array(3).fill(["skipped", `${long("chat01")} failed`])]);
      assert.equal(blocked.failed[0].agent, long("chat01"));
      assert.ok((await d.get("/find?q=Transaction test error")).runs.some((x) => x.agent === long("chat01")));
      press();
      assert.equal((await d.agent("chat01")).status, "blocked");
    }),
    on("resume", async (d, press) => {
      const { step, run: broken } = (await d.agent("backup01")).blocked[0], did = press();
      assert.match(did.to, /^#\/agents\/backup01\S+\/runs\/patch-\d+$/);
      assert.equal(did.says, `${broken.replace("-", " #")} goes on from step ${step}. When it succeeds, backup01 takes every job again.`);
      const run = (await d.agent("backup01")).running.run;
      assert.match(await d.ends({ host: "backup01", run }), /^succeeded after/);
      const { blocked, last, last_change, nothing_to_do } = await d.agent("backup01");
      assert.deepEqual([blocked, last.run, last_change.run, nothing_to_do.run], [undefined, run, broken, run]); // the last step only looked
      assert.equal(d.controls.resume.off(), "No machine is blocked");
    }),
    on("key", async (d, press) => {
      press();
      assert.match((await d.feed())[0], /^disconnected: ldap02\S+: the list of machines has no key \(none\) for it$/);
      const out = await d.agent("ldap02");
      assert.deepEqual([out.status, out.no_key, out.refused.why], ["lost", true, "the list of machines has no key (none) for it"]);
      assert.match(await d.ends(await d.run("ldap01", "patch")), /needs the lease, and ldap02\S+ did not answer\. Nobody gets/);
      press();
      d.on(MIN);
      const { status, no_key, refused } = await d.agent("ldap02");
      assert.deepEqual([status, no_key, refused], ["online", undefined, undefined]);
    }),
    on("hand", async (d, press) => {
      const { to, was, is } = press(), db02 = long("db02"), log = async (n) => (await d.get(`/agents/${db02}/runs`)).runs.slice(0, n).map((r) => [r.run, r.result, r.by, !!r.lease_taken, !!r.lease_over]);
      assert.deepEqual([to, was, is], ["#/agents/" + db02, "Take the lease on db02, to work on it by hand", "Give back the lease that root has on db02"]);
      for (let i = 0; i < 100 && !(await d.agent("db02")).lease?.held; i++) d.on(SEC / 10);
      assert.equal((await d.agent("db02")).lease.checks, "running");
      assert.match(await d.ends({ host: "db02", run: "lease-4" }), /^the machine has the lease, and no other member goes down for a job until it is over\. When/);
      const { lease, last, jobs } = await d.agent("db02");
      assert.deepEqual([lease.run, lease.held, lease.checks, last.run, jobs.includes("lease")], ["lease-4", true, undefined, "lease-4", false]);
      assert.match(await d.ends(await d.patch("db01")), /needs the lease, and db02\S+ has it since .* UTC, to work on it by hand, asked for by alice as root$/);
      assert.match((await d.patch("db02")).error, /patch needs the lease, and root has it since .* UTC, to work on it by hand, asked for by alice as root\. When the machine is well again: sudo upkeep-agent lease release$/);
      const { agents: turns } = await d.get("/schedules/db/now");
      assert.deepEqual(turns.map((x) => [x.turn, x.why, x.text]), [["no lease", "member", `no lease while ${db02} has it, for root to work there by hand`], ["refused", "by hand", "root has the lease, to work on the machine by hand"]]);
      press();
      assert.equal(await d.ends({ host: "db02", run: "lease-5" }), "the lease is over, and another member can have it");
      assert.equal((await d.agent("db02")).lease, undefined);
      assert.deepEqual(await log(2), [["lease-5", "succeeded", "alice as root", false, true], ["lease-4", "succeeded", "alice as root", true, false]]);
      assert.match(await d.ends(await d.patch("db01")), /^(succeeded|reboot pending)/);
    }),
    on("updates", async (d, press) => {
      press();
      assert.equal(d.controls.updates.off(), "They are out");
      const r = await d.run("ci01", "find-updates");
      await d.ends(r);
      assert.ok((await d.get(`/find?q=503.16.1.el9`)).runs.some((x) => x.run === r.run));
    }),
    on("other", async (d, press) => {
      const { was, is } = press();
      assert.deepEqual([was, is], ["Let alice move schedule storage to 02:00", "Let alice move schedule storage to 03:00"]);
      const { by, what } = (await d.get("/schedules/changes")).changes[0];
      assert.deepEqual([by, what], ["alice", ["changed storage: window 03:00-07:00 → 02:00-06:00"]]);
      assert.ok((await d.schedule("storage")).paused, "it stays paused");
      assert.equal(press().is, was);
    }),
    on("both", async (d, press) => {
      press();
      d.on(MIN);
      const { runs } = await d.get("/runs"), last = (host) => runs.filter((r) => r.agent === long(host)).at(0), [one, two] = [last("ldap01"), last("ldap02")];
      assert.deepEqual([one, two].map((r) => r.result).sort(), ["deferred", undefined]);
      const no = one.result ? { host: "ldap01", run: one.run } : { host: "ldap02", run: two.run };
      assert.match((await d.says(no)).at(-1), /needs the lease, and ldap0\d\S+ (has it since .* UTC, for|asks for it too, for) patch #\d+, (asked for by the Upkeep server, for mallory|and comes first in the group's members)$/);
    }),
    on("job", async (d, press) => {
      assert.equal(press().to, "#/activity?kind=person");
      assert.equal((await d.feed())[0], 'asked for wipe, which the agent refused: the config has no job "wipe"; its jobs are find-updates, patch, reboot');
    }),
  ]);
  assert.deepEqual(Object.keys(demo(0).controls).filter((k) => !pressed.has(k)), [], "no test presses these");
});

test("a reboot too soon, a member that is silent after a boot, and the server's own reboot", async () => {
  const d = demo();
  let r = await d.run("ldap02", "reboot");
  await d.until(async () => (await d.agent("ldap02")).status === "down", MIN);
  d.be("admin");
  await d.asks(`/agents/${long("ldap01")}/quarantine`);
  assert.match(await d.ends(r), /^succeeded after 3m\d*s?, with a warning at step reboot$/);
  assert.ok((await d.says(r)).includes(`step reboot: warning: nobody knows whether the machine still has the lease: ${long("ldap01")} did not answer`));
  await d.does(`/agents/${long("ldap01")}/quarantine/end`, { reason: "a try", same_key: true });
  d.on(MIN);
  r = await d.run("ldap02", "reboot");
  assert.match(await d.ends(r), /^reboot pending after \S+: a reboot is still needed: step reboot asked for it; not rebooted: the machine has been up for \d+m\S*, and reboot_limit\.min_uptime is 2h$/);
  assert.equal((await d.agent("ldap02")).status, "reboot pending");

  d.press("boot");
  d.on(3 * HOUR);
  r = await d.run("ldap02", "reboot");
  await d.until(async () => (await d.agent("ldap02")).status === "down", MIN);
  await d.asks(`/agents/${long("ldap01")}/quarantine`);
  d.on(16 * MIN);
  d.press("boot");
  assert.match(await d.ends(r), /^blocked after \S+, with a warning at step reboot: the machine was away for longer than reboot_limit\.boot_timeout, 15m, or its clock is behind\. So it may have been restored from a backup of when it had the lease: ldap01\S+ did not answer\./);

  const [, { run: n }] = await d.asks("/schedules/worker/run");
  await d.until(async () => (await d.turn("worker", n, "wrk01")).state === "running", MIN);
  const own = await d.run("upkeep01", "reboot");
  await d.until(() => d.ask("/me").then(() => false, () => true), MIN); // the server is down
  await d.until(() => d.ask("/me").then(() => true, () => false), 5 * MIN);
  assert.ok((await d.get("/agents")).agents.filter((a) => a.connected).length < 5);
  assert.equal((await d.feed(20)).filter((x) => /^the Upkeep server started/.test(x)).length, 1);
  d.on(2 * MIN); // ldap01 is quarantined
  assert.match((await d.feed(40)).join("\n"), new RegExp(`^25 of 26 agents connected within 2m0s of the Upkeep server's start, and not ${long("ldap01")}$`, "m"));
  assert.match(await d.ends(own), /^succeeded/);
  await d.until(async () => (await d.sched("worker", n)).ended, HOUR);
  assert.deepEqual((await d.sched("worker", n)).agents.map((x) => x.state).slice(1), Array(4).fill("skipped"));
  assert.equal((await d.turn("worker", n, "wrk02")).note, "the Upkeep server restarted during the run");
});

test("a lease that ends while its holder is cut off is still noted, and a group whose members are all quarantined is not there", async () => {
  const d = demo(), admin = (host, what) => d.asks(`/agents/${long(host)}/${what}`);
  d.be("admin");
  let r = await d.patch("ldap02");
  await d.until(async () => (await d.agent("ldap02")).lease?.held, 5 * MIN);
  d.press("key");
  d.on(3 * HOUR);
  const noted = (host, run) => new RegExp(`^deferred after 1m\\S*: step \\S+ needs the lease, and ${long(host)} did not answer; this machine noted that ${long(host)} has the lease since .* UTC, for ${run}, asked for by .*, and has not heard that it is over[.;]`);
  assert.match(await d.ends(await d.patch("ldap01")), noted("ldap02", r.run.replace("-", " #")));
  d.press("key");
  d.on(MIN);
  assert.match((await d.says(r)).at(-1), /^(succeeded|reboot pending|nothing to do) after/);
  assert.match(await d.ends(await d.run("ldap01", "patch")), /^(succeeded|reboot pending|nothing to do) after/);

  r = await d.patch("wrk02");
  await d.until(async () => (await d.agent("wrk02")).lease?.held, 5 * MIN);
  await admin("wrk02", "quarantine");
  d.on(3 * HOUR);
  const why = await d.ends(await d.patch("wrk04")), of = `the lease that ${long("wrk02")} got for ${r.run.replace("-", " #")} is over`;
  assert.match(why, noted("wrk02", r.run.replace("-", " #")));
  assert.ok(why.includes(["wrk01", "wrk03", "wrk05"].map((x) => `; ${long(x)} has not heard whether ${of}`).join("")), why);

  const check = async () => { const { schedules } = await d.get("/schedules"); return (await d.does("/schedules/check", { schedules, name: "lb-ldap" }))[1]; };
  assert.equal((await d.get("/groups")).groups.length, 5);
  await admin("ldap01", "quarantine");
  assert.equal((await d.get("/groups")).groups.length, 5);
  await admin("ldap02", "quarantine");
  assert.deepEqual((await d.get("/groups")).groups.map((g) => g.name), ["cluster", "db", "lb", "worker"]);
  const none = "no agent has said that it is in group ldap";
  assert.deepEqual((await check()).problems, [`schedule 1 (find-updates): targets has group ldap, and ${none}`, `schedule 5 (lb-ldap): targets has group ldap, and ${none}`]);
  const [, { run: n }] = await d.asks("/schedules/lb-ldap/run");
  await d.until(async () => (await d.sched("lb-ldap", n)).ended, 5 * HOUR);
  const run = await d.sched("lb-ldap", n);
  assert.deepEqual([run.result, run.notes, (await d.get("/schedules/lb-ldap/runs")).runs[0].notes], ["incomplete", [none], [none]]);
  assert.ok(run.summary.endsWith("; " + none) && !run.agents.some((x) => /^ldap/.test(x.agent)), run.summary);
});

test("the agents of one job are those that have it, with that job's runs", async () => {
  const d = demo(0), all = (await d.get("/agents")).agents, of = async (job) => d.get("/agents?job=" + job);
  for (const job of ["patch", "find-updates"]) {
    const got = await of(job);
    assert.deepEqual([got.job, got.agents.length, got.without], [job, 26, undefined]);
    for (const a of got.agents) {
      const runs = (await d.get(`/agents/${a.name}/runs?job=${job}`)).runs.filter((r) => r.result);
      assert.equal(a.last?.run, runs[0]?.run, a.name);
      assert.equal(a.last_success?.run, runs.find((r) => ["succeeded", "nothing to do"].includes(r.result))?.run, a.name);
      assert.deepEqual([(a.next || []).filter((n) => n.job !== job), a.last_change, a.nothing_to_do], [[], undefined, undefined]);
      if (a.last?.result !== "reboot pending") assert.equal(a.last_reboot, undefined, a.name);
      assert.equal(a.status, all.find((x) => x.name === a.name).status);
    }
  }
  const none = await of("nobody-has-it");
  assert.deepEqual([none.agents, none.without], [[], all.map((a) => a.name)]);
  const media = async () => { const { last, last_success: s, last_reboot: r } = (await of("patch")).agents.find((a) => a.name === long("media01")); return [last.run, last.result, s.run, r]; };
  assert.deepEqual(await media(), ["patch-11", "reboot pending", "patch-10", "waits"]);
  assert.match(await d.ends(await d.run("media01", "reboot")), /^succeeded/);
  assert.deepEqual(await media(), ["patch-11", "reboot pending", "patch-10", "done"]);
  assert.ok((await of("reboot")).agents.every((a) => !("next" in JSON.parse(JSON.stringify(a)))), "as from the server, which leaves out what is empty");
  for (const path of ["/agents?job=Patch", "/agents?job=patch%20", `/agents/${all[0].name}/runs?job=A%20B`]) await assert.rejects(d.get(path), /is not a job's name/);
});

test("a control says what happens at that moment, or why it cannot be pressed", async () => {
  const d = demo(0), c = (k) => d.controls[k].off() || d.controls[k].is()[1], hhmm = (t) => new Date(t).toISOString().slice(11, 16);
  const quiet = Object.fromEntries(Object.keys(d.controls).map((k) => [k, c(k)]));
  // The night: the schedules patch db01, and app01 before chat01 and game01.
  assert.match(quiet.packages, /^In schedule apps #12 chat01's patch fails and blocks it, the agents after it are skipped, and the schedule is blocked\.$/);
  assert.equal(quiet.network, "If game01 is still cut off at its turn in schedule apps #12, it is skipped.");
  d.press("network");
  await d.until(async () => (await d.agent("db01")).running?.job === "patch", MIN);
  assert.match(c("behind"), /^The check after db01's failover fails, so db01 is blocked at that step, and db02 serves\.$/);
  await d.until(() => /To see it/.test(c("behind")), 10 * MIN);
  assert.match(c("behind"), /db02 serves\. To see it, run patch on db01, when its patch #\d+ has ended\.$/);
  await d.until(async () => (await d.sched("apps", 12)).ended, 2 * HOUR);
  assert.equal((await d.turn("apps", 12, "game01")).state, "skipped");
  d.press("network");
  d.on(6 * HOUR);
  assert.equal(c("behind"), "The check after db01's failover fails, so db01 is blocked at that step, and db02 serves. To see it, run patch on db01.");
  assert.equal(c("packages"), "At its next turn, chat01's patch fails and blocks it, the agents after it are skipped, and the schedule is blocked. To see it, run schedule apps.");
  assert.match(c("network"), /^game01 is lost until it is back\. To see more, run patch on it first: what runs/);
  d.be("viewer");
  assert.match(c("behind"), / To see it, be an operator, and run patch on db01\.$/);
  d.be("operator");
  assert.equal(d.press("packages").to, "#/schedules/apps");
  d.press("packages");

  // Only a run that patches chat01 breaks it, and only the job that a schedule has started is lost for it.
  const packages = () => { const says = c("packages"), { to } = d.press("packages"); d.press("packages"); return [says, to]; };
  await d.asks("/schedules/find-updates/run");
  await d.until(async () => (await d.agent("chat01")).running?.job === "find-updates", 10 * MIN);
  assert.match(packages().join(), /^At its next turn, .* To see it, run schedule apps\.,#\/schedules\/apps$/);
  await d.until(async () => !(await d.schedule("find-updates")).going, 30 * MIN);
  const [, { run: n }] = await d.asks("/schedules/apps/run"), by = await d.run("game01", "patch");
  assert.match(packages().join(), new RegExp(`^In schedule apps #${n} chat01's .*,#/schedules/apps/runs/${n}$`));
  assert.equal(c("network"), `What runs on game01 goes on, and its output comes later. If game01 is still cut off at its turn in schedule apps #${n}, it is skipped.`);
  await d.asks(`/agents/${long("chat01")}/pause`);
  assert.deepEqual(packages(), ["chat01's patch fails, and blocks it. To see it, run patch on chat01.", "#/agents/" + long("chat01")]);
  await d.asks(`/agents/${long("chat01")}/resume`);
  await d.run("chat01", "patch");
  assert.deepEqual(packages(), ["chat01's patch fails, and blocks it.", "#/agents/" + long("chat01")]);
  await d.ends(by);
  await d.until(async () => (await d.sched("apps", n)).ended, 3 * HOUR);

  const r = await d.run("ldap02", "reboot");
  await d.until(async () => (await d.agent("ldap02")).status === "down", MIN);
  assert.deepEqual(["boot", "config", "both"].map(c), Array(3).fill("ldap02 is rebooting"));
  await d.ends(r);
  assert.match(c("boot"), new RegExp(`^ldap02 does not come back from its reboot\\. It keeps the lease then, .* To see it, run reboot on ldap02 after ${hhmm(d.machine("ldap02").booted + 2 * HOUR)}, as it was booted less than 2 hours ago\\.$`));
  d.on(3 * HOUR);
  d.press("key");
  assert.deepEqual(["boot", "config"].map(c), Array(2).fill("ldap02 is not connected"));
  d.press("key");
  d.on(MIN);
  d.press("config");
  d.on(3 * SEC);
  assert.equal(c("both"), "The group blocks of ldap01 and ldap02 differ, so neither gets it");
  d.press("config");
  d.be("admin");
  await d.asks(`/agents/${long("ldap02")}/quarantine`);
  assert.deepEqual(["boot", "config"].map(c), Array(2).fill("ldap02 is quarantined"));
  d.press("key"); // also one that is not connected
  assert.match((await d.does(`/agents/${long("ldap02")}/quarantine/end`, { reason: "a try", same_key: true }))[1].error, /^the list of machines has no key for it\. So/);
  assert.deepEqual(await d.asks(`/agents/${long("ldap02")}/quarantine/end`), [200, { quarantined: false, no_key: true }]);
  d.on(MIN);
  assert.equal((await d.agent("ldap02")).status, "lost");
  await d.asks(`/agents/${long("ldap02")}/quarantine`);
  d.press("key");
  assert.match((await d.does(`/agents/${long("ldap02")}/quarantine/end`, { reason: "a try", same_key: true }))[1].error, /^the list of machines has another key for it than before the quarantine: sha256/);
  const { key } = await d.agent("ldap02");
  assert.deepEqual(await d.asks(`/agents/${long("ldap02")}/quarantine/end`), [200, { quarantined: false, key: key.hash, since: key.since }]);
  assert.match((await d.feed())[0], /^ended the agent's quarantine: its key is sha256\S+…, and those that it had before stay out$/);
  const m = d.machine("ldap02"); // an old list is put back
  [m.key.gone, m.keys[0].since, m.key, m.quarantined] = [d.now(), d.now(), m.keys[0], { at: d.now(), by: "x", reason: "y" }];
  assert.deepEqual((await d.agent("ldap02")).key.newer, { key: key.hash, until: d.now() });
  assert.match((await d.asks(`/agents/${long("ldap02")}/quarantine/end`))[1].error, new RegExp(`^the list of machines has an old key for ldap02\\S+ again, sha256\\S+, since .+\\. Until .+ it had ${key.hash.slice(0, 12)}\\S+: put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one$`));
  m.key.since = d.now() + 1; // it had left the list before that
  assert.equal((await d.agent("ldap02")).key.newer, undefined);
  assert.match((await d.asks(`/agents/${long("ldap02")}/quarantine/end`))[1].error, /^the list of machines has an old key for ldap02\S+, sha256\S+, since .+\. It stays out\. If the machine is gone for good, take its line out\. Else the machine needs another key, /);
  [m.key, m.quarantined] = [m.keys.at(-1), undefined];
  d.on(MIN);
  assert.equal((await d.agent("ldap02")).status, "online");

  const s = await d.run("storage01", "patch");
  assert.equal(c("resilver"), `Wait until ${s.run.replace("-", " #")} on storage01 has ended: its last check looks at the pool too`);
  await d.ends(s);
  d.be("operator");
  await d.run("upkeep01", "reboot");
  await d.until(() => d.ask("/me").then(() => false, () => true), MIN);
  assert.deepEqual([...new Set(Object.keys(quiet).map(c))], ["The Upkeep server is rebooting"]);
  assert.equal(d.be("admin"), false);
  await d.until(() => d.ask("/me").then(() => true, () => false), 5 * MIN);
  assert.equal((await d.get("/me")).role, "operator");

  // Without schedules nothing is left to happen by itself.
  const { revision } = await d.get("/schedules");
  assert.equal((await d.does("/schedules", { revision, schedules: [], reason: "a try" }, "PUT"))[0], 200);
  d.on(2 * DAY);
  assert.deepEqual(await d.asks(`/agents/${long("wrk01")}/pause`), [200, { paused: true }]);
  assert.equal(c("packages"), "chat01's patch fails, and blocks it. To see it, run patch on chat01.");
});

// What the demo never sends.
const NEVER = [
  /^\/(agents\.agents\[\]\.(last|last_success|last_change|nothing_to_do)|runs\.runs\[\])\.(agent|by|lease_over|lease_taken|steps|summary|text)\b/, // the server sends no more of a run there either
  /^\/agents\.agents\[\]\.running\.(agent|ended|lease_over|result|text)$/, // it goes on
  /^\/agents\.unknown$|\.(never_connected|runs_unknown|state_unknown|more_blocked|remote_window|remote_min_interval)$/, // no agent is new, or older than the server, blocked by over 16 runs, or limits what the server may start
  /^\/(agents|groups)\..*\.outside\b/, // no agent says that it is in a group whose members do not name it
  /\/coming\..*\.more_groups$/, // it has five groups, and an overlap names that many
  /\/now\.notes\b/, // somebody is in every group that a schedule has
  /^\/activity\.dropped\b/, // the server has dropped nothing
  /^\/(runs|agents\/\{agent\}\/runs)\.left_out\b/, // no agent has that many more runs than the others
  /\/config\.now\.why$/, // every agent says which config it has
  /\/config\.member_keys$|\.keys_differ\b/, // its lists of machines are the same everywhere
  /^\/(server|agents)\.list_/, // and right
  /^\/agents\.agents\[\]\.key\.(also|first|of)$/, // and no two agents have one key
  /^\/(server|agents)\.also_quarantined\b/, // and nobody takes an agent's line out of it
  /^\/agents\.agents\[\]\.blocked\[\]\.then$/, // every blocked agent has a job to resume
  /^\/find\.(cut|back_to)$/, // the server has not too much output to look through all of it
];
test("the demo sends every other field, so that a new one, or one with another name, is noticed", () => {
  const all = (shape, at) => (typeof shape === "string" ? [] : Array.isArray(shape) ? all(shape[0], at + "[]") : "*" in shape ? all(shape["*"], at + ".*")
    : Object.entries(shape).flatMap(([k, v]) => { const f = `${at}.${k.replace("?", "")}`; return [f, ...all(v, f)]; }));
  const unsent = Object.entries(answers).flatMap(([form, shape]) => all(shape, form)).filter((f) => !seen.has(f));
  const missing = unsent.filter((f) => !NEVER.some((x) => x.test(f)));
  assert.ok(!missing.length, `demo.js never sends these: let it, or put them into NEVER with the reason: ${missing.join(", ")}`);
  assert.deepEqual(NEVER.filter((x) => !unsent.some((f) => x.test(f))), [], "the demo sends all of these now");
});

test("a run that failed before its first step with the lease ends that run of its schedule, and does not block the schedule", async () => {
  const d = demo(), go = async (name) => { const [, { run: n }] = await d.asks(`/schedules/${name}/run`); await d.until(async () => (await d.sched(name, n)).ended, 3 * HOUR); return d.sched(name, n); };
  const states = (r) => r.agents.map((t) => t.state).join(" ");
  d.outOfDate("app01", "chat01", "game01", "media01");
  d.machine("app01").trouble.unit = "docker.service"; // its pre-check fails
  const one = await go("apps"), a = await d.agent("app01");
  assert.deepEqual([one.result, states(one)], ["failed", "failed skipped skipped skipped skipped"]);
  assert.deepEqual([(await d.schedule("apps")).blocked, a.status, a.last.result, a.last.run], [undefined, "online", "failed", one.agents[0].run]);
  assert.ok(!(await d.feed(3)).some((text) => text.startsWith("blocked")), "nothing tells of a block");
  // The next run tries again. A failure with the lease blocks the agent, and the schedule with it.
  delete d.machine("app01").trouble.unit;
  d.machine("chat01").trouble.packages = true;
  const two = await go("apps"), { blocked } = await d.schedule("apps");
  assert.deepEqual([two.result, states(two)], ["failed", "succeeded blocked skipped skipped skipped"]);
  assert.deepEqual([blocked.run, blocked.failed.map((f) => f.agent)], [two.n, [long("chat01")]]);
  // From then on nobody starts a run of it, whatever they name.
  assert.deepEqual(await d.does("/schedules/apps/run", { reason: "a try", despite: ["pause", "freeze"] }), [409, { error: `it is blocked by the failure on ${long("chat01")}. patch has to succeed there: sudo upkeep-agent resume if the agent is blocked too, else upkeepctl run AGENT patch. Or somebody resumes the schedule anyway: upkeepctl schedule resume apps --anyway` }]);
  assert.equal((await d.get("/schedules/apps/now")).off, "blocked");
});

test("a freeze ends a run that a person started, unless they said that it passes the freeze", async () => {
  for (const despite of [[], ["freeze"]]) {
    const d = demo(), day0 = Math.floor(d.now() / DAY) * DAY, day = text(day0 + DAY).slice(0, 10), { revision, schedules } = await d.get("/schedules");
    const over = { name: "over", job: "patch", targets: [long("wrk01"), long("wrk02")], at: "12:00", at_once: 1 };
    assert.equal((await d.does("/schedules", { revision, schedules: [...schedules, over], freezes: [{ from: day, to: day, reason: "a try" }], reason: "a try" }, "PUT"))[0], 200);
    d.on(day0 + DAY - MIN - d.now());
    d.outOfDate("wrk01", "wrk02");
    const [status, { run: n }] = await d.does("/schedules/over/run", { reason: "a try", despite });
    assert.equal(status, 201);
    d.on(2 * MIN);
    const { agents } = await d.sched("over", n);
    if (despite.length) assert.notEqual(agents[1].state, "skipped", agents[1].note);
    else assert.deepEqual([agents[1].state, agents[1].note], ["skipped", `a freeze began, on ${day}: a try`]);
  }
});

test("a deferred run does not stay an agent's last run, and one that failed does until its job passes", async () => {
  const d = demo(), { trouble } = d.machine("storage01"), last = async () => (await d.agent("storage01")).last.run;
  // ends, of a run that need not be the agent's last one
  const over = async (r) => { await d.until(async () => (await d.get(`/agents/${long(r.host)}/runs`)).runs.find((x) => x.run === r.run).result, 5 * HOUR); return (await d.says(r)).at(-1); };
  trouble.resilver = true; // its pre-check says not now
  const deferred = await d.patch("storage01");
  assert.match(await over(deferred), /^deferred/);
  assert.equal(await last(), deferred.run);
  const looked = await d.run("storage01", "find-updates");
  await over(looked);
  assert.equal(await last(), looked.run);
  Object.assign(trouble, { resilver: false, unit: "nfs-server.service" });
  const failed = await d.patch("storage01");
  assert.match(await over(failed), /^failed/);
  await over(await d.run("storage01", "find-updates"));
  assert.equal(await last(), failed.run);
  trouble.unit = "";
  const passed = await d.patch("storage01");
  await over(passed);
  assert.equal(await last(), passed.run);
});
