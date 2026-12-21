# Upkeep: roadmap

Upkeep is built in increments. Each one is small enough to review in one
sitting, works on its own, and is reviewed for security and simple operation
before it lands on `dev`
([CONTRIBUTING.md](../CONTRIBUTING.md), [CHANGE_REVIEW.md](../CHANGE_REVIEW.md)).
The plan for each one is in its pull request. This page only says what each
increment delivers, and where it stands.

The first goal is **0.1: one group, safely** ([decision 34](decisions.md)). Two load
balancers are patched one after the other, for real, with everything tried that can go
wrong. Only if that is clearly better than a playbook does the rest follow.

## 0.1: one group, safely

| # | Increment | Delivers | Status |
|---|---|---|---|
| 0 | Repository and process | This repository, the review process, the documentation site, decisions 18 and 19 | Done |
| 1 | Agent config | `agent.yaml` loaded and checked strictly; `upkeep-agent check-config`; the Ansible role `kabsdk.upkeep.agent` writes the config and has the agent check it before it is put in place | Done |
| 2 | Command runner | Each command in its own transient systemd unit (decision 17): output file, exit file, timeout, re-attaching after the agent restarts. Tested against a real systemd | Done |
| 3a | Jobs: the logic | Steps, exit codes, results, facts, undo, abort, retries and timeouts, one job at a time (decision 21), and blocked. A run carries on after the agent restarts, and an unexpected reboot ends it | Done |
| 3b | The agent as a service | `upkeep-agent` runs under systemd, set up by the Ansible role, and waits for a disk that is mounted at `/var/lib/upkeep` (decision 27). The role installs a new program only if that accepts the config. `upkeep run`, `watch`, `abort`, `unblock` and `status` as root through the local socket (decision 26), and the agent's job log | Done |
| 3c | Keeping runs | The limit on a run's output (`max_output`), and deleting old runs (`keep`), but never the run that is going on, the one that blocked the agent, or a job's last one | Done |
| 4a | Reboots | The agent reboots the machine at a job's reboot step and carries on after the boot; the reboot limit, and root's option to ignore it (decision 30); a pending reboot that no later run hides (decision 29) | Done |
| 4b | The lease, on paper and as a protocol | Decisions 31 to 34, the spec, and `internal/lease`: how members say yes to each other, with a test that tries every order of events | Done |
| 4c | Limits and health | What the agent itself allows the server: how often and when it may start a job (decision 35). A closing check that has to stay well for a while, and warnings for groups without checks (decision 36) | Done |
| 5 | Groups in the agent | The lease around a run, the peer and shared checks, asking for it again after a boot, what happens to a machine that has forgotten its lease, and `upkeep lease take` and `release` (decision 33). Tested with several agents in one process and a hostile server between them. An installed agent can't take the lease of a group yet: it has no connection before increment 7 | Done |
| 6 | Certificates | The `kabsdk.upkeep.ca` role: the CA key in Vault, an agent's two keys made on the machine, certificates that are each good for one thing, revoking by name and the CRL (decision 38). The code that signs and checks lease messages, which the connection uses | Done |
| 7a | The stream | An `upkeep-server` that knows its list of agents and passes lease messages on (decision 39), and `upkeep-connect`, which isn't root (decision 32) and keeps the stream to it. Nothing else yet: jobs are started with `upkeep run`. Tested in one process, with real TLS. Built, and nothing installs it before 7c, so `dev` doesn't go to `main` before 7c | Done |
| 7b | The agent on the wire | The agent's socket for `upkeep-connect` (decision 40), and its lease messages through it, signed and checked. Tested with several agents, a server and `upkeep-connect` in one process, and the socket against a real systemd. Built, and nothing installs `upkeep-connect` before 7c | Done |
| 7c | Installed | The Ansible role for the server and its certificate, `upkeep-connect` in the agent role, and a role test with a server and two agents of one group that pass the lease. Planned in its pull request: the trials are 7d, the server makes its own key with `upkeep-server certificates --requests`, and its list of agents is an inventory group. In the roles: a server certificate (`serverAuth`) from the CA role, for a key made on the server; `server.yaml` with `name` from `upkeep_server_name` and `agents` from each agent's `upkeep_agent_name`, put in place only if `upkeep-server check-config` takes it, with `-` in check mode; the server restarted when its list, certificate or key changes, and not for a new CA or CRL, which it reads again itself; the CRL copied to the server in the play that revokes; the server's own user, which owns its key, mode 0600; `upkeep-connect` with a variable for its program, its own user and group `upkeep-connect`, made before the agent starts or restarts, and a unit with `User=`, `Restart=always`, `StartLimitIntervalSec=0`, `RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6` and no `RuntimeDirectory=`, which would take `/run/upkeep` from the agent; `--check` saying that the agent would restart for a new user; the agent and `upkeep-connect` installed and restarted together, as each refuses what the other's version adds | Done |
| 7d | Tried | Trials in containers: a group whose machines are killed, restored from an older copy of their disk, and cut off from the server and from each other, with a check after each step that no two members were down at once. Planned in its pull request: `make trial`, out of `make ansible-test` and CI; the server and three members installed by the play, the server's machine an agent too; a job that stops a service and starts it again; a witness outside the machines, written by the job's scripts and at each boot and shutdown; each case of the spec once, then at random from a seed; the person who looks unblocks at once; what the lease relies on kept, such as one member restored at a time | Done |
| 8 | Metrics | The agent's metrics for node_exporter (decision 12), and the alerts. Planned in its pull request: the file written at start, after each event and every 30 seconds, and replaced, never written into, nor through a link; removed when the setting goes; the metrics that the spec's alerts need, with the connection, the certificates, a pending reboot and the group block's hash; the alerts as Prometheus rules in `monitoring/`, tested with `promtool` | Done |
| 9 | The first pair | The lab's load balancers, with the trial in decision 34, beside a playbook. **The owner decides here whether Upkeep goes on**. The Upkeep server on its own VM, lbint's nightly patch moved from Jenkins to Upkeep, the five cases on lbext for Upkeep and for a playbook with `serial: 1` ([`test/rival/patch.yml`](../test/rival/patch.yml)), and what each did, in [first-pair.md](first-pair.md). Neither had both members down. The playbook as first written went on or hung where it shouldn't have; rewritten after the reviews, it stopped safely, but a restore went unnoticed, and after a lost controller or a dead holder a person had to look and clear its lease by hand, where Upkeep needed nobody or one command after a look. What the pair found in Upkeep is fixed, but for open question 6 | Done |

## 0.2: the server starts jobs

| # | Increment | Delivers |
|---|---|---|
| 10 | Runs over the stream | Job requests by name, live output, the spool and its acknowledgements; the people API with API tokens; `upkeepctl`. The server keeps its data in SQLite (decision 42). In the lab |
| 10b | Installed from files | Upkeep doesn't know what writes its files (decision 18): the collection is gone, and the units are in `dist/`. `upkeep-ca` is the CA, and `certificates --install` on each machine checks what it signed, with the CA and the CRL, before it puts any in place (decision 38). The container trial installs from files. In the lab |
| 11 | Schedules | The schedules document with revisions, exact times and time windows, a wait between two agents, schedule runs, stopping when an agent fails (decision 23); made with `upkeepctl` and the API. How the server runs them, and what the agent says of its config for that, is decision 44. In the lab: lbint's nightly patch, since 19 December 2026 |
| 11b | Schedule alerts | The Upkeep server's metrics, for node_exporter: blocked schedules, the file's time and the server's certificate, and their alerts; a warning for a start in the minute that an agent's `remote_limit` opens (decision 45). In the lab since 19 December 2026 |
| 12 | A page to look at | The list of agents and groups, a run with its output, live. It changes nothing yet. People sign in with OIDC, and a session can only look (decision 46). In the lab since 20 December 2026 |
| 12b | The agent's state on the server | The agent tells the server the runs that block it, a reboot that waits, its part in the lease, that it reboots, and when its certificates expire, so the page and `upkeepctl agents` show the spec's statuses: lost, down, blocked, config differs, running, certificate expires, reboot pending, online (decision 47). In the lab since 20 December 2026, where a member that reboots with the lease shows as down |
| 12c | The page as the mockup has it | The mockup's look and all of its pages that only look: search from every page, a job's steps and past runs, a group's board and past runs, Schedules with each one's runs as a grid and a time line, Activity, and the Upkeep server itself (decision 49). In the lab since 21 December 2026 |
| 12d | Facts, and the rest that only looks | Facts reach the server with the run, and the page has them on the agent, the job and the run, before and after, and in the filter; the agent's config file as it is; what a group's members check on each other, the lease's log and a schedule run's; search in the output of old runs; one line in Activity for a reconnect or the server's restart (decision 50). In the lab since 21 December 2026 |
| 12e | The buttons | The page asks for a run, aborts one, pauses and quarantines an agent, and pauses, runs, stops, edits, adds and deletes schedules, once its person has used a second factor. A change of the schedules can be tried before it is made (decision 51). In the lab since 21 December 2026 |
| 13 | Packages and install | `.rpm` and `.deb` packages with the programs, their units and users: `upkeep-agent`, `upkeep-server`, `upkeepctl` and `upkeep-ca`. Installing starts nothing, an upgrade restarts what runs, also when the agent's own job is what upgrades it, and removing keeps the config, the keys and what the agent knows (decision 48). Tested on AlmaLinux 9, Ubuntu 24.04 and Debian 13, and the container trial installs them. In the lab since 21 December 2026 |
| 14 | The lab | The ldap group and the single machines: since 21 December 2026, each with its own nightly schedule, and the server's own machine too. Then k3s and Ceph as one group, and storage01 |

## Found on 21 December 2026, and not done yet

From a look through the spec, the decisions, the code and a scan for known
vulnerabilities, in the order to do them.

1. **Go and one library are out of date.** `govulncheck` finds 19 known holes in Go
   1.26.8's standard library that Upkeep's code reaches, mostly ways to crash the
   server or to use up its memory or CPU. Go 1.26.12 and `golang.org/x/net` v0.64.0 have the
   fixes. The scan becomes part of `make check`, so that the next ones are seen.
2. **A machine that was rebuilt mixes its runs with its old ones** (open question 4 in
   [decisions.md](decisions.md)). Its agent starts at `patch #1` again, and the server
   takes that for the `patch #1` it has: `SQLStore.Add` drops the new messages up to the
   old run's length. The scheduler's `watch` then reads the old run's result as the new
   one's, and goes on while the machine still patches. The lease still keeps two members
   of a group from being down at once; `at_once` isn't kept. Read in the code, not tried yet.
3. **No limit by default on what the server may start** (open question 7). A job without
   `remote_limit` can be started at any time, as often as whoever has the server likes.
   Proposed: `min_interval: 1h` for a job that needs the lease, if its config says nothing.
4. **A check that passes without a word looks like nothing happened.** The page shows the
   command and an empty space below it, and a run that reported no facts says only "No facts."
   - The page: say of a command without output that it printed nothing and passed. The
     agent has to tell the server how each command ended; today only a step has an end.
   - The script contract: a check prints one line of what it saw, also when it passes.
   - The lab: the checks from the old patch jobs print only what is wrong: HAProxy,
     keepalived, LDAPS, DNS, containers, media, Plex, Valheim, Holdfast and Peerglass.
     Upkeep's own ones, such as `haproxy-peer`, do say what they saw.
     The LDAPS check says nothing when it fails either.
5. **Backing up the Upkeep server.** Nothing says how to back up `/var/lib/upkeep-server`, restore
   it or move the server to another machine, and what is lost without it: the schedules,
   the runs, and who is paused or quarantined. The lab has no backup job on the server's
   machine either, only a copy of the schedules.
6. **The documentation site.** Its Status section stops at the first goal; the API is
   described only in [architecture.md](architecture.md); and nothing says how to replace
   the CA's certificate, which is good for ten years.
7. **`upkeepctl` takes an API token only** (open question 3). Signing in as a person would
   be OIDC's device flow. Optional.
8. **A review by somebody else.** Every security review so far was made by Claude. Before
   others run Upkeep, somebody independent should look.
9. **A release.** No version has a tag, and `dev` hasn't gone to `main` since the design.

## Later

A repository with signed packages, publishing the
documentation on GitHub Pages.
