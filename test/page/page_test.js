// What the page shows when it doesn't know something, with its own script and a stand-in for the browser: make page-test. It opens nothing.
"use strict";
const fs = require("fs"), vm = require("vm"), assert = require("assert"), { test } = require("node:test");

class Node_ {
  constructor(tag) { Object.assign(this, { tag, kids: [], attrs: {}, style: {}, dataset: {}, className: "", classList: { toggle() {}, add() {}, remove() {} } }); }
  append(...k) { for (const x of k) { if (x instanceof Node_) x.up = this; this.kids.push(x); } }
  setAttribute(k, v) { this.attrs[k] = v; }
  removeAttribute(k) { delete this.attrs[k]; }
  getAttribute(k) { return this.attrs[k]; }
  addEventListener() {}
  get lastChild() { return this.kids.at(-1); }
  get childNodes() { return this.kids; }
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
    AbortSignal: { timeout: (ms) => { limits.push(ms); const c = new AbortController(); setImmediate(() => c.abort(new DOMException("late", "TimeoutError"))); return c.signal; } } });
  const src = fs.readFileSync(__dirname + "/../../internal/server/page/page.js", "utf8").replace(/\nstart\(\);\s*$/, "\n");
  vm.runInContext(src + "\nglobalThis.P = { besides, some, matching, words, wholeHint, FACTS, nowCard, pastH, runDraw, look, status, notesOf, runWhy, PAGES, setD: (x) => { D = x; }, setRV: (x) => { RV = x; }, setCur: (x) => { cur = x; } };", ctx);
  return { ...ctx.P, ids, limits };
}
const a = { name: "a.example.com", status: "online", connected: true }, t = 1.7e12;
const known = { agents: [a], groups: [], doc: [], status: [], warnings: [] };

test("a member that the server doesn't know isn't in service", () => {
  const P = page();
  P.setD(known);
  const tiles = has(P.nowCard({ name: "lb", members: [a.name, "b.example.com"] }, []), "tl");
  assert.match(tiles[0].text, /In service/);
  assert.match(tiles[1].text, /Unknown.*not in the server's list/);
  assert.match(tiles[1].className, /warn/);
});

test("a group whose runs aren't known isn't quiet", () => {
  const P = page(), b = { name: "b.example.com", status: "online", connected: true };
  const says = (more, members) => { P.setD({ ...known, agents: [a, { ...b, ...more }] }); return P.nowCard({ name: "lb", members }, []).text; };
  assert.match(says({}, [a.name, b.name]), /Nothing is running/);
  for (const text of [says({ status: "runs unknown", runs_unknown: "its journal says why" }, [a.name, b.name]), says({}, [a.name, "c.example.com"])]) {
    assert.doesNotMatch(text, /Nothing is running/);
    assert.match(text, /Whether anything runs on [bc] isn't known/);
  }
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
  for (const s of ["runs unknown", "unlisted", "a word of a newer server"]) assert.notEqual(P.status({ status: s })[0], "on", s);
});

test("the step in which a run was lost isn't marked as passed", () => {
  const P = page();
  P.setD(known);
  P.setCur({ agent: a.name, run: "patch-1.1", job: "patch", stops: [] });
  const part = (name, more) => ({ name, kind: "step", from: t, to: t + 5, el: {}, ...more });
  const marks = (result, parts) => {
    P.setRV({ c: { config: null }, all: [], runs: [], parts, first: { at: t }, end: { at: t + 5, result, text: "" }, sel: "", was: "", hits: [], facts: [] });
    P.runDraw();
    return P.ids["x-steps"].kids.slice(1).map((s) => icons(s)[0]).join();
  };
  assert.equal(marks("lost", [part("check"), part("update")]), "ic ok,ic warn");
  assert.equal(marks("failed", [part("check"), part("update", { bad: true }), part("undo")]), "ic ok,ic bad,ic ok");
  assert.equal(marks("lost", [part("check"), part("update", { bad: true }), part("undo")]), "ic ok,ic bad,ic warn");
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
  assert.equal(P.status(out)[2], "its group doesn't name it");
  assert.equal(P.status(odd)[2], "from its group");
  P.PAGES.group.draw({ group: "lb" }, { going: [], runs: [], sruns: [], configs: new Map() });
  assert.match(P.ids["x-ban"].text, /^x\.example\.com says that it is in this group, and none of its members names it\..*It says: a\.example\.com, x\.example\.com$/);
  P.setD({ ...known, groups: [{ ...lb, outside: undefined }] });
  P.PAGES.group.draw({ group: "lb" }, { going: [], runs: [], sruns: [], configs: new Map() });
  assert.equal(P.ids["x-ban"].text, "");
});

test("a server that doesn't answer shows", async () => {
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
  const P = page(), L = Array.from({ length: 25 }, (_, i) => ({ name: `m${i}.example.com`, status: "online", connected: true }));
  P.setD({ ...known, agents: L });
  P.FACTS.at = Date.now();
  P.FACTS.of = Object.fromEntries(L.map((x, i) => [x.name, { "find-updates": { "updates.pending": `${i}`, os: i < 12 ? "AlmaLinux 9.5" : "AlmaLinux 10.1", ...(i < 3 ? { "kernel.args": "ro quiet crashkernel=1G" } : {}) } }]));
  for (const [typed, n] of [["updates.pending=1", 1], ["Updates.Pending=1", 1], ["updates.pending=25", 0], ["updates.pend", 25], ["updates.pending=", 25],
    ["os=AlmaLinux", 25], ["os=AlmaLinux 9.5", 12], ["os=Alma", 0], ["9.5", 12], ["updates.pending=1 os=AlmaLinux", 1], ["updates.pending=1 10.1", 0],
    ["pending=1", 0], ["kernel.args=ro quiet crashkernel=1G", 3], ["crashkernel=1G", 3], ["crashkernel=1", 0]])
    assert.equal(P.matching(P.words(typed), () => {}).length, n, typed);
  assert.deepEqual(P.matching(["updates.pending=1"], () => {}).map(([x, f]) => x.name + " " + f), ["m1.example.com updates.pending=1 (find-updates)"]);
  const hint = (typed) => (P.wholeHint(P.words(typed)) || []).map((x) => x.text ?? x).join("");
  assert.equal(hint("updates.pending=1 os=Alma"), " os=alma is looked for exactly. Without its key, alma is looked for anywhere.");
  for (const typed of ["updates.pending=1 nosuch", "os="]) assert.equal(hint(typed), "", typed);
});

test("what is beside a run, in a list as long as the server makes one", () => {
  const { besides } = page(), L = (n) => Array.from({ length: n }, (_, i) => ({ run: "patch-" + (500 - i) })), around = (n, run) => besides(L(n), run).map((r) => r?.run);
  assert.deepEqual(around(200, "patch-499"), ["patch-498", "patch-500"]);
  assert.deepEqual(around(3, "patch-501"), ["patch-500", undefined]); // it has begun since
  assert.deepEqual(around(200, "patch-7"), [undefined, undefined]); // older than all of them, and not newer
});

test("a long list of agents is cut short", () => {
  const { some } = page(), n = (k) => Array.from({ length: k }, (_, i) => "a" + (i + 1));
  assert.equal(some(n(5)), "a1, a2, a3, a4 and a5");
  assert.equal(some(n(100)), "a1, a2, a3, a4 and 96 more");
});
