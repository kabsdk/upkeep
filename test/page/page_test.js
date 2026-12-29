// What the page shows when it does not know something, with its own script and a stand-in for the browser: make page-test. It opens nothing.
"use strict";
const fs = require("fs"), vm = require("vm"), assert = require("assert"), { test } = require("node:test");

class Node_ {
  constructor(tag) { Object.assign(this, { tag, kids: [], attrs: {}, style: {}, dataset: {}, className: "", classList: { toggle() {}, add() {}, remove() {}, contains: () => false } }); }
  append(...k) { for (const x of k) { if (x instanceof Node_) x.up = this; this.kids.push(x); } }
  setAttribute(k, v) { this.attrs[k] = v; }
  removeAttribute(k) { delete this.attrs[k]; }
  getAttribute(k) { return this.attrs[k]; }
  addEventListener() {}
  get lastChild() { return this.kids.at(-1); }
  get childNodes() { return this.kids; }
  get textContent() { return this.text; }
  set textContent(t) { this.kids = [t]; }
  before(n) { n.up = this.up; this.up.kids.splice(this.up.kids.indexOf(this), 0, n); }
  replaceChildren(...k) { this.kids = []; this.append(...k); }
  contains() { return false; }
  isEqualNode() { return false; }
  replaceWith(n) { n.up = this.up; this.up.kids[this.up.kids.indexOf(this)] = n; }
  remove() { this.up.kids.splice(this.up.kids.indexOf(this), 1); }
  querySelectorAll() { return []; }
  querySelector() { return null; }
  close() {}
  get text() { return this.kids.map((k) => (k instanceof Node_ ? k.text : String(k))).join(""); }
  find(f) { return (f(this) ? [this] : []).concat(...this.kids.map((k) => (k instanceof Node_ ? k.find(f) : []))); }
  get clientWidth() { return 1200; }
}
const icons = (n) => n.find((x) => x.tag === "svg").map((x) => x.attrs.class);
const has = (n, word) => n.find((x) => x.className === word || (x.className || "").split(" ").includes(word));

// page is the page's script in a browser of its own, with the names that the tests need.
function page(fetch) {
  const ids = {}, none = { getItem: () => null, setItem() {}, removeItem() {} };
  const document = { getElementById: (id) => (ids[id] ??= new Node_("#" + id)), createElement: (t) => new Node_(t), createElementNS: (_, t) => new Node_(t),
    createTextNode: (t) => Object.assign(new Node_("text"), { kids: [t] }), querySelectorAll: () => [], addEventListener() {}, activeElement: null, hidden: false };
  const limits = [];
  const ctx = vm.createContext({ document, Node: Node_, location: { hash: "" }, history: { replaceState() {} }, addEventListener() {}, setInterval() {}, clearTimeout() {}, setTimeout() {},
    fetch, getComputedStyle: () => ({ paddingLeft: "0", paddingRight: "0" }), console, AbortController, Intl, URLSearchParams, TextEncoder, Error, localStorage: none, sessionStorage: none, scrollTo() {},
    AbortSignal: { timeout: (ms) => { limits.push(ms); const c = new AbortController(); setImmediate(() => c.abort(new DOMException("late", "TimeoutError"))); return c.signal; }, any: (L) => AbortSignal.any(L) } });
  const src = fs.readFileSync(__dirname + "/../../internal/server/page/page.js", "utf8").replace(/\nstart\(\);\s*$/, "\n");
  vm.runInContext(src + "\nglobalThis.P = { boardH, valuesH, reportersOf, reasonIn, diffOf, hunksOf, beganElse, beganH, beganWith, whatH, changesOf, outOf, waitsT, soonest, skipsOne, SHAPES, saidOf, stepperH, saidIn, palNumber, PAL, palTry, typedIn, likes, config, some, whenNext, DO, matching, words, noneH, foundH, foundS, reportedH, factsIn, FACTS, nowCard, entryH, parse, pastH, runDraw, pastScale, look, status, notesOf, runWhy, PAGES, doneT, statusH, needs, groupNeeds, lastH, otherH, daysT, scaleOf, oneScale, versions, inAgent, pieces, stepsH, barH, notPassed, successH, nextH, colsOf, passes, tryAdd, nowH, host, twiceIn, D: () => D, listOf, goOn, setD: (x) => { D = x; }, setRV: (x) => { RV = x; }, setCur: (x) => { cur = x; } };", ctx);
  return { ...ctx.P, ids, limits };
}
const a = { name: "a.example.com", status: "online", connected: true }, t = 1.7e12;
const known = { agents: [a], groups: [], doc: [], status: [], warnings: [] };
// knows gives a page these agents, each by its name with its jobs' latest facts: a value, or [value, number of the run, whether it is old].
function knows(P, of) {
  const each = (what) => Object.fromEntries(Object.entries(of).map(([a, jobs]) => [a, Object.fromEntries(Object.entries(jobs).map(([j, F]) => [j, Object.fromEntries(Object.entries(F).map(([k, x]) => [k, what([x].flat(), j)]))]))]));
  P.setD({ ...known, agents: Object.keys(of).map((name) => ({ name, status: "online", connected: true })) });
  Object.assign(P.FACTS, { at: Date.now(), of: each(([v]) => v), from: each(([, n = 77, old, hours = 19], j) => ({ run: `${j}-${n}`, at: Date.now() - hours * 3600e3, old })) });
}
const flatText = (x) => [x].flat(9).map((x) => x?.text ?? x ?? "").join("");

test("a member that the server does not know is not online", () => {
  const P = page();
  P.setD(known);
  const tiles = has(P.nowCard({ name: "lb", members: [a.name, "b.example.com"] }, []), "tl");
  assert.match(tiles[0].text, /Online/);
  assert.match(tiles[1].text, /Unknown.*not in the server's list/);
  assert.match(tiles[1].className, /warn/);
});

test("a group whose runs are not known is not quiet", () => {
  const P = page(), b = { name: "b.example.com", status: "online", connected: true };
  const says = (more, members) => { P.setD({ ...known, agents: [a, { ...b, ...more }] }); return P.nowCard({ name: "lb", members }, []).text; };
  assert.match(says({}, [a.name, b.name]), /Nothing is running/);
  for (const text of [says({ status: "runs unknown", runs_unknown: "its journal says why" }, [a.name, b.name]), says({}, [a.name, "c.example.com"])]) {
    assert.doesNotMatch(text, /Nothing is running/);
    assert.match(text, /Whether anything runs on [bc] is not known/);
  }
});

test("only an agent that is connected, and of which the server knows how it is, is online", () => {
  const P = page(), not = [{ status: "lost" }, { status: "lost", never_connected: true }, { status: "down", down_since: t }, { status: "quarantined", quarantined: { by: "ann" } }, { status: "state unknown", connected: true, state_unknown: "it has not said it" },
    { status: "runs unknown", connected: true, runs_unknown: "its journal says why" }, { status: "a word of a newer server", connected: true }];
  for (const x of not) {
    const agent = { name: "b.example.com", ...x };
    P.setD({ ...known, agents: [a, agent] });
    const [tile] = has(P.nowCard({ name: "lb", members: [agent.name] }, []), "tl"), [c, word] = P.status(agent);
    for (const said of [word, tile.text]) assert.doesNotMatch(said, /online/i, JSON.stringify(x));
    assert.notEqual(c, "on", JSON.stringify(x));
  }
  assert.deepEqual([...P.status(not[4])], ["warn", "State unknown", "it may be blocked", "it has not said it"]);
});

test("a tile says that its member's state is unknown, also where a turn stands in the status's place", () => {
  const P = page(), unknown = { name: "b.example.com", status: "state unknown", connected: true, state_unknown: "it has not said it" }, r = { schedule: "lb-nightly", n: 7, started: t, settings: { job: "patch" } };
  P.setD({ ...known, agents: [a, unknown] });
  const tile = (state) => has(P.nowCard({ name: "lb", members: [unknown.name, a.name] }, state ? [{ ...r, agents: [{ agent: unknown.name, state, ...(["waiting", "skipped"].includes(state) ? {} : { started: t, ended: t + 1000 }) }, { agent: a.name, state: "waiting" }] }] : []), "tl")[0].text;
  assert.equal(tile(""), "b.example.comState unknownit may be blocked");
  assert.equal(tile("waiting"), "b.example.comWaiting for its turnin schedule lb-nightly #7 own state unknown");
  assert.equal(tile("succeeded"), "b.example.comDonetook 1s own state unknown");
  assert.equal(tile("skipped"), "b.example.comSkipped own state unknown"); // one that never began has no end either
  Object.assign(unknown, { runs_unknown: "the disk" });
  assert.equal(tile(""), "b.example.comState unknownit may be blocked runs unknown");
  assert.equal(tile("waiting"), "b.example.comWaiting for its turnin schedule lb-nightly #7 own state unknown, runs unknown");
  P.setD({ ...known, agents: [a, { ...unknown, status: "blocked", blocked: [{ run: "patch-1", why: "it says so" }] }] });
  assert.equal(tile("waiting"), "b.example.comBlockedby patch #1 own state unknown, runs unknown");
  P.setD({ ...known, agents: [a, unknown] });
  assert.deepEqual(P.nowCard({ name: "lb", members: [unknown.name] }, []).find((x) => x.tag === "p" && x.attrs.title).map((x) => x.attrs.title), ["it has not said it"]);
});

test("an agent needs attention for a status that waits for a person, and not for a run that failed or a reboot that waits", () => {
  const P = page(), run = (result) => ({ run: "patch-4", job: "patch", started: t, ended: t + 1000, result }), col = P.colsOf(new Map()).find((c) => c.k === "status");
  const b = { name: "b.example.com", connected: true, version: "1", jobs: ["patch"], lease_jobs: ["patch"], status: "online" };
  const stuck = [{ status: "lost", lost_since: t }, { status: "lost", never_connected: true }, { status: "quarantined", quarantined: { by: "ann" } }, { status: "blocked", blocked: [{ run: "patch-4", why: "x" }] },
    { status: "config differs" }, { status: "unlisted" }, { status: "state unknown", state_unknown: "x" }, { status: "runs unknown", runs_unknown: "x" }];
  const reboot = { status: "reboot pending", reboot: { run: "patch-4", step: "patch", since: t, window: "02:00-05:00" } };
  const well = [{}, { last: run("failed") }, { last: run("blocked") }, { last: run("deferred") }, reboot, { ...reboot, last: run("failed") }, { status: "paused", paused: { by: "ann" } }, { status: "running", running: { run: "patch-5", job: "patch", started: t } }, { status: "down", down_since: t }];
  const lists = (more) => { const x = { ...b, ...more }; P.setD({ ...known, agents: [a, x], groups: [{ name: "web", members: [x.name] }] }); return [P.needs(x), P.passes(x, new Map([["f", "needs"]])), P.groupNeeds(P.D().groups[0]), col.by(x) <= 1]; };
  for (const more of stuck) assert.deepEqual(lists(more), [true, true, true, true], more.status + (more.never_connected ? ", never connected" : ""));
  for (const more of well) assert.deepEqual(lists(more), [false, false, false, false], JSON.stringify(more));
  P.setD({ ...known, agents: [a] });
  assert.deepEqual([[a.name], [a.name, "nobody.example.com"]].map((members) => P.groupNeeds({ name: "web", members })), [false, true], "a member that the list does not have");
  assert.ok(P.groupNeeds({ name: "web", members: [a.name], differ: [{ agent: a.name }] }));
  // The run that failed is still in the row, in the colour of a failure, and the reboot in none of a warning.
  const cell = (kids) => { const n = new Node_("td"); n.append(...[kids].flat(Infinity).filter(Boolean)); return n; }, classes = (n) => n.find((x) => /(^| )(s|note)( |$)/.test(x.className || "")).map((x) => x.className);
  assert.deepEqual(classes(cell(P.lastH({ ...b, last: run("failed") }))), ["s bad"]);
  assert.match(cell(P.lastH({ ...b, last: run("failed") })).text, /^Failed\s*patch, /);
  assert.deepEqual(classes(cell(P.statusH({ ...b, ...reboot }, true))), ["s wait"]);
  assert.deepEqual(classes(cell(P.successH({ ...b, ...reboot }, "patch"))), ["s wait"]);
  assert.deepEqual(classes(cell(P.notesOf({ ...b, ...reboot }))), ["note"]);
  assert.ok(col.by({ ...b, status: "running", running: run() }) < col.by({ ...b, ...reboot }) && col.by({ ...b, ...reboot }) < col.by({ ...b, status: "paused", paused: { by: "ann" } }), "what runs, then what waits, then what is paused");
  assert.equal(col.value({ ...b, ...reboot })[3], "wait");
  // A holder that is down for its reboot leaves its group's card in the colour of a run. One that is lost has it in a failure's.
  const card = (more) => { const x = { ...b, lease: { held: true, run: "patch-5" }, running: { run: "patch-5", job: "patch", started: t }, ...more }; P.setD({ ...known, agents: [a, x] }); return P.nowCard({ name: "web", members: [x.name] }, []).className; };
  assert.deepEqual([card({ status: "down", down_since: t }), card({ status: "lost", lost_since: t })], ["now run", "now bad"]);
  assert.equal(P.status({ ...b, status: "down", down_since: t })[0], "run");
  const tile = (more) => { const x = { ...b, ...more }; P.setD({ ...known, agents: [a, x] }); return has(P.nowCard({ name: "web", members: [x.name] }, [{ schedule: "web-nightly", n: 7, started: t, settings: { job: "patch" }, agents: [{ agent: x.name, state: "running", run: "patch-5", started: t }] }]), "tl")[0].text; };
  assert.match(tile({ status: "down", down_since: Date.now() - 2 * 60e3 }), /^b\.example\.comDownrebooting for 2m/);
  assert.doesNotMatch(tile({ status: "down", down_since: t }), /Waiting/);
  assert.deepEqual(classes(cell(P.notesOf({ ...b, status: "down", down_since: t }))), ["note"], "the note of a machine that reboots is not a failure's");
});

test("a tile says who holds the lease, and whose turn is skipped", () => {
  const P = page(), r = { schedule: "lb-nightly", n: 7, started: t, settings: { job: "patch" }, agents: [{ agent: a.name, state: "waiting" }] };
  const tile = (more, runs = []) => { P.setD({ ...known, agents: [{ ...a, last_out: t, ...more }] }); return has(P.nowCard({ name: "lb", members: [a.name] }, runs), "tl")[0].text; };
  assert.match(tile({}), /^a\.example\.comOnlinelast had the lease /);
  assert.equal(tile({ lease: { held: true, run: "lease-1" } }), "a.example.comOnlineholds the lease by hand"); // root took it
  assert.match(tile({ status: "blocked", blocked: [{ run: "patch-1", why: "it failed" }], lease: { held: true, run: "patch-1", since: Date.now() - 2 * 3600e3 } }), /, holds the lease for 2h 00m$/);
  assert.equal(tile({}, [r]), "a.example.comWaiting for its turnin schedule lb-nightly #7");
  assert.equal(tile({ status: "paused", paused: { by: "ann" } }, [r]), "a.example.comWill be skipped: it is pausedin schedule lb-nightly #7");
});

test("what the server does not know of an agent stands beside every status, says why, and needs attention", () => {
  const P = page(), both = { name: "b.example.com", connected: true, state_unknown: "it has not said it", runs_unknown: "the disk" };
  const titles = (n) => n.find((x) => x.attrs.title).map((x) => `${x.text.trim()}: ${x.attrs.title}`), row = (x, links) => { const n = new Node_("td"); n.append(...[P.statusH(x, links)].flat(Infinity).filter(Boolean)); return n; };
  P.setD({ ...known, agents: [a, both] });
  for (const [more, says] of [
    [{ status: "state unknown" }, ["State unknown it may be blocked: it has not said it", "runs unknown: the disk"]],
    [{ status: "runs unknown", state_unknown: undefined }, ["Runs unknown the server cannot read them: the disk"]],
    [{ status: "paused", paused: { by: "ann" } }, ["own state unknown: it has not said it", "runs unknown: the disk"]],
    [{ status: "running", running: { run: "patch-2", job: "patch", started: t }, runs_unknown: undefined }, ["own state unknown: it has not said it"]],
  ]) {
    const x = { ...both, ...more };
    assert.deepEqual(titles(row(x, true)), says, x.status);
    assert.ok(P.needs(x), x.status);
    assert.equal(P.colsOf(new Map()).find((c) => c.k === "status").by(x), 1, x.status); // with those to look at, before what is well
  }
  assert.deepEqual(row({ ...both, status: "state unknown" }, true).find((x) => x.tag === "a").map((x) => x.attrs.href), ["#/agents/b.example.com"]);
  assert.ok(!P.needs({ ...a, status: "paused", paused: { by: "ann" } }) && !P.needs(a));
  P.setD({ ...known, agents: [a, both], groups: [{ name: "app", members: [a.name] }, { name: "web", members: [both.name] }] });
  Object.assign(both, { status: "paused", paused: { by: "ann" } });
  P.PAGES.groups.draw({}, []);
  assert.deepEqual(P.ids["x-gs"].find((x) => x.tag === "h2").map((x) => x.text), ["web", "app"]);
});

test("an agent that refused, or was skipped or lost, has not finished", () => {
  const { doneT } = page(), turns = (...states) => states.map((state) => ({ state, ended: state === "waiting" || state === "running" ? undefined : 5 }));
  assert.equal(doneT(turns("running", "waiting")), "0 of 2 finished");
  assert.equal(doneT(turns("succeeded", "failed", "refused", "skipped", "skipped", "running")), "2 of 6 finished, 1 refused, 2 skipped");
  assert.equal(doneT([{ state: "skipped" }, { state: "lost", ended: 5 }]), "0 of 2 finished, 1 skipped, 1 lost");
});

test("only a word that means it is a mark for a good end", () => {
  const P = page();
  P.setD(known);
  for (const [result, icon, word] of [["succeeded", "ok", "Succeeded"], ["reboot pending", "ok", "Succeeded, reboot pending"], ["nothing to do", "ok", "Nothing to do"], ["blocked", "bad", "Blocked"], ["failed", "bad", "Failed"], ["unknown", "idle", "Unknown"], ["melted", "idle", "Melted"]]) {
    const run = { agent: a.name, run: "patch-1", job: "patch", result, started: t, ended: t + 1000, steps: [] };
    const row = P.pastH({ name: "lb", members: [a.name] }, { run, at: t }, { configs: new Map() }, new Map([["a.example.com/patch-1", run]]), 0);
    assert.equal(icons(row)[0], "ic " + icon, result);
    assert.equal(has(row, "sr")[0].text, word);
  }
  assert.equal(P.status({ status: "online" })[0], "on");
  for (const s of ["runs unknown", "state unknown", "unlisted", "a word of a newer server"]) assert.notEqual(P.status({ status: s })[0], "on", s);
});

test("the step in which a run was lost is not marked as passed", () => {
  const P = page();
  P.setD(known);
  P.setCur({ agent: a.name, run: "patch-1.1", job: "patch", stops: [] });
  const part = (name, more) => ({ name, kind: "step", from: t, to: t + 5, el: {}, ...more });
  const marks = (result, parts) => {
    P.setRV({ c: { config: null }, is: null, runs: [], parts, first: { at: t }, end: { at: t + 5, result, text: "" }, sel: "", was: "", hits: [], facts: [] });
    P.runDraw();
    return P.ids["x-steps"].kids.slice(1).map((s) => icons(s)[0]).join();
  };
  assert.equal(marks("lost", [part("check"), part("update")]), "ic ok,ic warn");
  assert.equal(marks("failed", [part("check"), part("update", { bad: true }), part("start")]), "ic ok,ic bad,ic ok");
  assert.equal(marks("lost", [part("check"), part("update", { bad: true }), part("start")]), "ic ok,ic bad,ic warn");
  assert.equal(marks("succeeded", [part("check"), part("update")]), "ic ok,ic ok");
});

test("an agent outside the group that it names is shown, and the group goes on", () => {
  const P = page(), out = { ...a, name: "x.example.com", status: "config differs", differs_in: "lb", outside: true }, odd = { ...out, outside: undefined };
  const lb = { name: "lb", members: [a.name], outside: [{ agent: out.name, group: "lb", members: [a.name, out.name] }] };
  P.setD({ ...known, agents: [a, out], groups: [lb] });
  const said = (x) => x.map((n) => n.text).join("\n");
  assert.match(said(P.notesOf(out)), /It says that it is in group lb, and none of that group's members names it\. It gets no lease there/);
  assert.doesNotMatch(said(P.notesOf(out)), /have different configs/);
  assert.match(said(P.notesOf(odd)), /The members of group lb have different configs/);
  assert.equal(P.status(out)[2], "its group does not name it");
  assert.equal(P.status(odd)[2], "from its group");
  P.PAGES.group.draw({ group: "lb" }, { going: [], runs: [], sruns: [], configs: new Map() });
  assert.match(P.ids["x-ban"].text, /^x\.example\.com says that it is in this group, and none of its members names it\..*It says: a\.example\.com, x\.example\.com$/);
  P.setD({ ...known, groups: [{ ...lb, outside: undefined }] });
  P.PAGES.group.draw({ group: "lb" }, { going: [], runs: [], sruns: [], configs: new Map() });
  assert.equal(P.ids["x-ban"].text, "");
});

test("a server that does not answer shows", async () => {
  const P = page((_, { signal }) => new Promise((_, no) => signal.addEventListener("abort", () => no(signal.reason))));
  P.setD(known);
  P.ids.stale = Object.assign(new Node_("p"), { hidden: true });
  const cur = { page: "agents", stops: [] };
  P.setCur(cur);
  await P.look(cur);
  assert.equal(P.ids.stale.hidden, false);
  assert.ok(P.limits.every((ms) => ms > 10000 && ms <= 30000));
});

test("a fact with its key and value is found exactly, and a part of one anywhere", () => {
  const P = page();
  knows(P, Object.fromEntries(Array.from({ length: 25 }, (_, i) => [`m${i}.example.com`, { "find-updates": { "updates.pending": `${i}`, os: i < 12 ? "AlmaLinux 9.5" : "AlmaLinux 10.1", ...(i < 3 ? { "kernel.args": "ro quiet crashkernel=1G" } : {}) } }])));
  for (const [typed, n] of [["updates.pending=1", 1], ["Updates.Pending=1", 1], ["updates.pending=25", 0], ["updates.pend", 25], ["updates.pending=", 25],
    ["os=AlmaLinux", 25], ["os=AlmaLinux 9.5", 12], ["os=Alma", 0], ["9.5", 12], ["updates.pending=1 os=AlmaLinux", 1], ["updates.pending=1 10.1", 0],
    ["pending=1", 0], ["kernel.args=ro quiet crashkernel=1G", 3], ["crashkernel=1G", 3], ["crashkernel=1", 0]])
    assert.equal(P.matching(P.words(typed)).length, n, typed);
  const [[x, [f]]] = P.matching(["updates.pending=1"]);
  assert.equal(`${x.name} ${P.foundS(f)}`, "m1.example.com updates.pending=1 (find-updates #77, 19h ago)");
  const hint = (typed) => flatText(P.noneH(P.words(typed), "None."));
  assert.equal(hint("updates.pending=1 os=Alma"), "None. os=alma is looked for exactly. Without its key, alma is looked for anywhere.");
  for (const typed of ["updates.pending=1 nosuch", "os="]) assert.equal(hint(typed), "None.", typed);
});

test("the empty search tries a number that some agent has above 0", () => {
  const P = page(), last = () => P.palTry()[1].at(-1)[0];
  knows(P, { a: { check: { kernel: "5.14.0", pending: "0", "reboot.required": "1" } }, b: { check: { pending: "4" } } });
  assert.equal(last(), "pending>0");
  knows(P, { a: { check: { kernel: "5.14.0", pending: "0", "reboot.required": "1" } } });
  assert.equal(last(), "reboot.required=1");
});
test("facts are found by a comparison, a wildcard, and what is not reported", () => {
  const P = page();
  knows(P, {
    n12: { "find-updates": { pending: "12", kernel: "5.14.0-427", os: "AlmaLinux 9.5" } }, n10: { "find-updates": { pending: "10", kernel: "5.15.1", os: "AlmaLinux 10.1" } },
    n1: { "find-updates": { pending: "1", os: "Debian 12" } }, n0: { "find-updates": { pending: "0", kernel: "15.14.0" } }, less: { "find-updates": { pending: "-2.5" } },
    empty: { "find-updates": { pending: "" } }, na: { "find-updates": { pending: "n/a" } }, of6: { "find-updates": { pending: "5 of 6" } },
    two: { "find-updates": { pending: "3" }, patch: { pending: "0" } }, // two jobs report it, each its own
    old: { "find-updates": { pending: ["7", 60, true], "x.pending": "4" } }, none: {}, both: { "find-updates": { gone: ["1", 50, true, 90] }, patch: { gone: ["2", 8, true, 30] }, check: { gone: ["3", 4, true, 60] } },
  });
  const found = (typed) => P.matching(P.typedIn(typed)).map(([x]) => x.name).join(" ");
  for (const [typed, want] of [
    ["pending>0", "n12 n10 n1 two old"], ["pending>=1", "n12 n10 n1 two old"], ["pending>1", "n12 n10 two old"], ["pending<1", "n0 less two"], ["pending<=1", "n1 n0 less two"], ["pending>9.5", "n12 n10"], ["pending<-1", "less"],
    ["pending>=0", "n12 n10 n1 n0 two old"], ["PENDING>10", "n12"], ["pending>abc", ""], ["pending>1x", ""], ["nosuch>0", ""], ["ending>0", ""],
    ["pending>", "n12 n10 n1 n0 less empty na of6 two old"], ["pending!=0", "n12 n10 n1 less empty na of6 two old"], ["pending!=", "n12 n10 n1 n0 less na of6 two old"], ["pending!=1*", "n0 less empty na of6 two old"],
    ["kernel=5.14*", "n12"], ["kernel=5.1*", "n12 n10"], ["kernel=5*1", "n10"], ["kernel=*14.0*", "n12 n0"], ["kernel=5.14", ""], ["kernel=5x14*", ""], ["kernel=14*", ""], ["kernel=5*427*14*", ""], ["kernel=5*14*427*", "n12"], ["kernel=*", "n12 n10 n0"], ["os=alma*", "n12 n10"], ["os=alma*9.5", "n12"], ["os!=alma*", "n1"], ["kernel=5.15.1*1", ""], ["pending=4*", ""], ["5.1*", "n12 n10"], ["5*427", "n12"], ["kern*", "n12 n10 n0"], ["almalinux*1", "n10"], ["2*4", ""],
    ["pending > 10", "n12"], ["pending> 10", "n12"], ["pending >10", "n12"], ["pending  != 0 os = debian", "n1"], ["! kernel os=debian", "n1"], ["! nosuch", ""],
    ["!kernel", "n1 less empty na of6 two old none both"], ["!pending", "old none both"], ["!nosuch", ""], ["!kernel os=debian", "n1"], ["n1 pending>1", "n12 n10"], ["pending>0 pending<5", "n1 two"],
  ]) assert.equal(found(typed), want, typed);
  // An address with very many * takes the browser no time.
  assert.ok(P.typedIn("*a".repeat(3000)).join(" ").length <= 400);
  const began = performance.now(), like = P.likes("*a".repeat(200_000)), texts = Array.from({ length: 30_000 }, (_, i) => "kernel.args=" + "ab".repeat(100) + i);
  assert.ok(!texts.some(like));
  assert.ok(performance.now() - began < 2000, `${performance.now() - began} ms`);
  const says = (typed, i = 0) => P.matching(P.words(typed))[i][1].map(P.foundS);
  assert.deepEqual(says("pending>=0", 4), ["pending=3 (find-updates #77, 19h ago)", "pending=0 (patch #77, 19h ago)"]);
  assert.deepEqual(says("pending=7"), ["pending=7 (find-updates #60, 19h ago, not reported since)"]);
  assert.deepEqual([...says("!pending"), ...says("!pending", 1)], ["pending not reported since find-updates #60, 19h ago", "pending not reported"]);
  assert.deepEqual(says("!gone", 11), ["gone not reported since patch #8, 30h ago"]); // of three jobs, the last that did
  for (const typed of ["pending>=0", "pending=7", "!pending"]) for (const [, F] of P.matching(P.words(typed))) for (const f of F) assert.equal(flatText(P.foundH([f])), " " + P.foundS(f));
  const hint = (typed) => flatText(P.noneH(P.words(typed), "None."));
  for (const [typed, want] of [["pending>abc", "None. > compares numbers, and abc is not one."], ["pending>=99", "None. No pending is at least 99. On 3 agents it is not a number."], ["nosuch<5", "None. No agent reports a fact nosuch."], ["!nosuch", "None. No agent reports a fact nosuch."],
    ["os=xyz*", "None."], ["!kernel nosuch", "None."]]) assert.equal(hint(typed), want, typed);
  knows(P, { a: { check: { kernel: ["5", 50, true] }, patch: { kernel: "5" } }, b: { patch: { kernel: "6" } } });
  assert.deepEqual([found("!kernel"), hint("!kernel")], ["", "None. Each has a job that reports kernel."]);

  // Numbers that are not any, and what is typed a little wrong.
  knows(P, { a: { check: { "kernel.running": "4.18.0-553", "updates.pending": "1", "updates.security": "0", "os.name": "x" } } });
  for (const [typed, want] of [["kernel.running<5.14", "None. kernel.running is not a number on any agent, so < cannot compare it. != and * can."], ["pending > 10", "None. No agent reports a fact pending. There is updates.pending."],
    ["updates>10", "None. No agent reports a fact updates. There are updates.pending and updates.security."], ["running=5*", "None. No agent reports a fact running. There is kernel.running."], ["! kernel*", "None. No agent reports a fact kernel*. There is kernel.running."],
    ["updates.pending=>10", "None. No updates.pending is at least 10."], ["updates.pending =< 0", "None. No updates.pending is at most 0."], ["xyz=5", "None. xyz=5 is looked for exactly. Without its key, 5 is looked for anywhere."]]) assert.equal(flatText(P.noneH(P.typedIn(typed), "None.")), want, typed);

  // Two jobs report the same: what the other one said later is said too, and with a job chosen only its own facts count.
  knows(P, { a: { "find-updates": { pending: ["14", 91, false, 22], old: ["1", 5, true, 90] }, patch: { pending: ["0", 12, false, 2], old: ["", 9, false, 3] } }, b: { patch: { pending: ["3", 7, false, 30] }, check: { pending: ["2", 8, false, 1] }, lost: { pending: ["0", 1, false, 40] } } });
  const of = (typed, job) => P.matching(P.typedIn(typed), job).map(([x, F]) => x.name + " " + F.map(P.foundS).join(", ")), why = (typed, job) => flatText(P.noneH(P.typedIn(typed), "None.", job));
  assert.deepEqual(of("pending>0"), ["a pending=14 (find-updates #91, 22h ago; patch #12 reported 0, 2h ago)", "b pending=3 (patch #7, 30h ago), pending=2 (check #8, 1h ago)"]);
  assert.deepEqual(of("pending=0"), ["a pending=0 (patch #12, 2h ago)", "b pending=0 (lost #1, 2 days ago; check #8 reported 2, 1h ago)"]);
  assert.deepEqual(of("old=1"), ["a old=1 (find-updates #5, 4 days ago, not reported since; patch #9 reported nothing, 3h ago)"]);
  assert.deepEqual(of("pend"), ["a pending=14 (find-updates #91, 22h ago), pending=0 (patch #12, 2h ago)", "b pending=3 (patch #7, 30h ago), pending=2 (check #8, 1h ago), pending=0 (lost #1, 2 days ago)"]);
  assert.deepEqual(of("pending>0", "patch"), ["b pending=3 (patch #7, 30h ago)"]);
  assert.deepEqual(of("!old", "patch"), ["b old not reported"]);
  assert.equal(why("pending>9", "check"), "None. No pending is more than 9.");
  assert.equal(why("old>0", "check"), "None. No agent reports a fact old from check.");
  P.D().agents.forEach((x) => { x.jobs = x.name === "a" ? ["find-updates", "patch"] : ["patch", "check"]; });
  assert.equal(why("!pending", "patch"), "None. Patch reports pending on each.");
  assert.deepEqual(of("pending=0").slice(1), ["b pending=0 (lost #1, 2 days ago, not in its config any more; check #8 reported 2, 1h ago)"]);
  P.D().agents.forEach((x) => { x.jobs = ["find-updates"]; });
  assert.deepEqual(of("!pending"), ["b pending not reported since check #8, 1h ago"]); // none of the jobs that did is left

  // A job's name before the key: only what that one reported counts.
  P.D().agents.forEach((x) => { x.jobs = x.name === "a" ? ["find-updates", "patch"] : ["patch", "check"]; });
  for (const [typed, ...want] of [["find-updates:pending>0", "a pending=14 (find-updates #91, 22h ago)"], ["patch:pending = 0", "a pending=0 (patch #12, 2h ago)"], ["patch:pending!=0", "b pending=3 (patch #7, 30h ago)"],
    ["patch:pend", "a pending=0 (patch #12, 2h ago)", "b pending=3 (patch #7, 30h ago)"], ["check:pending=1*"], ["check:pending=*", "b pending=2 (check #8, 1h ago)"],
    ["!patch:old", "b old not reported"], ["!find-updates:old", "a old not reported since find-updates #5, 4 days ago"], ["! wipe:old"], ["!check:nothing"]]) assert.deepEqual(of(typed), want, typed);
  assert.deepEqual(of("patch:pending>0", "patch"), ["b pending=3 (patch #7, 30h ago)"]);
  assert.deepEqual(of("patch:pending>0", "check"), []);
  for (const [typed, want, job] of [["wipe:pending=0", "None. No agent has a job wipe."], ["!wipe:pending", "None. No agent has a job wipe."], ["patch:pending>9", "None. No pending is more than 9."], ["check:old>0", "None. No agent reports a fact old from check."],
    ["check:pending=7", "None. check:pending=7 is looked for exactly. Without its key, 7 is looked for anywhere."], ["!patch:pending", "None. Patch reports pending on each."], ["patch:pending>0", "None. Only the facts of check count, which is chosen above.", "check"], ["10:30", "None."]]) assert.equal(why(typed, job), want, typed);
});

test("a wildcard is looked for at once, however many there are", () => {
  const P = page(), from = Date.now();
  knows(P, { "a.example.com": { x: { key: "a".repeat(250) } } });
  assert.equal(P.matching(["key=" + "a*".repeat(100) + "b"]).length, 0);
  assert.ok(Date.now() - from < 500);
});

test("without the facts the page says so, and that no agent matches only when it knows", async () => {
  let answer;
  const P = page(() => new Promise((yes, no) => { answer = { yes, no }; }));
  P.setD(known);
  assert.deepEqual([P.matching(["!x"]).length, P.noneH(["!x"], "None.")], [0, "Reading the facts…"]);
  answer.no(new Error("the network is down"));
  await new Promise(setImmediate);
  assert.match(P.noneH(["!x"], "None."), /^None\. The facts cannot be read: /);
});

test("a run's facts stand under their steps, and one fact has a column for each step that reported it", () => {
  const P = page(), r = { run: "patch-9", started: 1, result: "succeeded" }, of = (step, key, value) => ({ step, key, value });
  P.setD(known);
  const is = P.factsIn(a.name, "patch", r, [of("pre-check", "pending", "12"), of("pre-check", "summary", "12 pending"), of("patch", "summary", "12 installed"), of("post-check", "kernel", ""), of("post-check", "pending", "0")], [], true);
  assert.equal(flatText(is).replace(/\s+/g, " ").trim(), "pre-checkpending12post-checkkernelpending0"); // a summary stands beside the run
  assert.deepEqual(hrefs(is[1]).filter((x) => x.includes("step=")), ["#/agents/a.example.com/runs/patch-9?step=pre-check", "#/agents/a.example.com/runs/patch-9?step=post-check"]);
  assert.match(flatText(P.factsIn(a.name, "patch", r, [of("patch", "summary", "done")], [], true)), /^None\. /);
  const one = (n, ...values) => ({ run: `patch-${n}`, started: n, values: values.map(([step, value]) => ({ step, value })) });
  const L = { all: [one(4, ["check", "4"]), one(3, ["pre-check", "3"], ["check", "0"]), one(2, ["patch", "2"], ["check", ""]), one(1, ["pre-check", "1"], ["patch", "1"], ["after", "1"])], more: "", n: 20 };
  assert.deepEqual(P.reportersOf(L.all).map((x) => (x.map ? [...x] : x)), [["pre-check", "patch", "check", "after"], 0]);
  // An agent can say any names. The latest runs have their columns, and the browser is not asked for thousands.
  const odd = Array.from({ length: 200 }, (_, n) => one(200 - n, ...Array.from({ length: 128 }, (_, k) => [`s${n}-${k}`, "1"]))), from = Date.now(), [few, more] = P.reportersOf([L.all[0], ...odd]);
  assert.deepEqual([few.length, few.slice(0, 3).join(), more], [12, "check,s0-117,s0-118", 200 * 128 - 11]);
  assert.ok(Date.now() - from < 500);
  assert.match(flatText(P.valuesH(a.name, "patch", "pending", { all: odd, more: "", n: 200 })), /not listed\. 25588 more steps reported it, and have no column: each run has them all\./);
  assert.match(flatText(P.valuesH(a.name, "patch", "pending", { all: [] })), /No run of patch has reported pending\./);
  const cells = (r) => { const all = []; (function walk(x) { if (Array.isArray(x)) x.forEach(walk); else if (x?.tag === "td") all.push(flatText(x)); else walk(x?.kids || []); })(P.valuesH(a.name, "patch", "pending", { all: [r], more: "", n: 20 })); return all.slice(2); };
  assert.deepEqual(cells(L.all[2]), ["2", ""]); // an empty value was reported
});

test("facts of an old run, and what a run did not report any more", () => {
  const P = page(), now = Date.now(), r = (n, started) => ({ run: `check-${n}`, started, ended: started + 5e3, result: "succeeded" });
  P.setD(known);
  const f = (key, n, at, more) => ({ job: "check", key, value: "v" + n, run: `check-${n}`, step: "s", at, ...more });
  let latest = [f("pending", 78, now - 3600e3), f("gone", 76, now - 50 * 3600e3, { old: true }), f("summary", 76, now - 50 * 3600e3, { old: true }), { ...f("other", 9, now), job: "patch", run: "patch-9" }], one = [{ step: "s", key: "pending", value: "3" }];
  const says = (run, over = true) => flatText(P.factsIn(a.name, "check", run, one, latest, over));
  assert.match(says(r(77, now - 26 * 3600e3)), /^check #78 reported newer facts, 1h ago\./);
  assert.doesNotMatch(says(r(77, now - 26 * 3600e3)), /Not reported by this run/);
  const is = says(r(78, now - 3601e3));
  assert.doesNotMatch(is, /newer facts|other|summary/);
  assert.match(is, /Not reported by this run.*gone.*v76.*check #76, 2 days ago/);
  assert.doesNotMatch(says({ ...r(79, now - 60e3), result: "" }, false), /Not reported by/); // it may still come
  assert.match(says(null, false), /pending/);
  assert.match(flatText(P.reportedH(a.name, "check", latest, { run: "check-79" })), /1 fact from #78, 1h ago$/);
  assert.match(flatText(P.reportedH(a.name, "check", latest, { run: "check-78" })), /1 fact$/);
  const links = (last) => [P.reportedH(a.name, "check", latest, { run: last })].flat(9).filter((x) => x?.find).flatMap(hrefs).filter((x) => /runs\/|run=/.test(x));
  assert.deepEqual(links("check-79"), ["#/agents/a.example.com/jobs/check?view=facts&run=78", "#/agents/a.example.com/runs/check-78"]);
  // The machine's clock was two hours ahead when #78 began, and is right again. The server has the time at which it heard of the facts.
  assert.match(says(r(78, now + 7200e3)), /Not reported by this run.*check #76/);
  latest = [f("pending", 79, now - 60e3)];
  assert.match(says(r(78, now + 7200e3)), /^check #79 reported newer facts, 1 min ago\./);
  latest = [f("pending", 1, now - 60e3), f("gone", 76, now - 50 * 3600e3, { old: true })]; // it was built anew
  assert.match(says(r(1, now - 61e3)), /^(?!.*newer facts).*Not reported by this run.*check #76/);
});

test("an arrow without a run beside it says why", () => {
  const { stepperH } = page(), says = (is) => stepperH(is, (run) => "#" + run).filter(Boolean).map((a) => a.attrs.href || a.attrs.title);
  assert.deepEqual(says({ older: "patch-1", newer: "patch-3" }), ["#patch-1", "#patch-3"]);
  assert.deepEqual(says({ older: "patch-1" }), ["#patch-1", "This is the job's latest run"]);
  assert.deepEqual(says({ newer: "patch-2" }), ["The server has no older run of this job", "#patch-2"]);
  assert.deepEqual(says(null), Array(2).fill("The server does not have this run yet"));
});

test("a page asks for a few things at a time, however many it needs", async () => {
  let open = 0, most = 0, n = 0;
  const P = page(async (path) => {
    most = Math.max(most, ++open);
    n++;
    await new Promise(setImmediate);
    open--;
    if (/lost/.test(path)) throw new Error("no network");
    return { ok: true, json: async () => ({ jobs: [] }) };
  });
  const agents = Array.from({ length: 300 }, (_, i) => ({ name: `${i % 7 ? "m" : "lost"}${i}.example.com` }));
  P.setD({ ...known, agents });
  const got = await Promise.allSettled(agents.map((a) => P.config(a.name)));
  assert.deepEqual([n, got.filter((x) => x.status === "fulfilled").length], [300, 257]);
  assert.ok(most <= 16, `${most} at once`);
  await P.config("m1.example.com");
});

// A schedule of a group with two members, and what the page says of it.
const lb = { name: "lb", members: ["lb01.example.com", "lb02.example.com"] }, sc = { name: "nightly", job: "patch", targets: ["group:lb"], at_once: 2 };
const hrefs = (n) => n.find((x) => x.tag === "a").map((x) => x.attrs.href), text = (body) => body.flat(9).filter(Boolean).map((x) => x.text ?? x).join("\n");
function withGroup(P, { more = [{}, {}], st = {}, next = { at: t }, doc = [sc] }) {
  P.setD({ ...known, groups: [lb], doc, status: [{ name: "nightly", next: t, ...st }], agents: lb.members.map((name, i) => ({ name, group: "lb", status: "online", connected: true, jobs: ["patch"], next: next && [{ schedule: "nightly", job: "patch", lease: true, ...next }], ...more[i] })) });
  return { card: P.nowCard(lb, []) };
}

test("a group says which schedules run on it, and which cannot", () => {
  const P = page(), failed = (...L) => ({ at: t, run: 5, failed: L.map((x) => ({ agent: x + ".example.com", run: "patch-5", why: "it failed" })) });
  const has_ = (more, says, not) => { const { card } = withGroup(P, more), gs = has(card, "gs")[0]; assert.match(gs.text, says); if (not) assert.doesNotMatch(card.text, not); return gs; };
  has_({}, /nightlypatch, /, /skips/i);
  assert.match(withGroup(P, { next: null }).card.text, /Nothing is running.*nightly.*Skips this group as the server cannot tell who is in it/);
  has_({ next: null }, /Skips this group/, /No schedule runs|not scheduled/);
  has_({ more: [{}, { next: undefined }] }, /Skips this group/); // the first is a target by itself too
  has_({ next: null, doc: [{ ...sc, targets: ["db01.example.com"] }] }, /No schedule runs anything on lb/);
  has_({ more: [{ paused: {} }, { quarantined: {} }] }, /skips lb01 \(paused\) and lb02 \(quarantined\)/);
  const both = has_({ st: { going: 6, blocked: failed("lb01") } }, /Running.*Blocked by lb01/);
  assert.deepEqual(hrefs(both).slice(1), ["#/schedules/nightly/runs/6?group=lb", "#/agents/lb01.example.com/runs/patch-5"]);
  assert.deepEqual(icons(both), ["ic run", "ic bad"]);
});

test("a blocked schedule leads to the run that blocked it, and to itself if there are more", () => {
  const P = page(), f = (agent) => ({ agent, run: "patch-5" }), at = (failed, links) => text([P.whenNext({ name: "nightly", next: t, blocked: { failed } }, links)]);
  P.setD(known);
  const to = (failed, links) => [P.whenNext({ name: "nightly", next: t, blocked: { failed } }, links)].flat(9).filter((x) => x?.tag === "a").map((x) => x.attrs.href);
  assert.deepEqual(to([f("a")], {}), ["#/agents/a/runs/patch-5"]);
  assert.deepEqual(to([f("a"), f("b")], {}), ["#/schedules/nightly"]);
  assert.deepEqual(to([f("a"), f("b")], { here: true }), []);
  assert.deepEqual(to([f("a")]), []);
  assert.match(at([], {}), /^Blocked/); // the server says who failed: if it does not, the schedule is blocked all the same
});

test("Run now says what the server says: on whom it runs, on whom not and why, and that each decides at its turn", () => {
  const P = page(), name = (i) => `m${i}.example.com`, turn = (turn, text, from) => (_, i) => ({ agent: name(i), turn, text, from }), of = (...turns) => turns.map((f, i) => f(0, i));
  const says = (x) => { withGroup(P, {}); return text(P.nowH("nightly", { at: t, job: "patch", at_once: 1, runs: 0, agents: [], ...x })).replace(/\n(?=[ ,:.])/g, ""); }, runs = turn("runs"), away = turn("skipped", "not connected"), last = /\nEach agent decides at its turn, by what is so then\.$/;
  for (const x of [{}, { agents: of(runs) }, { agents: of(away) }]) assert.match(says(x), last);
  assert.match(says({ agents: of(runs) }), /^As it is now, it runs patch on 1 agent:\nm0\n/);
  assert.match(says({ agents: of(runs, runs, runs) }), /^As it is now, it runs patch on all 3 agents, 1 at a time:\nm0, m1 and m2\n/);
  assert.match(says({ at_once: 3, agents: of(runs, runs, runs, away) }), /patch on 3 of 4 agents:\nm0, m1 and m2\nNot on:\nm3\n?.*not connected\n/s);
  assert.match(says({ agents: of(away, away, turn("skipped", "paused by ann")) }), /runs patch on \n?no agent\.\nNot on:\nm0 and m1.*not connected.*m2.*paused by ann\n/s);
  assert.match(says({ agents: of(turn("may", "its state is not known")) }), /it is not known to run patch on \n?any agent\.\nPerhaps on:\nm0.*its state is not known/s);
  assert.match(says({ agents: of(turn("refused", "too many", t + 3600e3)) }), /too many, until \S/);
  assert.doesNotMatch(says({ agents: of(away) }), /until|Perhaps|window|days/);
  // Its first steps run, so it is not one of those on which nothing happens.
  assert.match(says({ agents: of(runs, away, turn("no lease", "no lease while m9 is not connected")) }), /on 1 of 3 agents:\nm0\nOnly its first steps, up to the one that needs the lease, on:\nm2.*no lease while m9 is not connected\nIt goes on there if the lease comes within a minute\.\nNot on:\nm1.*not connected\n/s);
  assert.match(says({ off: "blocked" }), /\nThe schedule is blocked, so no run of it starts\.\n/);
  assert.match(says({ notes: ["group lb: nobody is in it"] }), /no agent\.\nIt leaves out a group: group lb: nobody is in it\./);
  assert.match(says({ going: 7, agents: of(runs), outside: "window", window: "02:00-05:00" }), /^Schedule nightly #7 is running now\.\n? ?Run now is refused until that has ended\.$/);
  assert.match(says({ outside: "window", window: "02:00-05:00" }), /Now is outside its window, 02:00–05:00\. The run starts all the same\./);
  assert.match(says({ outside: "days", days: ["mon"] }), /Now is outside its days, Mon\. The run starts all the same\./);
});

test("an agent has its whole name where another one has the same first label", () => {
  const P = page(), a = (name) => ({ name, status: "online", connected: true, jobs: [] });
  assert.deepEqual([...P.twiceIn(["db01", "web01", "db01", "db01"])], ["db01"]);
  P.setD({ ...known, twice: new Set(["db01"]), agents: [a("db01.north.example.com"), a("db01.south.example.com"), a("web01.north.example.com")] });
  assert.deepEqual(["db01.south.example.com", "web01.north.example.com"].map(P.host), ["db01.south.example.com", "web01"]);
  assert.equal(P.DO.pause("db01.south.example.com").title, "Pause all jobs on db01.south.example.com?");
});

test("the answer to a quarantine names the other machines that it cuts off, and its end those that it lets in again", () => {
  const P = page(), key = { hash: "sha256//" + "a".repeat(43) + "=", since: t }, also = ["web01.example.com", "db01.example.com"];
  P.setD({ ...known, twice: new Set(), agents: [{ name: "a.example.com", status: "online", connected: true, jobs: [], key }, { name: "b.example.com", status: "quarantined", jobs: [], quarantined: { at: t, by: "x", reason: "y" } }] });
  const says = (what, a, is) => P.DO[what](a).said(is);
  assert.equal(says("quarantine", "a.example.com", { quarantined: true }), "Quarantined");
  assert.equal(says("quarantine", "a.example.com", { also }), "Quarantined. web01, db01 had the same key, and the server refuses that there too");
  assert.equal(says("unquarantine", "a.example.com", { key: key.hash }), "It may connect again");
  assert.equal(says("unquarantine", "a.example.com", { key: key.hash, also }), "It may connect again, and so may web01, db01");
  assert.equal(says("unquarantine", "b.example.com", { no_key: true }), "Ended");
  // Before that, the dialog says whom the box lets in too, and which quarantine is to end first.
  const body = (k) => (P.setD({ ...known, twice: new Set(), agents: [{ name: "a.example.com", status: "quarantined", jobs: [], quarantined: { at: t, by: "x", reason: "y" }, key: { ...key, out: t, ...k } }] }), text([P.DO.unquarantine("a.example.com").body]));
  assert.match(body({ before: true, also }), /\nWith the box ticked, web01, db01 may connect again too\.$/);
  assert.doesNotMatch(body({ before: true }), /ticked/);
  assert.match(body({ of: "web01.example.com" }), /^The list of machines has a key for it that a quarantine of web01\.example\.com put out: \S+ Put in the line that sudo upkeep-agent key prints on that machine\. If that has the same key, it needs another one\./);
  assert.match(body({ of: "web01.example.com", first: true }), /: \S+ If that was a false alarm too, end that one first\. Else put in the line that sudo/);
  assert.match(body({}), /^The list of machines has an old key for it: \S+ It stays out, so this cannot end before the list has another one, or none\./);
});

test("what asks for a reason names a schedule's run as every page does", () => {
  const P = page(), body = (what, ...of) => text([P.DO[what](...of).body]);
  withGroup(P, { st: { going: 6 }, next: { at: t, waits: 6 } });
  assert.match(body("pause", "lb01.example.com"), /\nSchedule nightly #6 is waiting to run it, and skips it if its turn comes in the pause\.\n/);
  assert.match(body("spause", "nightly"), /\nSchedule nightly #6 is running/);
  assert.match(body("sremove", "nightly"), /Schedule nightly #6 is running now\. What runs on an agent now finishes, and lb01 and lb02 do not start\.$/);
  assert.equal(P.DO.sstop("nightly", 6).title, "Stop schedule nightly #6?");
});

test("a start names what is in its way, as the server does, and nothing that is not", () => {
  const P = page(), pause = { at: t, by: "ann", reason: "a disk" }, frozen = { from: "2023-11-14", to: "2023-11-15", reason: "the move" };
  const way = (what, name, st, more) => {
    P.setD({ ...known, freezes: [], doc: [sc], status: [{ name: "nightly", ...st }], agents: [{ ...a, group: "", jobs: ["patch"], ...more }], frozen: st.frozen });
    return P.DO[what](...name).way.map(([kind, ...says]) => [kind, text([says]).replace(/\n/g, "")]);
  };
  const run = [a.name, "patch"];
  assert.deepEqual([way("srun", ["nightly"], {}), way("run", run, {})], [[], []]);
  const [[k1, w1], [k2, w2]] = way("srun", ["nightly"], { paused: pause, frozen });
  assert.deepEqual([k1, k2], ["pause", "freeze"]);
  assert.match(w1, /^The schedule is paused since .* by ann: a disk\. It stays paused\.$/);
  assert.match(w2, /^There is a freeze from \S+ 14 Nov.* to \S+ 15 Nov.*: the move\.$/);
  assert.deepEqual(way("srun", ["nightly"], { paused: { ...pause, until: Date.now() - 1 } }), []); // it is over
  assert.deepEqual(way("srun", ["nightly"], {}, { paused: pause }), []); // the run skips that agent
  assert.deepEqual(way("run", run, { frozen }, { paused: pause }).map(([kind]) => kind), ["pause", "freeze"]);
  assert.match(way("run", run, {}, { paused: pause })[0][1], /^a is paused since .* by ann: a disk/);
});

test("a pause that ends before a run skips nobody in it, and what is over or is not made is no next start", () => {
  const P = page(), soon = Date.now() + 60_000, past = Date.now() - 1, by = { by: "ann", reason: "x" };
  const of = (a) => [P.outOf(a, "patch", soon), P.waitsT(a, "patch")];
  assert.deepEqual(of({}), ["", "Waiting for its turn"]);
  assert.deepEqual(of({ paused: by }), ["paused", "Will be skipped: it is paused"]);
  assert.deepEqual([P.outOf({ paused: { ...by, until: soon } }, "patch", soon), P.outOf({ paused: { ...by, until: soon + 1 } }, "patch", soon)], ["", "paused"]);
  assert.match(P.waitsT({ paused: { ...by, until: soon } }, "patch"), /^Waiting for its turn, and skipped if that comes before \S+ \d\d:\d\d$/);
  // A pause of the job counts too, and of the two the longer one.
  assert.equal(P.outOf({ paused_jobs: { patch: by } }, "constructor", soon), ""); // which each object has
  assert.deepEqual([of({ paused_jobs: { restic: by } }), of({ paused_jobs: { patch: by } })], [["", "Waiting for its turn"], ["patch paused", "Will be skipped: patch is paused on it"]]);
  assert.deepEqual(of({ paused: { ...by, until: soon }, paused_jobs: { patch: by } }), ["patch paused", "Will be skipped: patch is paused on it"]);
  assert.deepEqual([of({ paused: by, paused_jobs: { patch: { ...by, until: soon } } }), of({ paused: by, paused_jobs: { patch: by } })], [["paused", "Will be skipped: it is paused"], ["paused", "Will be skipped: it is paused"]]);
  assert.match(P.waitsT({ paused: { ...by, until: soon }, paused_jobs: { patch: { ...by, until: soon + 86_400_000 } } }, "patch"), new RegExp(`skipped if that comes before .*${String(new Date(soon + 86_400_000).getHours()).padStart(2, "0")}:`));
  assert.deepEqual(of({ quarantined: by, paused: { ...by, until: past } }), ["quarantined", "Will be skipped: it is quarantined"]);
  assert.deepEqual([P.soonest({ next: 5, once: { start: 3 } }), P.soonest({ next: 5, once: { start: 3 }, once_off: "paused" }), P.soonest({ once: { start: 3 } })], [3, 5, 3]);
  assert.deepEqual([P.skipsOne({ skipped: { start: soon } }), P.skipsOne({ skipped: { start: past } }), P.skipsOne({})], [true, false, false]);
});

test("a line of a change leads to a schedule, and one about a freeze to none", () => {
  const P = page(), links = (line) => [P.whatH(line)].flat(9).filter((x) => x?.find).flatMap((x) => x.find((k) => k.tag === "a")).map((x) => x.text);
  P.setD(known);
  assert.deepEqual(["changed lb: at 02:00 → 03:00", "changed 2026-12-24 to 2027-01-03: Christmas → the move", "froze 2026-12-24: x"].map(links), [["lb"], [], []]);
  assert.deepEqual(P.changesOf([{ what: ["froze 2026-12-24 to 2027-01-03: lb: x", "changed lb: does not run on 2026-12-24 21:00"] }], "lb").map((c) => c.what), [["changed lb: does not run on 2026-12-24 21:00"]]);
});

test("a freeze's reason stands once in its change, and every other reason has a line of its own", () => {
  const P = page(), f = "froze 2026-12-24 to 2027-01-03: Christmas", again = (text, reason) => !!P.reasonIn(text, reason);
  assert.deepEqual([again(f, "Christmas"), again(f + "; changed lb: does not run on 2026-12-24 21:00", "Christmas"), again("changed lb: at 02:00; " + f, "Christmas"), again(f, "")], [true, true, true, true]);
  assert.deepEqual([again(f, "mas"), again(f, "we are away"), again("unfroze 2026-12-24: Christmas", "Christmas"), again("changed lb: patch", "patch")], [false, false, false, false]);
});

test("what a stop kept from starting is in the log when it was stopped, and after that", () => {
  const P = page(), r = { schedule: "nightly", n: 6, started: t, ended: t + 9000, result: "stopped", settings: { job: "patch" }, agents: [{ agent: a.name, state: "skipped", note: "stopped by ann" }], stopped: { at: t + 5000, by: "ann", reason: "enough" } };
  P.setD(known);
  const log = P.PAGES.srun.log(r, [], new Map(), [a.name]);
  assert.equal(log[2].kids[0].text, log[1].kids[0].text);
  assert.deepEqual(log.map((x) => x.kids[2].text), ["Schedule nightly #6 started, at its time: patch on 1 agent", "Stopped by ann: enough", "skipped: stopped by ann", "It ended: Stopped"]);
});

test("a long list of agents is cut short", () => {
  const { some } = page(), n = (k) => Array.from({ length: k }, (_, i) => "a" + (i + 1));
  assert.equal(some(n(5)), "a1, a2, a3, a4 and a5");
  assert.equal(some(n(100)), "a1, a2, a3, a4 and 96 more");
});

test("a list that goes on has all of the server's once, whatever comes meanwhile", async () => {
  let all = [], id = 0, held = null, calls = 0; // the latest first, some of the same moment
  const add = (n, when) => { for (let i = 0; i < n; i++) { id++; all.push({ at: when ?? 1000 + (id >> 1), kind: "connection", text: "entry " + id }); } all.sort((x, y) => y.at - x.at || y.text.slice(6) - x.text.slice(6)); };
  const { listOf, goOn } = page(async (path) => {
    const u = new URL(path, "http://x"), [at, n] = (u.searchParams.get("before") || "").split(".").map(Number), slow = u.searchParams.get("kind") === "slow";
    const L = all.filter((e) => !at || e.at < at || (e.at === at && +e.text.slice(6) < n)), some = L.slice(0, 5), last = some.at(-1);
    calls++;
    if (slow) await new Promise((go) => { held = go; });
    return { ok: true, json: async () => ({ entries: slow ? [] : some, more: L.length > 5 ? `${last.at}.${last.text.slice(6)}` : undefined }) };
  });
  const p = { lists: {}, turns: {} }, load = (...q) => listOf(p, "activity", "/activity", q), text = (L) => L.all.map((e) => e.text), down = (L) => all.slice(0, all.findIndex((e) => e.text === L.all.at(-1).text) + 1).map((e) => e.text);
  add(23);
  let L = await load();
  assert.deepEqual(text(L), all.slice(0, 5).map((e) => e.text));
  await goOn(p, L);
  await goOn(p, L);
  const end = L.all.at(-1).text;
  for (const n of [0, 1, 4, 5, 17, 2]) { // 17 are more than the newest part has
    add(n);
    L = await load();
    assert.deepEqual([text(L), L.all.at(-1).text], [down(L), end], n + " more");
  }
  // What comes late, or is gone since, is so within as many looks as there are parts, and no look asks for more than two.
  add(3, 1008);
  all = all.filter((e) => e.text !== "entry 15");
  calls = 0;
  for (let i = 0; i < 9; i++) L = await load();
  assert.ok(calls <= 18, calls + " questions");
  assert.deepEqual([text(L), L.all.at(-1).text, text(L).includes("entry " + id), text(L).includes("entry 15")], [down(L), end, true, false]);
  while (L.more) await goOn(p, L);
  assert.deepEqual(text(L), all.map((e) => e.text));
  // Up to a day, it goes on before that day.
  L = await load("before=1010");
  while (L.more) await goOn(p, L);
  assert.deepEqual(text(L), all.filter((e) => e.at < 1010).map((e) => e.text));
  // The answer to an earlier choice comes last, and changes nothing.
  const late = load("kind=slow");
  L = await load("kind=quick");
  held();
  await late;
  assert.equal(p.lists.activity, L);
});

test("the icons of a schedule's grid are the page's own", () => {
  const css = fs.readFileSync(__dirname + "/../../internal/server/page/page.css", "utf8"), { SHAPES } = page();
  for (const k of ["ok", "bad", "warn", "idle", "wait"]) {
    const drawn = [...css.matchAll(new RegExp(`\\.mx td>a\\.${k}\\{background-image:url\\("(.*?)"\\)`, "g"))], [d, c] = SHAPES[k], colour = new RegExp(`--${k === "idle" || k === "wait" ? "mu" : k}:light-dark\\(#(\\w+),#(\\w+)\\)`).exec(css);
    assert.equal(drawn.length, 2, k); // for a light page and a dark one
    drawn.forEach(([, x], i) => assert.ok(x.includes(d ? `d='${d}'` : `cx='${c[0]}' cy='${c[1]}' r='${c[2]}'`) && x.includes(`stroke='%23${colour[i + 1]}'`), `${k}: ${x}`));
  }
});

test("the page's words have the server's limits", () => {
  const src = fs.readFileSync(__dirname + "/../../internal/server/page/page.js", "utf8"), { feedOfOne, keptOfAgent } = require("./api.json").limits;
  assert.ok(src.includes(`more than ${feedOfOne} runs or connections in a day`) && src.includes(`keeps the last ${keptOfAgent.toLocaleString("en")} of each agent`));
});

test("each way to the guide leads to a place that is there, by the name that it has", () => {
  const root = __dirname + "/../../", src = fs.readFileSync(root + "internal/server/page/page.js", "utf8"), guide = fs.readdirSync(root + "website").filter((f) => f.endsWith(".html")).map((f) => fs.readFileSync(root + "website/" + f, "utf8")).join("\n");
  const ways = [...new Set([...src.matchAll(/guideA\("([^"]+)", "([^"]+)"\)/g)].map((m) => m[1] + "|" + m[2]))].map((x) => x.split("|"));
  assert.deepEqual(ways.map(([id]) => id).sort(), ["by-hand", "keys", "lease-rules", "machine-broken-into", "one-key-twice", "reboots", "recover", "unknown-lease"]);
  assert.equal(new Set(ways.map(([id]) => id)).size, ways.length); // one name each
  assert.equal([...src.matchAll(/guideA\("[^"]+", "[^"]+"\)/g)].length, [...src.matchAll(/guideA\("/g)].length); // and none with words of its own
  for (const [id, name] of ways) {
    const at = guide.split(`id="${id}"`);
    assert.equal(at.length, 2, id);
    assert.equal(/<(h2|h3|b)\b[^>]*>(.*?)<\/\1>/s.exec(at[1])[2].replace(/<[^>]+>/g, "").replace(/[.,]$/, "").trim(), name);
  }
  const frame = fs.readFileSync(root + "internal/server/page/index.html", "utf8");
  assert.match(frame, /<a href="https:\/\/kabsdk\.github\.io\/upkeep\/" target="_blank" rel="noreferrer">Documentation<\/a>/);
});

test("days are words, and three in a row are from one to another", () => {
  const { daysT } = page();
  for (const [days, says] of [["", "every day"], ["mon tue wed thu fri sat sun", "every day"], ["wed", "Wed"], ["sat wed", "Wed, Sat"], ["mon tue", "Mon, Tue"], ["mon tue wed thu fri", "Mon–Fri"], ["mon wed thu fri sun", "Mon, Wed–Fri, Sun"], ["sat sun mon", "Mon, Sat, Sun"]])
    assert.equal(daysT(days ? days.split(" ") : undefined), says);
  assert.equal(daysT([]), "every day");
});

test("bars of one list have one scale, and say from where on they have not", () => {
  const P = page(), MIN = 60_000, W = 500, line = (...mins) => { let from = 0; return mins.map((m) => { const span = [from, from + m * MIN]; from = span[1] + 90 * MIN; return span; }); };
  const scale = (...lines) => { const all = P.oneScale(lines.map((x) => P.scaleOf(x)), W); return { under: all.under, px: lines.map((x) => { const S = P.scaleOf(x, { all }), [f, t] = x[0]; return Math.round(((S.x(t) - S.x(f)) / 100) * W); }) }; };
  assert.deepEqual(scale(line(5), line(10)), { under: 0, px: [250, 500] });
  const hours = scale(line(180), line(3), line(6), line(4));
  assert.equal(hours.px[0], 500);
  assert.deepEqual(hours.px.slice(1), [167, 167, 167]); // to scale they would be 8, 17 and 11
  assert.equal(hours.under, 60 * MIN);
  const one = scale(line(60), line(50), line(1));
  assert.deepEqual([one.px, Math.round(one.under / 6000) / 10], [[500, 417, 60], 7.2]);
  assert.equal(P.oneScale([], W), null);
  const two = scale(line(10, 10), line(10)); // the wait between two has room of its own, and the longest line fits
  assert.equal(two.px[0], two.px[1]);
});

test("a run that was lost counts until then, and not until today", () => {
  const P = page(), now = Date.now(), x = { r: { settings: {} }, turns: [{ agent: "a", run: "patch-1", state: "lost", started: now - 9e8, ended: now - 9e8 + 60_000 }] };
  P.setD({ ...known, agents: [a] });
  for (const known of [[], [["a/patch-1", { agent: "a", run: "patch-1", started: now - 9e8 }]]]) assert.equal(P.pastScale(x, new Map(known)).work, 60_000);
});

test("version and a number find the agents that have that one", () => {
  const P = page(), L = ["0.1.0", "10.1.0", "0.1.0-RC.1", undefined, "0.1.0", "c7d4ac3", "0.1.0 Custom"].map((version, i) => ({ name: `m${i}.example.com`, status: "online", connected: true, version }));
  P.setD({ ...known, agents: L });
  const found = (typed) => P.matching(P.versions(P.words(typed))).map(([x]) => x.name[1]).join("");
  for (const [typed, want] of [["version 0.1.0", "04"], ["Version 10.1.0", "1"], ["version 0.1.0-rc.1", "2"], ["version unknown", "3"], ["m4 version 0.1.0", "4"], ["version 0.1.0 m4", "4"], ["version C7D4ac3", "5"], ["version 0.1.0  custom", "6"], ["m6 version 0.1.0 custom", "6"], ["version 0.1.0 custom m6", "6"], ["version custom", ""], ["version 9", ""], ["version", ""]]) assert.equal(found(typed), want, typed);
  assert.equal(P.noneH(["version", "9"], "None."), "None. The versions are 0.1.0, 0.1.0 Custom, 0.1.0-RC.1, 10.1.0, c7d4ac3 and unknown.");
  Object.assign(P.FACTS, { of: { [L[1].name]: { inventory: { "postgres.version": "16.4" } } }, from: { [L[1].name]: { inventory: { "postgres.version": { run: "inventory-1", at: 1 } } } } }); // one that no agent has may be something else's
  assert.equal(found("postgres version 16"), "1");
});

test("a request without an answer holds up neither the page of a blocked agent nor the search", async () => {
  const P = page((path, o) => new Promise((_, no) => { o.signal.addEventListener("abort", () => no(o.signal.reason)); }));
  assert.deepEqual([...await P.saidIn("a.example.com", "patch-1", "check")], []); // the page is there without them
  await P.palNumber(55, new AbortController().signal);
  assert.equal(P.PAL.num.why, "No answer from the Upkeep server");
  assert.deepEqual(P.limits, [20_000, 20_000]);
});

test("a status says what somebody needs to know next, and its note what to do", () => {
  const P = page(), b = (more) => ({ ...a, ...more }), says = (x, c, said) => P.notesOf(x, c, said).map((n) => n.text).join("\n"), S = (x) => { const [c, w, more, why] = P.status(x); return [c, w, [more].flat().map((m) => m?.text ?? m).join(""), why]; };
  const blocked = b({ status: "blocked", blocked: [{ run: "patch-13", step: "post-check", why: "step post-check, try 3: exit code 2", since: t }] });
  P.setD({ ...known, agents: [blocked] });
  assert.deepEqual(S(blocked), ["bad", "Blocked", "at post-check, patch #13", "step post-check, try 3: exit code 2"]);
  assert.equal(S(b({ status: "blocked", blocked: [{ run: "patch-13", why: "it rebooted by itself" }] }))[2], "by patch #13");
  // Only one of them has the command: it goes on with the first.
  const both = b({ status: "blocked", blocked: [{ run: "patch-13", why: "x" }, { run: "k3s-2", step: "drain", why: "y" }] }), texts = P.notesOf(both).filter((n) => n.text.startsWith("Blocked")).map((n) => n.text);
  assert.match(texts[0], /sudo upkeep-agent resume --from-step STEP/);
  assert.match(texts[1], /First resume patch #13\. After that, the same command goes on with this one\./);
  assert.doesNotMatch(texts[1], /sudo/);
  // A lease of which the agent knows nothing is not resumed: the agent says what to do. The reason of another block may have the same command.
  const mine = "sudo upkeep-agent lease forget a.example.com", other = "it cannot get the lease. If b is gone for good: sudo upkeep-agent lease forget b.example.com";
  const stray = { run: "gone-1", why: "it had the lease", then: "Once the machine is well, run on a.example.com, as root: " + mine, since: t };
  const codes = (n) => n.find((x) => x.tag === "code").map((x) => x.text);
  const three = P.notesOf(b({ status: "blocked", blocked: [stray, { run: "patch-13", why: other }, { run: "k3s-2", step: "drain", why: "y" }] })).filter((n) => n.text.startsWith("Blocked"));
  assert.match(three[0].text, /by gone #1: it had the lease Once the machine is well, run on a\.example\.com, as root: sudo upkeep-agent lease forget a\.example\.com Guide: No job in the config can have had the lease$/);
  assert.deepEqual(hrefs(three[0]), ["https://kabsdk.github.io/upkeep/#unknown-lease"]); // the server has no such run
  assert.deepEqual(codes(three[0]), [mine]);
  const leads = (...blocked) => { const x = b({ status: "blocked", blocked, group: "lb" }), n = new Node_("p"); n.append(...[P.statusH(x, true), P.boardH([x], [])].flat(Infinity).filter(Boolean)); return hrefs(n); };
  const here = "#/agents/a.example.com", real = { run: "patch-13", why: "x" };
  assert.deepEqual([leads(stray, real), leads(real, stray)], [[here, here], Array(2).fill(here + "/runs/patch-13")]);
  assert.deepEqual(codes(three[1]), ["sudo upkeep-agent resume --from-step STEP"]);
  assert.match(three[2].text, /First resume patch #13\. After that/);
  assert.deepEqual(codes(P.notesOf(b({ status: "blocked", blocked: [{ ...stray, then: "Run " + mine + ".com" }] }))[0]), []);
  const note = P.notesOf(blocked, null, ["one", "two"])[0];
  assert.match(note.text, /by patch #13: step post-check, try 3: exit code 2 See the outputone\ntwoLook at the machine, repair what is wrong, and then run there: sudo upkeep-agent resume It runs step post-check again, and every step after it\. Guide: When an agent is blocked$/);
  assert.deepEqual(hrefs(note), ["#/agents/a.example.com/runs/patch-13", "#/agents/a.example.com/runs/patch-13?step=post-check", "https://kabsdk.github.io/upkeep/#recover"]);

  const reboot = { run: "patch-11", step: "patch", since: t }, jobs = (...L) => ({ config: { jobs: L.map((x) => ({ name: x.toLowerCase(), reboot: x !== x.toLowerCase() })) } });
  const inWindow = b({ status: "reboot pending", reboot: { ...reboot, window: "02:00-05:00" } });
  assert.deepEqual(S(inWindow).slice(0, 3), ["wait", "Reboot pending", "may reboot 02:00–05:00"]);
  assert.match(S(inWindow)[3], /^Since .*\. It may reboot only between 02:00 and 05:00, by the machine's clock\.$/);
  assert.match(S(b({ status: "reboot pending", reboot }))[2], /^since /);
  assert.match(says(inWindow, jobs("PATCH", "find", "REBOOT")), /asked for it\. The next run of patch or reboot can do it, between 02:00 and 05:00 by the machine's clock\. Guide: Reboots$/);
  assert.match(says(b({ reboot }), jobs("PATCH")), /asked for it\. The next run of patch can do it\. Guide/);
  assert.match(says(inWindow, jobs("find")), /asked for it\. It may reboot only between 02:00 and 05:00 by the machine's clock\. Guide/); // no job of its config does
  assert.match(says(b({ reboot })), /asked for it\. Guide/);
  assert.match(says({ ...inWindow, blocked: blocked.blocked }, jobs("PATCH")), /asked for it\. It may reboot only between .* clock\. Guide/); // nothing runs until somebody resumes it
  assert.match(says(b({ reboot, differs_in: "lb" }), jobs("PATCH")).split("\n")[1], /asked for it\. Guide/); // nobody gets the lease
  const steps = { config: { jobs: [{ name: "patch", reboot: true, steps: [{ name: "patch" }, { name: "reboot", reboot: "if_requested" }, { name: "check" }] }, { name: "reboot", reboot: true, steps: [{ name: "reboot", reboot: "always" }] }] } };
  const goes = (job, ...names) => says(b({ reboot, running: { run: job + "-12", job, steps: names.map((name) => ({ name })) } }), steps);
  for (const x of [goes("patch"), goes("patch", "patch"), goes("patch", "patch", "reboot")]) assert.match(x, /asked for it\. patch #12, which runs now, can do it\. Guide/);
  for (const x of [goes("patch", "patch", "reboot", "check"), goes("find-updates", "find")]) assert.match(x, /asked for it\. The next run of patch or reboot can do it\. Guide/); // that step is behind it, or it has none

  // Why it is not let in, and that somebody else tries with its name.
  const refused = { name: "a.example.com", from: "192.0.2.7", why: "the list of machines has another key for it", at: t, times: 3 };
  assert.match(says(b({ status: "lost", lost_since: t, connected: false, refused })), /^No connection for \S+.*\n?The server refused it, or somebody with its name .* ago, from 192\.0\.2\.7: the list of machines has another key for it\. Guide: When a key has to change$/s);
  assert.match(says(b({ status: "lost", lost_since: t, connected: false })), /Check its network/);
  assert.match(says(b({ refused })), /^The server refused somebody with its name .* from 192\.0\.2\.7: /);
  assert.equal(P.notesOf(b({ refused }))[0].className, "note warn");
  assert.match(says(b({ status: "lost", never_connected: true, connected: false, no_key: true })), /The server's list of machines has no key for it, so it cannot connect\. Guide: When a key has to change$/);
  assert.match(says(b({ status: "lost", never_connected: true, connected: false, no_key: true, refused })), /so it cannot connect\. Somebody with its name was last refused .* ago, from 192\.0\.2\.7\. Guide: When a key has to change$/);

  // Its key is out. If the list had a newer one, that is not the machine's fault.
  const out = { hash: "sha256//" + "a".repeat(43) + "=", since: t, out: t };
  assert.match(says(b({ status: "online", key: out })), /^The server refuses its key, which a quarantine put out .* ago\. If the machine is gone for good, take its line out\. Else it needs another key\. Once the agent there is stopped: sudo upkeep-agent key --new/);
  assert.match(says(b({ status: "online", key: { ...out, of: "b.example.com" } })), /^The server refuses its key, which a quarantine of b\S* put out .* ago\. Put in the line that sudo upkeep-agent key prints on that machine\. If that has the same key, it needs another one\. Once the agent there is stopped: sudo upkeep-agent key --new/);
  assert.match(says(b({ status: "online", key: { ...out, newer: { key: "sha256//" + "b".repeat(43) + "=", until: t } } })), /^The server refuses its key, .* ago\. An old list has been put back: until .* it had sha256\/\/bbbbbbbb…\. Put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one\. /);
  assert.doesNotMatch(says(b({ status: "quarantined", quarantined: { at: t, by: "x", reason: "y" }, key: out })), /refuses its key/);

  // Whether a group's configs differ, or its members' keys for each other.
  const says2 = (g) => { P.setD({ ...known, agents: [b({ differs_in: "lb" })], groups: [{ name: "lb", members: ["a.example.com", "b.example.com"], ...g }] }); return says(b({ differs_in: "lb" })); };
  const same = (agent, more) => ({ agent, group: "lb", members: ["a.example.com", "b.example.com"], peer_check: ["x"], ...more });
  assert.match(says2({ keys_differ: ["b.example.com"], differ: [same("a.example.com"), same("b.example.com")] }), /have different keys for b\. None of them can take the lease/);
  for (const more of [{ members: ["b.example.com"] }, { peer_check: ["y"] }, { group: undefined }, { shared_check: ["z"] }]) assert.match(says2({ keys_differ: ["b.example.com"], differ: [same("a.example.com"), same("b.example.com", more)] }), /have different configs\./);
  P.setD({ ...known, agents: [blocked] });
  assert.match(says(b({ differs_in: "lb" })), /Guide: How the lease works$/);
  assert.match(says(b({ differs_in: "lb", outside: true })), /Guide: How the lease works$/);
});

test("a reboot that was not needed is not drawn, and says so", () => {
  const P = page(), c = { config: { jobs: [{ name: "patch", steps: [{ name: "patch" }, { name: "reboot", reboot: "if_requested" }, { name: "check" }] }, { name: "reboot", steps: [{ name: "reboot", reboot: "always" }] }] } };
  const run = (ms, more) => ({ agent: a.name, run: "patch-1", job: "patch", result: "succeeded", started: t, ended: t + 9000 + ms, steps: [{ name: "patch", from: t, to: t + 5000 }, { name: "reboot", from: t + 5000, to: t + 5000 + ms }, { name: "check", from: t + 5000 + ms, to: t + 9000 + ms }], ...more });
  const not = (r) => P.pieces(r, c).map((p) => p.stayed || "").join();
  assert.equal(not(run(20)), ",not needed,");
  assert.equal(P.stepsH(P.pieces(run(20), c)).text, "patch 5s→ reboot not needed→ check 4s");
  assert.equal(has(P.barH(run(20), c, 900), "sg").length, 2);
  assert.equal(not(run(65_000)), ",,"); // it rebooted
  assert.equal(not(run(20, { result: "nothing to do" })), ",not needed,");
  for (const result of ["blocked", "reboot pending", "aborted"]) assert.equal(not(run(20, { result })), ",not done,", result); // the limit may have refused it, or nobody had asked for it
  assert.equal(not(run(20, { job: "reboot", result: "reboot pending" })), ",not done,");
  assert.equal(not(run(20, { job: "reboot" })), ",not done,"); // it reboots always, so it was needed
  assert.equal(not(run(65_000, { job: "reboot" })), ",,");
  assert.equal(not(run(20, { result: undefined, ended: undefined })), ",,");
  const failed = run(20, { result: "failed" });
  failed.steps[1].bad = true;
  assert.deepEqual(P.pieces(failed, c).map((p) => p.c), ["", "bad", ""]);
  assert.equal(not(failed), ",,"); // it failed
  const log = (r) => P.PAGES.srun.log({ schedule: "apps", n: 1, started: t, ended: t + 9000, result: "succeeded", settings: { job: "patch" }, agents: [{ agent: a.name, run: "patch-1", state: r.result, started: t, ended: r.ended }] }, [r], new Map([[a.name, c]]), [a.name]).map((n) => n.text).join("\n");
  assert.match(log(run(20)), /reboot was not needed\n/);
  assert.match(log(run(20, { result: "blocked" })), /reboot was not done\n/);
});

test("those that did not pass are named, the worst first, and only a few of many", () => {
  const { notPassed } = page(), L = (...x) => x.map((s, i) => ({ agent: `m${i}.example.com`, state: s }));
  assert.equal(notPassed(L("failed")), "m0");
  assert.equal(notPassed(L("deferred", "failed", "skipped", "skipped")), "m1, 1 deferred, 2 skipped"); // nothing ran on those
  assert.equal(notPassed(L("skipped", "failed", "skipped", "blocked", "refused", "lost", "failed")), "m1, m3 and 2 more, 1 refused, 2 skipped");
  assert.equal(notPassed(L("skipped", "deferred")), "m1 deferred, 1 skipped"); // the run says "Not all passed"
  assert.equal(notPassed(L("skipped", "skipped")), "m0 and m1 skipped");
});

test("the last change is the machine's, or a run of any job that did not pass, and says why there is none", () => {
  const P = page(), run = (job, n, result, ago) => ({ run: `${job}-${n}`, job, started: Date.now() - ago - 1000, ended: Date.now() - ago, result }), H = 3600e3, col = P.colsOf(new Map()).find((c) => c.k === "ended");
  const patched = run("patch", 4, "succeeded", 48 * H), looked = run("find-updates", 9, "succeeded", 2 * H), idle = run("patch", 5, "nothing to do", 3 * H);
  const base = { name: "a.example.com", version: "1", jobs: ["patch", "find-updates"], lease_jobs: ["patch"], last: looked, last_change: patched };
  for (const [more, says, value, to] of [
    [{}, "Succeeded patch, 2 days ago", "succeeded-patch", ["patch-4"]],
    [{ nothing_to_do: idle, last: idle }, "Succeeded patch, 2 days ago | patch had nothing to do, 3h ago", "succeeded-patch", ["patch-4", "patch-5"]],
    [{ nothing_to_do: run("patch", 5, "reboot pending", 3 * H), last: idle }, "Succeeded patch, 2 days ago | patch passed, 3h ago", "succeeded-patch", ["patch-4", "patch-5"]], // as one whose reboot is still to come
    [{ last_change: run("patch", 4, "reboot pending", 48 * H) }, "Succeeded patch, 2 days ago", "succeeded-patch", ["patch-4"]], // the machine may have booted since
    [{ last: run("find-updates", 9, "failed", 72 * H), nothing_to_do: idle }, "Failed find-updates, 3 days ago | last change: patch, 2 days ago", "failed-find-updates", ["find-updates-9", "patch-4"]],
    [{ last: run("find-updates", 9, "aborted", 2 * H) }, "Succeeded patch, 2 days ago", "succeeded-patch", ["patch-4"]],
    [{ last: run("patch", 9, "failed", 2 * H), last_change: run("patch", 9, "failed", 2 * H) }, "Failed patch, 2h ago", "failed-patch", ["patch-9"]], // after its steps with the lease
    [{ last: run("find-updates", 9, "deferred", 2 * H) }, "Succeeded patch, 2 days ago", "succeeded-patch", ["patch-4"]], // nothing broke
    [{ last: run("find-updates", 9, "deferred", 2 * H), last_change: undefined }, "never", "never", []],
    [{ last_change: run("patch", 4, "blocked", 48 * H) }, "Blocked patch, 2 days ago, unblocked since", "unblocked-patch", ["patch-4"]],
    [{ last: run("patch", 4, "blocked", 48 * H), last_change: run("patch", 4, "blocked", 48 * H) }, "Blocked patch, 2 days ago", "blocked-patch", ["patch-4"]],
    [{ last_change: undefined }, "never", "never", []],
    [{ last_change: undefined, nothing_to_do: idle }, "never | patch had nothing to do, 3h ago", "never", ["patch-5"]],
    [{ last_change: undefined, lease_jobs: undefined }, "none", "none", []],
    [{ last_change: undefined, lease_jobs: undefined, jobs: undefined, version: undefined }, "unknown", "unknown", []],
    [{ last_change: undefined, last: undefined, runs_unknown: "the disk" }, "unknown", "unknown", []],
  ]) {
    const x = { ...base, ...more }, n = new Node_("td");
    n.append(...P.lastH(x).filter(Boolean));
    assert.equal(n.kids.map((k) => k.text.replace(/\s+/g, " ").trim()).join(" | "), says);
    assert.equal(col.value(x)[0], value, says);
    assert.deepEqual(n.find((k) => k.tag === "a").map((k) => k.attrs.href.split("/").at(-1)), to, says);
  }
  const none = (more) => P.lastH({ ...base, last_change: undefined, ...more })[0].attrs.title;
  assert.match(none({}), /^No run of the jobs in its config counts as a change/);
  assert.match(none({ lease_jobs: undefined }), /^No step of its jobs has lease: true/);
  assert.ok(!none({ version: undefined }));
  const order = (more) => col.value({ ...base, ...more })[2], gone = { last_change: undefined };
  assert.ok(order({ ...gone, version: undefined }) < order({}) && order({}) < order(gone), "in the menu, what is not known is before what is well, and never is last");
  const by = (more) => col.by({ ...base, ...more });
  assert.ok(by({}) < by({ last_change: run("patch", 3, "succeeded", 72 * H), last: run("find-updates", 9, "failed", H) }) && by({}) < by({ last_change: undefined }), "the newest change first, whatever failed since, and those without one last");
  assert.equal(P.saidOf(col, "unblocked-os-patch"), "Blocked os-patch, unblocked since");
  assert.equal(P.saidOf(col, "failed-os-patch"), "Failed os-patch");
});

test("for one job the list says its last run, its last success and its next, and what never passed is the oldest", () => {
  const P = page(), D = 86400e3, q = new Map([["job", "patch"]]), col = Object.fromEntries(P.colsOf(q).map((c) => [c.k, c])), run = (n, result, ago) => ({ run: `patch-${n}`, job: "patch", started: Date.now() - ago - 1000, ended: Date.now() - ago, result });
  assert.deepEqual(P.colsOf(q).map((c) => c.title), ["Agent", "Group", "Status", "Last run", "Last success", "Next"]);
  assert.deepEqual(P.colsOf(new Map()).map((c) => c.title), ["Agent", "Group", "Status", "Last change", "Next change"]);
  const says = (x) => { const n = new Node_("td"); n.append(...x.filter(Boolean)); return n.kids.map((k) => k.text).join(" ").replace(/\s+/g, " ").trim(); };
  const base = { name: "a.example.com", version: "1", status: "online", jobs: ["patch"], lease_jobs: ["patch"] }, ok = run(4, "succeeded", 3 * D), pending = run(5, "reboot pending", D);
  const waits = { run: "patch-5", step: "reboot" }, left = "succeeded-reboot-pending", tomorrow = [{ schedule: "p", job: "patch", lease: true, at: Date.now() + D }];
  for (const [more, last, success, next, values] of [
    [{ last: ok, last_success: ok, next: tomorrow }, "Succeeded 3 days ago", "3 days ago", /^tomorrow/, ["succeeded", "7-days"]],
    [{ last: run(5, "failed", D), last_success: run(4, "nothing to do", 20 * D) }, "Failed 24h ago", "20 days ago", /^not scheduled$/, ["failed", "30-days"]],
    [{ last: run(5, "blocked", D), last_success: run(4, "succeeded", 40 * D), status: "blocked", blocked: [{ run: "patch-5", why: "x" }], next: tomorrow }, "Blocked 24h ago", "40 days ago", /^not while blocked$/, ["blocked", "older"]],
    [{ last: pending, last_success: ok, last_reboot: "waits", reboot: waits }, "Succeeded reboot pending, 24h ago", "3 days ago reboot pending", /./, [left, "7-days"]],
    [{ last: pending, last_success: ok, last_reboot: "waits", reboot: { run: "apps-2", step: "reboot" } }, "Succeeded reboot pending, 24h ago", "3 days ago reboot pending", /./, [left, "7-days"]], // which another job asked for first
    [{ last: pending, last_success: ok, last_reboot: "done" }, "Succeeded reboot pending, 24h ago, rebooted since", "3 days ago", /./, [left, "7-days"]],
    [{ last: pending, last_success: ok, status: "lost" }, "Succeeded reboot pending, 24h ago", "3 days ago", /./, [left, "7-days"]], // the server does not know
    [{ last: run(6, "failed", D), last_success: ok, reboot: waits }, "Failed 24h ago", "3 days ago reboot pending", /./, ["failed", "7-days"]], // the run before it left that
    [{ last: ok, last_success: ok, reboot: { run: "apps-2", step: "reboot" } }, "Succeeded 3 days ago", "3 days ago", /./, ["succeeded", "7-days"]], // another job's
    [{ last: pending, last_reboot: "waits", reboot: waits }, "Succeeded reboot pending, 24h ago", "never reboot pending", /./, [left, "never"]],
    [{}, "never", "never", /./, ["never", "never"]],
    [{ runs_unknown: "the disk" }, "unknown", "unknown", /./, ["unknown", "unknown"]],
  ]) {
    const x = { ...base, ...more }, all = [says(P.lastH(x, "patch")), says(P.successH(x, "patch"))];
    assert.deepEqual(all, [last, success]);
    assert.match(says([P.nextH(x, "patch")].flat()), next, last);
    assert.deepEqual([col.ended.value(x)[0], col.success.value(x)[0]], values, last);
  }
  const nightly = new Map([["job", "find-updates"]]), blocked = { ...base, status: "blocked", blocked: [{ run: "patch-5", why: "x" }], next: [{ schedule: "f", job: "find-updates", at: Date.now() + D }] };
  assert.match(says([P.nextH(blocked, "find-updates")].flat()), /^tomorrow/, "a blocked agent still runs what does not need the lease");
  assert.match(P.colsOf(nightly).find((c) => c.k === "next").value(blocked)[0], /^\d{4}-/);
  const by = [[], [40], [3], [20]].map(([d]) => col.success.by({ ...base, last_success: d && run(1, "succeeded", d * D) }));
  assert.deepEqual([...by].sort((x, y) => y - x), [by[0], by[1], by[3], by[2]], "oldest first");
  for (const [d, k] of [[7.3, "7-days"], [7.6, "30-days"], [30.4, "30-days"], [30.6, "older"]]) { // as the column says it, rounded
    const x = { ...base, last_success: run(1, "succeeded", d * D) };
    assert.deepEqual([col.success.value(x)[0], says(P.successH(x, "patch"))], [k, `${Math.round(d)} days ago`]);
  }
  const x = { ...base, last: ok, last_success: ok };
  assert.deepEqual(["7-days", "older,never", "7-days,older"].map((v) => P.passes(x, new Map([...q, ["success", v]]))), [true, false, true]);
  assert.ok(P.passes(x, new Map([["success", "never"]])), "a list of any change has no such column");
  assert.deepEqual([P.saidOf(col.ended, left), P.saidOf(col.ended, "failed")], ["Succeeded, reboot pending", "Failed"]);

  // Another job's run that failed is in the agent's row, and not in the order: its status says what is wrong now.
  const other = { run: "find-updates-9", job: "find-updates", started: 1, ended: Date.now() - 2 * 3600e3, result: "failed" }, row = (more, all) => { P.setD({ ...known, agents: [{ ...x, last: other, ...more, ...all }] }); return [says([P.otherH({ ...x, ...more })]), col.status.by({ ...x, ...more })]; };
  assert.deepEqual(row({}), ["find-updates failed 2h ago", 5]);
  assert.deepEqual(row({ status: "blocked", blocked: [{ run: "find-updates-9", why: "x" }] })[0], "", "the status says it");
  assert.deepEqual([row({ last: other })[0], row({}, { last: ok }), row({}, { last: { ...other, result: "succeeded" } }), row({}, { last: { ...other, result: "deferred" } })], ["", ["", 5], ["", 5], ["", 5]]);
});

test("tries that say the same are folded, but for the first and the last, by what the agent says", () => {
  const tries = require("./tries.json"), P = page();
  // What is there of the last step, when each of its tries has written out(its number): how many lines show, and in brackets how many tries are folded.
  const shows = (events, out = () => [], facts = () => []) => {
    const v = { folds: [], hits: [] }, el = new Node_("section"), part = { el };
    const add = (m) => { const div = new Node_("div"); el.append(div); P.tryAdd(v, part, m, div); };
    for (const e of events.filter((x) => x.step === "post-check")) {
      for (const text of /; the next try is in /.test(e.text) ? facts() : []) add({ step: e.step, text });
      add(e);
      const [, n = 1] = /^step post-check(?:, try (\d+))?: command \d+, \S+( a)?$/.exec(e.text) || [, 0];
      for (const text of n ? out(+n) : []) add({ command: 1, text });
    }
    const L = [];
    for (const x of el.kids) {
      if (x.tag === "p") L.push(`[${/^\d+/.exec(x.text)[0]}]`, 0);
      else if (!x.hidden) L.push((typeof L.at(-1) === "number" ? L.pop() : 0) + 1);
    }
    assert.equal(v.folds.length, el.find((x) => x.tag === "p").length);
    return L.join(" ");
  };
  assert.equal(shows(tries.fails), "2 [17] 2"); // the last one ends in other words: that the step failed
  assert.equal(shows(tries.fails, () => ["no", "still not"]), "4 [17] 4");
  assert.equal(shows(tries.fails, (n) => ["no", ...(n === 10 ? ["yes?"] : [])]), "3 [7] 10 [7] 3"); // one that writes something else is never folded, nor are those beside it
  assert.equal(shows(tries.fails, (n) => ["at " + n]), "57");
  let n = 0;
  for (const fact of ["n=", "summary=replica lags, try ", "at=command "]) assert.equal(shows(tries.fails, undefined, () => [`step post-check reported ${fact}${++n}`]), "56", "a fact is the script's own words");
  const three = tries.fails.slice(0, tries.fails.findIndex((x) => /, try 4\b/.test(x.text)));
  assert.equal(shows(three), "6", "a fold in place of one try saves nothing");
  // Four with exit code 1, one with 2, four with 1, one that timed out, one of which the second command failed, and five that passed.
  assert.equal(shows(tries.passes), "2 [2] 6 [2] 13 [3] 5");
});

test("the lines that differ between two configs are the fewest, in order, and the rest is in both", () => {
  const P = page(), diff = (a, b, most) => P.diffOf(a, b, most).map(([op, l]) => op + l);
  assert.deepEqual(diff("a\nb\nc\n", "a\nx\nc\n"), [" a", "-b", "+x", " c"]);
  assert.deepEqual(diff("a\n", "a\nb\n"), [" a", "+b"]);
  assert.deepEqual(diff("a\nb\na\n", "a\na\n"), [" a", "-b", " a"]);
  assert.deepEqual(diff("a\nb", "a\nb\n"), [" a", " b"]);
  let seed = 7;
  const some = (n, of) => Array.from({ length: n }, () => "abcdef"[(seed = (seed * 1103515245 + 12345) % 2147483648) % of]);
  const common = (X, Y) => { let W = Array(Y.length + 1).fill(0); for (const x of X) { const N = [0]; Y.forEach((y, j) => N.push(x === y ? W[j] + 1 : Math.max(W[j + 1], N[j]))); W = N; } return W.at(-1); };
  for (let i = 0; i < 300; i++) {
    const X = some(1 + (i % 17), 2 + (i % 4)), Y = some(1 + (i % 13), 2 + (i % 5)), D = P.diffOf(X.join("\n"), Y.join("\n")), side = (not) => D.filter(([op]) => op !== not).map(([, l]) => l).join("");
    assert.deepEqual([side("+"), side("-")], [X.join(""), Y.join("")]);
    assert.equal(D.filter(([op]) => op === " ").length, common(X, Y), `${X.join("")} and ${Y.join("")}`);
  }
  // Too many: one text and then the other.
  assert.deepEqual(diff("s\na\nb\nx\ne", "s\nc\nx\nd\ne", 2), [" s", "-a", "-b", "-x", "+c", "+x", "+d", " e"]);
  const long = (c) => Array.from({ length: 30000 }, (_, i) => c + i).join("\n"), from = Date.now();
  assert.equal(diff(long("a"), long("b")).length, 60000);
  assert.ok(Date.now() - from < 3000, `it took ${Date.now() - from} ms`);
});

test("each part of what changed has some lines around it, and the number of its first one", () => {
  const P = page(), text = (L) => L.join("\n"), ten = Array.from({ length: 30 }, (_, i) => "l" + (i + 1)), to = [...ten];
  to.splice(24, 1, "new", "newer");
  to.splice(4, 1);
  const parts = P.hunksOf(P.diffOf(text(ten), text(to))).map(([at, L]) => [at, L.map(([op, l]) => op + l).join(",")]);
  assert.deepEqual(parts, [[2, " l2, l3, l4,-l5, l6, l7, l8"], [21, " l22, l23, l24,-l25,+new,+newer, l26, l27, l28"]]);
  assert.deepEqual(P.hunksOf(P.diffOf("a\nb\nc", "x\nb\ny")).map(([at, L]) => [at, L.map(([op, l]) => op + l).join(",")]), [[1, "-a,+x, b,-c,+y"]]);
  assert.deepEqual(P.hunksOf([["+", "1"], ["-", "2"], ["+", "3"], ["-", "4"], [" ", "5"], ["+", "6"], ["-", "7"]])[0][1].map(([op, l]) => op + l).join(","), "-2,-4,+1,+3, 5,-7,+6");
  assert.deepEqual(P.hunksOf(P.diffOf("a\nb", "a\nb")), []);
});

test("each part of what changed says which job and step it is in, however far above that is", () => {
  const P = page(), job = (n, same) => [`  job-${n}:`, "    steps:", `${same ? "    " : "      "}- name: work-${n}`, ...["run: [/x]", "timeout: 1m", "# a remark", "retry: 1", "", "lease: true", "every: 2"].map((l) => (l && " ".repeat(same ? 6 : 8)) + l)];
  const where = (of, to) => P.hunksOf(P.diffOf(of.join("\n"), to.join("\n"))).map(([, , path]) => path);
  for (const same of [false, true]) {
    const all = ["version: 1", "jobs:", ...Array.from({ length: 9 }, (_, n) => job(n, same)).flat(), "group:", "  name: lb"], at = (l, n) => all.map((x, i) => (x.trim() === l ? i : -1)).filter((i) => i >= 0)[n];
    const but = (i, l) => all.map((x, j) => (j === i ? l : x));
    assert.deepEqual(where(all, but(at("every: 2", 0), " ".repeat(same ? 6 : 8) + "every: 3")), ["jobs › job-0 › steps › work-0"]);
    assert.deepEqual(where(all, all.toSpliced(at("lease: true", 8), 1)), ["jobs › job-8 › steps › work-8"]);
    assert.deepEqual(where(all, all.toSpliced(at("# a remark", 3), 1)), ["jobs › job-3 › steps › work-3"]);
    assert.deepEqual(where(all, but(at("- name: work-4", 0), all[at("- name: work-4", 0)] + "b")), ["jobs › job-4 › steps"]);
    assert.deepEqual(where(all, but(all.length - 1, "  name: web")), ["group"]);
    assert.deepEqual(where(all, but(0, "version: 2")), [""]);
    assert.deepEqual(where(all, all.toSpliced(at("job-5:", 0), all.indexOf("  job-6:") - at("job-5:", 0))), ["jobs"]); // a whole job
    assert.deepEqual(where(all, but(at("every: 2", 6), "# x").toSpliced(at("lease: true", 7), 1)), ["jobs › job-6 › steps › work-6", "jobs › job-7 › steps › work-7"]);
    const remark = all.toSpliced(at("run: [/x]", 2), 0, "# at the start of the line"), end = (n) => remark.map((x, i) => (x.trim() === "every: 2" ? i : -1)).filter((i) => i >= 0)[n];
    assert.deepEqual(where(remark, remark.toSpliced(end(2), 1)), ["jobs › job-2 › steps › work-2"]);
    const one = all.toSpliced(at("job-5:", 0), 2), last = one.findIndex((x, i) => i > one.indexOf(all[at("- name: work-5", 0)]) && x.trim() === "every: 2"); // its steps are the job's before it now
    assert.deepEqual(where(all, one.toSpliced(last + 1, 0, one[last].replace("every", "more"))), ["jobs", "jobs › job-4 › steps › work-5"]);
  }
});

test("a run's page says what changed in the config, or why it cannot, and never takes a text that is missing for one that is the same", () => {
  const P = page(), p = { agent: a.name, run: "patch-9" }, says = (cfg, result = "failed") => flatText(P.beganH(p, { cfg: cfg && { result, now: {}, ...cfg } })).replace(/\s+/g, " ");
  const v = (sha256, file, why) => ({ sha256, file, why }), one = v("1", "a: 1\nb: 2\n"), two = v("2", "a: 1\nb: 3\nc: 4\n");
  assert.equal(says(undefined), "Asking the server…");
  assert.equal(says({ why: "the agent did not say it", now: two }), "Not known: the agent did not say it.");
  const all = says({ ...two, now: v("2"), passed: { run: "patch-7", ...one } });
  assert.equal(all, "What changed since patch #7, the last run that passed before this one2 lines added, 1 line removed.line 1 a: 1- b: 2+ b: 3+ c: 4What has changed since this run beganNothing: the agent still goes by the same config.The config that this run began witha: 1 b: 3 c: 4 ");
  assert.match(says({ ...one, now: two }), /^The server has no run of patch before this one that passed\.What has changed since this run began2 lines added, 1 line removed/);
  assert.match(says({ ...one, now: two }, "succeeded"), /^What has changed since this run began/);
  assert.match(says({ ...one, now: two }, ""), /^What has changed since this run began/); // it goes on
  assert.match(says({ ...one, now: { why: "it does not say it" } }), /What has changed since this run beganNot known: it does not say it\./);
  assert.match(says({ ...one, now: v("3", undefined, "it is too long") }), /It is another file\. What changed cannot be shown: it is too long\./);
  const gone = says({ ...v("1", undefined, "the Upkeep server does not have it"), now: v("1", undefined, "too"), passed: { run: "patch-7", ...two } });
  assert.match(gone, /that passed before this oneIt is another file\. What changed cannot be shown: the Upkeep server does not have it\.What has changed since this run beganNothing: the agent still goes by the same config\.The config that this run began withIt cannot be shown: the Upkeep server does not have it\. Its SHA-256 is 1\.$/);
  assert.match(says({ ...one, now: v("4", "a: 1\nb: 2") }), /Only a line break at its end, or characters that are shown here as \?\./);
  assert.match(says({ ...one, now: two, passed: { run: "patch-7", ...v("1") } }), /that passed before this oneNothing: it began with the same config\./);
  // Beside the tab it says so only if both are known.
  assert.deepEqual([undefined, one, { ...one, passed: v("1") }, { ...one, passed: v(undefined) }, { passed: one }, { ...one, passed: two }].map(P.beganElse), [false, false, false, false, false, true]);
  // Of an agent that is not connected, it says from when that is.
  const heard = { ...one, now: { ...v("1"), heard: t } }, last = /What has changed since this run beganBy what the agent said last, .*, as it is not connected\.Nothing: the agent still goes by the same config\./;
  P.setD(known);
  assert.doesNotMatch(says(heard), /said last/);
  P.setD({ ...known, agents: [{ ...a, connected: false }] });
  assert.match(says(heard), last);
});

test("a run's page asks for its config again when the run has another result, or after a minute, and for none that the server does not have yet", async () => {
  let no;
  const asks = [], P = page(async (path) => { asks.push(path); return { ok: !no, status: no || 200, json: async () => (no ? { error: "x" } : { sha256: "1", now: {} }) }; }), p = { agent: a.name, run: "patch-9", q: new URLSearchParams("view=config") };
  P.setD(known);
  const run = (result) => Promise.resolve({ run: { result } }), none = await P.beganWith(p, Promise.resolve(null));
  assert.equal(none.why, "the server has nothing of this run yet");
  assert.equal(asks.length, 0);
  const goes = await P.beganWith(p, run(undefined), none);
  assert.equal(goes.sha256, "1");
  assert.equal(await P.beganWith(p, run(undefined), goes), goes);
  assert.equal(asks.length, 1);
  const failed = await P.beganWith(p, run("failed"), goes);
  assert.deepEqual([failed.result, asks.length], ["failed", 2]);
  await P.beganWith(p, run("failed"), { ...failed, at: Date.now() - 61e3 });
  assert.equal(asks.length, 3);
  // The agent has connected again, perhaps with another config.
  P.setD({ ...known, agents: [{ ...a, connected_since: t }] });
  const back = await P.beganWith(p, run("failed"), failed);
  assert.equal(await P.beganWith(p, run("failed"), back), back);
  assert.equal(asks.length, 4);
  // In another view it is asked for only if the run did not pass, for the tab, and the page is there also without an answer.
  const other = { ...p, q: new URLSearchParams() };
  for (const result of [undefined, "succeeded", "reboot pending"]) assert.equal(await P.beganWith(other, run(result), goes), goes);
  assert.equal(asks.length, 4);
  assert.equal((await P.beganWith(other, run("blocked"))).sha256, "1");
  assert.equal(asks.length, 5);
  no = 500;
  assert.equal(await P.beganWith(other, run("blocked"), undefined), undefined);
  await assert.rejects(P.beganWith(p, run("blocked"), undefined));
  assert.deepEqual(asks, Array(7).fill("/api/v1/agents/a.example.com/runs/patch-9/config"));
});

test("root's lease by hand is no job, and is not hidden while root has it", async () => {
  const P = page(), at = "a.example.com", config = { group: "lb", jobs: [{ name: "patch", lease: true, steps: [{ name: "patch", lease: true }] }] }, q = new URLSearchParams();
  const why = "b.example.com has it since 2026-12-23 06:15:53 UTC, to work on it by hand, asked for by ann as root";
  const run = (n, result, text, more) => ({ agent: at, job: "lease", run: "lease-" + n, by: "ann as root", started: t + n * 1e6, ended: t + n * 1e6 + 5000, result, text, ...more });
  const taken = run(1, "succeeded", "the machine has the lease, and no other member goes down for a job until it is over", { lease_taken: t + 1e6 + 4000 });
  const given = run(2, "succeeded", "the lease is over, and another member can have it", { lease_over: t + 2e6 + 4000 });
  const not = run(3, "deferred", "the machine does not have the lease: " + why), kept = run(4, "failed", "failed: the shared check did not pass. The machine keeps the lease");
  const cut = run(5, "failed", "failed: the machine went down. To see whether the machine has the lease: sudo upkeep-agent lease", { lease_taken: t + 5e6 + 1000 }), now = run(6, undefined, undefined, { ended: undefined, by: undefined }), runs = [now, cut, kept, not, given, taken];
  const hand = fs.readFileSync(__dirname + "/../../internal/jobs/hand.go", "utf8");
  for (const says of ["the machine has the lease, and", "the lease is over, and", "the machine does not have the lease: ", ". The machine keeps the lease"]) assert.ok(hand.includes(`"${says}`), says); // the page goes by these
  const old = { agent: at, job: "gone", run: "gone-1", result: "succeeded", started: t, ended: t + 1 };
  const agent = (more) => { P.setD({ ...known, agents: [{ ...a, group: "lb", version: "1", jobs: ["patch"], ...more }], groups: [{ name: "lb", members: [at] }] }); };

  // The table has the jobs of the config and those that left it.
  agent();
  P.PAGES.agent.draw({ agent: at, q }, { c: { config }, runs: [...runs, old], facts: [] });
  assert.deepEqual(P.ids["x-jb"].kids.map((r) => has(r, "jn")[0].text), ["patch", "gone"]);
  assert.match(P.ids["x-jb"].text, /not in its config any more/);
  assert.equal(P.ids["x-ban"].text, "");
  P.PAGES.agent.draw({ agent: at, q }, { c: { why: "It has not sent its config." }, runs: [not], facts: [] });
  assert.equal(P.ids["x-in"].text, "It has not sent its config.");

  // While root has the lease, the agent's page and its tile say so, also when the agent is away.
  const mine = { run: "lease-1", held: true, since: t }, notes = (more) => { agent(more); return P.notesOf(P.D().agents[0]).map((n) => n.text); };
  const [note] = notes({ lease: mine });
  assert.match(note, /^Root has the lease since .*, to work on the machine by hand: lease #1\. No job that needs the lease starts here, and none gets it on another member, until somebody runs on this machine: sudo upkeep-agent lease release Guide: Working on a machine by hand$/);
  assert.equal(P.notesOf(P.D().agents[0])[0].className, "note");
  assert.deepEqual(hrefs(P.notesOf(P.D().agents[0])[0]), ["#/agents/a.example.com/runs/lease-1", "https://kabsdk.github.io/upkeep/#by-hand"]);
  const away = notes({ lease: mine, status: "lost", connected: false, said_at: t });
  assert.match(away.at(-2), /^As it said .* before its connection ended:$/);
  assert.match(away.at(-1), /^Root has the lease since /);
  assert.match(notes({ lease: mine, last: taken })[0], /lease release Guide: /, "all is well");
  assert.match(notes({ lease: mine, last: kept })[0], /lease release\. A run by hand failed: lease #4 Guide: /);
  assert.match(notes({ lease: { ...mine, checks: "cut off" }, last: kept })[0], /lease release\. This machine has no record that the checks of the other members passed, so nobody knows whether they are well\. Before you take this one down, run that, and then: sudo upkeep-agent lease take Guide: /);
  assert.match(notes({ lease: mine, last: { ...kept, run: "patch-7", job: "patch" } })[0], /lease release Guide: /, "that was another job");
  assert.match(notes({ lease: mine, group: undefined })[0], / starts here until somebody runs on this machine: /);
  assert.match(notes({ lease: mine, outside: true, differs_in: "lb" }).at(-1), / starts here until somebody runs on this machine: /, "the group does not ask it");
  assert.match(notes({ lease: mine, status: "blocked", blocked: [{ run: "patch-7", why: "it failed" }] })[1], /\. No other job that needs the lease starts here, and none gets it on another member, until the block has ended and somebody runs on this machine: /);
  assert.deepEqual(notes({ lease: { ...mine, checks: "running" } }), [], "it still checks the other members");
  assert.deepEqual(notes({ lease: mine, status: "running", running: { ...now, run: "lease-1" } }), [], "an older agent does not say that it checks them");
  assert.deepEqual(notes({ lease: { ...mine, run: "patch-7" } }), []);
  assert.deepEqual(notes({ lease: { ...mine, run: "patch-7" }, status: "lost", connected: false, said_at: t }).filter((x) => /As it said/.test(x)), [], "nothing would come after it");
  const asks = { run: "lease-1", waits: "b.example.com did not answer" };
  assert.deepEqual(notes({ lease: asks, running: { ...now, run: "lease-1" }, status: "running" }), ["It asks for the group's lease for lease #1: b.example.com did not answer"]);
  assert.deepEqual(notes({ lease: asks }), ["It asks again for root's lease by hand, as the machine has booted, its group has changed or it has lost its files since: lease #1: b.example.com did not answer. Do not take the machine down before it has the lease. Or give it up on this machine: sudo upkeep-agent lease release Guide: Working on a machine by hand"]);
  assert.match(notes({ lease: asks, status: "blocked", blocked: [{ run: "patch-7", why: "it failed" }] })[1], / Or, once the block has ended, give it up on this machine: /);
  assert.deepEqual(notes({ lease: { ...asks, run: "patch-7" } }), ["It asks for the group's lease for patch #7: b.example.com did not answer"]);
  const keyed = (more) => { agent(more); return P.statusH(P.D().agents[0]).flat(Infinity).filter((x) => x?.attrs?.title).map((x) => x.attrs.title); };
  assert.deepEqual([keyed({ lease: mine }), keyed({ lease: mine, group: undefined }), keyed({ lease: asks }), keyed({ lease: { ...mine, run: "patch-7" } }), keyed({ lease: { ...mine, run: "patch-7" }, group: undefined }), keyed({ lease: mine, status: "lost", connected: false, said_at: t })],
    [["Root has the lease"], ["Root has the lease"], [], ["Holds the lease of group lb"], ["Holds the lease of its group"], ["Root has the lease, as it last said"]]);
  const tile = (lease, more) => { agent({ lease, ...more }); return has(P.nowCard({ name: "lb", members: [at] }, []), "tl")[0].text; };
  assert.match(tile(mine), /holds the lease by hand for /);
  assert.match(tile({ ...mine, run: "patch-7" }), /holds the lease for /);
  assert.match(tile(mine, { status: "running", running: { run: "patch-7", job: "patch", started: t } }), /Holds the lease by hand, /);
  assert.match(tile(mine, { status: "lost", connected: false, said_at: t }), /held the lease by hand when it last said/);
  // A lease that somebody asks for is not free: after a boot no other member gets it before that is settled.
  const group = (lease, more) => { agent({ lease, last_out: t, ...more }); return P.nowCard({ name: "lb", members: [at] }, []).text; };
  assert.match(group(undefined), /Lease is free.*last had the lease /);
  assert.match(group(asks), /a asks for the lease.*asks for the lease by handNo schedule/);
  assert.doesNotMatch(group(asks), /Lease is free|last had/);
  assert.match(group({ run: "patch-7" }, { status: "running", running: { run: "patch-7", job: "patch", started: t } }), /a asks for the lease.*Asks for the lease for patch #7No schedule/);
  assert.match(group(asks, { status: "running", running: { run: "logs-7", job: "logs", started: t } }), /Asks for the lease by handNo schedule/, "of another run than the one that runs");
  assert.match(group(asks, { status: "lost", connected: false, said_at: t }), /Whether a holds the lease is not known/);

  // The group's log has each of them, with who asked, and why one did not get the lease or give it back.
  agent();
  const patch = { ...taken, job: "patch", run: "patch-7", lease_taken: t + 9e6, lease_over: t + 9.5e6, by: "the Upkeep server, for bob" };
  const log = (runs) => { P.PAGES.group.draw({ group: "lb" }, { going: [], runs, sruns: [], configs: new Map([[at, { config }]]) }); return P.ids["x-kl"].kids.map((r) => r.kids.slice(2).map((c) => c.text)); };
  assert.deepEqual(log([patch, ...runs]), [["was done", "patch #7"], ["took", "patch #7"],
    ["failed, by handThe machine went down. To see whether the machine has the lease: sudo upkeep-agent lease", "lease #5, by ann as root"], ["took, by hand", "lease #5, by ann as root"],
    ["did not give it back, by handThe shared check did not pass. The machine keeps the lease", "lease #4, by ann as root"],
    ["did not get it, by handThe machine does not have the lease: " + why, "lease #3, by ann as root"],
    ["was done, by hand", "lease #2, by ann as root"], ["took, by hand", "lease #1, by ann as root"]]);
  assert.deepEqual(log([patch, { ...not, ended: t + 9.2e6 }]).map(([x]) => x.slice(0, 10)), ["was done", "did not ge", "took"], "at the time when it ended");
  assert.equal(log([{ ...given, by: undefined }])[0][1], "lease #2");
  assert.deepEqual(log([{ ...not, lease_taken: t + 1, lease_over: t + 2 }]).map(([x]) => x.slice(0, 10)), ["did not ge"], "it had the lease only while it checked the others");
  // Many attempts do not push out who had it.
  const many = Array.from({ length: 45 }, (_, i) => ({ ...not, run: "lease-" + (50 + i), ended: t + 5e6 + i }));
  assert.deepEqual([log([...many, given, taken]).length, log([...many, given, taken]).at(-1)[0]], [47, "took, by hand"]);

  // Activity says what a run came to, and none of these has facts.
  const says = (r) => P.entryH({ kind: "run", at: r.ended, ...r }, false).kids[1].text;
  assert.equal(says(taken), "Succeeded lease #1 on a.example.com by ann as root, who took the lease, to work on the machine by hand");
  assert.equal(says(given), "Succeeded lease #2 on a.example.com by ann as root, who gave the lease back");
  assert.match(says(kept), /^Failed lease #4 on a\.example\.com by ann as root, who did not give the lease backThe shared check did not pass\. The machine keeps the lease$/);
  assert.match(says({ ...cut, result: "deferred", text: "deferred: root had the lease before. To see" }), /by ann as rootRoot had the lease before/);
  assert.match(says(cut), /^Failed lease #5 on a\.example\.com by ann as rootThe machine went down\./);
  assert.match(says(not), /^Deferred lease #3 on a\.example\.com by ann as root, who did not get the leaseThe machine does not have the lease: b\.example\.com has it since/);
  assert.equal(says({ ...taken, run: "patch-1", job: "patch" }), "Succeeded patch #1 on a.example.com by ann as root");
  const view = (run, v) => P.PAGES.run.view({ run, q: new URLSearchParams("view=" + v) }), facts = (job) => P.PAGES.job.facts({ job, q: new URLSearchParams("view=facts") });
  assert.deepEqual([view("lease-1", "facts"), view("lease-1", "config"), view("patch-1", "facts"), facts("lease"), facts("patch")], ["", "config", "facts", false, true]);
  const tabs = (job) => P.PAGES.job.frame({ agent: at, job, q }).flat(9).filter((x) => x?.tag === "nav" && !/crumb/.test(x.className + x.attrs["aria-label"])).length;
  assert.deepEqual([tabs("lease"), tabs("patch")], [0, 1]);
  const next = (job) => { P.PAGES.job.draw({ agent: at, job, q }, { c: { config }, L: { all: [], shown: 9, left: [] } }); return /next/.test(P.ids["x-st"].text); };
  assert.deepEqual([next("lease"), next("patch")], [false, true]);
  const bars = (job) => { P.PAGES.job.draw({ agent: at, job, q }, { c: { config }, L: { path: `runs?job=${job}`, base: "runs", name: "runs", all: [{ ...taken, job }], shown: 9, left: [] } }); return !P.ids["x-how"].hidden; };
  assert.equal(P.barH(kept, config, { from: t, to: t + 1e6 }).text, "The shared check did not pass. The machine keeps the lease");
  assert.deepEqual([bars("lease"), bars("patch")], [false, true]);

  // Nor is it what one can look for.
  const can = (last) => { agent({ last }); return P.palTry()[0].map(([fill]) => fill); };
  assert.deepEqual([can(given), can({ ...given, job: "backup" })], [["a", "a patch"], ["a", "a backup"]]);
});
