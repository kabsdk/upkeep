"use strict";
// The made-up API of the UI demo (decision 64). The page beside this file is the Upkeep server's own, and everything it asks
// with fetch is answered here, by machines, runs and schedules that exist nowhere else. The answers have the fields, words
// and limits of internal/server, and a run says what an agent says (internal/jobs). What the page never asks, such as
// each=0, isn't refused as the server refuses it. It draws nothing.

(() => {

// ---------- chance, and the demo's clock ----------

const MIN = 60_000, HOUR = 60 * MIN, DAY = 24 * HOUR;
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

// The demo starts at 02:00 today and runs ten times as fast as the day. It is in UTC, as its server is, so that a link into it
// shows the same run to everybody. So the browser's own Date is changed, for the page too. Its methods are changed in place:
// a test may have put a clock of its own in front of it, and its objects are still the browser's.
const Real = Date, today = Math.floor(Real.now() / DAY) * DAY, START = today + 2 * HOUR;
for (const [k, names] of [["get", ["Hours", "Minutes", "Seconds", "Day", "Date", "Month", "FullYear"]], ["set", ["Hours", "Minutes", "Date"]]]) {
  for (const n of names) Real.prototype[k + n] = Real.prototype[k + "UTC" + n];
}
const zoned = Intl.DateTimeFormat.prototype.resolvedOptions;
Intl.DateTimeFormat.prototype.resolvedOptions = function () { return { ...zoned.call(this), timeZone: "UTC" }; };

const rate = 10;
let opened = 0, clock = 0; // when the history was done; and the time of what happens now, or null in between, when it goes by itself
const now = () => clock ?? Math.floor(START + (performance.now() - opened) * rate);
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

// go carries out a process: a generator that yields for how many seconds it waits, or a function that is given what goes on with it.
function go(process) {
  const on = () => {
    const { value, done } = process.next();
    if (done) return;
    if (typeof value === "number") at(now() + value * 1000, on);
    else value(on);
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
    before: [["failover", own("pg-failover"), "failback"], ["post-failover-check", own("pg-cluster-ok"), "none"]], after: ["failback", own("pg-failback")], closing: [own("pg-cluster-ok")] },
  k3s: { checks: [check("unit-active", "k3s.service"), check("k8s-node-ready")], services: ["k3s.service"],
    before: [["drain", [LIB + "jobs/k8s-drain", "--timeout=15m"], "uncordon"]], after: ["uncordon", [LIB + "jobs/k8s-uncordon"]] },
  ceph: { checks: [check("unit-active", "ceph.target")], opening: [check("ceph-ok-to-stop")], closing: [check("ceph-health-ok")], every: 60, tries: 12 * 3600,
    before: [["enter-maintenance", [LIB + "jobs/ceph-maintenance", "enter"], "leave-maintenance"]], after: ["leave-maintenance", [LIB + "jobs/ceph-maintenance", "exit"]] },
  worker: { checks: [check("unit-active", "worker.service"), check("http", "http://127.0.0.1:9000/healthz")], services: ["worker.service"],
    before: [["pause-work", own("worker-pause"), "resume-work"]], after: ["resume-work", own("worker-resume")] },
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
  ["backup01", "backup"], ["storage01", "storage", undefined, { certificate: 24 }],
]) {
  for (const host of hosts.split(" ")) {
    AGENTS.set(host + DOMAIN, {
      name: host + DOMAIN, host, kind, group, connected: false, went: 0, reboots: 0, jobs: jobsOf(KINDS[kind], group),
      runs: [], numbers: {}, facts: {}, blocked: [], // runs: the latest last
      kernel: 10, installed: 10, pending: [], looked: 0, booted: 0, // its packages
      trouble: {}, // what is wrong with it, for its scripts to find
      ...more, certificate: START + (more?.certificate || whole(110, 330)) * DAY,
    });
  }
}
const agent = (host) => AGENTS.get(host + DOMAIN);
for (const [name, g] of Object.entries(GROUPS)) Object.assign(g, { name, members: [...AGENTS.values()].filter((a) => a.group === name).map((a) => a.name), lease: null });
let primary = agent("db01"); // of the databases

// The jobs of a kind, as its agent.yaml has them. Times are in seconds.
function jobsOf(k, group) {
  const checks = [...k.checks, [LIB + "jobs/dnf-facts"], ...(k.facts || [])];
  const pre = { name: "pre-check", run: [...(k.opening || []), ...checks], timeout: 120 };
  const before = (k.before || []).map(([name, argv, undo]) => ({ name, lease: true, undo, run: [argv] }));
  const after = k.after ? [{ name: k.after[0], lease: true, run: [k.after[1]], timeout: 120, every: 30, tries: 900 }] : [];
  const post = { name: "post-check", lease: true, run: [...(k.closing || []), ...checks], timeout: 120, every: k.every || 30, tries: k.tries || 3600 };
  const reboot = (when) => ({ name: "reboot", lease: true, reboot: when });
  return {
    "find-updates": [{ name: "list-updates", run: [[LIB + "jobs/dnf-check"]], timeout: 300 }],
    patch: [pre, ...before, { name: "patch", lease: true, run: [[LIB + "jobs/dnf-patch"]] }, reboot("if_requested"), ...after, post],
    reboot: [pre, ...before, reboot("always"), ...after, post],
  };
}

const lasts = (s) => (s % 3600 ? s / 60 + "m" : s / 3600 + "h");
function yaml(a) {
  const argv = (c) => `[${c.map((v) => (/[{}:#]/.test(v) ? `"${v}"` : v)).join(", ")}]`, g = GROUPS[a.group];
  const lines = ["version: 1", `agent_name: ${a.name}`, "", "upkeep_server:", `  name: upkeep01${DOMAIN}`, "", "jobs:"];
  for (const [job, steps] of Object.entries(a.jobs)) {
    lines.push(`  ${job}:`, "    steps:");
    for (const s of steps) {
      lines.push(`      - name: ${s.name}`);
      if (s.lease) lines.push("        lease: true");
      if (s.undo) lines.push(`        undo: ${s.undo}`);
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
const some = (n, what) => `${n} ${what}${n === 1 ? "" : "s"}`;
const secure = (a) => a.pending.filter((p) => p.security).length;
const outdated = (a) => a.installed > a.kernel; // it runs an older kernel than it has
function* needsRestarting(m) {
  m.out("+ needs-restarting -r");
  yield 0.6;
  for (const line of outdated(m.a) ? ["Core libraries or services have been updated since boot-up:", "  * kernel", "", "Reboot is required to fully utilize these updates."]
    : ["No core libraries or services have been updated since boot-up.", "Reboot should not be necessary."]) m.out(line);
}
function* upgrade(m) {
  const list = m.a.pending, fresh = list.filter((p) => p.beside), newer = list.filter((p) => !p.beside), wide = "=".repeat(86);
  const size = (mb) => (mb >= 1 ? mb.toFixed(1) + " M" : Math.max(1, Math.round(mb * 1024)) + " k"), full = (p) => `${p.name}-${p.version}.x86_64`;
  const row = (p) => " " + p.name.padEnd(27) + "x86_64".padEnd(9) + p.version.padEnd(29) + "baseos".padEnd(12) + size(p.size).padStart(7);
  m.out("+ dnf -y upgrade --refresh");
  for (const [repo, speed, kb, s] of [["BaseOS", "7.9", "4.1", 1.1], ["AppStream", " 12", "4.5", 0.5], ["Extras", "5.6", "2.9", 0.4]]) {
    yield s;
    m.out(`${("Rocky Linux 9 - " + repo).padEnd(46)}${speed} kB/s | ${kb} kB     00:00`);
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
  m.out("", `Total download size: ${total} M`, "Downloading Packages:");
  for (const [i, p] of list.entries()) {
    yield 0.2 + p.size / 30;
    m.out(`(${i + 1}/${list.length}): ${full(p).replace(/-\d+:/, "-")}.rpm`.padEnd(56) + `${between(4, 34).toFixed(1).padStart(5)} MB/s | ${size(p.size).padStart(6)}     00:0${Math.min(9, Math.round(p.size / 20))}`);
  }
  m.out("-".repeat(86), "Total".padEnd(56) + `${between(18, 30).toFixed(1).padStart(5)} MB/s | ${(total + " M").padStart(6)}     00:0${Math.min(9, Math.round(total / 25))}`);
  for (const [s, line] of [[0.6, "Running transaction check"], [0.4, "Transaction check succeeded."], [0.3, "Running transaction test"], [1.2, "Transaction test succeeded."], [0.1, "Running transaction"]]) {
    yield s;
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
const well = (a) => a.connected && !a.away && !a.blocked.length; // away: its owner's steps took it out of service

// A script gets its machine as m, with m.out to print lines, m.fact to report a fact and m.no to print why it doesn't pass, and
// then its arguments. It gives its exit code, or nothing for 0.
const SCRIPTS = {
  *"unit-active"(m, unit) {
    if (m.a.trouble.unit === unit) return m.no(3, `${unit} is inactive`);
    m.out(`${unit} is active`);
  },
  *tcp(m, to) {
    const there = AGENTS.get(to.split(":")[0]);
    if (there && !well(there)) return m.no(1, `connect to ${to}: Connection refused`);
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
    if (!well(there)) return m.no(1, `connect to ${peer}:${ports[0]}: Connection refused`);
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
    m.fact("updates.pending", m.a.pending.length);
    m.fact("updates.security", secure(m.a));
    m.fact("reboot.required", outdated(m.a) ? 1 : 0);
    m.fact("kernel.running", kernelVersion(m.a.kernel));
  },
  *"dnf-check"(m) {
    refresh(m.a);
    m.out("+ dnf -q check-update --refresh");
    yield between(2, 6);
    if (m.a.pending.length) m.out("", ...m.a.pending.map((p) => `${(p.name + ".x86_64").padEnd(34)}${p.version.padEnd(30)}baseos`));
    yield* needsRestarting(m);
    m.fact("updates.pending", m.a.pending.length);
    m.fact("updates.security", secure(m.a));
    m.fact("reboot.required", outdated(m.a) ? 1 : 0);
    m.fact("kernel.running", kernelVersion(m.a.kernel));
    m.fact("summary", m.a.pending.length ? `${some(m.a.pending.length, "update")} pending, ${secure(m.a)} security` : "up to date");
  },
  *"dnf-patch"(m) {
    refresh(m.a);
    const n = m.a.pending.length;
    yield* upgrade(m);
    m.a.pending = [];
    m.a.trouble.afterPatch?.();
    yield 0.5;
    yield* needsRestarting(m);
    m.fact("updates.pending", 0);
    if (!n && !outdated(m.a)) {
      m.fact("summary", "nothing to install");
      return 11;
    }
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
      return m.no(12, "error: timed out waiting for the condition after 15m0s", "still on the node: media/postgres-0 (PodDisruptionBudget media/postgres)");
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
    if (m.a.trouble.behind) return m.no(12, `${m.a.host} is 412 MB behind; the limit is 16 MB`);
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
const title = (r) => `${r.job} #${r.n}`;
const UNBLOCK = ". Look at the machine, do what is left, and then: sudo upkeep unblock";

const RUNS = []; // of every agent, the latest last
function tell(r, m) {
  m = { n: r.messages.length + 1, at: now(), ...m };
  r.messages.push(m);
  for (const f of r.readers) f(m);
  happened();
}

// ask asks an agent for a job, for whoever by names, as the Upkeep server does. It gives the run, or why the agent refuses.
function ask(a, job, by) {
  const b = a.blocked[0], lease = a.jobs[job].some((s) => s.lease);
  if (a.running) return { refused: `it is running ${title(a.running)}, and runs one job at a time` };
  if (b && lease) {
    return { refused: `it is blocked since ${stamp(b.since)}, and ${job} needs the lease. The reason is ${title(runOf(a, b.run))}, ${b.why}. Look at the machine, then run upkeep unblock on it, as root` };
  }
  const n = (a.numbers[job] = (a.numbers[job] || 0) + 1);
  const r = { agent: a.name, run: `${job}-${n}`, job, n, by: "the Upkeep server, for " + by, started: now(), messages: [], facts: {}, commands: 0,
    readers: new Set(), ends: [] }; // who is told of each message, and of its end
  a.runs.push(r);
  RUNS.push(r);
  a.running = r;
  tell(r, { text: `started, asked for by ${r.by}`, by: r.by });
  go(carryOut(a, r));
  return { run: r };
}
const runOf = (a, name) => a.runs.find((r) => r.run === name);

function* carryOut(a, r) {
  const steps = a.jobs[r.job], g = GROUPS[a.group], needs = steps.findIndex((s) => s.lease), closing = steps.findLastIndex((s) => s.lease);
  const noReturn = steps.findIndex((s) => s.lease && !s.undo), done = new Set(); // done: the steps of which a command has run
  let asked = "", stays = "", warned = ""; // the step that asked for the reboot; why there was none; the step that had a warning
  const say = (text, more) => tell(r, { text, ...more });

  // The command with the next number. what is the part of the run that it belongs to, and step its step, if it has one.
  function* command(argv, what, step) {
    const n = ++r.commands, began = now(), line = `command ${two(n)}, ${argv.join(" ")}`, facts = [];
    let quiet = true;
    say(`${what}: ${line}`, step && { step: step.name });
    yield between(0.2, 0.7);
    const out = (...lines) => { quiet = false; for (const text of lines) tell(r, { command: n, text }); };
    const code = (yield* SCRIPTS[argv[0].split("/").pop()]({
      a, out,
      no: (code, ...lines) => { out(...lines); return code; },
      fact: (key, value) => { facts.push([key, String(value)]); },
    }, ...argv.slice(1))) || 0;
    const side = needs >= 0 && steps.indexOf(step) < needs ? "before" : "after";
    const news = facts.filter(([key, value]) => { const was = r.facts[key]?.[side]; return was?.value !== value || was.step !== step.name; });
    for (const [key, value] of news) {
      (r.facts[key] ??= {})[side] = { value, step: step.name };
      (a.facts[r.job] ??= {})[key] = { job: r.job, key, value, run: r.run, step: step.name, at: now() };
    }
    if (news.length) say(`step ${step.name} reported ${news.sort().map((f) => f.join("=")).join(", ")}`, { step: step.name });
    if (quiet && (code === 0 || code === 10)) say(`command ${two(n)} printed nothing, and passed in ${took(now() - began)}${code ? " with exit code 10" : ""}`, step && { step: step.name });
    return { code, line: `${line}: exit code ${code}${{ 11: " (nothing to do)", 12: " (not now)" }[code] || ""}` };
  }

  // The other members, and the service as its clients see it: why one of them isn't well, or "".
  function* checks(shared) {
    for (const [what, argv] of [...others(a).flatMap((o) => g.peer.map((c) => [`the peer check of ${o.name}`, c.map((x) => x.replace("{peer}", o.name))])),
      ...(shared ? g.shared.map((c) => ["the shared check", c]) : [])]) {
      const c = yield* command(argv, what);
      if (c.code) return `${what} didn't pass: ${c.line}`;
    }
    return "";
  }

  // Why the run doesn't get the lease, or "".
  function* lease() {
    say("it asks the other members of the group for the lease");
    const since = now(), silent = (names) => `${names.join(" and ")} didn't answer. Nobody gets the lease until every member answers: see whether each is up and its agent runs, ` +
      "and take one that is gone for good out of the group's members";
    a.lease = { run: r.run, held: false, since, waits: silent(others(a).map((o) => o.name)) };
    yield between(0.3, 1.5);
    const holder = g.lease && AGENTS.get(g.lease.agent), mute = others(a).filter((o) => !o.connected).map((o) => o.name);
    if (holder?.connected) return `needs the lease, and ${holder.name} has it since ${stamp(g.lease.since)}, for ${title(g.lease.run)}, asked for by ${g.lease.run.by}`;
    if (mute.length) {
      a.lease.waits = silent(mute);
      yield 60;
      return `needs the lease, and ${silent(mute)}`;
    }
    g.lease = { agent: a.name, run: r, since };
    r.leaseTaken = now();
    a.lease = { run: r.run, held: true, since };
    say("every other member says yes to the lease");
    const why = yield* checks(true);
    return why && `isn't started, because ${why}`;
  }
  function over() {
    a.lease = null;
    if (g?.lease?.run !== r) return;
    g.lease = null;
    r.leaseOver = a.lastOut = now();
    say("the lease is over, and another member can have it");
  }

  function* reboot(step) {
    if (step.reboot === "always") asked = step.name;
    if (!asked) return say(`step ${step.name}: not needed`, { step: step.name });
    const why = limit(a) || (g && [...done].some((s) => s.lease) && (yield* checks(false)));
    if (why) {
      stays = `not rebooted: ${why}`;
      return say(`step ${step.name}: ${stays}`, { step: step.name });
    }
    say(`step ${step.name}: the agent asks systemd to reboot the machine${asked === step.name ? "" : `, because step ${asked} asked for it`}. The run goes on after the boot`, { step: step.name });
    const began = now();
    yield between(1, 3);
    goesDown(a, began);
    yield a.trouble.boot || between(55, 95);
    Object.assign(a, { booted: now() - whole(15, 30) * 1000, kernel: a.installed, reboot: null });
    asked = "";
    comesBack(a);
    const away = now() - began;
    say("the agent is back after a reboot", { step: step.name });
    if (away > BOOT_TIMEOUT) {
      warned = step.name;
      say(`step ${step.name}: warning: the machine was away for ${took(away)}, and reboot_limit.boot_timeout is ${took(BOOT_TIMEOUT)}`, { step: step.name, bad: true });
    }
    say(`step ${step.name}: the machine was back after ${took(away)}`, { step: step.name });
    if (!g) return;
    say(`it asks the other members of the group for the lease again, because the machine has booted or its group has changed. ${away > BOOT_TIMEOUT
      ? `It was away for long, or its clock is behind, so if one doesn't answer within ${took(BOOT_TIMEOUT)}, the agent is blocked` : "If one doesn't answer within 1m, the run goes on"}`);
    yield between(0.3, 1.5);
    say("the machine still has the lease: every other member says so");
  }

  // A step with its tries: how the run ends because of it, and why, or nothing if it passed. phase is what it is for, once the run ends early.
  function* carry(step, phase) {
    const i = steps.indexOf(step), began = now(), last = i === closing, list = [...step.run, ...(last && g ? g.shared : [])];
    const passes = last && g ? 1 + Math.ceil(60 / step.every) : 1; // in a group the closing check has to go on passing for a minute
    for (let n = 1, passed = 0; ; n++) {
      let bad = "";
      for (const argv of list) {
        const shared = !step.run.includes(argv), c = yield* command(argv, `step ${step.name}${n > 1 ? `, try ${n}` : ""}${phase ? ", " + phase : ""}`, step);
        const early = !phase && !last && (noReturn < 0 || i < noReturn || (i === noReturn && !done.has(step))) && { 11: "nothing to do", 12: "deferred" }[c.code];
        done.add(step);
        if (c.code === 10 && !shared) {
          asked ||= step.name;
          a.reboot ||= { run: r.run, step: step.name, since: now() };
        }
        const where = `step ${step.name}${n > 1 ? `, try ${n} in ${took(now() - began)}` : ""}: `;
        if (early) return { as: early, why: where + c.line };
        if (!c.code || (c.code === 10 && !shared) || (c.code === 11 && !phase && !last)) continue;
        bad = (shared ? "the shared check, " : "") + c.line + (shared ? ", and it passes only with 0" : c.code !== 11 && c.code !== 12 ? "" : last ? ", but the closing check passes only with 0 or 10"
          : phase ? ", but putting things back passes only with 0 or 10" : `, but the run is past its point of no return, step ${steps[noReturn].name}`);
        if (passed) bad = `it had passed ${passed === 1 ? "once" : `${passed} times in a row`}, and then ${bad}`;
        if (!step.every || now() - began + step.every * 1000 > step.tries * 1000) {
          say(`step ${step.name} failed after ${took(now() - began)}: ${bad}`, { step: step.name, bad: true });
          return { as: step.lease ? "blocked" : "failed", why: where + bad };
        }
        break;
      }
      if (bad) say(`step ${step.name}: ${bad}; the next try is in ${took(step.every * 1000)}`, { step: step.name, bad: true });
      else if (++passed === passes) return say(`step ${step.name} passed in ${took(now() - began)}`, { step: step.name });
      else say(`step ${step.name} passed ${passed} of ${passes} times in a row; the next try is in ${took(step.every * 1000)}`, { step: step.name });
      if (bad) passed = 0;
      yield step.every;
    }
  }

  let end = null; // {as, why}, once the run doesn't end well
  for (const step of steps) {
    if (g && step === steps[needs]) {
      const why = yield* lease();
      if (why) {
        end = { as: "deferred", why: `step ${step.name} ${why}` };
        break;
      }
    }
    end = (yield* step.reboot ? reboot(step) : carry(step)) || null;
    if (!end) continue;
    if (end.as === "blocked" || !step.lease) break;
    say(`it ends early, as ${end.as}: ${end.why}`);
    // What was done is put back, and the closing check says whether the lease may be given back.
    for (const s of [...new Set([...done].map((x) => steps.find((y) => y.name === x.undo)).filter(Boolean)), steps[closing]]) {
      const worse = yield* carry(s, s === steps[closing] ? "closing check" : "putting back");
      if (worse) end = { as: "blocked", why: `${end.why}; then ${worse.why}` };
      if (worse) break;
    }
    break;
  }

  let { as, why } = end || { as: "succeeded", why: "" };
  if (as === "blocked") a.blocked.push({ run: r.run, why, since: now() });
  else over();
  if (stays) {
    if (as === "succeeded") as = "reboot pending";
    why = [why, `a reboot is still needed: ${`step ${asked}`} asked for it; ${stays}`].filter(Boolean).join("; ");
  }
  Object.assign(r, { ended: now(), result: as, text: `${as} after ${took(now() - r.started)}${warned && `, with a warning at step ${warned}`}${why && ": " + why}${as === "blocked" ? UNBLOCK : ""}` });
  a.running = null;
  say(r.text, { result: as, bad: FAILED.includes(as) || undefined });
  if (as === "succeeded") succeeded(r);
  for (const f of r.ends) f(as);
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
const server = { name: "upkeep01" + DOMAIN, started: 0 };

function goesDown(a, asked) {
  Object.assign(a, { connected: false, went: now(), reboots: asked });
  if (a.name !== server.name) note({ kind: "connection", agent: a.name, text: "went down for its reboot" });
}
function comesBack(a) {
  const away = now() - a.went, rebooted = !!a.reboots;
  a.reboots = 0;
  if (a.name === server.name) {
    starts();
    return;
  }
  connects(a);
  note({ kind: "connection", agent: a.name, away, text: rebooted ? `back after a reboot, away for ${goes(away)}` : `reconnected after ${goes(away)}, version ${VERSION}` });
}
const connects = (a) => Object.assign(a, { connected: true, heard: now() }); // heard: when it last said what its config is
// The server starts, and the agents connect to it, the one on its own machine at once.
function starts() {
  server.started = now();
  note({ kind: "connection", text: `the Upkeep server started, version ${VERSION}` });
  let last = 0;
  for (const a of AGENTS.values()) {
    const t = now() + (a.name === server.name ? 0 : between(2, 40) * 1000);
    last = Math.max(last, t);
    Object.assign(a, { connected: false, went: now() });
    at(t, () => { connects(a); note({ kind: "start", agent: a.name, text: `connected, version ${VERSION}` }); });
  }
  at(last, () => note({ kind: "connection", text: `all ${AGENTS.size} agents connected within ${goes(now() - server.started)} of the server's start` }));
}

// ---------- the server: its schedules ----------

const DAYS = ["sun", "mon", "tue", "wed", "thu", "fri", "sat"];
let doc = { revision: 0, schedules: [] }, plan = 0;
const CHANGES = [], STATES = {}, GOING = {}, SCHED_RUNS = Object.create(null); // the latest first; by the schedule's name; and its runs, the latest first, by a name that may come from the address
const stateOf = (name) => (STATES[name] ??= { runs: 0 });
const agentsOf = (sc) => [...new Set(sc.targets.flatMap((t) => (t.startsWith("group:") ? GROUPS[t.slice(6)].members : [t])))].map((n) => AGENTS.get(n));

const daysOf = (sc) => sc.days?.join(", ") || "every day";
function describe(sc) {
  return `${sc.job} on ${sc.targets.join(", ")}, ${daysOf(sc)} ${sc.window ? "in " + sc.window : "at " + sc.at}${sc.at_once > 1 ? `, ${sc.at_once} at once` : ""}${sc.wait ? `, waiting ${sc.wait} between two` : ""}${sc.stop_on_failure ? "" : ", going on after a failure"}`;
}
function changed(old, sc) {
  if (!old) return `added ${sc.name}: ${describe(sc)}`;
  const parts = [["job", (s) => s.job], ["targets", (s) => s.targets.join(", ")], ["days", daysOf], ["at", (s) => s.at], ["window", (s) => s.window], ["at_once", (s) => s.at_once],
    ["wait", (s) => s.wait], ["stop_on_failure", (s) => s.stop_on_failure]].map(([k, of]) => [k, of(old) ?? "none", of(sc) ?? "none"]).filter(([, a, b]) => a !== b);
  return `changed ${sc.name}: ${parts.map(([k, a, b]) => `${k} ${a} → ${b}`).join("; ")}`;
}
// A person or a program saves one schedule, new or changed.
function save(by, reason, sc) {
  sc = { at_once: 1, stop_on_failure: true, ...sc };
  const old = doc.schedules.find((s) => s.name === sc.name);
  doc = { revision: doc.revision + 1, schedules: old ? doc.schedules.map((s) => (s === old ? sc : s)) : [...doc.schedules, sc] };
  CHANGES.unshift({ revision: doc.revision, at: now(), by, reason, what: [changed(old, sc)] });
  stateOf(sc.name).next = nextStart(sc, now());
  wait();
}

const clockAt = (day, hhmm) => day + Number(hhmm.slice(0, 2)) * HOUR + Number(hhmm.slice(3)) * MIN;
function nextStart(sc, after) {
  for (let day = Math.floor(after / DAY) * DAY; ; day += DAY) {
    const t = clockAt(day, sc.at || sc.window.slice(0, 5));
    if (t > after && (!sc.days || sc.days.includes(DAYS[new Date(day).getUTCDay()]))) return t;
  }
}
// The next start of any schedule: an older wait ends without one.
function wait() {
  const mine = ++plan, t = Math.min(...doc.schedules.map((sc) => stateOf(sc.name).next));
  at(t, () => {
    if (mine !== plan) return;
    for (const sc of doc.schedules) {
      const st = stateOf(sc.name), start = st.next;
      if (start > now()) continue;
      st.next = nextStart(sc, now());
      const off = st.paused ? "it is paused" : st.blocked ? "it is blocked" : GOING[sc.name] ? `its run #${GOING[sc.name].run.n} still goes on` : "";
      if (!off) begin(sc, start);
      else st.missed = { start, why: off };
      if (off && !st.paused && !st.blocked) note({ kind: "alert", schedule: sc.name, text: `didn't start: ${off}` });
    }
    wait();
  });
}

function begin(sc, from) {
  const st = stateOf(sc.name), length = sc.window && (clockAt(0, sc.window.slice(6)) - clockAt(0, sc.window.slice(0, 5)) + DAY) % DAY;
  const run = { schedule: sc.name, n: ++st.runs, started: now(), from, until: sc.window && from + length, settings: sc, agents: agentsOf(sc).map((a) => ({ agent: a.name, group: a.group, state: "waiting" })) };
  st.last_start = now();
  (SCHED_RUNS[sc.name] ??= []).unshift(run);
  drive((GOING[sc.name] = { run, halt: "", active: new Map(), places: Array(sc.at_once).fill(0), groups: {} })); // active: a turn → its place; and from when each place and group is free
  if (run.until) at(run.until, () => drive(GOING[sc.name]));
}

// drive starts the agents of a schedule's run that may start now, and ends the run when each has had its turn.
function drive(g) {
  if (!g || g.run.ended) return;
  const { run, active } = g, sc = run.settings, t = now();
  if (run.until && t >= run.until) g.halt ||= `the schedule's window closed at ${sc.window.slice(6)}`;
  if (g.halt) for (const turn of run.agents) if (turn.state === "waiting") Object.assign(turn, { state: "skipped", note: g.halt });
  for (;;) {
    const busy = new Set([...active.keys()].map((x) => x.group)), turn = run.agents.find((x) => x.state === "waiting" && !(x.group && (busy.has(x.group) || g.groups[x.group] > t)));
    const place = g.places.findIndex((free, i) => free <= t && ![...active.values()].includes(i));
    if (!turn || place < 0) break;
    const a = AGENTS.get(turn.agent), off = a.paused ? `it is paused, by ${a.paused.by}` : a.connected ? "" : "it isn't connected to the Upkeep server";
    if (off) {
      Object.assign(turn, { state: "skipped", note: off, ended: t });
      continue;
    }
    Object.assign(turn, { state: "asking", started: t });
    active.set(turn, place);
    at(t + between(0.1, 0.6) * 1000, () => {
      const got = ask(a, sc.job, "schedule " + run.schedule);
      if (got.refused) return ends(g, turn, "refused", got.refused);
      Object.assign(turn, { state: "running", run: got.run.run, born: got.run.started });
      got.run.ends.push((as) => ends(g, turn, as));
    });
  }
  if (!active.size && !run.agents.some((x) => x.state === "waiting")) finish(g);
  happened();
}

const FAILED = ["failed", "blocked"], PASSED = ["succeeded", "nothing to do", "reboot pending"];
function ends(g, turn, state, said) {
  const { run } = g, sc = run.settings, free = now() + (turn.run && sc.wait ? Number.parseInt(sc.wait, 10) * MIN : 0);
  Object.assign(turn, { state, note: said, ended: now() });
  g.places[g.active.get(turn)] = free;
  g.active.delete(turn);
  if (turn.group) g.groups[turn.group] = free;
  if (FAILED.includes(state) && sc.stop_on_failure) {
    g.halt ||= `${turn.agent} failed`;
    block(run, { agent: turn.agent, run: turn.run, why: `${turn.run} failed${state === "blocked" ? ", and blocked the agent" : ""}` });
  }
  drive(g);
  if (free > now()) at(free, () => drive(g));
}
function finish({ run }) {
  const passed = run.agents.filter((t) => PASSED.includes(t.state)).length, rest = run.agents.filter((t) => !PASSED.includes(t.state));
  run.ended = now();
  run.result = rest.some((t) => FAILED.includes(t.state)) ? "failed" : rest.length ? "incomplete" : "succeeded";
  run.summary = [`${passed} of ${run.agents.length} agents passed`, rest.map((t) => `${t.agent} ${t.state}`).join(", ")].filter(Boolean).join("; ");
  delete GOING[run.schedule];
  note({ kind: "run", text: run.summary, schedule: run.schedule, n: run.n, result: run.result });
}

// A failure blocks its schedule until the job has succeeded on the agent, or a person resumes the schedule anyway.
function block(run, failure) {
  const st = stateOf(run.schedule);
  if (!st.blocked) {
    st.blocked = { at: now(), run: run.n, failed: [] };
    note({ kind: "alert", text: "blocked: " + failure.why, agent: failure.agent, run: failure.run, schedule: run.schedule, n: run.n });
  }
  if (!st.blocked.failed.some((f) => f.agent === failure.agent)) st.blocked.failed.push(failure);
}
function succeeded(r) {
  for (const sc of doc.schedules) {
    const st = stateOf(sc.name), left = st.blocked?.failed.filter((f) => f.agent !== r.agent);
    if (sc.job !== r.job || !st.blocked || left.length === st.blocked.failed.length) continue;
    st.blocked = left.length ? { ...st.blocked, failed: left } : null;
    if (!st.blocked) note({ kind: "alert", text: "no longer blocked: the job succeeded", agent: r.agent, run: r.run, schedule: sc.name });
  }
}
function pause(name, by, reason) {
  stateOf(name).paused = { at: now(), by, reason };
  note({ kind: "person", text: "paused the schedule", by, reason, schedule: name });
}
function resumeAnyway(name, by, reason) {
  note({ kind: "person", text: `resumed the schedule anyway, blocked by ${stateOf(name).blocked.failed.map((f) => f.agent).join(", ")}`, by, reason, schedule: name });
  stateOf(name).blocked = null;
}
function runNow(host, job, by, reason) {
  const a = agent(host), got = ask(a, job, by);
  note({ kind: "person", text: got.refused ? `asked for ${job}, which the agent refused: ${got.refused}` : "asked for a run", by, reason, agent: a.name, run: got.run?.run });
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
]) ago(weeks * 7 + 1, "16:00", () => save(by, reason || `schedules.yaml in Git at ${hex(7)}`, sc));

ago(49, "01:59", () => wrong("game01", { unit: "gameserver.service" }, 3));
ago(49, "10:12", () => runNow("game01", "patch", "alice", "the game server runs again"));
ago(41, "01:59", () => wrong("ldap02", { boot: 660 }, 3));
ago(40, "23:00", () => away(agent("k3s02"), 3));
ago(30, "17:00", () => runNow("k3s01", "reboot", "bob", "try the drain before the k3s schedule"));
ago(28, "01:59", () => afterPatch("backup01", { lock: 2 }));
ago(21, "01:59", () => wrong("db01", { behind: true }, 1));
ago(20, "13:00", () => runNow("game01", "reboot", "alice", "the game server is stuck"));
ago(20, "01:59", () => wrong("ldap01", { replication: true }, 2));
ago(19, "01:59", () => wrong("k3s02", { budget: true }, 3));
ago(17, "15:24", () => away(agent("game01"), 7));
ago(14, "01:59", () => wrong("wrk04", { unit: "worker.service" }, 1));
ago(14, "09:36", () => runNow("wrk04", "patch", "bob", "the worker runs again"));
ago(9, "02:59", () => wrong("storage01", { resilver: true }, 5));
ago(9, "14:36", () => save("alice", "Ceph takes longer since the new disks", { ...doc.schedules.find((s) => s.name === "storage"), window: "03:00-07:00" }));
ago(7, "01:59", () => afterPatch("backup01", { lock: Infinity }));
ago(6, "09:18", () => resumeAnyway("apps", "alice", "the repair of backup01 takes days; patch the others"));
ago(5, "12:12", () => away(agent("home01"), 12));
ago(3, "16:30", () => runNow("home01", "reboot", "bob", "its integrations hang"));
ago(2, "02:59", () => wrong("ceph02", { heals: 380 }, 5));
ago(2, "12:00", () => runNow("ldap01", "find-updates", "bob", "is the openssl fix out?"));
ago(2, "16:18", () => runNow("media01", "patch", "alice", "openssl security fix"));
ago(1, "15:12", () => pause("storage", "alice", "new disks in ceph02 this week"));
function away(a, minutes) { // its network is gone
  Object.assign(a, { connected: false, went: now() });
  note({ kind: "connection", agent: a.name, text: "disconnected" });
  at(now() + minutes * MIN, () => comesBack(a));
}
runTo(START - 1);
opened = performance.now();

// From here on it goes by the clock.
function live() {
  runTo(now());
  clearTimeout(timer);
  timer = setTimeout(live, Math.min(Math.max(ahead[0][0] - now(), 0) / rate, HOUR));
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
const summary = (r) => (r.facts.summary?.after || r.facts.summary?.before)?.value;
const short = ({ run, job, started, ended, result }) => ({ run, job, started, ended, result });
const full = (r) => ({ ...short(r), agent: r.agent, by: r.by, text: r.text, steps: stepsOf(r.messages), summary: summary(r), lease_taken: r.leaseTaken, lease_over: r.leaseOver });

// The latest runs of every agent. Those of one beyond half of them come only where there is room.
function allRuns(limit) {
  const of = {}, some = [], more = [];
  for (const r of latest(RUNS)) ((of[r.agent] = (of[r.agent] || 0) + 1) <= (limit + 1) / 2 ? some : more).push(r);
  return [...some, ...more].slice(0, limit).sort((a, b) => b.started - a.started || (a.agent < b.agent ? -1 : a.agent > b.agent ? 1 : a.run < b.run ? -1 : 1));
}

function agentInfo(a) {
  const running = a.running, newest = {}; // of each job, the last run that passed or stays
  for (const r of a.runs) if (r.result) newest[r.job] = r;
  const lasts = Object.values(newest).sort((x, y) => y.started - x.started), last = lasts.find((r) => ["failed", "blocked", "deferred"].includes(r.result)) || lasts[0];
  const certificate = { use: "connection", until: a.certificate }, expires = a.certificate < now() + 30 * DAY ? certificate : undefined;
  const down = !a.connected && a.reboots && now() < a.reboots + BOOT_TIMEOUT;
  return {
    name: a.name, connected: a.connected, group: a.group, version: VERSION, jobs: Object.keys(a.jobs), next: nextOf(a),
    status: down ? "down" : !a.connected ? "lost" : a.blocked.length ? "blocked" : running ? "running" : expires ? "certificate expires" : a.reboot ? "reboot pending" : a.paused ? "paused" : "online",
    running: running ? { ...full(running), agent: undefined } : undefined, last: last && short(last), last_out: a.lastOut, down_since: down ? a.reboots : undefined, lost_since: a.connected || down ? undefined : a.went,
    said_at: a.connected ? undefined : a.went, blocked: a.blocked.length ? a.blocked : undefined, reboot: a.reboot || undefined, lease: a.lease || undefined, certificate, expires, paused: a.paused,
  };
}
// When the schedules next start its jobs: the one in which it waits now, then the soonest, and last those that are off.
function nextOf(a) {
  const next = doc.schedules.filter((sc) => agentsOf(sc).includes(a)).map((sc) => {
    const st = stateOf(sc.name), off = a.paused ? "agent paused" : st.blocked ? "blocked" : st.paused ? "paused" : undefined, going = GOING[sc.name]?.run;
    const waits = !a.paused && going?.agents.some((t) => t.agent === a.name && t.state === "waiting") ? going.n : undefined;
    return { schedule: sc.name, job: sc.job, lease: a.jobs[sc.job].some((s) => s.lease) || undefined, at: off ? undefined : st.next, off, waits };
  });
  const rank = (n) => (n.waits ? 0 : n.at || Infinity);
  return next.length ? next.sort((x, y) => (rank(x) === rank(y) ? 0 : rank(x) - rank(y))) : undefined;
}

function config(a) {
  const g = GROUPS[a.group], argv = (list) => list.map((c) => c.join(" "));
  return {
    group: a.group, members: g?.members, boot_timeout: goes(BOOT_TIMEOUT), time_zone: "UTC", version: VERSION, heard: a.heard, file: yaml(a), peer_check: g && argv(g.peer), shared_check: g && argv(g.shared),
    jobs: Object.entries(a.jobs).map(([name, steps]) => {
      const back = steps.find((s) => s.lease && !s.undo);
      return { name, remote: true, lease: !!back, reboot: steps.some((s) => s.reboot), steps: steps.map((s) => ({ name: s.name, lease: s.lease, reboot: s.reboot, no_return: s === back || undefined })) };
    }),
  };
}

function activity(kind, name) {
  if (kind && !["person", "run", "connection", "alert"].includes(kind)) throw no(400, "kind is one of person, run, connection, alert, or left out for all");
  const a = name && known(name), all = [];
  for (const k of ["person", "run", "connection", "alert", "start"]) {
    if (k === "start" ? a && (!kind || kind === "connection") : !kind || kind === k) {
      all.push(...latest(ENTRIES.filter((e) => e.kind === k && (!a || e.agent === name))).slice(0, 200).map((e) => (k === "start" ? { ...e, kind: "connection" } : e)));
    }
  }
  if (!kind || kind === "run") {
    for (const r of a ? latest(a.runs).slice(0, 200) : allRuns(200)) all.push({ at: r.ended || r.started, kind: "run", text: r.text, by: r.by, agent: r.agent, run: r.run, result: r.result, summary: summary(r) });
  }
  if (!a && (!kind || kind === "person")) all.push(...CHANGES.slice(0, 200).map((c) => ({ at: c.at, kind: "person", by: c.by, reason: c.reason, text: c.what.join("; ") })));
  all.sort((x, y) => y.at - x.at);
  // Of all agents together: not that one went, if it was soon back, and at most 50 entries of one.
  const back = {}, of = {};
  return (a ? all : all.filter((e) => {
    if (!e.agent || e.kind !== "connection") return true;
    const drop = back[e.agent] && e.text === "disconnected";
    back[e.agent] = e.away < MIN;
    return !drop;
  }).filter((e) => !e.agent || (e.kind !== "run" && e.kind !== "connection") || (of[e.agent] = (of[e.agent] || 0) + 1) <= 50)).slice(0, 200);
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
  if (!a) throw no(404, `${name} isn't in the Upkeep server's list of agents`);
  return a;
}
function knownRun(name, run) {
  const r = runOf(known(name), run);
  if (!r) throw no(404, `the Upkeep server has no run ${run} of ${name}`);
  return r;
}
const NAME = /^[a-z][a-z0-9-]{0,62}$/, RUN = /^[a-z][a-z0-9-]{0,62}-[1-9]\d{0,18}(\.[1-9]\d{0,8})?$/;
function schedRuns(name) {
  if (!NAME.test(name)) throw no(404, `${name} isn't a schedule's name`);
  if (!SCHED_RUNS[name] && !doc.schedules.some((sc) => sc.name === name)) throw no(404, `there is no schedule ${name}, and it has no runs`);
  return SCHED_RUNS[name] || [];
}
function status({ name }) {
  const st = stateOf(name), last = SCHED_RUNS[name]?.find((r) => r.ended);
  return { name, paused: st.paused, blocked: st.blocked || undefined, missed: st.missed, next: st.next, going: GOING[name]?.run.n, runs: st.runs, last_start: st.last_start,
    last: last && { n: last.n, ended: last.ended, result: last.result, summary: last.summary } };
}

// What the server answers to each GET: q is the query, and then what is in the path.
const ANSWERS = {
  "/me": () => ({ name: "you", role: "operator", via: "sign-in", until: now() + 12 * HOUR, changes: true, second_factor: false }),
  "/server": () => ({ name: server.name, version: VERSION, started: server.started, time_zone: "UTC", agents: AGENTS.size, connected: [...AGENTS.values()].filter((a) => a.connected).length,
    certificates: [{ use: "server", until: START + 254 * DAY }, { use: "people", until: START + 61 * DAY }], schedules: doc.schedules.length, revision: doc.revision }),
  "/agents": () => ({ agents: [...AGENTS.values()].map(agentInfo).sort((a, b) => (a.name < b.name ? -1 : 1)) }),
  "/groups": () => ({ groups: Object.values(GROUPS).map(({ name, members }) => ({ name, members })) }),
  "/facts": () => ({ agents: Object.fromEntries([...AGENTS.values()].map((a) => [a.name, Object.fromEntries(Object.entries(a.facts).map(([job, f]) => [job, Object.fromEntries(Object.values(f).map(({ key, value }) => [key, value]))]))])) }),
  "/runs": () => ({ runs: allRuns(300).map((r) => ({ agent: r.agent, ...short(r) })) }),
  "/find": (q) => find(q.get("q") || ""),
  "/activity": (q) => ({ time_zone: "UTC", entries: activity(q.get("kind"), q.get("agent")) }),
  "/agents/{agent}/config": (q, name) => config(known(name)),
  "/agents/{agent}/facts": (q, name) => ({ facts: Object.values(known(name).facts).flatMap(Object.values).sort((a, b) => (a.job + " " + a.key < b.job + " " + b.key ? -1 : 1)) }),
  "/agents/{agent}/runs": (q, name) => {
    const n = {}, job = q.get("job"), each = Number(q.get("each")) || 200;
    return { runs: latest(known(name).runs).filter((r) => (!job || r.job === job) && (n[q.get("each") ? r.job : ""] = (n[q.get("each") ? r.job : ""] || 0) + 1) <= each).map(full) };
  },
  "/agents/{agent}/runs/{run}/facts": (q, name, run) => ({ facts: Object.entries(knownRun(name, run).facts).sort().map(([key, f]) => ({ key, ...f })) }),
  "/schedules": () => ({ revision: doc.revision, time_zone: "UTC", schedules: doc.schedules, status: doc.schedules.map(status), warnings: [] }),
  "/schedules/changes": () => ({ time_zone: "UTC", changes: CHANGES.slice(0, 200) }),
  "/schedules/{name}/runs": (q, name) => ({ time_zone: "UTC", runs: schedRuns(name).slice(0, 100) }),
  "/schedules/{name}/runs/{n}": (q, name, n) => {
    if (!NAME.test(name) || !/^\d{1,18}$/.test(n) || n < 1) throw no(404, "a schedule's run is a schedule's name and a number, from 1");
    const run = SCHED_RUNS[name]?.find((r) => r.n === Number(n));
    if (!run) throw no(404, `schedule ${name} has no run #${n}`);
    return { time_zone: "UTC", run, runs: run.agents.filter((t) => t.run).map((t) => full(knownRun(t.agent, t.run))) };
  },
};
const PATHS = Object.entries(ANSWERS).map(([path, f]) => [new RegExp(`^${path.replace(/\{\w+\}/g, "([^/]+)")}$`), f]);

// A run's messages, one JSON object a line. With follow the answer stays open until the run ends, or the page leaves it. A run
// that isn't there is waited for, for 30 seconds, as its first messages may be on their way.
async function messages(name, run, q, signal) {
  known(name);
  if (!RUN.test(run)) throw no(404, `${run} isn't a run's name, such as patch-15`);
  const follow = q.get("follow") === "1";
  for (let i = 0; follow && !runOf(known(name), run) && i < 300; i++) {
    await new Promise((go) => setTimeout(go, 100));
    signal?.throwIfAborted();
  }
  const r = knownRun(name, run), lines = (all) => all.map((m) => JSON.stringify(m) + "\n").join("");
  const body = lines(r.messages.slice((Number(q.get("from")) || 1) - 1));
  if (!follow || r.result) return new Response(body, { headers: { "Content-Type": "application/x-ndjson" } });
  let each;
  return new Response(new ReadableStream({
    start(to) {
      each = (m) => { to.enqueue(lines([m])); if (m.result) to.close(); };
      if (body) to.enqueue(body);
      r.readers.add(each);
      signal?.addEventListener("abort", () => { r.readers.delete(each); to.error(signal.reason); });
    },
    cancel() { r.readers.delete(each); },
  }).pipeThrough(new TextEncoderStream()), { headers: { "Content-Type": "application/x-ndjson" } });
}

const answer = (status, body) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
globalThis.fetch = async (url, { method = "GET", signal } = {}) => {
  signal?.throwIfAborted();
  const [, path, query] = /^\/api\/v1(\/[^?]*)\??(.*)$/.exec(url) || [];
  if (!path) throw new TypeError("Failed to fetch"); // nothing goes out
  if (method !== "GET") return answer(501, { error: "The demo can't do this yet" });
  const q = new URLSearchParams(query), of = /^\/agents\/([^/]+)\/runs\/([^/]+)\/messages$/.exec(path);
  try {
    if (of) return await messages(decodeURIComponent(of[1]), decodeURIComponent(of[2]), q, signal);
    for (const [form, f] of PATHS) {
      const m = form.exec(path);
      if (m) return answer(200, f(q, ...m.slice(1).map(decodeURIComponent)));
    }
    return new Response("404 page not found\n", { status: 404 });
  } catch (e) {
    if (!e.status) throw e;
    return answer(e.status, { error: e.message });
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
    if (cur.ready && !document.hidden) look(cur);
  }, 1000);
}

live();
})();
