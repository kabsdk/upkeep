// What a static site without a generator cannot do by itself. Without this file, every page and the contents can still be read.

// The guide was one page once, and an address such as /#recover is in bookmarks, in installed programs and in files that they wrote.
// So an address that this page does not have leads to the page that has it. A test compares this list with the pages.
const PLACES = {
  "index.html": "a-failure a-group a-job a-schedule begin concepts fit how introduction parts setup status what who why wont",
  "getting-started.html": "example example-check example-job example-patch example-plan example-run first-agent first-agent-config first-ca " +
    "first-group first-lease first-need first-next first-packages first-run first-schedule first-server first-server-config " +
    "from-here getting-started pair patching second-machine",
  "jobs.html": "abort abort-refused after-the-lease apply closing-check contract early exit-codes facts first-script jobs meanwhile more-jobs " +
    "other-system out-of-service reboots remote-limit retry stable step-keys steps three-windows units",
  "groups.html": "after-a-boot around by-hand group-changes group-config groups lease-rules normal-night one-at-a-time the-lease",
  "schedules.html": "bad-night coming-up freezes good-night less-often new-schedule pause-until schedule-file schedules server-zone " +
    "using-schedules",
  "using.html": "find-by-fact first-upkeepctl last-change page page-agents page-others page-runs root-on-the-server upkeepctl using " +
    "using-commands",
  "running.html": "agent apply-server by-program install move-server need older packages removing retire running server server-agent " +
    "three-steps upgrades versions",
  "access.html": "access audit-log browser-certificate first-token leaves port-443 roles safe second-factor security sign-in token waysin",
  "alerts.html": "backup history journal keep-journal kept metrics no-success watching",
  "keys.html": "certificates changing-keys copied keys machine-keys machines pem rename replace-ca revoke server-crl spare-key",
  "trouble.html": "agent-status agent-trouble alerts blocked-otherwise both-down by-alert deferred ends-a-block failed-night failed-unblocked " +
    "failures going-on gone-for-good hold-back lost metrics-missing no-lease not-connected not-started not-working reboot-trouble " +
    "rebuilt recover restore restored server-down stuck",
  "break-in.html": "after-a-quarantine break-in machine-broken-into one-key-twice server-broken-into",
  "reference.html": "api api-examples check-config commands config machine machine-exit-codes reference refused results schedule-commands " +
    "schedule-results server-commands server-config settings states the-api words",
  "from-0.1.0.html": "back-to-0-1-0 from-0-1-0 upgrade",
};

function goOn() {
  const id = location.hash.slice(1);
  if (!id || document.getElementById(id)) return;
  const page = Object.keys(PLACES).find((p) => PLACES[p].split(" ").includes(id));
  if (page) location.replace(page + "#" + id);
}

// make gives an element with these attributes and children.
function make(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) if (v !== false) e.setAttribute(k, v);
  e.append(...kids);
  return e;
}

// ---------- the contents ----------

// On a narrow screen the contents are a bar that unfolds, see guide.css. On a wide one they always stand beside the text.
const toc = document.querySelector(".toc"), contents = toc.querySelector("details"), links = [...toc.querySelectorAll("nav a:not([href^='#'])")];
const all = document.getElementById("all"), narrow = matchMedia("(max-width:959px)");
const fold = () => { contents.open = !narrow.matches; };
narrow.addEventListener("change", fold);
contents.addEventListener("click", (e) => { if (e.target.closest("a")) fold(); });
fold();
contents.querySelector("summary").append(make("span", {}, document.querySelector("h1").textContent));

// The text of every page, read once and when it is needed: for the contents, the search and all.html. So there is no copy of it.
let reading;
const guide = () => (reading ||= Promise.all(links.map(async (a) => {
  const file = a.getAttribute("href"), answer = await fetch(file);
  if (!answer.ok) throw new Error(file + ": " + answer.status);
  const page = new DOMParser().parseFromString(await answer.text(), "text/html");
  return { file, title: a.textContent, main: page.querySelector("main"), list: page.querySelector(".toc ol ol") };
})));

// Each other page in the contents gets its sections, to unfold.
async function unfoldable() {
  for (const [n, { file, title, list }] of (await guide()).entries()) {
    const li = links[n].parentElement;
    if (li.querySelector("ol")) continue;
    for (const a of list.querySelectorAll("a")) a.setAttribute("href", file + a.getAttribute("href"));
    const b = make("button", { type: "button", "aria-expanded": false, "aria-label": "Sections of " + title });
    list.hidden = true;
    b.addEventListener("click", () => {
      list.hidden = !list.hidden;
      b.setAttribute("aria-expanded", !list.hidden);
    });
    li.append(b, list);
  }
}

// The contents mark the section that one reads, and keep it in view.
let marked;
function mark() {
  const own = [...toc.querySelectorAll("a[href^='#']")], at = own.findLast((a) => document.getElementById(a.hash.slice(1))?.getBoundingClientRect().top < 120);
  if (at === marked) return;
  marked?.removeAttribute("aria-current");
  marked = at;
  if (!at) return;
  at.setAttribute("aria-current", "location");
  if (narrow.matches) return;
  const a = at.getBoundingClientRect(), frame = contents.getBoundingClientRect();
  if (a.top < frame.top + 40) contents.scrollTop -= frame.top + 40 - a.top;
  else if (a.bottom > frame.bottom - 40) contents.scrollTop += a.bottom - frame.bottom + 40;
}
addEventListener("scroll", () => requestAnimationFrame(mark), { passive: true });

// ---------- the search ----------

// parts are the sections of the guide, each with its text in pieces: a paragraph, a point, a row, a line of output. data-find has
// words that people look for and that the text does not use.
const PIECES = "p, li, tr, pre, h2, h3, text";
let parts;
async function sections() {
  return (parts ||= (await guide()).flatMap(({ file, title, main }) => [...main.querySelectorAll(".chapter, .sub")].map((e) => {
    const name = e.querySelector(":scope > h2, :scope > h3")?.textContent || title, pieces = [];
    for (const x of e.querySelectorAll(PIECES)) {
      if (x.parentElement.closest(".chapter, .sub") !== e || x.matches("h2, h3") || x.querySelector(PIECES)) continue;
      const cells = x.matches("tr") ? [...x.cells].map((c) => c.textContent) : x.textContent.split(x.matches("pre") ? "\n" : /$^/);
      pieces.push(...(x.matches("tr") ? [cells.join(" – ")] : cells).map((t) => t.replace(/\s+/g, " ").trim()).filter(Boolean));
    }
    return { to: (all ? "" : file) + "#" + e.id, title, name, also: e.dataset.find || "", pieces, term: e.id === "words" };
  })));
}
// find gives the sections that have every word, the best first. A word counts where it begins one, and in the middle of one only
// if nothing else has it.
function find(all, q) {
  const words = q.toLowerCase().split(/\s+/).filter(Boolean), safe = words.map((w) => w.replace(/[^\p{L}\p{N}]/gu, "\\$&"));
  for (const start of ["(?<![\\p{L}\\p{N}])", ""]) {
    const each = safe.map((w) => new RegExp(start + w, "giu")), any = new RegExp(start + "(?:" + safe.join("|") + ")", "giu"), whole = safe.join("\\s+");
    const phrase = new RegExp(start + whole, "iu"), term = new RegExp("^" + whole + "[^–]* – ", "iu");
    const found = all.flatMap((s) => {
      const text = s.pieces.join("\n"), named = each.filter((r) => s.name.search(r) >= 0).length, also = each.filter((r) => s.also.search(r) >= 0).length;
      if (!each.every((r) => [s.name, s.title, s.also, text].some((t) => t.search(r) >= 0))) return [];
      const many = each.reduce((n, r) => n + Math.min(5, (text.match(r) || []).length), 0) / each.length;
      const has = s.pieces.map((p) => [p, each.filter((r) => p.search(r) >= 0).length + (phrase.test(p) ? 1 : 0) + (p.length > 40 ? 0.5 : 0)]).sort((a, b) => b[1] - a[1])[0];
      const row = s.term && s.pieces.find((p) => term.test(p));
      return [{ ...s, any, line: row || (has?.[1] ? has[0] : s.pieces[0] || ""), score: 20 * (named / each.length) + (phrase.test(s.name) ? 10 : 0) + 12 * (also / each.length) + (phrase.test(text) ? 4 : 0) + many + (row ? 40 : 0) }];
    });
    if (found.length) return found.sort((a, b) => b.score - a.score);
  }
  return [];
}
// lit gives a text with what was looked for marked, and of a long one the part around it.
function lit(text, any) {
  const at = Math.max(0, text.search(any)), from = at > 70 ? text.lastIndexOf(" ", at - 40) + 1 : 0, out = [];
  let last = from;
  for (const m of text.matchAll(any)) if (m.index >= from && m[0]) { out.push(text.slice(last, m.index), make("mark", {}, m[0])); last = m.index + m[0].length; }
  return [from ? "… " : "", ...out, text.slice(last)];
}

const box = make("input", { type: "search", id: "find", placeholder: "Search the guide", "aria-label": "Search the guide", autocomplete: "off", spellcheck: "false", role: "combobox", "aria-expanded": "false", "aria-controls": "found" });
const found = make("div", { id: "found", role: "listbox", "aria-label": "Found" }), says = make("p", { role: "status" }), panel = make("div", { class: "found", hidden: "" }, says, found);
let chosen = -1;
function choose(n) {
  const L = [...found.children];
  chosen = L.length ? (n + L.length) % L.length : -1;
  L.forEach((a, i) => a.setAttribute("aria-selected", i === chosen));
  L[chosen]?.scrollIntoView({ block: "nearest" });
  box.setAttribute("aria-activedescendant", L[chosen]?.id || "");
}
function show(is) {
  panel.hidden = !is;
  box.setAttribute("aria-expanded", is);
}
async function look() {
  const q = box.value.trim();
  if (!q) return show(false);
  let L;
  try {
    L = find(await sections(), q);
  } catch (e) {
    reading = undefined; // the next try reads them again
    found.replaceChildren();
    says.textContent = "The pages could not be read: " + e.message + ".";
    return show(true);
  }
  if (q !== box.value.trim()) return; // somebody has gone on typing
  says.textContent = !L.length ? "Nothing in the guide has " + (/\s/.test(q) ? "all of these words." : "this word.") : L.length > 30 ? L.length + " sections, and these fit best:" : L.length === 1 ? "1 section" : L.length + " sections";
  found.replaceChildren(...L.slice(0, 30).map((s, i) => make("a", { href: s.to, role: "option", id: "found-" + i, tabindex: "-1" }, make("b", {}, ...lit(s.name, s.any)), make("small", {}, s.title), make("span", {}, ...lit(s.line, s.any)))));
  show(true);
  choose(0);
  found.scrollTop = 0;
}
box.addEventListener("input", look);
box.addEventListener("focus", look);
box.addEventListener("keydown", (e) => {
  if (e.key === "ArrowDown" || e.key === "ArrowUp") choose(chosen + (e.key === "ArrowDown" ? 1 : -1));
  else if (e.key === "Enter") found.children[chosen]?.click();
  else if (e.key === "Escape") { show(false); box.blur(); }
  else return;
  e.preventDefault();
});
found.addEventListener("click", (e) => { if (e.target.closest("a") && !e.ctrlKey && !e.metaKey && !e.shiftKey) { show(false); box.blur(); } });
document.addEventListener("pointerdown", (e) => { if (!search.contains(e.target)) show(false); });
document.addEventListener("keydown", (e) => {
  if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey || e.target.closest("input, textarea")) return;
  e.preventDefault();
  box.focus();
  box.select();
});
const search = make("div", { class: "search", role: "search" }, box, make("kbd", { "aria-hidden": "true" }, "/"), panel);
toc.prepend(search);

// ---------- the pages ----------

// all.html has every page in one, to print.
async function joinAll() {
  const status = all.querySelector("[role=status]");
  status.textContent = "Loading every page of the guide.";
  try {
    const pages = await guide(), files = pages.map((p) => p.file);
    await sections(); // before the text leaves the pages
    const text = pages.flatMap(({ file, main, list }, n) => {
      const title = main.querySelector("h1");
      title.id ||= file;
      links[n].setAttribute("href", "#" + title.id);
      links[n].after(list);
      main.querySelector("footer").remove();
      for (const a of main.querySelectorAll("a[href]")) {
        const [page, id] = a.getAttribute("href").split("#");
        if (id && (page === "" || files.includes(page))) a.setAttribute("href", "#" + id);
      }
      return [...main.childNodes];
    });
    all.replaceChildren(...text);
    await document.fonts.ready; // or the text moves after the scroll
    if (location.hash) document.getElementById(location.hash.slice(1))?.scrollIntoView({ behavior: "instant" });
  } catch (e) {
    status.textContent = "The pages could not be read: " + e.message + ". Each of them is in the list of contents.";
  }
}

if (all) joinAll();
else {
  addEventListener("hashchange", goOn);
  goOn();
  const next = links[links.findIndex((a) => a.hasAttribute("aria-current")) + 1];
  if (next) document.querySelector("main > footer").before(make("p", { class: "next" }, "Next: ", make("a", { href: next.getAttribute("href") }, next.textContent)));
  mark();
  addEventListener("load", () => setTimeout(() => unfoldable().catch(() => { reading = undefined; }), 200)); // without them the contents still have every page
}
