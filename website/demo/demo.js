"use strict";
// The made-up API of the UI demo (decision 64). The page beside this file is the Upkeep server's own, and everything it asks
// with fetch is answered here, by machines, runs and schedules that exist nowhere else. The answers have the fields, words
// and limits of internal/server, and a run says what an agent says (internal/jobs). What the page never asks, such as
// each=0, is not refused as the server refuses it, and neither is asking for more changes a minute than a person can. It draws
// only its own controls, which break the machines.

(() => {

// ---------- chance, and the demo's clock ----------

const MIN = 60_000, HOUR = 60 * MIN, DAY = 24 * HOUR;
const srunT = (s, n) => `schedule ${s} #${n}`;
const two = (n) => String(n).padStart(2, "0");

// A seeded generator, so that everybody sees the same history.
let seed = 1214;
function chance() {
  seed = (seed + 0x6d2b79f5) | 0;
  let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
  t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
  return ((t ^ (t >>> 14)) >>> 0) / 2 ** 32;
}
const between = (a, b) => a + chance() * (b - a);
const whole = (a, b) => Math.floor(between(a, b + 1));
const oneOf = (list) => list[whole(0, list.length - 1)];
const hex = (n) => Array.from({ length: n }, () => whole(0, 15).toString(16)).join("");

// The demo starts at 02:00 today, and runs in real time until the visitor chooses otherwise. It is in UTC, as its server is, so that a link into it
// shows the same run to everybody. So the browser's own Date is changed, for the page too. Its methods are changed in place:
// a test may have put a clock of its own in front of it, and its objects are still the browser's.
const Real = Date, today = Math.floor(Real.now() / DAY) * DAY, START = today + 2 * HOUR;
for (const [k, names] of [["get", ["Hours", "Minutes", "Seconds", "Day", "Date", "Month", "FullYear"]], ["set", ["Hours", "Minutes", "Date"]]]) {
  for (const n of names) Real.prototype[k + n] = Real.prototype[k + "UTC" + n];
}
const zoned = Intl.DateTimeFormat.prototype.resolvedOptions;
Intl.DateTimeFormat.prototype.resolvedOptions = function () { return { ...zoned.call(this), timeZone: "UTC" }; };

let rate = 1, since = START, opened = 0; // it has gone at this rate since then, which was so long after the page was opened
let clock = 0; // the time of what happens now, or null in between, when it goes by itself
const now = () => clock ?? Math.floor(since + (performance.now() - opened) * rate);
function pace(n) {
  [since, opened, rate] = [now(), performance.now(), n];
  live();
}
globalThis.Date = class extends Real {
  constructor(...a) { if (a.length) super(...a); else super(now()); }
  static now() { return now(); }
};

// What is still to happen, the soonest first: a heap of [time, order, function].
const ahead = [];
let order = 0, timer = 0;
const sooner = (i, j) => ahead[i][0] - ahead[j][0] || ahead[i][1] - ahead[j][1];
function swap(i, j) { [ahead[i], ahead[j]] = [ahead[j], ahead[i]]; }
function at(t, f) {
  let i = ahead.push([Math.round(t), order++, f]) - 1;
  for (let up; i > 0 && sooner(i, (up = (i - 1) >> 1)) < 0; i = up) swap(i, up);
}
function first() {
  swap(0, ahead.length - 1);
  const [t, , f] = ahead.pop();
  for (let i = 0; ; ) {
    let least = i;
    for (const j of [2 * i + 1, 2 * i + 2]) if (j < ahead.length && sooner(j, least) < 0) least = j;
    if (least === i) return [t, f];
    swap(i, least);
    i = least;
  }
}
function runTo(until) {
  while (ahead.length && ahead[0][0] <= until) {
    const [t, f] = first();
    clock = t;
    f();
  }
  clock = null;
}

// go carries out a process: a generator that yields for how many seconds it waits, or a function that is given what goes on with
// it. r.wake makes it go on at once.
function go(process, r) {
  let waits = 0;
  const on = () => {
    const mine = ++waits, { value, done } = process.next();
    if (done) return;
    r.wake = () => { if (mine === waits) on(); };
    if (typeof value === "number") at(now() + value * 1000, r.wake);
    else value(r.wake);
  };
  on();
}

// ---------- the machines ----------

const DOMAIN = ".infra.example.com", LIB = "/usr/libexec/upkeep/", VERSION = "0.1.0", BOOT_TIMEOUT = 15 * MIN;
const check = (name, ...args) => [LIB + "checks/" + name, ...args];
const own = (name, ...args) => ["/usr/local/libexec/" + name, ...args]; // scripts that the machine's owner wrote

// What each kind of machine checks, the services that a patch restarts, and the owner's steps around the patch.
const KINDS = {
  lb: { checks: [check("unit-active", "haproxy.service"), check("unit-active", "keepalived.service")], services: ["haproxy.service"] },
  ldap: { checks: [check("unit-active", "slapd.service"), check("tcp", "127.0.0.1:636"), check("ldap-search")], services: ["slapd.service"] },
  postgres: { checks: [check("unit-active", "postgresql-16.service"), own("pg-ready")], facts: [own("pg-facts")], services: ["postgresql-16.service"],
    before: [["failover", own("pg-failover")], ["post-failover-check", own("pg-cluster-ok")]], after: ["failback", own("pg-failback")], final: [own("pg-cluster-ok")] },
  k3s: { checks: [check("unit-active", "k3s.service"), check("k8s-node-ready")], services: ["k3s.service"],
    before: [["drain", [LIB + "jobs/k8s-drain", "--timeout=15m"]]], after: ["uncordon", [LIB + "jobs/k8s-uncordon"]] },
  ceph: { noReboot: true, checks: [check("unit-active", "ceph.target")], opening: [check("ceph-ok-to-stop")], final: [check("ceph-health-ok")], every: 60, tries: 12 * 3600,
    before: [["enter-maintenance", [LIB + "jobs/ceph-maintenance", "enter"]]], after: ["leave-maintenance", [LIB + "jobs/ceph-maintenance", "exit"]] },
  worker: { checks: [check("unit-active", "worker.service"), check("http", "http://127.0.0.1:9000/healthz")], services: ["worker.service"],
    before: [["pause-work", own("worker-pause")]], after: ["resume-work", own("worker-resume")] },
  upkeep: { checks: [check("unit-active", "upkeep-server.service"), check("tcp", "127.0.0.1:8443")], services: ["upkeep-server.service"] },
  ci: { checks: [check("unit-active", "jenkins.service"), check("http", "http://127.0.0.1:8080/login")], services: ["jenkins.service"] },
  home: { checks: [check("http", "http://127.0.0.1:8123/")], services: ["docker.service"] },
  app: { checks: [check("unit-active", "docker.service"), check("http", "http://127.0.0.1:8080/status")], services: ["docker.service"] },
  game: { checks: [check("unit-active", "gameserver.service")], services: ["gameserver.service"] },
  media: { checks: [check("unit-active", "plexmediaserver.service"), check("http", "http://127.0.0.1:32400/identity")], services: ["plexmediaserver.service"] },
  chat: { checks: [check("unit-active", "docker.service"), check("http", "http://127.0.0.1:8008/health")], services: ["docker.service"] },
  backup: { checks: [check("unit-active", "borgmatic.timer"), check("borg-repo-ok", "/srv/borg/main")] },
  storage: { checks: [check("zfs-pool-ok", "tank"), check("unit-active", "nfs-server.service")], services: ["nfs-server.service"] },
};

// The k3s nodes keep their disks in Ceph, so all six are one group: no two of them are ever down at once.
const GROUPS = {
  cluster: { peer: [check("node-ok", "{peer}")], shared: [check("tcp", `k3s${DOMAIN}:6443`)] },
  db: { peer: [check("tcp", "{peer}:5432"), own("pg-streaming", "{peer}")], shared: [check("tcp", `db${DOMAIN}:5432`)] },
  lb: { peer: [check("tcp", "{peer}:443"), check("haproxy-backends", "{peer}")], shared: [check("tcp", `lb${DOMAIN}:443`)] },
  ldap: { peer: [check("tcp", "{peer}:636"), check("ldap-replication", "{peer}")], shared: [check("tcp", `ldap${DOMAIN}:636`)] },
  worker: { peer: [check("tcp", "{peer}:9000")], shared: [check("tcp", `worker${DOMAIN}:9000`)] },
};

const AGENTS = new Map(); // by name
for (const [hosts, kind, group, more] of [
  ["lb01 lb02", "lb", "lb"], ["ldap01 ldap02", "ldap", "ldap"], ["db01 db02", "postgres", "db"], ["k3s01 k3s02 k3s03", "k3s", "cluster"],
  ["wrk01 wrk02 wrk03 wrk04 wrk05", "worker", "worker"], ["ceph01 ceph02 ceph03", "ceph", "cluster"], ["upkeep01", "upkeep"], ["ci01", "ci"],
  ["home01", "home"], ["app01", "app"], ["game01", "game"], ["media01", "media", undefined, { window: "02:00-05:00" }], ["chat01", "chat"],
  ["backup01", "backup"], ["storage01", "storage"],
]) {
  for (const host of hosts.split(" ")) {
    AGENTS.set(host + DOMAIN, {
      name: host + DOMAIN, host, kind, group, jobs: jobsOf(KINDS[kind], group), numbers: {}, blocked: [],
      connected: false, went: 0, outbox: [], runs: [], facts: {}, // for the server: since when it is away, what it still has to hand in, and what it has said, the latest run last
      kernel: 10, installed: 10, pending: [], looked: 0, booted: 0, // its packages
      trouble: {}, // what is wrong with it, for its scripts to find
      noted: {}, // the leases of the other members that it has said yes to and has not heard are over, by member
      ...more,
    });
  }
}
const agent = (host) => AGENTS.get(host + DOMAIN);
// The key that the list of machines has for an agent, and those that it had: hash, since when, and when a quarantine put it out.
const B64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
let made = 0; // not by chance(), which decides what happens in the demo
const newKey = (since) => { let x = ++made * 7919; return { hash: "sha256//" + Array.from({ length: 42 }, () => B64[(x = (x * 1664525 + 1013904223) % 2 ** 32) >>> 26]).join("") + "A=", since }; };
// newerOf is the key that the list had for an agent until the one that it has now came back, which a quarantine had put out.
const newerOf = (a) => { const n = a.key?.out && a.keys.find((k) => !k.out && k.gone === a.key.since); return n ? { key: n.hash, until: n.gone } : undefined; };
const brief = (k) => k.hash.slice(0, 16) + "…";
for (const a of AGENTS.values()) a.keys = [(a.key = newKey(START - 104 * DAY + 9 * HOUR))];
for (const [name, g] of Object.entries(GROUPS)) Object.assign(g, { name, members: [...AGENTS.values()].filter((a) => a.group === name).map((a) => a.name) });
const groupOf = (a) => (a.edited ? { ...GROUPS[a.group], ...a.edited } : GROUPS[a.group]); // as its own config has it
let primary = agent("db01"); // of the databases

// The jobs of a kind, as its agent.yaml has them. Times are in seconds.
function jobsOf(k, group) {
  const checks = [...k.checks, [LIB + "jobs/dnf-facts"], ...(k.facts || [])];
  const pre = { name: "pre-check", run: [...(k.opening || []), ...checks], timeout: 120 };
  const before = (k.before || []).map(([name, argv]) => ({ name, lease: true, run: [argv] }));
  const after = k.after ? [{ name: k.after[0], lease: true, run: [k.after[1]], timeout: 120, every: 30, tries: 900 }] : [];
  const post = { name: "post-check", lease: true, run: [...(k.final || []), ...checks], timeout: 120, every: k.every || 30, tries: k.tries || 3600 };
  const reboot = (when) => ({ name: "reboot", lease: true, reboot: when });
  return {
    __proto__: null, // so that it has no job "constructor"
    "find-updates": [{ name: "list-updates", run: [[LIB + "jobs/dnf-check"]], timeout: 300 }],
    patch: [pre, { name: "download", run: [[LIB + "jobs/dnf-download"]], timeout: 1800 }, ...before, { name: "patch", lease: true, run: [[LIB + "jobs/dnf-patch"]] }, reboot("if_requested"), ...after, post],
    ...(k.noReboot ? {} : { reboot: [pre, ...before, reboot("always"), ...after, post] }), // its patch does what is needed
  };
}

const lasts = (s) => (s % 3600 ? s / 60 + "m" : s / 3600 + "h");
function yaml(a) {
  const argv = (c) => `[${c.map((v) => (/[{}:#]/.test(v) ? `"${v}"` : v)).join(", ")}]`, g = groupOf(a);
  const lines = ["version: 1", `agent_name: ${a.name}`, "", "upkeep_server:", `  name: upkeep01${DOMAIN}`, "", "jobs:"];
  for (const [job, steps] of Object.entries(a.jobs)) {
    lines.push(`  ${job}:`, "    steps:");
    for (const s of steps) {
      lines.push(`      - name: ${s.name}`);
      lines.push(`        lease: ${!!s.lease}`);
      if (s.reboot) lines.push(`        reboot: ${s.reboot}`);
      else if (s.run.length === 1) lines.push(`        run: ${argv(s.run[0])}`);
      else lines.push("        run:", ...s.run.map((c) => `          - ${argv(c)}`));
      if (s.timeout) lines.push(`        timeout: ${lasts(s.timeout)}`);
      if (s.every) lines.push(`        retry: {every: ${s.every === 60 ? "1m" : s.every + "s"}, for: ${lasts(s.tries)}}`);
    }
  }
  if (a.window) lines.push("", "reboot_limit:", `  window: "${a.window}"`);
  if (g) lines.push("", "group:", `  name: ${g.name}`, "  members:", ...g.members.map((m) => `    - ${m}`), "  peer_check:", ...g.peer.map((c) => `    - ${argv(c)}`), "  shared_check:", ...g.shared.map((c) => `    - ${argv(c)}`));
  return lines.join("\n") + "\n";
}

// The versions that a config had before: until how many days ago, and what each had otherwise. Before SAYS days ago the agents were of a version that does not say with which one
// a run begins.
const SAYS = 50, WERE = { backup01: [[4, "timeout: 2m\n        retry: {every: 30s, for: 1h}", "timeout: 1m\n        retry: {every: 30s, for: 1h}"], [10, "for: 1h", "for: 2h"]] };
const configAt = (a, t) => (t < START - SAYS * DAY ? undefined : (WERE[a.name.split(".")[0]] || []).reduce((f, [days, is, was]) => (t < START - days * DAY ? f.replace(is, was) : f), yaml(a)));
// A hash in name only, as the page just compares them.
const hashed = (text) => Array.from({ length: 8 }, (_, n) => [...text].reduce((x, c) => Math.imul(x ^ c.charCodeAt(0), 16777619) >>> 0, 2166136261 + n).toString(16).padStart(8, "0")).join("");
const versionAt = (a, t) => { const file = configAt(a, t); return file ? { sha256: hashed(file), file } : { why: "nobody noted which config it was, as when the agent or the Upkeep server is of an older version: update both, and the runs that begin after that have it" }; };

// ---------- packages: what dnf finds and does ----------

// Name, version, size in MB, and whether it is a security update.
const PACKAGES = [
  ["openssl-libs", "1:3.2.2-6.el9_5.1", 2.3, 1], ["openssl", "1:3.2.2-6.el9_5.1", 1.4, 1], ["glibc", "2.34-125.el9_5.3", 2.0, 1], ["glibc-common", "2.34-125.el9_5.3", 0.3, 1],
  ["systemd", "252-46.el9_5.3", 4.2, 0], ["systemd-libs", "252-46.el9_5.3", 0.7, 0], ["curl", "7.76.1-31.el9_5.1", 0.3, 1], ["libcurl", "7.76.1-31.el9_5.1", 0.3, 1],
  ["sudo", "1.9.5p2-10.el9_5.1", 1.0, 1], ["python3-libs", "3.9.21-1.el9_5", 7.8, 0], ["tzdata", "2024b-2.el9", 0.8, 0], ["libxml2", "2.9.13-6.el9_5.2", 0.7, 1],
  ["NetworkManager", "1:1.48.10-5.el9_5", 2.3, 0], ["openssh-server", "8.7p1-43.el9_5", 0.5, 1], ["openssh-clients", "8.7p1-43.el9_5", 0.7, 1], ["krb5-libs", "1.21.1-4.el9_5", 0.8, 1],
  ["vim-minimal", "2:8.2.2637-21.el9_5", 0.7, 0], ["rsync", "3.2.3-20.el9_5.1", 0.4, 0], ["expat", "2.5.0-3.el9_5.1", 0.1, 1], ["iptables-libs", "1.8.10-5.el9_5", 0.4, 0],
  ["microcode_ctl", "4:20240910-1.el9_5", 8.0, 0], ["bind-libs", "32:9.16.23-24.el9_5", 1.3, 1], ["libssh", "0.10.4-13.el9_5", 0.2, 1], ["pam", "1.5.1-22.el9_5", 0.6, 0],
].map(([name, version, size, security]) => ({ name, version, size, security: !!security }));
const kernelVersion = (n) => `5.14.0-503.${n}.1.el9_5`;
const kernelPackages = (n) => [["kernel", 0.2, 1], ["kernel-core", 17.8, 1], ["kernel-modules", 36.1, 1], ["kernel-modules-core", 31.2, 1], ["kernel-tools", 1.1], ["kernel-tools-libs", 0.3]]
  .map(([name, size, beside]) => ({ name, version: kernelVersion(n), size, security: true, beside: !!beside, kernel: n })); // beside: installed beside the old one
const KERNELS = [[11, 87], [12, 66], [13, 45], [14, 24], [15, 3]].map(([n, days]) => [n, START - days * DAY]);

// The updates that have come out for a machine since it looked last.
function refresh(a) {
  const days = (now() - a.looked) / DAY;
  a.looked = now();
  for (let i = Math.round(days * 0.8 + (days > 0.5 ? between(-1, 2) : 0)); i > 0 && a.pending.length < PACKAGES.length + 6; i--) {
    const p = oneOf(PACKAGES);
    if (!a.pending.includes(p)) a.pending.push(p);
  }
  const newest = Math.max(10, ...KERNELS.filter(([, t]) => t <= now()).map(([n]) => n));
  if (newest > a.installed) a.pending = [...kernelPackages(newest), ...a.pending.filter((p) => !p.kernel)];
}
// outOfDate sees to it that there is something to install on these machines: a run of patch without anything ends before it needs the lease.
const outOfDate = (...hosts) => { for (const a of hosts.map(agent)) if (!a.pending.length) a.pending.push(PACKAGES[0]); };
const some = (n, what) => `${n} ${what}${n === 1 ? "" : "s"}`;
const secure = (a) => a.pending.filter((p) => p.security).length;
const outdated = (a) => a.installed > a.kernel; // it runs an older kernel than it has
function updateFacts(m) {
  m.fact("updates.pending", m.a.pending.length);
  m.fact("updates.security", secure(m.a));
  if (secure(m.a)) m.fact("updates.security_for", m.a.pending.filter((p) => p.security).map((p) => p.name).join(" ")); // without any, a run says nothing of them
  m.fact("reboot.required", outdated(m.a) ? 1 : 0);
  m.fact("kernel.running", kernelVersion(m.a.kernel));
}
function* needsRestarting(m) {
  m.out("+ needs-restarting -r");
  yield 0.6;
  for (const line of outdated(m.a) ? ["Core libraries or services have been updated since boot-up:", "  * kernel", "", "Reboot is required to fully utilize these updates."]
    : ["No core libraries or services have been updated since boot-up.", "Reboot should not be necessary."]) m.out(line);
}
// upgrade is dnf upgrade: only says that it stops after the download.
function* upgrade(m, only) {
  const list = m.a.pending, fresh = list.filter((p) => p.beside), newer = list.filter((p) => !p.beside), wide = "=".repeat(86);
  const size = (mb) => (mb >= 1 ? mb.toFixed(1) + " M" : Math.max(1, Math.round(mb * 1024)) + " k"), full = (p) => `${p.name}-${p.version}.x86_64`, file = (p) => full(p).replace(/-\d+:/, "-") + ".rpm";
  const row = (p) => " " + p.name.padEnd(27) + "x86_64".padEnd(9) + p.version.padEnd(29) + "baseos".padEnd(12) + size(p.size).padStart(7);
  m.out(only ? "+ dnf -y upgrade --refresh --downloadonly" : "+ dnf -y upgrade --cacheonly");
  if (only) {
    for (const [repo, speed, kb, s] of [["BaseOS", "7.9", "4.1", 1.1], ["AppStream", " 12", "4.5", 0.5], ["Extras", "5.6", "2.9", 0.4]]) {
      yield s;
      m.out(`${("Rocky Linux 9 - " + repo).padEnd(46)}${speed} kB/s | ${kb} kB     00:00`);
    }
  }
  yield 1.5;
  m.out("Dependencies resolved.");
  if (!list.length) {
    m.out("Nothing to do.", "Complete!");
    return;
  }
  m.out(wide, " Package".padEnd(28) + "Arch".padEnd(9) + "Version".padEnd(29) + "Repository".padEnd(12) + "Size".padStart(7), wide);
  if (fresh.length) m.out("Installing:", ...fresh.map(row));
  if (newer.length) m.out("Upgrading:", ...newer.map(row));
  m.out("", "Transaction Summary", wide);
  if (fresh.length) m.out(`Install  ${String(fresh.length).padStart(2)} Packages`);
  if (newer.length) m.out(`Upgrade  ${String(newer.length).padStart(2)} Packages`);
  const total = Math.max(1, Math.round(list.reduce((n, p) => n + p.size, 0)));
  if (only) {
    m.out("", `Total download size: ${total} M`, "DNF will only download packages for the transaction.", "Downloading Packages:");
    for (const [i, p] of list.entries()) {
      yield 0.2 + p.size / 30;
      m.out(`(${i + 1}/${list.length}): ${file(p)}`.padEnd(56) + `${between(4, 34).toFixed(1).padStart(5)} MB/s | ${size(p.size).padStart(6)}     00:0${Math.min(9, Math.round(p.size / 20))}`);
    }
    return void m.out("-".repeat(86), "Total".padEnd(56) + `${between(18, 30).toFixed(1).padStart(5)} MB/s | ${(total + " M").padStart(6)}     00:0${Math.min(9, Math.round(total / 25))}`, "Complete!", "The downloaded packages were saved in cache until the next successful transaction.");
  }
  m.out("", `Total size: ${total} M`, "Downloading Packages:", ...list.map((p) => `[SKIPPED] ${file(p)}: Already downloaded`));
  for (const [s, line] of [[0.6, "Running transaction check"], [0.4, "Transaction check succeeded."], [0.3, "Running transaction test"], [1.2, "Transaction test succeeded."], [0.1, "Running transaction"]]) {
    yield s;
    if (m.a.trouble.packages && s === 1.2) {
      return m.no(1, "The downloaded packages were saved in cache until the next successful transaction.", "You can remove cached packages by executing 'dnf clean packages'.", "Error: Transaction test error:",
        `  file /usr/lib64/libssl.so.3 from install of ${full(PACKAGES[0])} conflicts with file from package openssl-libs-1:3.0.7-27.el9.x86_64`);
    }
    m.out(line);
  }
  let i = 0;
  const steps = fresh.length + 2 * newer.length, did = (what, p, n) => m.out(`  ${what.padEnd(17)}: ${full(p).padEnd(52)}${`${n}/${steps}`.padStart(7)}`);
  m.out("  Preparing        :".padEnd(72) + "1/1".padStart(7));
  for (const p of list) {
    yield 1.2 + p.size / 6;
    did(p.beside ? "Installing" : "Upgrading", p, ++i);
    if (p.name === "kernel-core") {
      yield 22;
      did("Running scriptlet", p, i);
    }
  }
  for (const p of newer) {
    yield 0.15;
    did("Cleanup", p, ++i);
  }
  yield 0.5;
  m.out("", "Complete!");
  m.a.installed = Math.max(m.a.installed, ...fresh.map((p) => p.kernel));
}

// ---------- the scripts ----------

const PODS = {
  k3s01: ["media/jellyfin-7c9d8f6b5-x2lpk", "monitoring/grafana-6f8b9c7d4-7qzrt", "default/whoami-5d8f7c9b6-k2mfn"],
  k3s02: ["media/postgres-0", "monitoring/prometheus-0", "web/blog-84c7d9f5b-9mtzq"],
  k3s03: ["web/wiki-6c9f8d7b5-p4kxw", "media/sonarr-5b8c7d6f9-h2rnv", "monitoring/alertmanager-0"],
};
const CEPH = "Ceph cluster 5d3c0e8a-41c7-11ef-9b6e-525400c3a1f2";
const others = (a) => [...AGENTS.values()].filter((o) => o.group === a.group && o !== a);
const well = (a) => !a.down && !a.cut && !a.away && !a.blocked.length; // away: its owner's steps took it out of service
const reach = (m, there) => (m.a.cut || there?.cut ? "No route to host" : there && !well(there) ? "Connection refused" : ""); // why one machine cannot connect to another

// A script gets its machine as m, with m.out to print lines, m.fact to report a fact and m.no to print why it does not pass, and
// then its arguments. It gives its exit code, or nothing for 0.
const SCRIPTS = {
  *"unit-active"(m, unit) {
    if (m.a.trouble.unit === unit) return m.no(3, `${unit} is inactive`);
    m.out(`${unit} is active`);
  },
  *tcp(m, to) {
    const why = !to.startsWith("127.") && reach(m, AGENTS.get(to.split(":")[0]));
    if (why) return m.no(1, `connect to ${to}: ${why}`);
    m.out(`connected to ${to} in ${whole(1, 6)} ms`);
  },
  *http(m) { m.out("HTTP/1.1 200 OK"); },
  *"ldap-search"(m) { m.out("dn: dc=example,dc=com", "# numEntries: 1"); },
  *"ldap-replication"(m, peer) {
    const csn = new Date(now() - 40 * MIN).toISOString().replace(/[-:T]|\.\d+Z/g, "") + ".418812Z#000000#001#000000", late = AGENTS.get(peer).trouble.replication;
    m.out(`${m.a.name}: contextCSN ${csn}`);
    if (late) return m.no(1, `${peer}: contextCSN is 3h12m behind`);
    m.out(`${peer}: contextCSN ${csn}`, "in sync");
  },
  *"haproxy-backends"(m, peer) { m.out(`${peer}: 6 of 6 backends UP`); },
  *"node-ok"(m, peer) {
    const there = AGENTS.get(peer), ports = there.kind === "ceph" ? [3300, 6800] : [6443, 10250];
    if (reach(m, there)) return m.no(1, `connect to ${peer}:${ports[0]}: ${reach(m, there)}`);
    m.out(`${peer}: ${ports.join(" and ")} answer`);
  },
  *"k8s-node-ready"(m) { m.out(`${m.a.host}   Ready    <none>   141d   v1.31.4+k3s1`); },
  *"zfs-pool-ok"(m, pool) {
    if (m.a.trouble.resilver) return m.no(12, `pool '${pool}' is resilvering (41% done)`);
    m.out(`pool '${pool}' is healthy`, `zfs module built for ${kernelVersion(m.a.installed)}`);
  },
  *"borg-repo-ok"(m, repo) {
    if (m.a.trouble.lock) {
      m.a.trouble.lock--;
      return m.no(2, `Failed to create/acquire the lock ${repo}/lock.exclusive (timeout).`);
    }
    m.out(`${repo}: 214 archives, newest 01:12, consistent`);
  },
  *"ceph-ok-to-stop"(m) {
    const n = Number(m.a.host.slice(-1)), down = others(m.a).find((o) => o.kind === "ceph" && !well(o));
    if (down) return m.no(12, `HEALTH_WARN 1 host (2 osds) down: ${down.host}`, "not ok to stop");
    m.out("HEALTH_OK", `OSD(s) ${n * 2 - 2},${n * 2 - 1} are ok to stop without reducing availability or risking data, provided there are no other concurrent failures or interventions.`,
      `quorum should be preserved (${others(m.a).filter((o) => o.kind === "ceph").map((o) => o.host).join(",")}) after stopping [${m.a.host}]`);
  },
  *"ceph-health-ok"(m) {
    if (now() < (m.a.heals || 0)) return m.no(1, `HEALTH_WARN Degraded data redundancy: ${whole(900, 4000)}/1236120 objects degraded, ${whole(4, 30)} pgs degraded`);
    m.out("HEALTH_OK");
  },

  *"dnf-facts"(m) {
    yield between(0.8, 2);
    refresh(m.a);
    updateFacts(m);
  },
  *"dnf-check"(m) {
    refresh(m.a);
    m.out("+ dnf -q check-update --refresh");
    yield between(2, 6);
    if (m.a.pending.length) m.out("", ...m.a.pending.map((p) => `${(p.name + ".x86_64").padEnd(34)}${p.version.padEnd(30)}baseos`));
    yield* needsRestarting(m);
    updateFacts(m);
    m.fact("summary", m.a.pending.length ? `${some(m.a.pending.length, "update")} pending, ${secure(m.a)} security` : "up to date");
  },
  // Before the lease: with nothing to install and no reboot to do, the run ends here.
  *"dnf-download"(m) {
    refresh(m.a);
    if (m.a.trouble.packages) outOfDate(m.a.host);
    yield* upgrade(m, true);
    if (m.a.pending.length || outdated(m.a)) return;
    m.fact("summary", "nothing to install");
    return 11;
  },
  *"dnf-patch"(m) {
    const n = m.a.pending.length, failed = yield* upgrade(m);
    if (failed) return failed;
    m.a.pending = [];
    m.a.trouble.afterPatch?.();
    yield 0.5;
    yield* needsRestarting(m);
    m.fact("updates.pending", 0);
    if (!outdated(m.a)) {
      const services = KINDS[m.a.kind].services || [];
      m.out("+ needs-restarting -s", ...services);
      for (const s of services) {
        yield 0.8;
        m.out(`+ systemctl restart ${s}`);
        if (s === "upkeep-server.service") starts();
      }
    }
    m.fact("updates.installed", n);
    m.fact("summary", n ? some(n, "package") + " installed" : "no new packages; a reboot is needed");
    return outdated(m.a) ? 10 : 0;
  },

  *"k8s-drain"(m) {
    const pods = PODS[m.a.host];
    m.out(`+ kubectl cordon ${m.a.host}`);
    yield 0.6;
    m.out(`node/${m.a.host} cordoned`, `+ kubectl drain ${m.a.host} --ignore-daemonsets --delete-emptydir-data --timeout=15m`);
    m.a.away = true;
    yield 1;
    m.out(`Warning: ignoring DaemonSet-managed Pods: kube-system/svclb-traefik-${hex(5)}`, ...pods.map((p) => `evicting pod ${p}`));
    if (m.a.trouble.budget) {
      for (const s of [5, 200, 200, 200]) {
        yield s;
        m.out(`error when evicting pods/"postgres-0" -n "media" (will retry after 5s): Cannot evict pod as it would violate the pod's disruption budget.`);
      }
      yield 295;
      return m.no(1, "error: timed out waiting for the condition after 15m0s", "still on the node: media/postgres-0 (PodDisruptionBudget media/postgres)");
    }
    for (const p of pods) {
      yield between(3, 12);
      m.out(`pod/${p.split("/")[1]} evicted`);
    }
    m.out(`node/${m.a.host} drained`);
  },
  *"k8s-uncordon"(m) {
    m.out(`+ kubectl uncordon ${m.a.host}`);
    yield 0.6;
    m.out(`node/${m.a.host} uncordoned`);
    m.a.away = false;
  },
  *"ceph-maintenance"(m, way) {
    if (way === "enter") {
      m.out(`+ ceph mgr fail ${m.a.host}`);
      yield 2;
      m.out(`+ ceph orch host maintenance enter ${m.a.host}`);
      yield 8;
      m.out(`Daemons for ${CEPH} stopped on host ${m.a.host}. Host ${m.a.host} moved to maintenance mode`);
      m.a.away = true;
      return;
    }
    m.out(`+ ceph orch host maintenance exit ${m.a.host}`);
    yield 6;
    m.out(`${CEPH} on ${m.a.host} has exited maintenance mode`);
    m.a.away = false;
    m.a.heals = now() + (m.a.trouble.heals || between(40, 110)) * 1000;
  },

  *"pg-ready"(m) { m.out("127.0.0.1:5432 - accepting connections"); },
  *"pg-facts"(m) {
    m.fact("postgres.primary", primary.host);
    m.fact("postgres.role", primary === m.a ? "primary" : "standby");
  },
  *"pg-streaming"(m, peer) {
    const there = AGENTS.get(peer);
    m.out(`${primary === there ? `${m.a.host} streams from ${there.host}` : `${there.host} streams from ${m.a.host}`}, 0 bytes behind`);
  },
  *"pg-cluster-ok"(m) {
    m.out("+ repmgr cluster show", " ID | Name | Role    | Status    | Upstream", "----+------+---------+-----------+----------",
      ...GROUPS.db.members.map((n, i) => { const a = AGENTS.get(n), p = a === primary; return ` ${i + 1}  | ${a.host} | ${p ? "primary" : "standby"} | ${p ? "* running" : "  running"} | ${p ? "" : primary.host}`; }));
    if (m.a.trouble.behind && m.a.moved) return m.no(1, `${m.a.host} is 412 MB behind; the limit is 16 MB`);
  },
  *"pg-failover"(m) {
    if (primary !== m.a) return m.no(0, `${m.a.host} is a standby: nothing to move`);
    m.a.moved = true;
    yield* switchover(m, m.a, others(m.a)[0]);
  },
  *"pg-failback"(m) {
    if (!m.a.moved) return m.no(0, `${m.a.host} was a standby: nothing to move back`);
    m.a.moved = false;
    yield* switchover(m, primary, m.a);
  },

  *"worker-pause"(m) {
    m.out(`${m.a.host} takes no new work; ${some(whole(1, 4), "task")} still running`);
    yield between(4, 11);
    m.out("no task left");
    m.a.away = true;
  },
  *"worker-resume"(m) {
    m.out(`${m.a.host} takes work again`);
    m.a.away = false;
  },
};
function* switchover(m, from, to) {
  m.out(`+ ssh ${to.host} repmgr standby switchover`);
  for (const [s, line] of [[0.9, `executing switchover on node "${to.host}"`],
    [0.8, `local node "${to.host}" will be promoted to primary; current primary "${from.host}" will be demoted to standby`], [1.4, `stopping current primary node "${from.host}"`],
    [4.5, "current primary has been cleanly shut down"], [1.2, "promoting standby to primary"], [1.6, "STANDBY PROMOTE successful"],
    [3, `node "${from.host}" is now a standby of "${to.host}"`], [0.4, "STANDBY SWITCHOVER has completed successfully"]]) {
    yield s;
    m.out("NOTICE: " + line);
  }
  primary = to;
}

// ---------- the agent: it carries out a job's steps, and says what it does as internal/jobs does ----------

const stamp = (t) => new Date(t).toISOString().slice(0, 19).replace("T", " ") + " UTC";
const took = (ms) => goes(ms).replace("m0s", "m").replace("h0m", "h"); // an agent's 1m10s, 17m and 2h
function goes(ms) { // Go's 1m10s, 17m0s and 2h0m0s
  const s = Math.round(ms / 1000), h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60;
  return (h ? h + "h" : "") + (h || m ? m + "m" : "") + (s % 60) + "s";
}
const title = (run) => run.replace(/-(\d+)$/, " #$1"), jobOf = (run) => run.replace(/-\d+$/, "");
const thenResume = (step) => (step ? `. Look at the machine, repair what is wrong, and then: sudo upkeep-agent resume, which runs step ${step} again and every step after it`
  : ". Look at the machine, repair what is wrong, and name the step to go on from: sudo upkeep-agent resume --from-step STEP");

const RUNS = []; // of every agent, the latest last

// hands gives the server what an agent has for it: at once, or when it is connected again.
function hands(a, f) {
  if (a.connected) f();
  else a.outbox.push(f);
}
function tell(r, m) {
  m = { n: ++r.told, at: now(), ...m };
  hands(AGENTS.get(r.agent), () => {
    r.messages.push(m);
    for (const f of r.readers) f(m);
    happened();
  });
}

const needs = (a, job) => a.jobs[job]?.some((s) => s.lease); // the lease
// The server's starts on it within the last hour that count for a job, and from when on it takes the job again, if that is too many.
const MOST = 10, startedOn = (a, job) => a.runs.filter((r) => now() - r.started < HOUR && r.by.startsWith("the Upkeep server") && (r.job === job || (needs(a, job) && needs(a, r.job)))).map((r) => r.started);
const tooMany = (a, job) => { const began = startedOn(a, job); return began.length >= MOST ? began.at(-MOST) + HOUR : 0; };
// ask asks an agent for a job, for whoever by names, as the Upkeep server does. It gives the run, or why the agent refuses.
function ask(a, job, by) {
  const b = a.blocked[0];
  if (a.running) return { refused: `it is running ${title(a.running.run)}, and runs one job at a time` };
  if (!Object.hasOwn(a.jobs, job)) return { refused: `the config has no job "${job}"; its jobs are ${Object.keys(a.jobs).sort().join(", ")}` };
  if (b && needs(a, job)) {
    return { refused: `it is blocked since ${stamp(b.since)}, and ${job} needs the lease. The reason is ${title(b.run)}, ${b.why}. Look at the machine, then run upkeep-agent resume on it, as root` };
  }
  if (byHand(a.lease) && needs(a, job)) return { refused: `${job} needs the lease, and root has it since ${stamp(a.lease.since)}, ${purpose(a.lease)}, asked for by ${a.lease.by}. When the machine is well again: sudo upkeep-agent lease release` };
  const leased = needs(a, job), began = startedOn(a, job), again = tooMany(a, job);
  if (again) {
    return { refused: `${job} is not started: the Upkeep server started ${leased ? `${began.length} runs of the jobs that need the lease` : `it ${began.length} times`} in the last hour, and the agent takes no more than ${MOST} an hour from it, `
      + `so not before ${stamp(again)} by this machine's clock. No setting changes that. If nobody meant to start that many, the server's journal says who asked. Root on this machine can: sudo upkeep-agent run ${job}` };
  }
  return { run: starting(a, job, "the Upkeep server, for " + by) };
}

// Root takes the lease to work on a machine, and gives it back (internal/jobs/hand.go). Such a run is no job's: what is "take" or "release".
const byHand = (lease) => !!lease && jobOf(lease.run) === "lease", purpose = (lease) => (byHand(lease) ? "to work on it by hand" : "for " + title(lease.run));
const hand = (a, what, by) => starting(a, "lease", by, null, what);
const handEnds = (what, as, why) => (what === "take" ? (why ? "the machine does not have the lease: " + why : "the machine has the lease, and no other member goes down for a job until it is over. When the machine is well again: sudo upkeep-agent lease release")
  : why ? `${as === "aborted" ? "" : as + ": "}${why}. The machine keeps the lease` : "the lease is over, and another member can have it");

// starting starts a run. resumes is what blocked the agent, for root's upkeep-agent resume, and from the step that it begins at.
function starting(a, job, by, resumes, from) {
  a.numbers[job] = (a.numbers[job] || 0) + 1;
  const r = { agent: a.name, run: `${job}-${a.numbers[job]}`, job, by, started: now(), told: 0, messages: [], facts: [],
    readers: new Set(), ends: [] }; // who is told of each message, and of its end
  hands(a, () => {
    a.runs.push(r);
    RUNS.push(r);
  });
  a.running = r;
  tell(r, { text: `started${job === "lease" ? `, to ${from === "take" ? "take the lease to work on the machine by hand" : "end the lease that the machine has for work by hand"}` : resumes ? `, to go on with ${title(resumes.run)} from step ${from}${resumes.step === from ? ", where it had stopped" : ""}` : ""}, asked for by ${by}${resumes && !resumes.step ? ". Nobody knows where it had stopped" : ""}`, by });
  go(carryOut(a, r, resumes, from), r);
  return r;
}
// The step that root resumes the job of a blocked agent from: where it stopped, or if nobody knows, the one after the reboot.
const goesOnAt = (a) => { const [b] = a.blocked, steps = a.jobs[jobOf(b.run)]; return b.step || steps[steps.findIndex((s) => s.reboot) + 1].name; };
const goOn = (a, by) => { const [b] = a.blocked; return starting(a, jobOf(b.run), by, b, goesOnAt(a)); }; // upkeep-agent resume
const runOf = (a, name) => a.runs.find((r) => r.run === name);

// Each step has a fact once, with its last value, and what was said last stands last.
function putFact(facts, is) {
  const i = facts.findIndex((f) => f.step === is.step && f.key === is.key);
  if (i >= 0) facts.splice(i, 1);
  facts.push(is);
}
// A run's facts as the server gives them: by step, in the order of the run, and by key.
const factsBy = (facts) => [...new Set(facts.toReversed().map((f) => f.step))].reverse().flatMap((step) => facts.filter((f) => f.step === step).sort((x, y) => (x.key < y.key ? -1 : 1)));

const ABORTED = Symbol(); // thrown to leave what an abort cuts short
function* carryOut(a, r, resumes, from) {
  const what = r.job === "lease" && from, steps = a.jobs[r.job] || [], g = GROUPS[a.group], { peer, shared } = groupOf(a) || {}, needs = steps.findIndex((s) => s.lease), final = steps.findLastIndex((s) => s.lease);
  const begun = r.begun = new Set(), idle = new Set(), facts = []; // begun: the steps of which a command has started; idle: those that had nothing to do
  let asked = "", stays = "", warned = "", wants = null; // the step that asked for the reboot; what to say of the job's reboot step if one is still needed; the step that had a warning; the reboot that is pending once the run ends
  let step = resumes ? steps.find((s) => s.name === from) : steps[0], commands = 0, unsure = false; // unsure: nobody knows whether it still has the lease
  let aborted = "", stop = false; // who aborted it, and that nothing is waited for because of that
  const underway = () => !!resumes || [...begun].some((s) => s.lease); // then it gets to its end, or leaves the agent blocked
  const say = (text, more) => tell(r, { text, ...more });
  function* rest(seconds) {
    yield seconds;
    if (stop) throw ABORTED;
  }

  // An abort: Run.abort in internal/jobs/run.go.
  r.abort = (by) => {
    if (aborted || a.running !== r) return;
    if (underway()) {
      return say(`an abort is refused: ${title(r.run)} ${resumes ? `goes on with ${title(resumes.run)}, which had blocked the agent: it gets to its end, or leaves the agent blocked again`
        : `has begun its first step with the lease, ${steps[needs].name}: the machine may be half changed, so the run goes on to its end`}`, { by });
    }
    aborted = by;
    stop = true;
    say(`aborted by ${by}`, { by });
    r.wake();
  };

  // The command with the next number. what is the part of the run that it belongs to, and of its step, if it has one.
  function* command(argv, what, of) {
    const n = ++commands, at = now(), line = `command ${two(n)}, ${argv.join(" ")}`, reported = [];
    let quiet = true, code;
    say(`${what}: ${line}`, of && { step: of.name });
    yield* rest(between(0.2, 0.7));
    const out = (...lines) => { quiet = false; for (const text of lines) tell(r, { command: n, text }); };
    const script = SCRIPTS[argv[0].split("/").pop()]({
      a, out,
      no: (code, ...lines) => { out(...lines); return code; },
      fact: (key, value) => { reported.push([key, String(value)]); },
    }, ...argv.slice(1));
    for (;;) {
      const { value, done } = script.next();
      if (done) {
        code = value || 0;
        break;
      }
      yield* rest(value);
    }
    const news = reported.filter(([key, value]) => facts.find((f) => f.step === of.name && f.key === key)?.value !== value);
    for (const [key, value] of news) {
      const is = { step: of.name, key, value }, at = now();
      putFact(facts, is);
      hands(a, () => {
        putFact(r.facts, is);
        (a.facts[r.job] ??= {})[key] = { job: r.job, key, value, run: r.run, step: of.name, at };
      });
    }
    if (news.length) say(`step ${of.name} reported ${news.sort().map((f) => f.join("=")).join(", ")}`, { step: of.name });
    if (quiet && (code === 0 || code === 10)) say(`command ${two(n)} printed nothing, and passed in ${took(now() - at)}${code ? " with exit code 10" : ""}`, of && { step: of.name });
    return { code, line: `${line}: exit code ${code}${{ 11: " (nothing to do)", 12: " (not now)" }[code] || ""}` };
  }

  // The other members, and the service as its clients see it: why one of them is not well, or "".
  function* checks(both, members = others(a)) {
    for (const [what, argv] of [...members.flatMap((o) => peer.map((c) => [`the peer check of ${o.name}`, c.map((x) => x.replace("{peer}", o.name))])),
      ...(both ? shared.map((c) => ["the shared check", c]) : [])]) {
      const c = yield* command(argv, what);
      if (c.code) return `${what} did not pass: ${c.line}`;
    }
    return "";
  }

  // The lease. What the members say to each other goes through the Upkeep server.
  const mute = () => others(a).filter((o) => !talks(a, o)).map((o) => o.name), EVERY = ". Nobody gets the lease until every member answers";
  // What the other members answer: why one of them says no, and what those say that have not heard that a third one's lease is over.
  function answers() {
    const no = [], third = [], place = (o) => g.members.indexOf(o.name);
    for (const o of others(a).filter((x) => talks(a, x))) {
      const has = o.lease, [of] = Object.values(o.noted).filter((l) => l.agent !== a.name);
      if (o.edited !== a.edited) no.push(`the group block in the config of ${o.name}, or the key of a member in its list of machines, is not the same as here. \`upkeep-agent check-config\` shows one hash of both, to compare; an agent uses new ones once it has been restarted`);
      else if (has?.held) no.push(`${o.name} has it since ${stamp(has.since)}, ${purpose(has)}, asked for by ${has.by}`);
      else if (has && place(o) < place(a)) no.push(`${o.name} asks for it too, ${purpose(has)}, and comes first in the group's members`);
      else if (!has && of) third.push(`${o.name} has not heard whether the lease that ${of.agent} got ${purpose(of)} is over`);
    }
    return { no: no[0], third };
  }
  // What it waits for, and what to do about that.
  function waits(names, third) {
    const noted = names.map((n) => a.noted[n]).filter(Boolean);
    return [names.length && `${names.join(" and ")} did not answer`, ...noted.map((l) => `this machine noted that ${l.agent} has the lease since ${stamp(l.since)}, ${purpose(l)}, asked for by ${l.by}, and has not heard that it is over`), ...third].filter(Boolean).join("; ")
      + (noted.length ? `${EVERY}. One that has the lease may be down in the middle of its run: bring it back, and see with upkeep-agent status on it whether its run goes on or it is blocked. Only if it will never come back, `
        + `run on this machine and on every other member that is left: ${noted.map((l) => "sudo upkeep-agent lease forget " + l.agent).join(", and ")}, and then take it out of the group's members`
        : names.length ? `${EVERY}: see whether each is up and its agent runs, and take one that is gone for good out of the group's members. One that is up may have an old key of this machine, or this machine an old one of its: sudo upkeep-agent lease there says which, and what to do. If it says nothing of that, both may have an old one: sudo upkeep-agent key on each prints its line for the other` : "");
  }
  // Why the run does not get the lease, or "".
  function* lease() {
    say("it asks the other members of the group for the lease");
    const needing = what ? "" : "needs the lease, and ";
    const mine = { agent: a.name, run: r.run, by: r.by, since: now(), held: false };
    a.lease = { ...mine, waits: waits(others(a).map((o) => o.name), []) };
    yield* rest(between(0.3, 1.5));
    for (let waited = 0; ; waited++) {
      const { no, third } = answers(), names = mute();
      if (no) return needing + no;
      if (!names.length && !third.length) break;
      a.lease = { ...mine, waits: waits(names, third) };
      if (waited === 60) return needing + a.lease.waits;
      yield* rest(1);
    }
    a.lease = { ...mine, held: true, checks: what ? "running" : undefined };
    for (const o of others(a)) o.noted[a.name] = a.lease;
    const taken = now();
    hands(a, () => { r.leaseTaken = taken; });
    say("every other member says yes to the lease");
    const why = yield* checks(true);
    if (!why) a.lease.checks = undefined;
    return why && (what ? "" : "is not started, because ") + why;
  }
  function over() {
    const had = a.lease;
    if (had && had.run !== r.run && !resumes && !what) return; // another run blocked the agent, or root has it
    a.lease = null;
    if (!had?.held) return;
    had.over = true;
    hear(a);
    if (unsure) return;
    const at = now();
    hands(a, () => { r.leaseOver = a.lastOut = at; });
    if (what !== "release") say("the lease is over, and another member can have it"); // that run's last word is the same
  }

  const asks = () => { asked ||= step.name; wants ||= { run: r.run, step: step.name, since: now() }; };
  const asker = () => `step ${asked || `${a.reboot.step} of ${title(a.reboot.run)}`}`; // of this run, or of the one before that asked for the reboot that waits
  function* reboot() {
    if (step.reboot === "always") asks();
    if (!asked && !a.reboot) {
      stays = " after the job's reboot step"; // if a later step asks for one
      return say(`step ${step.name}: not needed`, { step: step.name });
    }
    const why = limit(a) || (g && underway() && (yield* checks(false)));
    if (why) {
      stays = `; not rebooted: ${why}`;
      return say(`step ${step.name}: not rebooted: ${why}`, { step: step.name });
    }
    begun.add(step);
    say(`step ${step.name}: the agent asks systemd to reboot the machine${asked === step.name ? "" : `, because ${asker()} asked for it`}. The run goes on after the boot`, { step: step.name });
    const began = now();
    yield between(1, 3);
    goesDown(a, began);
    yield a.trouble.hangs ? (on) => { a.console = on; } : a.trouble.boot || between(55, 95);
    Object.assign(a, { booted: now() - whole(15, 30) * 1000, kernel: a.installed, reboot: null });
    asked = "";
    stays = " after the job's reboot step";
    wants = null;
    comesBack(a);
    const away = now() - began, long = away > BOOT_TIMEOUT;
    say("the agent is back after a reboot", { step: step.name });
    if (long) {
      warned = step.name;
      say(`step ${step.name}: warning: the machine was away for ${took(away)}, and reboot_limit.boot_timeout is ${took(BOOT_TIMEOUT)}`, { step: step.name, bad: true });
    }
    say(`step ${step.name}: the machine was back after ${took(away)}`, { step: step.name });
    if (!g) return;
    say(`it asks the other members of the group for the lease again, because the machine has booted or its group has changed. ${long
      ? `It was away for long, or its clock is behind, so if one does not answer within ${took(BOOT_TIMEOUT)}, the agent is blocked` : "If one does not answer within 1m, the run goes on"}`);
    yield between(0.3, 1.5);
    for (let waited = 0; mute().length && waited < (long ? BOOT_TIMEOUT / 1000 : 60); waited++) yield 1;
    const names = mute();
    if (!names.length) return say("the machine still has the lease: every other member says so");
    if (long) {
      return { as: "blocked", why: `the machine was away for longer than reboot_limit.boot_timeout, ${took(BOOT_TIMEOUT)}, or its clock is behind. So it may have been restored from a backup of when it had the lease: ${waits(names, [])}` };
    }
    unsure = true;
    warned = step.name;
    say(`step ${step.name}: warning: nobody knows whether the machine still has the lease: ${names.join(" and ")} did not answer`, { step: step.name, bad: true });
  }

  // Before a resumed run goes on: why it does not, or "".
  function* again() {
    say("it asks the other members of the group for the lease again, before it goes on. If one does not answer within 1m, the agent stays blocked");
    yield between(0.3, 1.5);
    for (let waited = 0; mute().length && waited < 60; waited++) yield 1;
    if (mute().length) {
      return `not every other member has said yes to the lease: ${waits(mute(), [])}. If this machine is well already and step ${steps[final].name} only looks at it, that step can run without them: sudo upkeep-agent resume --from-step ${steps[final].name}`;
    }
    say("the machine still has the lease: every other member says so");
    const why = yield* checks(false);
    return why && `step ${step.name} is not started, because ${why}`;
  }

  // A step with its tries: how the run ends because of it, and why, or nothing if it passed.
  function* carry(step) {
    const at = now(), last = step === steps[final], list = [...step.run, ...(last && g ? shared : [])], codes = [];
    const passes = last && g ? 1 + Math.ceil(60 / step.every) : 1; // in a group the last step with the lease has to go on passing for a minute
    for (let n = 1, passed = 0; ; n++) {
      let bad = "";
      for (const argv of list) {
        const both = !step.run.includes(argv);
        begun.add(step);
        const c = yield* command(argv, `step ${step.name}${n > 1 ? `, try ${n}` : ""}`, step);
        codes.push(c.code);
        if (c.code === 10 && !both) asks();
        const where = `step ${step.name}${n > 1 ? `, try ${n} in ${took(now() - at)}` : ""}: `, ends = !underway() && { 11: "nothing to do", 12: "deferred" }[c.code];
        if (ends) return { as: ends, why: where + c.line };
        if (!c.code || ([10, 11].includes(c.code) && !both)) continue;
        bad = (both ? "the shared check, " : "") + c.line + (both ? ", and it passes only with 0" : c.code === 12 ? ", but a step with the lease has begun, so the run cannot wait" : "");
        if (passed) bad = `it had passed ${passed === 1 ? "once" : `${passed} times in a row`}, and then ${bad}`;
        if (!step.every || now() - at + step.every * 1000 > step.tries * 1000) {
          say(`step ${step.name} failed after ${took(now() - at)}: ${bad}`, { step: step.name, bad: true });
          return { as: step.lease ? "blocked" : "failed", why: where + bad, step: step.name };
        }
        break;
      }
      if (bad) say(`step ${step.name}: ${bad}; the next try is in ${took(step.every * 1000)}`, { step: step.name, bad: true });
      else if (++passed === passes) {
        if (codes.every((c) => c === 11)) idle.add(step);
        return void say(`step ${step.name} passed in ${took(now() - at)}`, { step: step.name });
      } else say(`step ${step.name} passed ${passed} of ${passes} times in a row; the next try is in ${took(step.every * 1000)}`, { step: step.name });
      if (bad) passed = 0;
      yield* rest(step.every);
    }
  }

  let end = null; // {as, why}, once the run does not end well
  try {
    const why = what ? yield* what === "take" ? lease() : checks(true, []) : resumes && g && (yield* again());
    if (why) end = { as: what === "take" ? "deferred" : "failed", why };
    else if (!what) for (step of steps.slice(steps.indexOf(step))) {
      const why = g && !resumes && step === steps[needs] && (yield* lease());
      end = why ? { as: "deferred", why: `step ${step.name} ${why}` } : (yield* step.reboot ? reboot() : carry(step)) || null;
      if (end) break;
    }
  } catch (e) {
    if (e !== ABORTED) throw e;
    end = { as: "aborted", why: "aborted by " + aborted };
  }
  if (end && resumes) Object.assign(end, { as: "blocked", step: step.name });

  let { as, why } = end || { as: "succeeded", why: "" };
  const was = a.blocked.find((b) => b === resumes);
  a.blocked = a.blocked.filter((b) => b !== resumes);
  if (as === "blocked") a.blocked = [...a.blocked, { run: r.run, step: end.step, why, since: was?.since || now() }];
  else if (!what || (what === "take") === !!end) over(); // a take keeps it, and so does a release that did not succeed
  // Run.changed in internal/jobs/run.go, and Run.finish.
  const changed = steps.some((s, i) => s.lease && begun.has(s) && !idle.has(s) && (i < final || i === needs));
  const well = ["succeeded", "nothing to do"].includes(as), its = steps.find((s) => s.reboot);
  if (asked || (a.reboot && its && well)) {
    why = [why, `a reboot is still needed: ${asker()} asked for it${!its ? ", and this job has no reboot step" : resumes && steps.indexOf(its) < steps.findIndex((s) => s.name === from) ? ", and the run began after its reboot step"
      : stays || ", and the run ended before its reboot step"}`].filter(Boolean).join("; ");
    if (as === "succeeded" || (well && its)) as = "reboot pending";
  }
  const ended = now(), text = what ? handEnds(what, as, why)
    : `${as} after ${took(ended - r.started)}${warned && `, with a warning at step ${warned}`}${why && ": " + why}${as === "blocked" ? thenResume(end.step) : ""}`;
  a.running = null;
  a.reboot ||= wants;
  hands(a, () => Object.assign(r, { ended, result: as, text, changed }));
  say(text, { result: as, bad: FAILED.includes(as) || undefined });
  hands(a, () => {
    if (as === "succeeded") succeeded(r);
    for (const f of r.ends) f(as);
  });
}

// Why the machine may not reboot now, or "".
function limit(a) {
  const up = now() - a.booted, at = new Date(now()).toISOString().slice(11, 16);
  if (up < 2 * HOUR) return `the machine has been up for ${took(up)}, and reboot_limit.min_uptime is 2h`;
  if (a.window && (at < a.window.slice(0, 5) || at >= a.window.slice(6))) return `it is ${at} by this machine's clock, and reboot_limit.window is ${a.window}`;
  return "";
}

// ---------- the server: connections and what happened ----------

const ENTRIES = []; // what the server keeps for the activity, the latest last
const note = (e) => { ENTRIES.push({ at: now(), ...e }); happened(); };
const NO_KEY = "the list of machines has no key (none) for it"; // as the server says it
const server = { name: "upkeep01" + DOMAIN, started: 0, away: false, streams: new Set() }; // streams: ends each answer that is still open

const reaches = (a) => !a.down && !a.cut && !a.quarantined && !a.keyless && !server.away;
// An agent says how it is every 30 seconds, and when that changes.
const reported = (a) => (a.down ? now() : Math.max(now() - ((now() - a.came) % 30_000), ...[a.lease, a.reboot, ...a.blocked].map((x) => x?.since || 0)));
// drops ends an agent's connection. The server keeps what it said of itself last, and what it tells from now on waits.
function drops(a, text, rebooting) {
  if (!a.connected) return;
  Object.assign(a, { connected: false, went: now(), gone: now(), said: { at: reported(a), blocked: a.blocked, reboot: a.reboot, lease: a.lease, rebooting } });
  if (text) note({ kind: "connection", agent: a.name, text });
  misses(a);
}
// Two members of a group that are both connected hear from each other that a lease is over.
const talks = (a, o) => a.connected && o.connected;
const hear = (a) => { for (const o of others(a)) for (const [x, y] of [[a, o], [o, a]]) if (talks(a, o) && x.noted[y.name]?.over) delete x.noted[y.name]; };
// comes connects an agent, if it can reach the server.
function comes(a) {
  if (a.connected || !reaches(a)) return;
  const away = now() - a.gone, text = !a.gone ? `connected, version ${VERSION}` : a.boot !== a.booted ? `back after a reboot, away for ${goes(away)}` : `reconnected after ${goes(away)}, version ${VERSION}`;
  note(a.gone ? { kind: "connection", agent: a.name, away, text } : { kind: now() < server.started + 2 * MIN ? "start" : "connection", agent: a.name, text });
  Object.assign(a, { connected: true, came: now(), heard: now(), boot: a.booted, gone: 0, said: null }); // heard: when it last said what its config is
  for (const f of a.outbox.splice(0)) f();
  hear(a);
}
const tries = (a) => at(now() + between(1, 30) * 1000, () => comes(a)); // it tries again every so often

function goesDown(a, asked) {
  a.down = true;
  if (a.name !== server.name) return drops(a, "went down for its reboot", asked);
  server.away = true;
  for (const o of AGENTS.values()) drops(o);
  for (const end of [...server.streams]) end();
}
function comesBack(a) {
  a.down = false;
  if (a.name === server.name) starts();
  else comes(a);
}
// The server starts, and the agents connect to it, the one on its own machine at once.
function starts() {
  Object.assign(server, { away: false, started: now() });
  for (const end of [...server.streams]) end();
  note({ kind: "connection", text: `the Upkeep server started, version ${VERSION}` });
  const { started } = server;
  let last = 0;
  for (const a of AGENTS.values()) {
    const t = now() + (a.name === server.name ? 0 : between(2, 40) * 1000);
    last = Math.max(last, t);
    drops(a);
    Object.assign(a, { went: now(), came: 0, gone: 0, said: null });
    misses(a);
    at(t, () => comes(a));
  }
  const came = (all) => {
    const not = [...AGENTS.values()].filter((a) => !a.came).map((a) => a.name), n = AGENTS.size;
    if (server.started !== started || server.away || (not.length && !all)) return;
    note({ kind: "connection", text: not.length ? `${n - not.length} of ${n} agents connected within ${goes(2 * MIN)} of the Upkeep server's start, and not ${not.slice(0, 3).join(", ")}${not.length > 3 ? ` and ${not.length - 3} more` : ""}`
      : `all ${n} agents connected within ${goes(Math.max(...[...AGENTS.values()].map((a) => a.came)) - started)} of the Upkeep server's start` });
    return true;
  };
  at(last, () => came() || at(started + 2 * MIN, () => came(true)));
  // What a schedule asked goes on, and it asks no other.
  for (const g of Object.values(GOING)) {
    g.halt = "the Upkeep server restarted during the run";
    for (const turn of [...g.active.keys()]) if (turn.state === "asking") ends(g, turn, "lost", "the Upkeep server restarted while it asked the agent for the job, which it may have started");
    drive(g);
  }
  due();
  wait();
}

// ---------- the server: its schedules ----------

const DAYS = ["sun", "mon", "tue", "wed", "thu", "fri", "sat"];
let doc = { revision: 0, schedules: [], freezes: [] }, plan = 0;
const CHANGES = [], [STATES, GOING, SCHED_RUNS] = [1, 2, 3].map(() => Object.create(null)); // the latest first; by the schedule's name; and its runs, the latest first, by a name that may come from the address
const stateOf = (name) => (STATES[name] ??= { runs: 0 });
const groups = () => Object.values(GROUPS).filter((g) => g.members.some((m) => !AGENTS.get(m).quarantined)), called = (name) => groups().find((g) => g.name === name); // what one that is quarantined said counts for nothing
const nobody = (name) => `no agent has said that it is in group ${name}`, empty = (sc) => sc.targets.filter((t) => t.startsWith("group:") && !called(t.slice(6))).map((t) => nobody(t.slice(6)));
const agentsOf = (sc) => [...new Set(sc.targets.flatMap((t) => (t.startsWith("group:") ? called(t.slice(6))?.members || [] : [t])))].map((n) => AGENTS.get(n));

const daysOf = (sc) => sc.days?.join(", ") || "every day";
function describe(sc) {
  return `${sc.job} on ${sc.targets.join(", ")}, ${daysOf(sc)} ${sc.window ? "in " + sc.window : "at " + sc.at}${sc.at_once > 1 ? `, ${sc.at_once} at once` : ""}${sc.wait ? `, waiting ${sc.wait} between two` : ""}${sc.stop_on_failure ? "" : ", continues if an agent fails"}`;
}
// What a change does, a line for each schedule.
function changes(old, list) {
  return [...list.map((sc) => {
    const was = old.find((s) => s.name === sc.name);
    if (!was) return `added ${sc.name}: ${describe(sc)}`;
    const parts = [["job", (s) => s.job], ["targets", (s) => s.targets.join(", ")], ["days", daysOf], ["at", (s) => s.at], ["window", (s) => s.window], ["at_once", (s) => s.at_once],
      ["wait", (s) => s.wait], ["stop_on_failure", (s) => s.stop_on_failure]].map(([k, of]) => [k, of(was) || (k === "stop_on_failure" ? "false" : "none"), of(sc) || (k === "stop_on_failure" ? "false" : "none")]).filter(([, a, b]) => a !== b);
    return parts.length ? `changed ${sc.name}: ${parts.map(([k, a, b]) => `${k} ${a} → ${b}`).join("; ")}` : "";
  }).filter(Boolean), ...old.filter((s) => !list.some((sc) => sc.name === s.name)).map((s) => "removed " + s.name)];
}

// A wait as Go reads one, such as 1h30m, in milliseconds, or NaN.
const UNITS = { h: HOUR, m: MIN, s: 1000, ms: 1, us: 1e-3, "\u00b5s": 1e-3, "\u03bcs": 1e-3, ns: 1e-6 };
function long(text) {
  const [, sign, rest] = /^([-+]?)(.*)$/s.exec(text), parts = [...rest.matchAll(/(\d+\.?\d*|\.\d+)(ms|[nu\u00b5\u03bc]?s|[hm])/g)];
  if (rest === "0") return 0;
  return parts.length && parts.map(([p]) => p).join("") === rest ? parts.reduce((n, [, x, unit]) => n + x * UNITS[unit], 0) * (sign === "-" ? -1 : 1) : NaN;
}
// The server's own zone. make ui-test gives another one in the page's address, as ?zone=NAME, since the page is wider when it
// is not the browser's. The schedules stay in UTC: only the times go by it that a person gives, and that a text has.
let zone = new URLSearchParams(globalThis.location?.search).get("zone") || "UTC";
try { new Intl.DateTimeFormat("en", { timeZone: zone }); } catch { zone = "UTC"; }
const clockOf = new Intl.DateTimeFormat("sv-SE", { timeZone: zone, year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" }), when = (t) => clockOf.format(t);
const asUTC = (x) => Date.parse(x.replace(" ", "T") + "Z");
function clockTime(text) { // the clocks may change on that day, and then it may have none
  const t = asUTC(text);
  return Math.max(...[-DAY, DAY].map((near) => t - (asUTC(when(t + near)) - (t + near))).filter((x) => when(x) === text));
}
// The time that a person means by a text such as 2026-12-30 08:00 (ahead in internal/server/scheduler.go).
function meant(field, text) {
  const t = /^\d{4}-\d\d-\d\d \d\d:\d\d$/.test(text) ? asUTC(text) : NaN;
  if (Number.isNaN(t) || new Date(t).toISOString().slice(0, 16).replace("T", " ") !== text) throw no(400, `${field}: ${cut(text)} is not a time such as ${when(now() + DAY)}, by the Upkeep server's clock, ${zone}`);
  const time = clockTime(text);
  if (time < 0) throw no(400, `${field}: the Upkeep server's clock has no ${text}, as it goes forward then`);
  if (time <= now()) throw no(400, `${field}: ${text} has passed, by the Upkeep server's clock, ${zone}`);
  if (time > now() + 365 * DAY) throw no(400, `${field}: ${text} is more than a year from now`);
  return time;
}

const TIME = /^([01]\d|2[0-3]):[0-5]\d$/, NAME = /^[a-z][a-z0-9-]{0,62}$/, quoted = (s) => JSON.stringify(cut(s)), cut = (s) => (String(s).length > 64 ? String(s).slice(0, 64) + "..." : String(s));
// What is wrong with a schedule (form in internal/server/schedule.go).
function wrongWith(sc) {
  const wrong = [], { targets = [], days = [], at, window, at_once = 0, wait } = sc, [from, to] = (window || "").split("-");
  if (targets.length > 500 || days.length > 7) return [`it has ${targets.length} targets and ${days.length} days, and may have at most 500 and 7`];
  if (!NAME.test(sc.name)) wrong.push(`name ${quoted(sc.name || "")} is not one: a lower-case letter, then up to 62 lower-case letters, digits and hyphens`);
  if (!NAME.test(sc.job)) wrong.push(`job ${quoted(sc.job || "")} is not a job's name, such as patch`);
  if (!targets.length) wrong.push("targets has to list from 1 to 500 agents and groups");
  for (const [i, t] of targets.entries()) {
    if (targets.indexOf(t) < i) wrong.push(`targets has ${cut(t)} twice`);
    if (t.startsWith("group:") && !called(t.slice(6))) wrong.push(`targets has group ${cut(t.slice(6))}, and ${nobody(cut(t.slice(6)))}`);
    if (!t.startsWith("group:") && !AGENTS.has(t)) wrong.push(`targets has ${cut(t)}, which is not in the Upkeep server's list of machines; a group is group:NAME`);
  }
  for (const [i, d] of days.entries()) if (!DAYS.includes(d) || days.indexOf(d) < i) wrong.push(`days has ${quoted(d)}: each day once, as mon, tue, wed, thu, fri, sat or sun`);
  if (!at === !window) wrong.push("it needs either at, an exact time such as 02:00, or window, such as 01:00-05:00");
  else if (at && !TIME.test(at)) wrong.push(`at is ${quoted(at)}, and has to be a time of day such as 02:00`);
  else if (window && !(TIME.test(from) && TIME.test(to))) wrong.push(`window is ${quoted(window)}, and has to be two times of day such as 01:00-05:00`);
  else if (window && from === to) wrong.push(`window ${window} starts when it ends`);
  if (at_once < 0 || at_once > 100) wrong.push(`at_once is ${at_once}, and has to be from 1 to 100`);
  if (wait && !(long(wait) >= 0 && long(wait) <= DAY)) wrong.push(`wait is ${quoted(wait)}, and has to be a duration of at most 24h0m0s, such as 10m`);
  return wrong;
}
// The schedules of a change with what was left out filled in, and what is wrong with them.
function checked(list) {
  const problems = list.flatMap((sc, i) => [...(NAME.test(sc.name) && list.findIndex((x) => x.name === sc.name) < i ? [`another schedule has the name ${sc.name}`] : []), ...wrongWith(sc)]
    .map((p) => `schedule ${i + 1}${sc.name ? ` (${cut(sc.name)})` : ""}: ${p}`));
  return { problems, list: problems.length ? [] : list.map((sc) => ({ ...sc, at_once: sc.at_once || 1, stop_on_failure: sc.stop_on_failure ?? agentsOf(sc).some((a) => a.jobs[sc.job]?.some((s) => s.lease)) })) };
}
// What will likely not go as meant.
const warnings = (list) => list.flatMap((sc) => {
  const of = agentsOf(sc), names = (all) => all.map((a) => a.name).join(", "), without = of.filter((a) => !a.jobs[sc.job]), too = list.filter((x) => x !== sc && x.job === sc.job && agentsOf(x).some((a) => of.includes(a)));
  const twice = of.filter((a) => too.some((x) => agentsOf(x).includes(a)));
  return [...empty(sc).map((why) => why + ", so its run skips the group"), ...(without.length ? [`${names(without)} ${without.length > 1 ? "have" : "has"} no job ${sc.job}, and will refuse it`] : []),
    ...(twice.length ? [`${names(twice)} ${twice.length > 1 ? "are" : "is"} in schedule ${too.map((x) => x.name).sort().join(", ")} too, of the same job`] : [])].map((text) => ({ of: sc.name, text }));
});
// The failures that still block a schedule once it has changed, or why none does.
function left(failed, was, sc) {
  if (!sc.stop_on_failure) return { why: "it is set to continue if an agent fails" };
  if (sc.job !== was.job) return { why: `its job is ${sc.job} now` };
  const still = failed.filter((f) => agentsOf(sc).some((a) => a.name === f.agent));
  return still.length ? { still } : { why: "the agents that failed are not in it any more" };
}

// The freezes of a change, without those that are over, which it says, and what is wrong with them (checkFreezes in internal/server/freeze.go).
const freezeT = (f) => (f.from === f.to ? "on " + f.from : `from ${f.from} to ${f.to}`), freezeDays = (f) => (f.from === f.to ? f.from : `${f.from} to ${f.to}`), dayOf = (t) => when(t).slice(0, 10);
const sameDays = (f) => (o) => f.from === o.from && f.to === o.to, freezeAt = (t, freezes = doc.freezes) => { const d = dayOf(t); return freezes.find((f) => f.from <= d && d <= f.to); };
function frozenBy(given) {
  if (!given && doc.freezes.length) {
    const f = doc.freezes[0];
    return { over: [], freezes: [], problems: [`the change says nothing of the freezes, and there is one ${freezeT(f)} (${f.reason}): load the web interface again, or update upkeepctl and get the schedules again. An empty list of freezes ends them`] };
  }
  const isDay = (d) => /^\d{4}-\d\d-\d\d$/.test(d) && new Date(asUTC(d + " 00:00") || 0).toISOString().slice(0, 10) === d, all = (given || []).map((f) => ({ from: f.from || "", to: f.to || "", reason: (f.reason || "").trim() }));
  const wrong = (f, i) => (!isDay(f.from) ? `from is ${quoted(f.from)}, and has to be its first day, such as 2026-12-23` : !isDay(f.to) ? `to is ${quoted(f.to)}, and has to be its last day, such as 2027-01-03` : f.to < f.from ? `its last day, ${f.to}, is before its first, ${f.from}`
    : Date.parse(f.to) - Date.parse(f.from) >= 366 * DAY ? "it is longer than 366 days" : !f.reason ? "it needs a reason, as everybody wonders why nothing starts" : all.slice(0, i).some(sameDays(f)) ? "another freeze has the same days" : "");
  const problems = all.flatMap((f, i) => (wrong(f, i) ? [`freeze ${i + 1}: ${wrong(f, i)}`] : [])), over = (f) => f.to < dayOf(now());
  return { problems, over: problems.length ? [] : all.filter(over).map((f) => `the freeze ${freezeT(f)} is over, as it is ${dayOf(now())} by the Upkeep server's clock, so it is left out`), freezes: all.filter((f) => !over(f)).sort((a, b) => (a.from + a.to < b.from + b.to ? -1 : 1)) };
}
const overIn = (freezes) => freezes.filter((f) => f.to < dayOf(now())).map((f) => `unfroze ${freezeDays(f)}, as that is over: ${f.reason}`);
const freezeChanges = (old, freezes) => [...freezes.flatMap((f) => { const was = old.find(sameDays(f)); return !was ? [`froze ${freezeDays(f)}: ${f.reason}`] : was.reason !== f.reason ? [`changed ${freezeDays(f)}: ${was.reason} → ${f.reason}`] : []; }),
  ...old.filter((f) => !freezes.some(sameDays(f))).map((f) => `unfroze ${freezeDays(f)}: ${f.reason}`), ...kept(old, freezes).map((f) => `kept ${freezeDays(f)} frozen, as another freeze has these days`)];
// The days of old that stay frozen though a change removes it (kept in internal/server/freeze.go).
function kept(old, freezes) {
  const days = [], next = (d) => new Date(Date.parse(d) + DAY).toISOString().slice(0, 10);
  const both = old.filter((f) => !freezes.some(sameDays(f))).flatMap((f) => freezes.map((n) => ({ from: f.from > n.from ? f.from : n.from, to: f.to < n.to ? f.to : n.to }))).filter((f) => f.from <= f.to);
  for (const d of both.sort((a, b) => (a.from < b.from ? -1 : 1))) {
    const last = days.at(-1);
    if (last && d.from <= next(last.to)) last.to = d.to > last.to ? d.to : last.to;
    else days.push(d);
  }
  return days;
}

// save replaces the schedules and the freezes, for whoever by names, and says what changed, or what is wrong with them.
const otherTimes = (was, sc) => was.at !== sc.at || was.window !== sc.window || daysOf(was) !== daysOf(sc);
// What a change does, also to a start that somebody had a schedule skip and that it does not have any more, and to a run that they asked for: of a job that is another one now, or on a day that is frozen then.
const changed = (old, list, freezes) => { const what = changedNow(old, list, freezes); return what.length ? [...what, ...overIn(doc.freezes)] : what; };
const changedNow = (old, list, freezes) => [...changes(old, list), ...freezeChanges(doc.freezes.filter((f) => f.to >= dayOf(now())), freezes), ...old.flatMap((was) => {
  const sc = list.find((s) => s.name === was.name), st = stateOf(was.name), { skipped: x, once: o } = st, run = o && `does not make the run on ${when(o.start)}, which ${o.by} had asked for`;
  if (!sc) return o ? [`removed ${was.name}: ${run}`] : [];
  return [...(o && sc.job !== was.job ? [`changed ${sc.name}: ${run}, as its job is another one now`] : []), ...(otherTimes(was, sc) && unskips(st, sc) ? [`changed ${sc.name}: skips no start any more, as it has none on ${when(x.start)} now, which ${x.by} had it skip`] : []),
    ...(o && sc.job === was.job && !stopsOnce(st) && stopsOnce(st, freezes) ? [`changed ${sc.name}: ${run}, because of the freeze`] : []),
    ...(o && sc.job === was.job && stopsOnce(st) && !stopsOnce(st, freezes) ? [`changed ${sc.name}: makes the run on ${when(o.start)} after all, which ${o.by} had asked for`] : []), ...cutShort(sc.name, freezes)];
})];
// A run of a schedule that goes on ends with a freeze of today.
function cutShort(name, freezes) {
  const run = GOING[name]?.run, left = run && !run.frozen && freezeAt(now(), freezes) ? run.agents.filter((t) => t.state === "waiting").map((t) => t.agent) : [];
  return left.length ? [`changed ${name}: ${srunT(name, run.n)} skips ${left.length > 5 ? `${left.slice(0, 4).join(", ")} and ${left.length - 4} more` : left.join(", ").replace(/, ([^,]+)$/, " and $1")}, because of the freeze`] : [];
}
function save(by, reason, given, ofFreezes = doc.freezes) {
  const { problems, list } = checked(given), old = doc.schedules, f = frozenBy(ofFreezes), what = problems.push(...f.problems) ? [] : changed(old, list, f.freezes);
  if (!what.length) return { what, problems, over: f.over };
  doc = { revision: doc.revision + 1, schedules: list, freezes: f.freezes };
  CHANGES.unshift({ revision: doc.revision, at: now(), by, reason, what });
  for (const sc of list) {
    const was = old.find((s) => s.name === sc.name), st = stateOf(sc.name);
    if (!was || otherTimes(was, sc)) {
      st.next = nextStart(sc, now());
      if (unskips(st, sc)) st.skipped = undefined;
    }
    if (was && was.job !== sc.job) st.once = undefined;
    else if (st.once && !freezeAt(st.once.start) && !freezeAt(st.once.start + DAY)) st.since = { ...st.since, frozen: false }; // of a later freeze whoever asked knows nothing
    const still = was && st.blocked && left(st.blocked.failed, was, sc).still;
    if (st.blocked) st.blocked = still ? { ...st.blocked, failed: still } : null;
  }
  for (const { name } of old.filter((s) => !list.some((sc) => sc.name === s.name))) { // its runs stay
    Object.assign(stateOf(name), { next: undefined, paused: undefined, blocked: null, missed: undefined, skipped: undefined, once: undefined });
    const g = GOING[name];
    if (g && !g.run.stopped) {
      g.run.stopped = { at: now(), by, reason: "the schedule was removed: " + reason };
      g.halt = "the schedule was removed";
      drive(g);
    }
  }
  for (const g of Object.values(GOING)) drive(g); // a freeze may have begun for it
  wait();
  happened();
  return { what, problems, over: f.over };
}
const replaced = (sc) => (doc.schedules.some((s) => s.name === sc.name) ? doc.schedules.map((s) => (s.name === sc.name ? sc : s)) : [...doc.schedules, sc]);

// How long a schedule's run usually takes, and at most, by its agents' last runs, and when its last agent may start (takes in internal/server/api_schedules.go).
function takes(sc) {
  const of = agentsOf(sc).map((a) => ({ group: a.group, took: a.runs.filter((r) => r.job === sc.job).slice(-10).filter((r) => PASSED.includes(r.result) && r.result !== "nothing to do").map((r) => r.ended - r.started).sort((x, y) => x - y) }));
  if (of.some((t) => !t.took.length)) return {};
  const [usually] = spans(of.map((t) => ({ ...t, took: t.took[(t.took.length - 1) >> 1] })), sc), [at_most, last] = spans(of.map((t) => ({ ...t, took: t.took.at(-1) })), sc);
  return { usually, at_most, last };
}
function spans(turns, sc) {
  const free = Array(Math.min(sc.at_once, Math.max(turns.length, 1))).fill(0), busy = {};
  let total = 0, last = 0;
  for (let t = 0; turns.length; ) {
    const i = turns.findIndex((x) => !x.group || !(busy[x.group] > t)), n = free.findIndex((f) => f <= t);
    if (i < 0 || n < 0) {
      t = Math.min(...[...free, ...Object.values(busy)].filter((x) => x > t));
      continue;
    }
    const [{ group, took }] = turns.splice(i, 1), end = t + took;
    [total, last, free[n]] = [Math.max(total, end), t, end + (long(sc.wait) || 0)];
    if (group) busy[group] = end;
  }
  return [total, last];
}
// What a change would do, and more of the schedule called name (try in internal/server/scheduler.go).
function trial(given, ofFreezes, name) {
  const { problems, list } = checked(given), f = frozenBy(ofFreezes), sc = list.find((s) => s.name === name), was = doc.schedules.find((s) => s.name === name), st = STATES[name] || {}, { blocked, paused, skipped } = st, next = [];
  if (problems.push(...f.problems)) return { what: [], problems, warnings: [] };
  const what = changed(doc.schedules, list, f.freezes), all = warnings(list);
  if (!sc) return { what, warnings: [...f.over, ...(name ? [] : all.map((w) => `schedule ${w.of}: ${w.text}`))] };
  for (let t = nextStart(sc, now()); next.length < 4; t = nextStart(sc, t)) if (!(paused?.until && covers(paused, t)) && !freezeAt(t, f.freezes) && !skips(st, t)) next.push(t);
  const { usually, at_most, last } = takes(sc);
  return { what, schedule: sc, next, unblocks: (was && blocked && left(blocked.failed, was, sc).why) || undefined, usually: usually || undefined, at_most: at_most || undefined, warnings: [...f.over, ...all.filter((w) => w.of === name).map((w) => w.text),
    ...agentsOf(sc).filter((a) => held(a, sc.job)).map((a) => {
      const p = a.quarantined ? undefined : pauseOf(a, sc.job), until = p?.until ? when(p.until) : "somebody ends that";
      return p && p !== a.paused ? `${a.name} skips ${sc.job} until ${until}: ${p.by} paused it there` : `${held(a, sc.job, a.name)}, and is skipped until ${until}`;
    }),
    ...(unskips(st, sc) ? [`${skipped.by} had it skip the start on ${when(skipped.start)}, which it does not have any more, so it skips none`] : []),
    ...(was && st.once && was.job !== sc.job ? [`${st.once.by} asked for a run on ${when(st.once.start)}, of the job as it was: that is not made then`] : was && st.once && was.targets.join() !== sc.targets.join() ? [`${st.once.by} asked for a run on ${when(st.once.start)}: that runs on these agents then too`] : []),
    ...(sc.window && last >= open(sc) ? ["going by past runs, it can last longer than the window, and the last agents may not get their turn"] : [])] };
}
// pauseOf is the pause of the agent or of a job on it, whichever is longer, and held what keeps a schedule from the job there (Held.word in internal/server/held.go).
const pauseOf = ({ paused: p, paused_jobs: jobs }, job) => { const q = jobs?.[job]; return q && (!p || (p.until && !(q.until <= p.until))) ? q : p; };
const held = (a, job, it = "it") => { const p = pauseOf(a, job); return a.quarantined ? `${it} is quarantined, by ${a.quarantined.by}` : p ? (p === a.paused ? `${it} is paused, by ${p.by}` : `${job} is paused on ${it}, by ${p.by}`) : ""; };

const clockAt = (day, hhmm) => day + Number(hhmm.slice(0, 2)) * HOUR + Number(hhmm.slice(3)) * MIN;
const open = (sc) => (clockAt(0, sc.window.slice(6)) - clockAt(0, sc.window.slice(0, 5)) + DAY) % DAY; // how long its window is
function nextStart(sc, after) {
  for (let day = Math.floor(after / DAY) * DAY; ; day += DAY) {
    const t = clockAt(day, sc.at || sc.window.slice(0, 5));
    if (t > after && (!sc.days || sc.days.includes(DAYS[new Date(day).getUTCDay()]))) return t;
  }
}
// A pause is for the starts before its end, whenever they are looked at. A schedule may skip one start, and have one that a person asked for at
// a time of their own, which a pause, a freeze or a failure stops that came later: since has whether one did, and whether there was a freeze already.
const covers = (p, t) => !!p && (!p.until || t < p.until), skips = (st, t) => st.skipped?.start === t;
const unskips = (st, sc) => st.skipped?.start > now() && nextStart(sc, st.skipped.start - 1) !== st.skipped.start;
const stopsOnce = ({ once, since, blocked }, freezes) => (!once ? undefined : since.paused ? "paused" : since.failed && blocked ? "blocked" : !since.frozen && freezeAt(once.start, freezes) ? "frozen" : undefined);
// The first start from then on that is in no freeze and is not skipped, and the next one that it makes as things are now.
const past = (sc, t) => { let f; while (freezeAt(t) || skips(stateOf(sc.name), t)) { f ||= freezeAt(t); t = nextStart(sc, t); } return [t, f]; }; // the start, and the first freeze that it goes past
const firstPast = (sc, from) => past(sc, nextStart(sc, from - 1)), will = (sc) => willPast(sc)[0];
const willPast = (sc) => { const { paused: p, next } = stateOf(sc.name), [t, f] = p?.until && covers(p, next) ? firstPast(sc, p.until) : past(sc, next); return [t, freezeAt(now()) || f]; };

// The next start of any schedule, the next end of a pause, or the next freeze: an older wait ends without one.
function wait() {
  const mine = ++plan, all = [...doc.freezes.flatMap((f) => [startOf(f), endOf(f)]).filter((t) => t > now()), ...doc.schedules.flatMap((sc) => { const { next, once, paused } = stateOf(sc.name); return [next, once?.start, paused?.until]; }), ...[...AGENTS.values()].flatMap((a) => [a.paused?.until, ...Object.values(a.paused_jobs || {}).map((p) => p.until)])].filter(Boolean);
  if (all.length) at(Math.min(...all), () => {
    if (mine !== plan || server.away) return;
    due();
    wait();
  });
}
const drop = (a, job) => { const { [job]: _, ...left } = a.paused_jobs; a.paused_jobs = Object.keys(left).length ? left : undefined; }; // the pause of a job
const thawed = new Set(), startOf = (f) => clockTime(f.from + " 00:00"), endOf = (f) => clockTime(new Date(Date.parse(f.to) + DAY).toISOString().slice(0, 10) + " 00:00"); // the freezes whose end Activity has
// due starts the schedules whose time has come, once the pauses that end then have ended.
function due() {
  const LATE = "the Upkeep server was down or busy then, or its clock was set forward", didnt = (sc, start, text) => note({ at: start, kind: "alert", schedule: sc.name, text });
  const ends = (x, text, of) => {
    if (!(x.paused?.until <= now())) return;
    const { until, by, reason } = x.paused;
    x.paused = undefined;
    note({ at: until, kind: "person", text, by, reason, ...of });
  };
  for (const a of AGENTS.values()) {
    ends(a, "had paused the agent until now", { agent: a.name });
    for (const [job, paused] of Object.entries(a.paused_jobs || {})) if (paused.until <= now()) {
      ends({ paused }, `had paused ${job} on the agent until now`, { agent: a.name });
      drop(a, job);
    }
  }
  for (const f of doc.freezes) if (endOf(f) <= now() && !thawed.has(f)) {
    thawed.add(f);
    note({ at: endOf(f), kind: "person", by: CHANGES.find((c) => c.what.some((w) => w.startsWith(`froze ${freezeDays(f)}: `)))?.by || "somebody", text: `had frozen ${freezeDays(f)}, until now`, reason: f.reason });
  }
  for (const sc of doc.schedules) {
    const st = stateOf(sc.name), start = st.next, going = GOING[sc.name]?.run.n;
    if (start <= now()) {
      const late = now() - start >= (sc.window ? open(sc) : MIN + 1), off = st.blocked ? "it is blocked" : late ? LATE : going ? `${srunT(sc.name, going)} still goes on` : "";
      st.next = nextStart(sc, now());
      if (covers(st.paused, start) || skips(st, start) || freezeAt(start)) ; // as a person said
      else if (!off) begin(sc, start);
      else {
        st.missed = { start, why: off };
        if (!st.blocked) didnt(sc, start, `did not start: ${off}`);
      }
    }
    ends(st, "had paused the schedule until now", { schedule: sc.name });
    if (!(st.once?.start <= now())) continue;
    const { once } = st, why = stopsOnce(st), on = GOING[sc.name]?.run.n;
    const off = why ? `${why === "frozen" ? "that day" : "the schedule"} was ${why} after ${once.by} had asked for it` : now() - once.start > MIN ? LATE : on ? `${srunT(sc.name, on)} still went on` : "";
    st.once = undefined;
    if (!off) begin(sc, undefined, once.by, once.reason, { at: once.at, frozen: st.since.frozen });
    else {
      st.missed = { start: once.start, why: off, by: once.by };
      didnt(sc, once.start, `did not make the run that ${once.by} had asked for: ${off}`);
    }
  }
  if (freezeAt(now())) for (const g of Object.values(GOING)) drive(g);
}

// begin starts a run, for its start at from, or by hand: at once, or as somebody asked for it then. A frozen one is made despite a freeze, and
// passed says for Activity what it passes.
function begin(sc, from, by, reason, { at: asked, frozen, passed = "" } = {}) {
  const st = stateOf(sc.name);
  const run = { schedule: sc.name, n: ++st.runs, started: now(), by, reason, asked, frozen: frozen || undefined, from, until: from && sc.window && from + open(sc), settings: sc, notes: empty(sc).length ? empty(sc) : undefined,
    agents: agentsOf(sc).map((a) => ({ agent: a.name, group: called(a.group)?.name, state: "waiting" })) };
  st.last_start = now();
  (SCHED_RUNS[sc.name] ??= []).unshift(run);
  if (by) note({ kind: "person", text: asked ? "had asked for this run at this time" : "ran the schedule now" + passed, by, reason, schedule: sc.name, n: run.n });
  drive((GOING[sc.name] = { run, halt: "", active: new Map(), places: Array(sc.at_once).fill(0), groups: {} })); // active: a turn → its place; and from when each place and group is free
  if (run.until) at(run.until, () => drive(GOING[sc.name]));
  return run;
}

// drive starts the agents of a schedule's run that may start now, and ends the run when each has had its turn.
function drive(g) {
  if (!g || g.run.ended || server.away) return;
  const { run, active } = g, sc = run.settings, t = now();
  if (run.until && t >= run.until) g.halt ||= `the schedule's window closed at ${sc.window.slice(6)}`;
  const freeze = !run.frozen && freezeAt(t);
  if (freeze) g.halt ||= `a freeze began, ${freezeT(freeze)}: ${freeze.reason}`;
  if (g.halt) for (const turn of run.agents) if (turn.state === "waiting") Object.assign(turn, { state: "skipped", note: g.halt });
  for (;;) {
    const busy = new Set([...active.keys()].map((x) => x.group)), turn = run.agents.find((x) => x.state === "waiting" && !(x.group && (busy.has(x.group) || g.groups[x.group] > t)));
    const place = g.places.findIndex((free, i) => free <= t && ![...active.values()].includes(i));
    if (!turn || place < 0) break;
    const a = AGENTS.get(turn.agent), off = held(a, sc.job) || (a.connected ? "" : GONE);
    if (off) {
      Object.assign(turn, { state: "skipped", note: off, ended: t });
      continue;
    }
    Object.assign(turn, { state: "asking", started: t });
    active.set(turn, place);
    at(t + between(0.1, 0.6) * 1000, () => {
      if (turn.state !== "asking" || server.away) return;
      if (!a.connected) return ends(g, turn, "skipped", GONE);
      const got = ask(a, sc.job, `schedule ${run.schedule}${run.by ? (run.asked ? ", asked for by " : ", run now by ") + run.by : ""}`);
      if (got.refused) return ends(g, turn, "refused", got.refused);
      Object.assign(turn, { state: "running", run: got.run.run, born: got.run.started });
      got.run.ends.push((as) => ends(g, turn, as));
      happened();
    });
  }
  if (!active.size && !run.agents.some((x) => x.state === "waiting")) finish(g);
  happened();
}
const GONE = "it is not connected to the Upkeep server";

// An agent that is away for longer than its boot_timeout during its turn is lost for the schedule.
function misses(a) {
  const { went } = a;
  at(went + BOOT_TIMEOUT, () => {
    if (a.connected || a.went !== went || server.away) return;
    for (const g of Object.values(GOING)) {
      const turn = [...g.active.keys()].find((x) => x.agent === a.name && x.state === "running");
      if (turn) ends(g, turn, "lost", `it has not been connected to the Upkeep server since ${new Date(went).toISOString().slice(11, 19)}, longer than its boot_timeout of ${goes(BOOT_TIMEOUT)}, while it ran ${turn.run}: ` +
        "it may not be back from its reboot, or it may be cut off. Its run goes on on the machine, and when it succeeds there, the schedule goes on");
    }
  });
}

const FAILED = ["failed", "blocked", "lost"], PASSED = ["succeeded", "nothing to do", "reboot pending"], STAYS = ["failed", "blocked"]; // STAYS: as an agent's last run, until its job passes
function ends(g, turn, state, said) {
  if (!g.active.has(turn)) return; // it was lost, and its run has ended all the same
  const { run } = g, sc = run.settings, free = now() + (turn.run || state === "lost" ? long(sc.wait) || 0 : 0);
  Object.assign(turn, { state, note: said, ended: now() });
  g.places[g.active.get(turn)] = free;
  g.active.delete(turn);
  if (turn.group) g.groups[turn.group] = free;
  if (FAILED.includes(state) && sc.stop_on_failure) {
    g.halt ||= `${turn.agent} failed`;
    // One that failed and did not change the machine, of a job with a step that needs the lease there, leaves the schedule free.
    const a = AGENTS.get(turn.agent), spared = state === "failed" && needs(a, sc.job) && runOf(a, turn.run)?.changed === false;
    if (spared) turn.note = "the run did not change the machine, so " + (stateOf(run.schedule).blocked ? "this failure does not block the schedule" : "the schedule is not blocked, and tries again at its next run");
    else block(run, { agent: turn.agent, run: turn.run, why: state === "lost" ? said : `${turn.run} failed${state === "blocked" ? ", and blocked the agent" : ""}` });
  }
  drive(g);
  if (free > now()) at(free, () => drive(g));
}
function finish({ run }) {
  const passed = run.agents.filter((t) => PASSED.includes(t.state)).length, rest = run.agents.filter((t) => !PASSED.includes(t.state));
  run.ended = now();
  run.result = rest.some((t) => FAILED.includes(t.state)) ? "failed" : run.stopped ? "stopped" : rest.length || run.notes || !passed ? "incomplete" : "succeeded";
  run.summary = [`${passed} of ${run.agents.length} agents passed`, rest.map((t) => `${t.agent} ${t.state}`).join(", "), ...(run.notes || [])].filter(Boolean).join("; ");
  delete GOING[run.schedule];
  note({ kind: "run", text: run.summary, by: run.by, schedule: run.schedule, n: run.n, result: run.result });
}

// A failure blocks its schedule until the job has succeeded on the agent, or a person resumes the schedule anyway.
function block(run, failure) {
  const st = stateOf(run.schedule);
  if (doc.schedules.find((sc) => sc.name === run.schedule)?.job !== run.settings.job) return; // removed, or another one now
  if (st.once) st.since.failed = true;
  if (!st.blocked) {
    st.blocked = { at: now(), run: run.n, failed: [] };
    note({ kind: "alert", text: "blocked: " + failure.why, agent: failure.agent, run: failure.run, schedule: run.schedule, n: run.n });
  }
  if (!st.blocked.failed.some((f) => f.agent === failure.agent)) st.blocked = { ...st.blocked, failed: [...st.blocked.failed, failure] };
}
function succeeded(r) {
  for (const sc of doc.schedules) {
    const st = stateOf(sc.name), still = st.blocked?.failed.filter((f) => f.agent !== r.agent || r.started < runOf(AGENTS.get(f.agent), f.run)?.started);
    if (sc.job !== r.job || !st.blocked || still.length === st.blocked.failed.length) continue;
    st.blocked = still.length ? { ...st.blocked, failed: still } : null;
    if (!st.blocked) note({ kind: "alert", text: "no longer blocked: the job succeeded", agent: r.agent, run: r.run, schedule: sc.name });
  }
}

const untilT = (until) => (until ? " until " + when(until) : "");
function pause(name, by, reason, until) {
  const st = stateOf(name);
  st.paused = { at: now(), by, reason, until };
  if (st.once) st.since.paused = covers(st.paused, st.once.start);
  note({ kind: "person", text: "paused the schedule" + untilT(until), by, reason, schedule: name });
  wait();
}
const failedOn = (st) => st.blocked.failed.map((f) => f.agent).join(", ");
function resumeAnyway(name, by, reason) {
  note({ kind: "person", text: `resumed the schedule anyway, blocked by ${failedOn(stateOf(name))}`, by, reason, schedule: name });
  stateOf(name).blocked = null;
}
function runNow(host, job, by, reason, passed = "") {
  const a = agent(host), got = ask(a, job, by);
  note({ kind: "person", text: got.refused ? `asked for ${job}${passed}, which the agent refused: ${got.refused}` : "asked for a run" + passed, by, reason, agent: a.name, run: got.run?.run, result: got.refused && "refused" });
  return got;
}

// ---------- 13 weeks of history, and today ----------

const day = (n) => DAYS[(new Date(START).getUTCDay() + n + 7) % 7], hosts = (names) => names.split(" ").map((h) => h + DOMAIN);
const ago = (days, hhmm, f) => at(clockAt(today - days * DAY, hhmm), f); // so many days ago, at that time
const afterPatch = (host, what) => { const { trouble } = agent(host); trouble.afterPatch = () => { delete trouble.afterPatch; Object.assign(trouble, what); }; };
const wrong = (host, what, hours) => { const { trouble } = agent(host); Object.assign(trouble, what); at(now() + hours * HOUR, () => { for (const k of Object.keys(what)) delete trouble[k]; }); };

ago(92, "09:00", () => {
  for (const a of AGENTS.values()) Object.assign(a, { looked: now(), booted: now() - 2 * DAY });
  starts();
});
for (const [weeks, by, reason, sc] of [
  [13, "deploy", "", { name: "find-updates", job: "find-updates", at: "06:00", at_once: 4, stop_on_failure: false,
    targets: ["group:lb", "group:ldap", "group:db", "group:cluster", "group:worker", ...hosts("upkeep01 ci01 home01 app01 game01 media01 chat01 backup01 storage01")] }],
  [12, "deploy", "", { name: "tools", job: "patch", targets: hosts("ci01 home01"), days: [day(-1)], window: "01:00-02:00" }],
  [12, "deploy", "", { name: "upkeep-server", job: "patch", targets: hosts("upkeep01"), days: [day(-1)], at: "05:00" }],
  [11, "deploy", "", { name: "apps", job: "patch", targets: hosts("app01 chat01 game01 media01 backup01"), days: [day(0)], window: "02:00-05:00" }],
  [9, "deploy", "", { name: "lb-ldap", job: "patch", targets: ["group:lb", "group:ldap"], days: [day(1)], window: "02:00-04:00", at_once: 2 }],
  [8, "alice", "the new database pair", { name: "db", job: "patch", targets: ["group:db"], days: [day(0)], window: "02:00-04:00", wait: "10m" }],
  [7, "deploy", "", { name: "k3s", job: "patch", targets: hosts("k3s01 k3s02 k3s03"), days: [day(2)], window: "02:00-05:00" }],
  [7, "deploy", "", { name: "storage", job: "patch", targets: hosts("ceph01 ceph02 ceph03 storage01"), days: [day(5)], window: "03:00-06:00" }],
  [6, "bob", "the new workers", { name: "worker", job: "patch", targets: ["group:worker"], days: [day(0), day(3)], at: "02:00", wait: "10m" }],
]) ago(weeks * 7 + 1, "16:00", () => save(by, reason || `schedules.yaml in Git at ${hex(7)}`, replaced(sc)));

ago(5, "14:00", () => save("alice", "the office moves", doc.schedules, [{ from: dayOf(today + 20 * DAY), to: dayOf(today + 22 * DAY), reason: "the office moves" }]));

ago(49, "01:59", () => wrong("game01", { unit: "gameserver.service" }, 3));
ago(49, "10:12", () => runNow("game01", "patch", "alice", "the game server runs again"));
ago(41, "01:59", () => wrong("ldap02", { boot: 660 }, 3));
ago(40, "23:00", () => away(agent("k3s02"), 3));
ago(30, "17:00", () => runNow("k3s01", "reboot", "bob", "try the drain before the k3s schedule"));
ago(28, "01:59", () => afterPatch("backup01", { lock: 2 }));
ago(21, "01:59", () => wrong("db01", { behind: true }, 1));
ago(21, "08:31", () => hand(agent("db02"), "take", "alice as root")); // db01 still has it, blocked
ago(21, "08:52", () => goOn(agent("db01"), "alice as root"));
ago(21, "09:14", () => hand(agent("db02"), "take", "alice as root"));
ago(21, "09:47", () => hand(agent("db02"), "release", "alice as root"));
ago(20, "13:00", () => runNow("game01", "reboot", "alice", "the game server is stuck"));
ago(20, "01:59", () => wrong("ldap01", { replication: true }, 2));
ago(19, "01:59", () => wrong("k3s02", { budget: true }, 3));
ago(19, "08:31", () => goOn(agent("k3s02"), "bob as root"));
ago(17, "15:24", () => away(agent("game01"), 7));
ago(14, "01:59", () => wrong("wrk04", { unit: "worker.service" }, 1));
ago(14, "09:36", () => runNow("wrk04", "patch", "bob", "the worker runs again"));
ago(9, "02:59", () => wrong("storage01", { resilver: true }, 5));
ago(9, "14:36", () => save("alice", "Ceph takes longer since the new disks", replaced({ ...doc.schedules.find((s) => s.name === "storage"), window: "03:00-07:00" })));
ago(7, "01:59", () => afterPatch("backup01", { lock: Infinity }));
ago(6, "09:18", () => resumeAnyway("apps", "alice", "the repair of backup01 takes days; patch the others"));
ago(5, "12:12", () => away(agent("home01"), 12));
ago(3, "16:30", () => runNow("home01", "reboot", "bob", "its integrations hang"));
ago(2, "02:59", () => wrong("ceph02", { heals: 380 }, 5));
ago(2, "12:00", () => runNow("ldap01", "find-updates", "bob", "is the openssl fix out?"));
ago(2, "16:18", () => runNow("media01", "patch", "alice", "openssl security fix"));
ago(1, "15:12", () => pause("storage", "alice", "new disks in ceph02 this week", clockAt(today + 6 * DAY, "08:00")));
function away(a, minutes) { // its network is gone
  a.cut = true;
  drops(a, "disconnected");
  at(now() + minutes * MIN, () => {
    a.cut = false;
    comes(a);
  });
}
runTo(START - 1);
opened = performance.now();

// From here on it goes by the clock.
function live() {
  runTo(now());
  clearTimeout(timer);
  timer = setTimeout(live, Math.min(Math.max((ahead[0]?.[0] ?? Infinity) - now(), 0) / rate, HOUR));
}

// ---------- the API ----------

const no = (status, error) => Object.assign(new Error(error), { status });
const latest = (runs) => [...runs].reverse();

// The steps that a run came to, by what the agent said of them (stepsOf in internal/server/detail.go).
function stepsOf(messages) {
  const steps = [];
  for (const m of messages) {
    const last = steps.at(-1);
    if (m.command) continue;
    if (last && !last.to && (!m.step || m.step !== last.name)) last.to = m.at;
    if (!m.step) continue;
    if (last?.name === m.step) Object.assign(last, { to: undefined, bad: m.bad });
    else steps.push({ name: m.step, from: m.at, bad: m.bad });
  }
  return steps;
}
const summary = (r) => r.facts.findLast((f) => f.key === "summary")?.value;
// Whether a run of the job that began after the one of a fact passed without it.
const oldFact = (a, f) => a.runs.some((r) => r.job === f.job && PASSED.includes(r.result) && r.started > a.runs.find((x) => x.run === f.run).started) || undefined;
const short = ({ run, job, started, ended, result }) => ({ run, job, started, ended, result });
const full = (r) => ({ ...short(r), agent: r.agent, by: r.by, text: r.text, steps: stepsOf(r.messages), summary: summary(r), lease_taken: r.leaseTaken, lease_over: r.leaseOver });

// The lists that have the latest first (internal/server/older.go). A thing in one stands at [its time, 0 for an entry, 1 for a run or
// 2 for a change of the schedules, and its number, or a run's agent and name].
const runPlace = (r, time = r.ended || r.started) => [time, 1, r.agent, r.run];
const abc = (x, y) => (x < y ? -1 : x > y ? 1 : 0);
const orderOf = ([a, of, ...x], [b, to, ...y]) => b - a || of - to || (of === 1 ? abc(x[0], y[0]) || abc(x[1], y[1]) : y[0] - x[0]);
const RESULTS = ["succeeded", "nothing to do", "reboot pending", "failed", "blocked", "lost", "deferred", "aborted", "refused", "incomplete", "stopped", "unknown"];
function placeOf(text) {
  const [, at, of, id] = /^(\d{1,18})(?:\.([012])\.(.+))?$/.exec(text) || [];
  if (!at || at > 1e15 || (of !== "1" && at < 1e12) || (of && (of === "1" ? !/^[^/]*\/.+$/.test(id) : !(/^\d+$/.test(id) && id > 0)))) throw no(400, "before is what an earlier answer said as more, or a time in Unix milliseconds");
  return !of ? [at - 1, -1] : [+at, +of, ...(of === "1" ? id.split("/") : [+id])];
}
// part is what comes after ?before= of things [place, what the answer has of it, whose], at most limit, and of one agent at most ofOne in 24 hours.
function part(all, q, limit, ofOne) {
  const after = q.get("before") && placeOf(q.get("before")), L = all.filter(([p]) => !after || orderOf(after, p) < 0).sort(([x], [y]) => orderOf(x, y)), n = {}, some = [], left = {};
  let over = [];
  for (const x of L) {
    if (some.length === limit) break;
    const day = `${x[2]} ${Math.floor((L[0][0][0] - x[0][0]) / DAY)}`;
    if (x[2] && (n[day] = (n[day] || 0) + 1) > ofOne) {
      over.push(x);
      continue;
    }
    for (const [, , who] of over) left[who.split(" ")[0]] = (left[who.split(" ")[0]] || 0) + 1;
    over = [];
    some.push(x);
  }
  some.push(...over.slice(0, limit - some.length)); // there is nothing behind them to hide
  const last = some.at(-1)?.[0], [at, of, ...id] = last || [];
  return { list: some.map((x) => x[1]), more: last && orderOf(L.at(-1)[0], last) > 0 ? [at, of, id.join("/")].join(".") : undefined, left_out: Object.keys(left).length ? left : undefined };
}
// endedAs says whether something ended with one of ?result=.
function endedAs(q) {
  const only = q.get("result")?.split(",");
  if (only?.some((r) => !RESULTS.includes(r))) throw no(400, `result is one or more of ${RESULTS.join(", ")}, with commas between them`);
  return (x) => !only || only.includes(x.result) || (!!x.result && only.includes("unknown") && !RESULTS.includes(x.result));
}
function runsIn(runs, q, limit, ofOne, form) {
  const n = q.get("number");
  if (n && !/^[1-9]\d{0,18}(\.[1-9]\d{0,8})?$/.test(n)) throw no(400, "number is a run's, such as 55");
  if (n) runs = runs.filter((r) => (r.run.slice(r.job.length + 1) + ".").startsWith(n + "."));
  const { list, ...more } = part(runs.filter(endedAs(q)).map((r) => [runPlace(r, r.started), r, r.agent]), q, limit, ofOne);
  return { runs: list.map(form), ...more };
}

// How a connection that is gone looks: down for the reboot that it asked for, until its boot_timeout has passed.
const downFor = (a) => !a.quarantined && !a.connected && a.said?.rebooting && now() < a.said.rebooting + BOOT_TIMEOUT;

// What an agent's turn would be, if a run of the job started now (turn in internal/server/ahead.go). No agent here has a remote_limit, or
// is older than the server.
function turnNow(a, job) {
  const is = (turn, why, text, from) => ({ turn, why, text, from }), needed = needs(a, job), many = tooMany(a, job);
  const p = pauseOf(a, job);
  if (held(a, job)) return is("skipped", ...(a.quarantined ? ["quarantined", "quarantined by " + a.quarantined.by] : p === a.paused ? ["paused", "paused by " + p.by] : ["job paused", `${job} paused by ${p.by}`]));
  if (!a.connected) return is("skipped", "away", "not connected" + (downFor(a) ? ": rebooting" : ""));
  if (a.running) return is("refused", "busy", `busy with ${title(a.running.run)} now`);
  if (!a.jobs[job]) return is("refused", "no job", `no job ${job} in the config`);
  if (needed && a.blocked.length) return is("refused", "blocked", "blocked by " + title(a.blocked[0].run));
  if (needed && byHand(a.lease)) return is("refused", "by hand", "root has the lease, to work on the machine by hand");
  if (many) return is("refused", "many starts", "the Upkeep server has started as many runs in the last hour as an agent takes", many);
  if (!needed || !a.group) return is("runs");
  if (differ(a.group)) return is("no lease", "differs", `no lease: the members of group ${a.group} have different configs`);
  const o = others(a).find((x) => x.quarantined || !x.connected || x.lease?.held);
  return o ? is("no lease", "member", `no lease while ${o.name} ${o.quarantined ? "is quarantined" : !o.connected ? "is not connected" : o.blocked.length ? "is blocked" : byHand(o.lease) ? "has it, for root to work there by hand" : "has it for " + title(o.lease.run)}`) : is("runs");
}
// Which of the schedule's days or its window now is not in.
function outside(sc) {
  const day = (t) => !sc.days || sc.days.includes(DAYS[new Date(t).getUTCDay()]);
  if (!sc.window) return day(now()) ? undefined : "days";
  const starts = [0, 1].map((n) => clockAt((Math.floor(now() / DAY) - n) * DAY, sc.window.slice(0, 5))).filter((t) => t <= now() && now() < t + open(sc)); // it may go over midnight
  return !starts.length ? "window" : starts.some(day) ? undefined : "days";
}
// The starts of the next seven days, and which are likely to be in each other's way (apiComing in internal/server/ahead.go).
function coming() {
  const all = [], on = {}, few = (L) => (L.length > 5 ? [L.slice(0, 4), L.length - 4] : [L.length ? L : undefined]);
  const both = (A, j, B, k) => { // what two runs have in common, of the jobs j and k
    const agents = B.filter((a) => A.includes(a)).map((a) => a.name).sort(), groups = [...new Set(B.filter((a) => !A.includes(a) && a.group && needs(a, k) && A.some((x) => x.group === a.group && needs(x, j))).map((a) => a.group))].sort();
    if (!agents.length && !groups.length) return null;
    const [some, more_agents] = few(agents), [of, more_groups] = few(groups);
    return { agents: some, more_agents, groups: of, more_groups };
  };
  const goes = Object.values(GOING).map(({ run }) => ({ schedule: run.schedule, at: run.started, run: run.n, job: run.settings.job, on: run.agents.filter((t) => !t.ended).map((t) => AGENTS.get(t.agent)), usually: takes(run.settings).usually || 0 }));
  for (const sc of doc.schedules) {
    const st = stateOf(sc.name), { usually, at_most, last } = takes(sc), agents = (on[sc.name] = agentsOf(sc)), { once } = st;
    for (let t = nextStart(sc, (st.next || now() + 1) - 1); t < now() + 7 * DAY; t = nextStart(sc, t)) {
      const ends = sc.window ? t + open(sc) : undefined, cold = Math.min(...doc.freezes.map(startOf).filter((x) => x > t)), freeze = cold < (ends || t + last + 1) || undefined, until = freeze ? cold : ends; // as in apiComing
      all.push({ schedule: sc.name, job: sc.job, at: t, until, freeze, agents: agents.length, usually: usually || undefined, off: covers(st.paused, t) ? "paused" : freezeAt(t) ? "frozen" : st.blocked ? "blocked" : skips(st, t) ? "skipped" : undefined, ...(until && last >= until - t ? { late: true, most: at_most } : {}) });
    }
    if (once?.start < now() + 7 * DAY) all.push({ schedule: sc.name, job: sc.job, at: once.start, agents: agents.length, usually: usually || undefined, off: stopsOnce(st), by: once.by }); // of two at the same time its own is made
  }
  all.sort((a, b) => a.at - b.at);
  all.forEach((c, i) => {
    if (c.off) return;
    const with_ = (x) => { const o = x.schedule === c.schedule ? {} : both(x.on || on[x.schedule], x.job, on[c.schedule], c.job); return o ? [{ schedule: x.schedule, at: x.at, run: x.run, ...o }] : []; };
    const L = [...goes.filter((g) => c.at < g.at + g.usually), ...all.slice(0, i).filter((was) => !was.off && (was.at === c.at || was.at + (was.usually || 0) > c.at))].flatMap(with_);
    [c.overlaps, c.more_overlaps] = few(L);
  });
  return { time_zone: zone, days: 7, starts: all };
}

function agentInfo(a) {
  const said = a.connected ? a : a.said, latest = a.runs.at(-1), running = latest && !latest.result ? latest : undefined, decided = {}, ended = {}; // of each job, the last run that passed or stays, and the last that ended
  for (const r of a.runs) if (r.result) (STAYS.includes(r.result) || PASSED.includes(r.result) ? [decided, ended] : [ended]).forEach((of) => { of[r.job] = r; });
  const leased = Object.keys(a.jobs).filter((j) => needs(a, j)), done = a.runs.filter((r) => r.result && leased.includes(r.job)).reverse(), change = done.find((r) => r.changed ?? ["succeeded", "reboot pending", "blocked"].includes(r.result)), idle = done.find((r) => r === change || PASSED.includes(r.result));
  const newest = (of) => Object.values(of).sort((x, y) => y.started - x.started), past = (r) => r.job === "lease" && STAYS.includes(r.result) && said && !byHand(said.lease); // as in (*Server).last
  const last = newest(decided).find((r) => STAYS.includes(r.result) && !past(r)) || newest(ended).find((r) => !past(r));
  const { quarantined, paused } = a, away = !quarantined && !a.connected, down = downFor(a);
  const status = quarantined ? "quarantined" : down ? "down" : away ? "lost" : a.blocked.length ? "blocked" : differ(a.group) ? "config differs" : running ? "running" : a.reboot ? "reboot pending" : paused ? "paused" : "online";
  return {
    name: a.name, connected: a.connected, connected_since: a.connected ? a.came : undefined, group: a.group, version: VERSION, jobs: Object.keys(a.jobs), lease_jobs: leased.length ? leased : undefined, next: nextOf(a), status, differs_in: status === "config differs" ? a.group : undefined,
    running: running ? { ...full(running), agent: undefined } : undefined, last: last && short(last), last_change: change && short(change), nothing_to_do: idle && idle !== change ? short(idle) : undefined, last_out: a.lastOut, down_since: down ? said.rebooting : undefined, lost_since: away && !down ? a.went : undefined,
    said_at: !a.connected ? said?.at : undefined, blocked: said?.blocked.length ? said.blocked : undefined, reboot: said?.reboot ? { ...said.reboot, window: a.window } : undefined, lease: said?.lease ? (({ run, held, since, waits, checks }) => ({ run, held, since, waits, checks }))(said.lease) : undefined, paused, paused_jobs: a.paused_jobs, quarantined,
    key: a.key && { hash: a.key.hash, since: a.key.since, out: a.key.out, before: !!a.quarantined && a.key === a.before || undefined, newer: newerOf(a) }, no_key: a.keyless || undefined, refused: a.keyless && !a.down && !a.cut && !a.quarantined && !server.away ? { name: a.name, from: "192.0.2.22", why: NO_KEY, at: now() - ((now() - a.went) % 30_000), times: Math.min(120, 1 + Math.floor((now() - a.went) / 30_000)) } : undefined,
  };
}
// What the members of a group say of it, if they do not agree. One that is quarantined counts for nothing.
function differ(name) {
  const of = GROUPS[name]?.members.map((m) => AGENTS.get(m)).filter((a) => !a.quarantined) || [];
  return of.some((a) => a.edited !== of[0].edited) ? of.map((a) => { const { members, peer, shared } = groupOf(a); return { agent: a.name, group: name, members, peer_check: argvs(peer), shared_check: argvs(shared) }; }) : undefined;
}
const argvs = (list) => list.map((c) => c.join(" "));
// When the schedules next start its jobs: the one in which it waits now, then the soonest, and last those that are off.
function nextOf(a) {
  const next = [], lease = (job) => a.jobs[job]?.some((s) => s.lease) || undefined;
  for (const sc of doc.schedules) {
    const st = stateOf(sc.name), run = GOING[sc.name]?.run, stays = (p) => p && !p.until, waits = run && !a.quarantined && !stays(pauseOf(a, run.settings.job)) && run.agents.some((t) => t.agent === a.name && t.state === "waiting") ? run.n : undefined;
    const mine = agentsOf(sc).includes(a), other = waits && (!mine || run.settings.job !== sc.job); // it keeps the job and the agents that it began with
    const p = pauseOf(a, sc.job), is = a.quarantined ? "agent quarantined" : stays(p) ? (p === a.paused ? "agent" : "job") + " paused" : "", own = is || (st.blocked ? "blocked" : st.paused && !st.paused.until ? "paused" : undefined);
    const [start, over] = own ? [Infinity] : covers(p, will(sc)) ? firstPast(sc, p.until) : willPast(sc), frozen = over || freezeAt(now()), once = st.once && !is && !stopsOnce(st) && !covers(p, st.once.start) ? st.once.start : Infinity;
    const next1 = Math.min(start, once), off = next1 < Infinity ? undefined : own;
    if (other) next.push({ schedule: sc.name, job: run.settings.job, lease: lease(run.settings.job), waits });
    if (mine) next.push({ schedule: sc.name, job: sc.job, lease: lease(sc.job), at: off ? undefined : next1, frozen: (!!frozen && start <= once) || undefined, off, waits: other ? undefined : waits });
  }
  const rank = (n) => (n.waits ? 0 : n.at || Infinity);
  return next.length ? next.sort((x, y) => (rank(x) === rank(y) ? 0 : rank(x) - rank(y))) : undefined;
}

function config(a) {
  const g = groupOf(a);
  return {
    group: a.group, members: g?.members, boot_timeout: goes(BOOT_TIMEOUT), reboot_window: a.window, time_zone: "UTC", version: VERSION, heard: a.heard, file: yaml(a), file_sha256: hashed(yaml(a)), peer_check: g && argvs(g.peer), shared_check: g && argvs(g.shared),
    jobs: Object.entries(a.jobs).map(([name, steps]) => {
      return { name, remote: true, lease: steps.some((s) => s.lease), reboot: steps.some((s) => s.reboot), steps: steps.map((s) => ({ name: s.name, lease: s.lease, reboot: s.reboot })) };
    }),
  };
}

function activity(q) {
  const kind = q.get("kind"), a = q.get("agent") && known(q.get("agent")), ended = endedAs(q);
  if (kind && !["person", "run", "connection", "alert"].includes(kind)) throw no(400, "kind is one of person, run, connection, alert, or left out for all");
  const apart = !a && !q.get("result") && new Set(Object.values(SCHED_RUNS).flat().filter((r) => r.ended).flatMap((r) => r.agents.filter((t) => PASSED.includes(t.state)).map((t) => t.agent + "/" + t.run)));
  const back = {}, all = latest(ENTRIES.map((e, id) => [[e.at, 0, id], e])).filter(([, e]) => {
    if ((a && e.agent !== a.name) || (e.kind === "start" && !a) || (kind && kind !== (e.kind === "start" ? "connection" : e.kind)) || !ended(e)) return false;
    if (a || !e.agent || e.kind !== "connection") return true;
    const drop = back[e.agent] && e.text === "disconnected"; // it was soon back
    back[e.agent] = e.away < MIN;
    return !drop;
  }).map(([p, e]) => [p, e.kind === "start" ? { ...e, kind: "connection" } : e, e.agent && e.kind === "connection" && e.agent + " connection"]);
  if (!kind || kind === "run") for (const r of (a ? a.runs : RUNS).filter((r) => ended(r) && !(apart && PASSED.includes(r.result) && apart.has(r.agent + "/" + r.run)))) all.push([runPlace(r), { at: r.ended || r.started, kind: "run", text: r.text, by: r.by, agent: r.agent, run: r.run, result: r.result, summary: summary(r) }, r.agent + " run"]);
  if (!a && !q.get("result") && (!kind || kind === "person")) all.push(...CHANGES.map((c) => [[c.at, 2, c.revision], { at: c.at, kind: "person", by: c.by, reason: c.reason, text: c.what.join("; ") }]));
  const { list, ...more } = part(all, q, 200, a ? Infinity : 50);
  return { time_zone: zone, entries: list, ...more };
}

function find(q) {
  q = q.trim().toLowerCase();
  const bytes = new TextEncoder().encode(q).length, of = {}, runs = [];
  if (bytes < 3 || bytes > 200) throw no(400, "q is what to look for in the output, of 3 to 200 bytes");
  for (const r of latest(RUNS)) {
    const line = (of[r.agent] || 0) < 3 && r.messages.find((m) => m.command && m.text.toLowerCase().includes(q))?.text;
    if (!line) continue;
    of[r.agent] = (of[r.agent] || 0) + 1;
    const from = Math.max(0, line.toLowerCase().indexOf(q) - 40);
    if (runs.push({ agent: r.agent, run: r.run, job: r.job, started: r.started, text: line.slice(from, from + 160).trim().replace(/\s+/g, " ") }) === 8) break;
  }
  return { runs };
}

function known(name) {
  const a = AGENTS.get(name);
  if (!a) throw no(404, `${name} is not in the Upkeep server's list of machines`);
  return a;
}
function knownRun(name, run) {
  const r = runOf(known(name), run);
  if (!r) throw no(404, `the Upkeep server has no run ${run} of ${name}`);
  return r;
}
const RUN = /^[a-z][a-z0-9-]{0,62}-[1-9]\d{0,18}(\.[1-9]\d{0,8})?$/;
function schedRuns(name) {
  if (!NAME.test(name)) throw no(404, `${name} is not a schedule's name`);
  if (!SCHED_RUNS[name] && !doc.schedules.some((sc) => sc.name === name)) throw no(404, `there is no schedule ${name}, and it has no runs`);
  return SCHED_RUNS[name] || [];
}
const notPassed = (run) => { const L = run.agents.filter((t) => !PASSED.includes(t.state)).map(({ agent, state }) => ({ agent, state })); return L.length ? L : undefined; };
function status({ name }) {
  const st = stateOf(name), last = SCHED_RUNS[name]?.find((r) => r.ended);
  return { name, paused: st.paused, blocked: st.blocked || undefined, missed: st.missed, frozen: st.next && willPast(doc.schedules.find((sc) => sc.name === name))[1], next: will(doc.schedules.find((sc) => sc.name === name)), skipped: st.skipped?.start > now() ? st.skipped : undefined, once: st.once, once_off: stopsOnce(st), going: GOING[name]?.run.n, going_since: GOING[name]?.run.started, runs: st.runs, last_start: st.last_start,
    last: last && { n: last.n, ended: last.ended, result: last.result, summary: last.summary, not_passed: notPassed(last) } };
}

const YOU = "visitor", person = { role: "operator" }, ROLES = { viewer: 0, operator: 1, admin: 2 };

function jobIn(q) {
  const job = q.get("job");
  if (job && !NAME.test(job)) throw no(400, `${quoted(job)} is not a job's name`);
  return job;
}

// A new machine whose line nobody has given the server yet. It tries every 30 seconds.
const aboutList = () => ({ refused: server.away ? undefined : [{ name: "chat03" + DOMAIN, from: "192.0.2.43", why: "it is not in the list of machines", at: now() - ((now() - server.started) % 30e3), times: 120 }] });

// What the server answers to each GET: q is the query, and then what is in the path.
const ANSWERS = {
  "/me": () => ({ name: YOU, role: person.role, via: "sign-in", until: now() + 12 * HOUR, changes: person.role !== "viewer", second_factor: false }),
  "/server": () => ({ ...aboutList(), name: server.name, version: VERSION, started: server.started, time_zone: zone, agents: AGENTS.size, connected: [...AGENTS.values()].filter((a) => a.connected).length,
    people_certificate_until: START + 61 * DAY, schedules: doc.schedules.length, revision: doc.revision }),
  "/agents": (q) => {
    const job = jobIn(q), all = [...AGENTS.values()].sort((a, b) => (a.name < b.name ? -1 : 1)), without = job ? all.filter((a) => !a.jobs[job]).map((a) => a.name) : [];
    const agents = all.filter((a) => !without.includes(a.name)).map((a) => {
      const { last, last_change, nothing_to_do, next, ...info } = agentInfo(a);
      if (!job) return { ...info, last, last_change, nothing_to_do, next };
      const runs = a.runs.filter((r) => r.job === job && r.result), of = [runs.at(-1), runs.findLast((r) => ["succeeded", "nothing to do"].includes(r.result))].map((r) => r && short(r));
      const [one, success] = of, left = next?.filter((n) => n.job === job);
      return { ...info, last: one, last_success: success, last_reboot: one?.result !== "reboot pending" ? undefined : info.reboot?.since <= one.ended ? "waits" : "done", next: left?.length ? left : undefined };
    });
    return { ...aboutList(), agents, job: job || undefined, without: without.length ? without : undefined };
  },
  "/groups": () => ({ groups: groups().map(({ name, members }) => ({ name, members, differ: differ(name) })) }),
  "/facts": () => {
    const each = (what) => Object.fromEntries([...AGENTS.values()].map((a) => [a.name, Object.fromEntries(Object.entries(a.facts).map(([job, f]) => [job, Object.fromEntries(Object.values(f).map((x) => [x.key, what(a, x)]))]))]));
    return { agents: each((a, x) => x.value), from: each((a, x) => ({ run: x.run, at: x.at, old: oldFact(a, x) })) };
  },
  "/runs": (q) => {
    return runsIn(RUNS, q, 300, 150, (r) => ({ agent: r.agent, ...short(r) }));
  },
  "/find": (q) => find(q.get("q") || ""),
  "/activity": activity,
  "/agents/{agent}/config": (q, name) => config(known(name)),
  "/agents/{agent}/facts": (q, name) => ({ facts: Object.values(known(name).facts).flatMap(Object.values).sort((a, b) => (a.job + " " + a.key < b.job + " " + b.key ? -1 : 1)).map((f) => ({ ...f, old: oldFact(known(name), f) })) }),
  "/agents/{agent}/jobs/{job}/facts/{key}": (q, name, job, key) => {
    if (!/^[a-z][a-z0-9-]{0,62}$/.test(job) || !/^[a-z][a-z0-9_.]{0,63}$/.test(key)) throw no(400, `"${job}" is not a job's name, or "${key}" is not a fact's`);
    const L = known(name).runs.filter((r) => r.job === job && r.facts.some((f) => f.key === key)).sort((x, y) => orderOf(runPlace(x, x.started), runPlace(y, y.started)));
    const { list, more } = part(L.map((r) => [runPlace(r, r.started), { run: r.run, started: r.started, values: r.facts.filter((f) => f.key === key).map(({ step, value }) => ({ step, value })) }]), q, 200);
    return { values: list, more };
  },
  "/agents/{agent}/runs": (q, name) => {
    const n = {}, job = jobIn(q), each = Number(q.get("each")), runs = known(name).runs.filter((r) => !job || r.job === job);
    for (const x of ["before", "result", "number"]) if (each && q.has(x)) throw no(400, "each gives the latest runs of each job, so it does not go with " + x);
    return each ? { runs: latest(runs).filter((r) => (n[r.job] = (n[r.job] || 0) + 1) <= each).map(full) } : runsIn(runs, q, 200, Infinity, full);
  },
  "/agents/{agent}/runs/{run}": (q, name, run) => {
    const r = knownRun(name, run), L = known(name).runs.filter((x) => x.job === r.job).sort((x, y) => orderOf(runPlace(x, x.started), runPlace(y, y.started))), i = L.indexOf(r);
    return { run: full(r), older: L[i + 1]?.run, newer: L[i - 1]?.run, schedule_run: ((x) => x && { schedule: x.schedule, n: x.n })(Object.values(SCHED_RUNS).flat().find((x) => x.agents.some((t) => t.agent === name && t.run === run))) };
  },
  "/agents/{agent}/runs/{run}/facts": (q, name, run) => ({ facts: factsBy(knownRun(name, run).facts) }),
  "/agents/{agent}/runs/{run}/config": (q, name, run) => {
    const a = known(name), r = knownRun(name, run), is = versionAt(a, r.started), good = ["succeeded", "nothing to do", "reboot pending"], than = (v) => (v.sha256 === is.sha256 ? { ...v, file: undefined } : v);
    const p = r.result && !good.includes(r.result) && a.runs.findLast((x) => x.job === r.job && x.started < r.started && good.includes(x.result));
    return { ...is, now: { ...than(versionAt(a, now())), heard: a.heard }, passed: p ? { run: p.run, ...than(versionAt(a, p.started)) } : undefined };
  },
  "/schedules": () => ({ revision: doc.revision, time_zone: zone, schedules: doc.schedules, freezes: doc.freezes.filter((f) => f.to >= dayOf(now())), frozen: freezeAt(now()), warnings: warnings(doc.schedules).map((w) => `schedule ${w.of}: ${w.text}`),
    status: [...doc.schedules.map(status), ...Object.values(GOING).filter((g) => !doc.schedules.some((sc) => sc.name === g.run.schedule)).map(({ run }) => ({ name: run.schedule, removed: true, going: run.n, going_since: run.started, runs: run.n }))] }),
  "/schedules/changes": (q) => { const { list, more } = part(CHANGES.map((c) => [[c.at, 2, c.revision], c]), q, 200); return { time_zone: zone, changes: list, more }; },
  "/schedules/coming": coming,
  "/schedules/{name}/now": (q, name) => {
    const sc = schedule(name), agents = agentsOf(sc).map((a) => ({ agent: a.name, group: called(a.group)?.name, ...turnNow(a, sc.job) })), notes = empty(sc);
    return { time_zone: zone, at: now(), job: sc.job, at_once: sc.at_once, runs: agents.filter((t) => t.turn === "runs").length, going: GOING[name]?.run.n, off: ((st) => (st.blocked ? "blocked" : st.paused ? "paused" : undefined))(stateOf(name)), frozen: freezeAt(now()), outside: outside(sc), days: sc.days, window: sc.window, notes: notes.length ? notes : undefined, agents };
  },
  "/time": (q) => ({ time_zone: zone, at: meant("at", q.get("at") || "") }),
  "/schedules/{name}/first": (q, name) => { const from = meant("from", q.get("from") || ""), [first, past] = firstPast(schedule(name), from); return { time_zone: zone, from, first, past, frozen: freezeAt(from) }; },
  "/schedules/{name}/runs": (q, name) => {
    const before = q.get("before");
    if (before && !/^[1-9]\d{0,17}$/.test(before)) throw no(400, "before is the number of a run of the schedule, such as 55");
    const all = schedRuns(name).filter((r) => !before || r.n < before);
    return { time_zone: zone, runs: all.slice(0, 100), more: all.length > 100 ? String(all[99].n) : undefined };
  },
  "/schedules/{name}/runs/{n}": (q, name, n) => {
    if (!NAME.test(name) || !/^\d{1,18}$/.test(n) || n < 1) throw no(404, "a schedule's run is a schedule's name and a number, from 1");
    const run = SCHED_RUNS[name]?.find((r) => r.n === Number(n));
    if (!run) throw no(404, `there is no schedule ${name} #${n}`);
    return { time_zone: zone, run, runs: run.agents.filter((t) => t.run).map((t) => full(knownRun(t.agent, t.run))) };
  },
};
// What the server does for each change: who may, at least, and what it answers, with the body, and then what is in the path.
const conflict = (text) => no(409, text);
const unreached = (a) => no(503, a.quarantined ? `${a.name} is quarantined, by ${a.quarantined.by} on ${when(a.quarantined.at)}: ${a.quarantined.reason}. The Upkeep server refuses it until an admin ends that` : `${a.name} is not connected to the Upkeep server`);
function reasonOf(body) {
  const why = (body.reason || "").replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "");
  if (!why || new TextEncoder().encode(why).length > 1024) throw no(400, "every action needs a reason, for the audit log, of at most 1024 bytes");
  const all = [...why], i = all.findIndex((c) => !/[\t\u200c\u200d\p{L}\p{M}\p{N}\p{P}\p{S}\p{Zs}]/u.test(c)), after = JSON.stringify(all.slice(Math.max(0, i - 20), i).join("")); // Shown in internal/text
  if (i >= 0) {
    throw no(400, "a reason is one line of text, and this one has " + (/[\n\r]/.test(all[i]) ? "a line break after " + after
      : `a character that cannot be shown, U+${all[i].codePointAt(0).toString(16).toUpperCase().padStart(4, "0")}, after ${after}; leave it out`));
  }
  return why;
}
function schedule(name) {
  const sc = doc.schedules.find((s) => s.name === name);
  if (!sc) throw no(404, `there is no schedule ${name}`);
  return sc;
}
const already = (word, x, more = "") => conflict(`${x.by} ${word} it already, on ${when(x.at)}${untilT(x.until)}: ${x.reason}${word === "paused" ? "; resume it first to change that" : ""}${more}`);
// A time that is there and empty is not one that was left out.
const timeOf = (body, field, like) => {
  if (field in body && !body[field]) throw no(400, `the body is not {"reason": "...", "${field}": "${like}"}, where ${field} may be left out: a time in it is empty: leave it out if you mean none`);
  return body[field] ? meant(field, body[field]) : undefined;
};
// What a person's start passes only if the request names it: a pause and a freeze (internal/server/despite.go).
function passes({ despite = [] }, pause, freeze, job, ofJob) {
  const by = (p) => `by ${p.by} on ${when(p.at)}${untilT(p.until)}: ${p.reason}`;
  const way = [pause && ["pause", "it is paused, " + by(pause), "the pause by " + pause.by], ofJob && ["pause", `${job} is paused on it, ${by(ofJob)}`, `the pause of ${job} by ${ofJob.by}`], freeze && ["freeze", `there is a freeze ${freezeT(freeze)}: ${freeze.reason}`, "the freeze " + freezeT(freeze)]].filter(Boolean);
  const wrong = despite.find((x) => x !== "pause" && x !== "freeze"), left = way.filter(([what]) => !despite.includes(what));
  if (wrong !== undefined) throw no(400, `despite: ${wrong} is neither pause nor freeze`);
  if (left.length) throw Object.assign(conflict(left.map(([, why]) => why).join("; ")), { more: { despite: [...new Set(left.map(([what]) => what))] } });
  return way.length ? ", despite " + way.map(([, , what]) => what).join(" and ") : "";
}
const untilOf = (body) => timeOf(body, "until", "2026-12-30 08:00");
// pauses has the schedules skip an agent, or one job on it, or ends that: with the agent's pause also those of its jobs (apiPauseAgent in internal/server/held.go).
const pauses = (begin) => (body, name, job) => {
  const a = known(name), reason = reasonOf(body), until = begin ? untilOf(body) : undefined, is = job ? a.paused_jobs?.[job] : a.paused, jobs = job ? undefined : a.paused_jobs;
  const each = Object.keys(jobs || {}).sort().map((j) => `${j} (paused by ${jobs[j].by})`), them = each.length > 1 ? each.slice(0, -1).join(", ") + " and " + each.at(-1) : each[0];
  const blocked = a.blocked.length ? ". The agent is blocked, which only root on that machine can end: sudo upkeep-agent resume" : "";
  if (job && !(begin ? a.jobs[job] : NAME.test(job))) throw no(404, `${name} has no job ${job}`);
  if (begin && is) throw already("paused", is, them ? `. That resumes ${them} too` : "");
  if (!begin && !is) throw conflict(job ? `${job} is not paused on it` + (a.paused ? `: the whole agent is, by ${a.paused.by} on ${when(a.paused.at)}${untilT(a.paused.until)}: ${a.paused.reason}` : blocked)
    : them ? `it is not paused itself, only ${them}. To end that: upkeepctl agent resume ${name} --job ${each.length === 1 ? Object.keys(jobs)[0] : "JOB"}` : "it is not paused" + blocked);
  const p = begin ? { at: now(), by: YOU, reason, until } : undefined;
  if (!job) [a.paused, a.paused_jobs] = [p, begin ? jobs : undefined];
  else if (begin) a.paused_jobs = { ...a.paused_jobs, [job]: p };
  else drop(a, job);
  note({ kind: "person", text: `${begin ? "paused" : "resumed"} ${job ? job + " on " : ""}the agent${untilT(until)}${!begin && them ? ", and with it " + them : ""}`, by: YOU, reason, agent: name });
  wait();
  return { paused: begin, jobs, agent: job ? a.paused : undefined };
};
// quarantine has the server refuse an agent.
const quarantine = (body, name) => {
  const a = known(name), reason = reasonOf(body);
  if (a.quarantined) throw already("quarantined", a.quarantined);
  a.quarantined = { at: now(), by: YOU, reason };
  note({ kind: "person", text: "quarantined the agent", by: YOU, reason, agent: name });
  wait();
  a.before = a.key?.out ? undefined : a.key;
  for (const k of a.keys) k.out ||= now();
  drops(a, "disconnected: quarantined");
  return { quarantined: true };
};
// endQuarantine lets in the key that the list has now, and none that the agent had before, unless the person says that nobody else can have it.
const endQuarantine = (body, name) => {
  const a = known(name), reason = reasonOf(body), k = a.key, since = k && `${brief(k)}, since ${when(k.since)}`;
  if (!a.quarantined) throw conflict("it is not quarantined");
  if (body.key && body.key !== (k?.hash || "none")) throw conflict(`the list of machines has ${!k ? "no key for it any more" : (body.key === "none" ? "a key for it now: " : "another key for it now than the one that you were shown: ") + since}. Look again`);
  const newer = newerOf(a);
  if (newer && !(body.same_key && k === a.before)) throw conflict(`the list of machines has an old key for ${name} again, ${since}. Until ${when(newer.until)} it had ${brief({ hash: newer.key })}: put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one`);
  if (k?.out && k !== a.before) throw conflict(`the list of machines has an old key for ${name}, ${since}. It stays out. If the machine is gone for good, take its line out. Else the machine needs another key, and its new line has to be in the list. The guide has the steps, under "Somebody has broken into a machine"`);
  if (body.same_key && !k?.out) throw conflict(`the list of machines ${k ? "has another key for it than before the quarantine: " + since : "has no key for it"}. So it cannot be ended with the same key`);
  if (k?.out && !body.same_key) throw conflict(`the list of machines still has the key that ${name} had before the quarantine: ${since}. Whoever may have taken it would be let in again. The machine needs another key first, and its new line has to be in the list. The guide has the steps, under "Somebody has broken into a machine"`);
  a.quarantined = a.before = undefined;
  if (k) k.out = undefined;
  note({ kind: "person", text: "ended the agent's quarantine: " + (!k ? "the list of machines has no key for it, and those that it had stay out" : body.same_key ? "it keeps its key, " + brief(k) : `its key is ${brief(k)}, and those that it had before stay out`), by: YOU, reason, agent: name });
  wait();
  tries(a);
  return { quarantined: false, key: k?.hash, since: k?.since, no_key: !k || undefined };
};
// withStart is a change to one start of a schedule, which the request names. what does it, and gives the entry's text.
const withStart = (what) => (body, name) => {
  const reason = reasonOf(body), { start } = body;
  if (!start) throw no(400, "start is needed: which start is meant, in Unix milliseconds, as GET /api/v1/schedules says it");
  const text = what(schedule(name), stateOf(name), start, { at: now(), by: YOU, reason });
  note({ kind: "person", text, by: YOU, reason, schedule: name });
  wait();
  return { start };
};
const DOES = {
  "POST /agents/{agent}/jobs/{job}/run": ["operator", (body, name, job) => {
    const a = known(name), reason = reasonOf(body);
    if (!NAME.test(job)) throw no(404, `${job} is not a job's name, such as patch`);
    if (!a.connected) throw unreached(a);
    const got = runNow(a.host, job, YOU, reason, passes(body, a.paused, freezeAt(now()), job, a.paused_jobs?.[job]));
    if (got.refused) throw conflict(got.refused);
    return [201, { run: got.run.run, frozen: freezeAt(now()) }];
  }],
  "POST /agents/{agent}/runs/{run}/abort": ["operator", (body, name, run) => {
    const a = known(name);
    if (!RUN.test(run)) throw no(404, `${run} is not a run's name, such as patch-15`);
    const reason = reasonOf(body);
    if (!a.connected) throw unreached(a);
    note({ kind: "person", text: "asked to abort a run", by: YOU, reason, agent: name, run });
    runOf(a, run)?.abort("the Upkeep server, for " + YOU);
    return [202, { asked: "the run's messages say whether it was aborted" }];
  }],
  "POST /agents/{agent}/pause": ["operator", pauses(true)],
  "POST /agents/{agent}/resume": ["operator", pauses(false)],
  "POST /agents/{agent}/jobs/{job}/pause": ["operator", pauses(true)],
  "POST /agents/{agent}/jobs/{job}/resume": ["operator", pauses(false)],
  "POST /agents/{agent}/quarantine": ["admin", quarantine],
  "POST /agents/{agent}/quarantine/end": ["admin", endQuarantine],
  "POST /schedules/{name}/pause": ["operator", (body, name) => {
    const reason = reasonOf(body), until = untilOf(body), st = stateOf(schedule(name).name);
    if (st.paused) throw already("paused", st.paused);
    pause(name, YOU, reason, until);
    return { paused: true };
  }],
  "POST /schedules/{name}/resume": ["operator", (body, name) => {
    const reason = reasonOf(body), st = stateOf(schedule(name).name);
    if (!st.paused) throw conflict(st.blocked ? `it is not paused; it is blocked by the failure on ${failedOn(st)}, which resume --anyway ends` : "it is not paused");
    st.paused = undefined;
    if (st.once) st.since.paused = false;
    note({ kind: "person", text: "resumed the schedule", by: YOU, reason, schedule: name });
    return { paused: false };
  }],
  "POST /schedules/{name}/resume-anyway": ["operator", (body, name) => {
    const reason = reasonOf(body), st = stateOf(schedule(name).name);
    if (!st.blocked) throw conflict(st.paused ? "it is not blocked; it is paused, which resume without --anyway ends" : "it is not blocked");
    resumeAnyway(name, YOU, reason);
    return { blocked: false };
  }],
  "POST /schedules/{name}/run": ["operator", (body, name) => {
    const reason = reasonOf(body), start = timeOf(body, "at", "2026-12-30 23:00"), sc = schedule(name), st = stateOf(name), said = { by: YOU, reason, schedule: name };
    let frozen; // they named a freeze that there is, that day or the next: of a later one they know nothing
    const may = (t) => {
      if (st.blocked) throw conflict(`it is blocked by the failure on ${failedOn(st)}. ${sc.job} has to succeed there: sudo upkeep-agent resume if the agent is blocked too, else upkeepctl run AGENT ${sc.job}. Or somebody resumes the schedule anyway: upkeepctl schedule resume ${name} --anyway`);
      const freeze = freezeAt(t) || (body.despite?.includes("freeze") && freezeAt(t + DAY)), passed = passes(body, covers(st.paused, t) && st.paused, freeze);
      frozen = !!freeze;
      return passed;
    };
    if (start) {
      if (st.once) throw conflict(`${st.once.by} asked for a run of it on ${when(st.once.start)} already: ${st.once.reason}. It takes one at a time; undo that first`);
      const passed = may(start);
      st.once = { at: now(), by: YOU, reason, start };
      st.since = { paused: false, failed: false, frozen };
      note({ kind: "person", text: "asked for a run of the schedule on " + when(start) + passed, ...said });
      wait();
      return [202, { start, frozen: freezeAt(start) }];
    }
    if (GOING[name]) throw conflict(`${srunT(name, GOING[name].run.n)} still goes on`);
    return [201, { run: begin(sc, undefined, YOU, reason, { passed: may(now()), frozen }).n, frozen: freezeAt(now()) }];
  }],
  "POST /schedules/{name}/run/undo": ["operator", withStart((sc, st, start) => {
    if (st.once?.start !== start) throw conflict(`nobody asked for a run of it on ${when(start)}, or somebody undid that`);
    st.once = undefined;
    return "undid the schedule's run on " + when(start);
  })],
  "POST /schedules/{name}/skip": ["operator", withStart((sc, st, start, by) => {
    const { skipped: x } = st, next = will(sc);
    if (start <= now()) throw conflict(when(start) + " has passed");
    if (x?.start > now()) throw conflict(`${x.by} had it skip its start on ${when(x.start)} already: ${x.reason}. It skips one at a time; for more, pause it until a time`);
    if (st.paused && !st.paused.until) throw conflict("it is paused, so it starts nothing by itself");
    if (st.blocked) throw conflict("it is blocked, so it starts nothing by itself");
    if (next !== start) throw conflict(`its next start is on ${when(next)}, and not on ${when(start)}`);
    st.skipped = { ...by, start };
    return "had the schedule skip its start on " + when(start);
  })],
  "POST /schedules/{name}/skip/undo": ["operator", withStart((sc, st, start) => {
    if (start <= now()) throw conflict(when(start) + " has passed");
    if (st.skipped?.start !== start) throw conflict("it does not skip its start on " + when(start));
    st.skipped = undefined;
    return "undid the skip of the schedule's start on " + when(start);
  })],
  "POST /schedules/{name}/runs/{n}/stop": ["operator", (body, name, n) => {
    const reason = reasonOf(body), g = going(name, n), { run } = g;
    if (run.stopped) throw conflict(`${run.stopped.by} stopped it already, on ${when(run.stopped.at)}, and the agents that run finish. To count those as lost now, stop waiting for them`);
    run.stopped = { at: now(), by: YOU, reason };
    g.halt ||= "stopped by " + YOU;
    note({ kind: "person", text: "stopped the run", by: YOU, reason, schedule: name, n: run.n });
    drive(g);
    return [202, { stopped: "the agents that run finish, and no other starts" }];
  }],
  "POST /schedules/{name}/runs/{n}/stop-waiting": ["operator", (body, name, n) => {
    const reason = reasonOf(body), g = going(name, n), of = [...g.active.keys()], names = of.map((t) => t.agent).sort().join(", ");
    if (!g.run.stopped) throw conflict(`${srunT(name, n)} is not stopped, so more of its agents may still start; stop it first`);
    note({ kind: "person", text: `stopped waiting for ${names || "its agents"}`, by: YOU, reason, schedule: name, n: g.run.n });
    for (const turn of of) ends(g, turn, "lost", `${YOU} stopped waiting for it: its run goes on on the machine, and when it succeeds there, the schedule goes on`);
    return [202, { stopped: `the Upkeep server no longer waits for ${names || "the agents that it asks"}: each is lost, which counts as a failure, and its run goes on on the machine` }];
  }],
  "PUT /schedules": ["operator", (body) => {
    if (!Number.isSafeInteger(body.revision)) throw no(400, "a change names the revision that it was made from, as GET /api/v1/schedules gives it");
    if (!Array.isArray(body.schedules)) throw no(400, "a change has the schedules, all of them: [] for none");
    const reason = reasonOf(body);
    if (body.revision !== doc.revision) throw Object.assign(conflict(`the schedules are at revision ${doc.revision}, and the change was made from ${body.revision}; read them again`), { more: { revision: doc.revision } });
    const { what, problems, over } = save(YOU, reason, body.schedules, body.freezes ?? null);
    if (problems.length) throw Object.assign(no(400, "the schedules were not changed: " + problems.join("; ")), { more: { problems } });
    return { revision: doc.revision, what, warnings: [...over, ...warnings(doc.schedules).map((w) => `schedule ${w.of}: ${w.text}`)] };
  }],
  "POST /schedules/check": ["viewer", (body) => {
    if (!Array.isArray(body.schedules)) throw no(400, `the body is not {"schedules": [...], "freezes": [...], "name": "..."} of at most ${1 << 20} bytes: it has no schedules, all of them: [] for none`);
    return trial(body.schedules, body.freezes ?? null, body.name);
  }],
  "POST /sign-in/code": ["viewer", () => { throw no(501, "the demo has no sign-in, so there is no code for upkeepctl"); }],
};
function going(name, n) {
  const g = GOING[name];
  if (!g) schedule(name);
  if (!g || g.run.n !== Number(n)) throw conflict(`${srunT(name, n)} does not go on`);
  return g;
}
const pattern = (path) => new RegExp(`^${path.replace(/\{\w+\}/g, "([^/]+)")}$`);
const PATHS = [...Object.entries(ANSWERS).map(([path, f]) => ["GET", pattern(path), "viewer", f]), ...Object.entries(DOES).map(([k, [role, f]]) => { const [method, path] = k.split(" "); return [method, pattern(path), role, f]; })];

// A run's messages, one JSON object a line. With follow the answer stays open until the run ends, or the page leaves it. A run
// that is not there is waited for, for 30 seconds, as its first messages may be on their way.
async function messages(name, run, q, signal) {
  known(name);
  if (!RUN.test(run)) throw no(404, `${run} is not a run's name, such as patch-15`);
  const follow = q.get("follow") === "1";
  for (let i = 0; follow && !runOf(known(name), run) && i < 300; i++) {
    await new Promise((go) => setTimeout(go, 100));
    signal?.throwIfAborted();
  }
  const r = knownRun(name, run), lines = (all) => all.map((m) => JSON.stringify(m) + "\n").join("");
  const [from, last] = [["from", "1"], ["last", "0"]].map(([k, none]) => (/^\d+$/.test(q.get(k) || none) ? +(q.get(k) || none) : NaN));
  if (!(from > 0)) throw no(400, "from is a message's number, from 1");
  if (Number.isNaN(last)) throw no(400, "last is how many of the run's last messages to give");
  const body = lines(r.messages.slice(Math.max(from - 1, last ? r.messages.length - last : 0)));
  if (!follow || r.result) return new Response(body, { headers: { "Content-Type": "application/x-ndjson" } });
  let each, end;
  const done = () => { r.readers.delete(each); server.streams.delete(end); };
  return new Response(new ReadableStream({
    start(to) {
      each = (m) => { to.enqueue(lines([m])); if (m.result) { to.close(); done(); } };
      end = (why) => { done(); to.error(why || new TypeError("network error")); };
      if (body) to.enqueue(body);
      r.readers.add(each);
      server.streams.add(end);
      signal?.addEventListener("abort", () => end(signal.reason));
    },
    cancel: done,
  }).pipeThrough(new TextEncoderStream()), { headers: { "Content-Type": "application/x-ndjson" } });
}

const answer = (status, body) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
globalThis.fetch = async (url, { method = "GET", body, signal } = {}) => {
  signal?.throwIfAborted();
  const [, path, query] = /^\/api\/v1(\/[^?]*)\??(.*)$/.exec(url) || [];
  if (!path || server.away) throw new TypeError("Failed to fetch"); // nothing goes out
  const q = new URLSearchParams(query), of = /^\/agents\/([^/]+)\/runs\/([^/]+)\/messages$/.exec(path);
  try {
    if (of) return await messages(decodeURIComponent(of[1]), decodeURIComponent(of[2]), q, signal);
    for (const [verb, form, role, f] of PATHS) {
      const m = verb === method && form.exec(path);
      if (!m) continue;
      const a = (r) => (/^[ao]/.test(r) ? "an " : "a ") + r;
      if (ROLES[person.role] < ROLES[role]) throw no(403, `${YOU} is ${a(person.role)}, and this needs ${a(role)}${role === "admin" ? "" : " or more"}`);
      const got = f(method === "GET" ? q : JSON.parse(body ?? "null"), ...m.slice(1).map(decodeURIComponent));
      if (method !== "GET") live(); // what it started may come before anything else
      return Array.isArray(got) ? answer(...got) : answer(200, got);
    }
    return new Response("404 page not found\n", { status: 404 });
  } catch (e) {
    if (!e.status) {
      if (!signal?.aborted) console.error(e); // the page would only say that there was no answer
      throw e;
    }
    return answer(e.status, { error: e.message, ...e.more });
  }
};

globalThis.addEventListener?.("submit", (e) => {
  if (e.target.getAttribute("action") !== "/sign-out") return;
  e.preventDefault();
  toast("The demo has no sign-in, so there is no signing out");
});

// The page looks again when something has happened, at most once a second, and not only when it would have by itself.
let soon = 0;
function happened() {
  if (clock !== null && clock < START) return; // in the history
  soon ||= setTimeout(() => {
    soon = 0;
    if (typeof cur !== "undefined" && cur.ready && !document.hidden) look(cur); // page.js may still be on its way
  }, 1000);
}

// ---------- the demo's own controls ----------
// Break something, in the bar above the page. Each control has its name with what comes of it, both as things are now, why it
// cannot be used now, and what it does, which gives the page that shows it.

const pageOf = (host) => `#/agents/${host}${DOMAIN}`, toggle = (o, k, v) => { if (o[k]) delete o[k]; else o[k] = v; };
const blockedNow = () => [...AGENTS.values()].find((a) => a.blocked.length);
// Why the server cannot have anything of an agent now, or "". And why it would not run the job.
const gone = (a) => (a.quarantined ? a.host + " is quarantined" : a.down ? a.host + " is rebooting" : a.connected ? "" : a.host + " is not connected");
const unfit = (a, job) => gone(a) || (a.blocked.length ? `${a.host} is blocked, and takes no ${job}` : "");
const then = (what) => (person.role === "viewer" ? " To see it, be an operator, and run " : " To see it, run ") + what; // a viewer cannot
// What the visitor has to run on an agent, so that it comes to the step that a control has broken: "" when a run on its way does.
function runs(a, job, step) {
  const r = a.running, soon = step === "reboot" && a.booted + 2 * HOUR;
  if (r?.job === job && ![...r.begun].some((s) => s.name === step)) return "";
  return then(`${job} on ${a.host}`) + (soon > now() ? ` after ${when(soon).slice(11)}, as it was booted less than 2 hours ago.` : r ? `, when its ${title(r.run)} has ended.` : ".");
}
const back = (a, and) => (a.quarantined ? `${a.host} is quarantined, so the server refuses it all the same.` : `${a.host} connects again${a.down ? " once it has booted" : ""}, ${and}.`);
// The run of a schedule in which an agent has its turn, or else one in which it will have it. on says whether it has it.
function turnOf(a, job) {
  const all = Object.values(GOING).map(({ run }) => ({ run, state: run.agents.find((t) => t.agent === a.name)?.state })).filter(({ run }) => !job || run.settings.job === job);
  const on = all.find((x) => x.state === "running"), will = all.find((x) => ["waiting", "asking"].includes(x.state) && !held(a, x.run.settings.job));
  return on || will ? { run: (on || will).run, on: !!on } : null;
}
const named = (name) => doc.schedules.find((s) => s.name === name), early = () => named("storage")?.window?.startsWith("02");
// Where chat01 is patched next: in a run of a schedule, in schedule apps once that is run, or else as how says.
function patched() {
  const a = agent("chat01"), how = runs(a, "patch", "patch"), its = turnOf(a, "patch"), apps = named("apps");
  if (its && its.on === !how) return { run: its.run };
  return { how, schedule: how && !held(a, "patch") && apps?.job === "patch" && agentsOf(apps).includes(a) ? apps : null };
}
const CONTROLS = { // slow: whether a run has to go on for minutes before what the control has done is to be seen
  "Something breaks": {
    packages: { slow: () => !agent("chat01").trouble.packages, is() {
      const a = agent("chat01"), { run, schedule, how } = patched(), sc = run?.settings || schedule;
      if (a.trouble.packages) return ["Repair chat01's packages", "chat01's next patch goes well" + (a.blocked.length ? ", once root has run upkeep-agent resume on it." : ".")];
      const all = "chat01's patch fails and blocks it" + (sc?.stop_on_failure ? ", the agents after it are skipped, and the schedule is blocked." : ".");
      return ["Break chat01's packages", run ? `In schedule ${run.schedule} #${run.n} ${all}` : !schedule ? "chat01's patch fails, and blocks it." + how
        : `At its next turn, ${all}${then("schedule apps")}${GOING.apps ? `, when ${srunT("apps", GOING.apps.run.n)} has ended` : ""}.`];
    },
      off: () => { const a = agent("chat01"); return !a.trouble.packages && unfit(a, "patch"); },
      act() {
        const { run, schedule } = patched();
        toggle(agent("chat01").trouble, "packages", true);
        return !agent("chat01").trouble.packages ? pageOf("chat01") : run ? `#/schedules/${run.schedule}/runs/${run.n}` : schedule ? "#/schedules/apps" : pageOf("chat01");
      } },
    network: { is() {
      const a = agent("game01"), its = turnOf(a), goesOn = "What runs on game01 goes on, and its output comes later.";
      if (a.cut) return ["Restore game01's network", back(a, "and sends what it kept")];
      const turn = !its ? "" : its.on ? `After 15 minutes schedule ${its.run.schedule} #${its.run.n} counts game01 as lost.` : `If game01 is still cut off at its turn in schedule ${its.run.schedule} #${its.run.n}, it is skipped.`;
      return ["Cut game01's network", a.running ? [goesOn, turn].filter(Boolean).join(" ") : turn || `game01 is lost until it is back. To see more, ${person.role === "viewer" ? "be an operator and " : ""}run patch on it first: ${goesOn[0].toLowerCase()}${goesOn.slice(1)}`];
    },
      off: () => { const a = agent("game01"); return a.cut ? a.down && gone(a) : gone(a); },
      act() {
        const a = agent("game01");
        a.cut = !a.cut;
        if (a.cut) drops(a, "disconnected");
        else tries(a);
        return pageOf("game01");
      } },
    boot: { slow: () => { const a = agent("ldap02"); return a.console || !a.trouble.hangs; }, is() {
      const a = agent("ldap02");
      if (a.console) return ["Fix ldap02 at the console", "ldap02 boots, and goes on with its run."];
      return a.trouble.hangs ? ["Let ldap02 boot again", "ldap02's next reboot goes well."] : ["Let ldap02's next boot hang", "ldap02 does not come back from its reboot. It keeps the lease then, so ldap01 cannot have it, and after 15 minutes it counts as lost." + runs(a, "reboot", "reboot")];
    },
      off: () => { const a = agent("ldap02"); return !a.console && !a.trouble.hangs && unfit(a, "reboot"); },
      act() {
        const a = agent("ldap02"), on = a.console;
        toggle(a.trouble, "hangs", true);
        outOfDate("ldap01");
        a.console = null;
        if (on) at(now() + 20_000, on);
        return pageOf("ldap02");
      } },
    behind: { is: () => { const a = agent("db01"); return a.trouble.behind ? ["Let db01 catch up", "db01's next patch goes well."] : ["Let db01 fall behind after its failover", "The check after db01's failover fails, so db01 is blocked at that step, and db02 serves." + runs(a, "patch", "post-failover-check")]; },
      off: () => { const a = agent("db01"); return !a.trouble.behind && unfit(a, "patch"); },
      act() { toggle(agent("db01").trouble, "behind", true); outOfDate("db01"); return pageOf("db01"); } },
    config: { is: () => (agent("ldap02").edited ? ["Put the check back into ldap02's group block", "ldap01 and ldap02 agree again, so they can have the lease."]
      : ["Take a check out of ldap02's group block", "Root edits the config on ldap02. When the members do not agree, none of them gets the lease."]),
      off: () => { const a = agent("ldap02"); return gone(a) || (a.running && `ldap02 runs ${title(a.running.run)}, and its agent takes a new config when it restarts`); },
      act() {
        const a = agent("ldap02");
        toggle(a, "edited", { peer: GROUPS.ldap.peer.slice(0, 1) });
        outOfDate("ldap01", "ldap02");
        drops(a, "disconnected");
        at(now() + 2000, () => comes(a));
        return "#/groups/ldap";
      } },
    resilver: { is: () => { const a = agent("storage01"); return a.trouble.resilver ? ["Finish the resilver on storage01", "storage01's pre-check passes again."] : ["Start a resilver on storage01", "While it goes on, storage01's pre-check says not now, so a patch is deferred." + runs(a, "patch", "pre-check")]; },
      off: () => { const a = agent("storage01"); return !a.trouble.resilver && (unfit(a, "patch") || (a.running?.job === "patch" && `Wait until ${title(a.running.run)} on storage01 has ended: its last check looks at the pool too`)); },
      act() { toggle(agent("storage01").trouble, "resilver", true); return pageOf("storage01"); } },
  },
  "Somebody acts": {
    resume: { slow: () => { const a = blockedNow(); return a && !/check$/.test(goesOnAt(a)); }, is: () => { const a = blockedNow(); return [`Fix ${a?.host || "a blocked machine"} and run upkeep-agent resume on it`, a ? `${title(a.blocked[0].run)} goes on from step ${goesOnAt(a)}. When it succeeds, ${a.host} takes every job again.` : "Its job goes on from the step that failed."]; },
      off: () => { const a = blockedNow(); return !a ? "No machine is blocked" : a.running && `${a.host} runs ${title(a.running.run)}`; },
      act() {
        const a = blockedNow();
        Object.assign(a, { trouble: {}, away: false });
        const r = goOn(a, "alice as root");
        return a.connected ? `${pageOf(a.host)}/runs/${r.run}` : pageOf(a.host);
      } },
    key: { is: () => { const a = agent("ldap02"); return a.keyless ? ["Put ldap02's new key in the lists of machines", "Once the machine is rebuilt, on the server's machine and on ldap01. " + back(a, "so ldap01 can have the lease too")]
      : ["Take ldap02's key out of the server's list of machines", `As when it may be stolen. Root on the server's machine does that, and the server refuses ldap02 until the list has another key for it. ldap01 cannot have the lease either.${then("patch on ldap01")}.`]; },
      act() {
        const a = agent("ldap02");
        a.keyless = !a.keyless;
        outOfDate("ldap01");
        const was = a.key;
        if (was) was.gone = now();
        a.key = a.keyless ? undefined : newKey(now());
        if (a.key) a.keys.push(a.key);
        note({ kind: "person", by: "root on the server's machine", agent: a.name, text: a.keyless ? `took the agent's key, ${brief(was)}, out of the list of machines` : `gave the agent its key in the list of machines, ${brief(a.key)}` });
        if (a.keyless) drops(a, `disconnected: ${a.name}: ${NO_KEY}`);
        else tries(a);
        return pageOf("ldap02") + "?tab=connection";
      } },
    hand: { is: () => (byHand(agent("db02").lease) ? ["Give back the lease that root has on db02", "db01 and db02 can be patched again."]
      : ["Take the lease on db02, to work on it by hand", `As root there, before a reboot or a repair: sudo upkeep-agent lease take. No job takes db01 down until root gives the lease back.${then("patch on db01")}.`]),
      off() {
        const a = agent("db02"), o = agent("db01");
        return gone(a) || (a.running && `${a.host} runs ${title(a.running.run)}`) || (byHand(a.lease) ? "" : unfit(a, "lease").replace(/, and takes.*/, "") || gone(o) || (o.lease && `${o.host} has the lease`));
      },
      act() {
        const a = agent("db02");
        hand(a, byHand(a.lease) ? "release" : "take", "alice as root");
        outOfDate("db01");
        return pageOf("db02");
      } },
    updates: { is: () => ["Publish new updates, with a kernel", "No agent knows of them yet." + then("schedule find-updates") + "."], off: () => KERNELS.some(([n]) => n === 16) && "They are out",
      act() {
        KERNELS.push([16, now()]);
        for (const a of AGENTS.values()) a.looked -= 4 * DAY;
        return named("find-updates") ? "#/schedules/find-updates" : "#/agents";
      } },
    other: { is: () => [`Let alice move schedule storage to ${early() ? "03:00" : "02:00"}`, "alice does it with upkeepctl. The schedule's changes and Activity show it. While you edit storage, the editor does too."],
      off: () => !named("storage") && "Schedule storage was deleted",
      act() {
        save("alice", early() ? "the backups take longer again" : "the backups are done earlier now", replaced({ ...named("storage"), at: undefined, window: early() ? "03:00-07:00" : "02:00-06:00" }));
        return typeof cur !== "undefined" && cur.page === "editor" ? cur.hash : "#/schedules/storage";
      } },
  },
  "The server is hijacked": {
    both: { is: () => ["Ask ldap01 and ldap02 for patch at once", "Only one gets the lease, as the members decide that and not the server. That one is patched: such a server can start any job that a config has."],
      off() {
        for (const a of [agent("ldap01"), agent("ldap02")]) {
          const why = unfit(a, "patch") || (a.running && `${a.host} runs ${title(a.running.run)}, and takes no other job`);
          if (why) return why;
        }
        return differ("ldap") && "The group blocks of ldap01 and ldap02 differ, so neither gets it";
      },
      act() {
        outOfDate("ldap01", "ldap02");
        const no = ["ldap01", "ldap02"].map((h) => [h, ask(agent(h), "patch", "mallory").refused]).filter(([, why]) => why);
        return ["#/groups/ldap", no.map(([h, why]) => `${h} refuses: ${why}.`).join(" ")];
      } },
    job: { is: () => ["Ask media01 for a job called wipe", "The config on media01 has no such job, so its agent refuses, and says so in its journal. Activity is the server's own word: such a server can leave it out."],
      off: () => { const a = agent("media01"); return gone(a) || (a.running && `media01 runs ${title(a.running.run)}, and refuses everything meanwhile`); },
      act() { runNow("media01", "wipe", "mallory", "whatever a hijacked server says"); return "#/activity?kind=person"; } },
  },
};
for (const c of Object.values(CONTROLS).flatMap(Object.values)) {
  const { off } = c;
  c.off = () => (server.away ? "The Upkeep server is rebooting" : off?.() || "");
}

// press does what a control does, and gives where it shows and what to say.
function press({ is, act }) {
  const [, text] = is(), [to, says] = [act()].flat();
  runTo(now());
  live();
  return { to, says: says || text };
}
// be gives the visitor a role, which the page has to ask for, so not while the server is away.
function be(role) {
  if (!server.away) person.role = role;
  return !server.away;
}
globalThis.demo = { controls: CONTROLS, press, pace, now, agents: AGENTS, be }; // for test/page/demo_test.js, and for whoever tries things in the console

// The bar above the page has all of it, and the page below is what Upkeep's server shows.
const BAR = `
:root{--demo:52px;scroll-padding-top:calc(var(--demo) + 8px)}
body{padding-top:var(--demo);align-content:start}
.rail{top:var(--demo);height:calc(100vh - var(--above));overflow-y:auto}
main.fit{height:max(400px,calc(100vh - var(--above)))}
.new{top:calc(var(--demo) + 12px)}
#demo{position:fixed;inset:0 0 auto;z-index:30;height:var(--demo);display:flex;align-items:center;gap:0 24px;padding:0 20px;background:var(--key);color:var(--kink);white-space:nowrap}
#demo b{font-weight:800}
#demo :focus-visible{outline-color:var(--kink)}
#demo time{font-variant-numeric:tabular-nums}
#demo a{text-decoration:underline;text-underline-offset:3px}
#demo .pick{display:flex;align-items:center;gap:8px}
#demo .pick>span:last-child{display:flex}
#demo .pick button{border-radius:0;margin-left:-1px}
#demo .pick button:first-child{border-radius:8px 0 0 8px}
#demo .pick button:last-child{border-radius:0 8px 8px 0}
#demo .btn{background:#fff;color:var(--kink);border-color:#14171a59}
#demo .btn[aria-pressed=true],#demo .btn[aria-expanded=true]{background:var(--kink);color:#fff;border-color:var(--kink)}
#demo .far{margin-left:auto}
#break{grid-column:1/-1;background:light-dark(#fff8dc,#2a2614);border-bottom:1px solid var(--bd);padding:10px 20px 12px;display:grid;gap:8px}
#break>div{display:grid;grid-template-columns:154px minmax(0,1fr);gap:4px 14px;align-items:baseline}
#break .acts{margin:0;gap:6px}
#break .btn{white-space:normal;text-align:left}
#break h2{margin:0;font-size:13.5px;line-height:1.3}
#break p{margin:0;font-size:14.5px;min-height:1.45em}
@media(max-width:1179px){:root{--demo:0px}#demo{position:static;height:auto;grid-column:1/-1;flex-wrap:wrap;gap:8px 24px;padding:10px 20px}}
@media(max-width:699px){#break>div{grid-template-columns:minmax(0,1fr)}}
`;

globalThis.addEventListener?.("DOMContentLoaded", () => {
  const sheet = new CSSStyleSheet();
  sheet.replaceSync(BAR);
  document.adoptedStyleSheets = [...document.adoptedStyleSheets, sheet];
  const button = (name, does, c = "btn sm") => {
    const b = h("button", { class: c, type: "button" }, name);
    b.addEventListener("click", does);
    return b;
  };
  // The controls are made once, and say each second how things are now.
  const looks = [], fill = () => { for (const f of looks) f(); }, shows = (e, text) => { if (e.textContent !== text) e.textContent = text; };
  const choice = (name, of, is, choose) => h("div", { class: "pick", role: "group", "aria-label": name }, h("span", {}, name), h("span", {}, of.map(([v, text]) => {
    const b = button(text, () => choose(v));
    looks.push(() => b.setAttribute("aria-pressed", v === is()));
    return b;
  })));
  const told = h("p", { role: "status" }, "This bar and its buttons are not part of Upkeep. Press one of these, and see below what Upkeep makes of it.");
  const tell = (...what) => {
    put(told, ...what);
    const { height, bottom } = told.getBoundingClientRect();
    if (!height || bottom < 80) toast(told.textContent); // folded, or scrolled away under the bar
  };
  const control = (c) => {
    const b = button("", (e) => {
      const [name] = c.is(), off = c.off();
      if (e.detail > 1) return; // a double click would repair what it has just broken
      if (name !== b.textContent) return fill(); // it is about something else since the last look
      if (off) return tell(h("b", {}, name + ": "), "not now. " + off + ".");
      const late = rate === 1 && c.slow?.(), { to, says } = press(c);
      tell(h("b", {}, name + ": "), says, late && " In real time that takes minutes. Choose 60× above to see it in seconds.");
      fill();
      location.hash = to;
    });
    looks.push(() => {
      const [name, text] = c.is(), off = c.off();
      shows(b, name);
      b.title = off ? off + "." : text;
      if (off) b.setAttribute("aria-disabled", "true");
      else b.removeAttribute("aria-disabled");
    });
    return b;
  };
  const time = h("time", {}), clocks = () => shows(time, new Date(now()).toISOString().slice(11, 19) + " UTC");
  const panel = h("div", { id: "break", role: "region", "aria-label": "Break something" },
    Object.entries(CONTROLS).map(([heading, of]) => h("div", {}, h("h2", {}, heading), h("div", { class: "acts" }, Object.values(of).map(control)))), told);
  const opens = button("", () => {
    const show = panel.hidden || panel.getBoundingClientRect().bottom <= bar.getBoundingClientRect().bottom; // or scrolled away
    pref("demo", show ? "open" : "folded");
    folded(!show);
    if (show) scrollTo(0, 0);
  });
  const folded = (is) => { panel.hidden = is; opens.setAttribute("aria-expanded", !is); shows(opens, `Break something ${is ? "▾" : "▴"}`); };
  const bar = h("div", { id: "demo", role: "region", "aria-label": "The demo's controls" }, h("span", {}, h("b", {}, "Demo"), " with made-up machines"), time,
    choice("Speed", [[1, "1×"], [10, "10×"], [60, "60×"]], () => rate, (n) => { pace(n); fill(); }),
    choice("You are", [["viewer", "viewer"], ["operator", "operator"], ["admin", "admin"]], () => person.role, async (role) => {
      if (!be(role)) return tell("The Upkeep server is rebooting.");
      ME = await api("/me");
      $("who-name").textContent = `${ME.name} (${ME.role})`;
      tell({ viewer: "A viewer can only look.", operator: "An operator can do everything but quarantine an agent.", admin: "An admin can do everything." }[role]);
      fill();
      if (cur.failed) route();
      else redraw(); // which keeps what the visitor has typed into the editor
    }),
    opens, button("Start again", () => { location.hash = "#/agents"; location.reload(); }), h("a", { class: "far", href: "../" }, "About Upkeep"));
  folded(pref("demo") ? pref("demo") === "folded" : innerWidth < 700); // on a phone they would fill the screen
  fill();
  clocks();
  setInterval(() => { clocks(); fill(); }, 1000);
  document.body.prepend(bar, panel);
  // As much of the window as the bar and the controls take now: the page below fits into the rest, with a run's newest output.
  const above = () => document.documentElement.style.setProperty("--above", Math.max(0, bar.getBoundingClientRect().bottom, panel.getBoundingClientRect().bottom) + "px");
  new ResizeObserver(above).observe(panel);
  new ResizeObserver(above).observe(bar);
  addEventListener("scroll", above, { passive: true });
  above();
});

live();
})();
