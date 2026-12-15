# Upkeep: decisions

14 December 2026. The design is in [architecture.md](architecture.md), and the
complete agent config is in [agent.yaml](agent.yaml).

## In one paragraph

Upkeep is a generic job runner for machines that must not all go down at
once. The Upkeep server decides **when** a job runs. The agent's config,
written by Ansible, decides **what** the job does and **whether** it is safe:
a job is a few scripts, and the Upkeep server can only ask for it by name.
Upkeep knows no package manager, kernel or cluster. It knows phases, exit
codes, output, groups, leases and reboots. Scripts may report facts, which
Upkeep shows but never acts on. There is no rollback: an agent that ends
unhealthy blocks until a person clears it. Each agent dials out and keeps a
gRPC stream open, so no machine listens on a port.

## Decided

### 1. Upkeep is a generic job runner

Jobs are defined in the agent config as scripts: pre-check, drain, run,
undrain, post-check. Everything that names a tool (dnf, kubectl, ceph, zpool)
lives in the `upkeep_scripts` Ansible role, versioned and tested with Upkeep.

- **Why:** the "adapters" are where the change happens. In the core they
  would mean a root daemon that links a Kubernetes client and parses dnf and
  ceph output, and a core release for every new kind of machine. The safety
  never came from knowing dnf. It comes from the lease, the reboot limit, the
  checks, and requests that carry no commands, and all of those stay.
- **Rejected:** a package-aware core (the earlier design). Also rejected:
  "pre-check, run, post-check" with nothing else, where scripts reboot by
  themselves. No script can hold the group's lease across its own reboot, and
  the checks between installing and rebooting would be lost.
- **Compose stacks are out of scope, in the scripts too** (the owner, 15
  December 2026). Whoever wants them updated does it in their own patch
  script. They then share the patch's checks, lease and reboot, with no second
  job or schedule to keep in step.

### 2. The agent owns phases and reboots

The phases are fixed: Pre-check, Take lease, Drain, Run, Reboot, Undrain,
Post-check, Release lease. Exit codes: `0` ok, `10` ok and reboot needed, `11`
nothing to do, `12` not now, anything else failed. Scripts never reboot; the
agent does, after its reboot limit and peer checks, and carries on after the
boot.

- **Why:** this is the part that is hard and the same everywhere. Undrain
  always runs if Drain started, the lease is held until Post-check passes, and
  an unexpected reboot is noticed.

### 3. Scripts may report facts, which Upkeep never acts on

A script writes `key=value` lines to `$UPKEEP_FACTS`, such as
`updates.pending=12`. The agent forwards them, and the UI shows them with the
run and the time they came from.

- **Why:** it keeps the useful view ("12 updates pending", "reboot required")
  without Upkeep knowing dnf. Swapping dnf for apt changes only the script.
- **Rule:** a fact never changes what the agent does. Only exit codes do.

### 4. No rollback

When Run fails, a reboot doesn't come back, or Post-check never passes, the
agent is **blocked**. It keeps the lease, alerts, and takes no more disruptive
jobs until root on the machine runs `upkeep unblock`. `upkeep unblock` runs
Post-check again, and releases the lease if it passes.

- **Why:** a real rollback isn't available on these machines. `dnf history
  undo` fails once the mirrors drop old versions, scriptlets and data
  migrations don't reverse, and snapshots are dangerous for LDAP, Ceph and
  etcd members. A person decides what to undo.
- **Rejected:** a rollback phase, and a trial boot of a new kernel. The trial
  boot was a rollback too, and is dropped with it.

### 5. The agent dials out and keeps a gRPC stream open

Each agent dials the Upkeep server over mTLS on port 8443 and keeps one
bidirectional gRPC stream open. A request names a job and has no field for a
command or an argument.

- **Why:** no machine listens on a port, Ceph and storage01 included.
  Requests arrive at once, output is live, and a lost agent shows at once.
- **Rejected:** the Upkeep server dialing agents, which puts a port on every
  machine. Long-polling, which has no live output.

### 6. The Upkeep server decides when, the agent config decides what and whether

The Upkeep server holds schedules, the order of agents, how many run at once
and which agents are paused. The agent config holds the agent's name, its
jobs, its group and its reboot limit.

- **Why:** whoever controls the Upkeep server, a person or an attacker, can
  get the timing wrong but can't make a job unsafe or run anything new.

### 7. Schedules and groups are different things

A **schedule** is a job, a list of groups and agents, the days, an exact time
or a time window, and how many run at once. A **group** says who may never be
down together, with any number of members. An agent is in a group or
**single**.

- **Why:** the Upkeep server can put two members of a group in schedules
  that run at once, and nothing breaks, because the lease lets only one go.

### 8. Agents are named and shown by their full name

`agent_name` in the config is the FQDN, from the Ansible inventory. The same
name is in the certificate, the UI, URLs, metrics and the audit log. The
group block is identical on every member, and each agent sends its hash.

- **Why:** one name everywhere. If someone changes the group block on one
  member, the hashes differ, the keeper refuses it and no member is
  scheduled until they agree.

### 9. The lease is one file on the group's keeper

The keeper is the first agent in `members`. Its file
`/var/lib/upkeep/lease/<group>.json` says `free` or who holds the lease. Only
the holder releases it, after Post-check passes. Root on the keeper can clear
it by hand. The Upkeep server never can.

- **Why:** a single place that says who holds the lease, and it fails the
  right way: if the keeper is down, a member is already down.
- **Rejected:** the Upkeep server's database, which a hijacked server could
  misuse. A record on every member, which is several sources of truth.

### 10. Agents never connect to each other

Lease messages travel over the streams that are already open, signed by their
sender with a nonce and an epoch. Peer checks reach the peers' services
directly, on their own ports.

- **Why:** no port is opened for Upkeep. The Upkeep server can delay a lease
  message, which only stops jobs, but can't forge one.

### 11. The reboot limit lives in each agent's config

A minimum uptime of 2 hours by default, or a window, plus a boot timeout.
Root can override it locally.

### 12. The agent writes its metrics for node_exporter

Blocked since, last success per job, the phase it is in and since when, and
the lease holder if it's a keeper.

- **Why:** alerts work without the Upkeep server, and Upkeep opens no port.

### 13. One Upkeep server. HA only ever as three nodes with a quorum

- **Why:** nothing about safety depends on it. When it is down, jobs wait,
  output is spooled and lease releases wait.
- **Rejected:** two equal servers. Two can't tell a dead peer from a cut
  network, and every agent would see every request twice.

### 14. Runs are shown per agent, like Jenkins builds

Runs are numbered per agent and job (`ldap02.infra.aslot-int.dk › patch
#15`). An agent's page is its jobs, each with its runs. A run shows its
steps, the time in each, and every line of output, live. The agent spools
output while the stream is down. The Upkeep server keeps a year.

- **Why:** this is what the Jenkins jobs give today, and the earlier global
  list of runs was hard to follow.

### 17. Each command runs in its own transient systemd unit

Decided 14 December 2026. The agent never runs a command as its own child
process, and never through a shell. For each command of a phase it starts a
transient unit over D-Bus, as `systemd-run` does, and watches it.

- **The unit:** `upkeep-<run>-<step>.service` in `upkeep.slice`, such as
  `upkeep-1187-04.service`. Its `ExecStart` is the argv from the agent's
  config, as it is. Input is `/dev/null`.
- **Output:** stdout and stderr go to one file in the run's folder,
  `/var/lib/upkeep/runs/1187/04.out`, so their order is kept. The agent reads
  the file as it grows, stamps each line and sends it. The file is the spool.
- **Exit code:** an `ExecStopPost=` helper from the Upkeep package writes the
  unit's result and exit status to `04.exit`.
- **Timeout:** `RuntimeMaxSec=` is what is left of the phase's timeout. Then
  systemd sends SIGTERM to every process in the unit, and SIGKILL 30 seconds
  later.
- **When the agent restarts:** it finds each unfinished step in the run's
  folder. If the unit is still running, it carries on reading the file from
  where it stopped. If the unit has ended, it reads `.exit`. If there is
  neither a unit nor an `.exit`, the machine rebooted under the step: that
  is an unexpected reboot, and the agent is blocked.
- **Why:**
  - A command must outlive the agent. The agent will restart while jobs run:
    when it crashes, when Ansible changes its config, and when it is updated.
    Run can't be aborted, so an agent restart mustn't kill it either.
  - A timeout stops the whole process tree, dnf's scriptlets included, not
    just one process.
  - Everything a step leaves behind is in one folder, which survives the
    agent and the reboot.
- **Cost:** stdout and stderr are one stream, so the UI can't show stderr in
  another colour. Lines written while the agent was down get the time the
  agent read them, marked as caught up.
- **Rejected:**
  - Running commands as the agent's own child: an agent restart kills or
    orphans them.
  - A fixed template unit, `upkeep-job@.service`: its instance name would
    have to be mapped to a command through another file. A transient unit
    takes the argv directly.
  - Output to the journal: the run folder is already the spool, and keeps 30
    days whatever the machine's journald limits are.
  - A small exec wrapper, like Podman's conmon, that would also tag stderr
    and stamp lines while the agent is down: more of Upkeep's own code in
    the path of every command. Not now.

### 18. Files deploy, the API configures, the UI operates and edits schedules

Decided 14 December 2026, changed 15 December by the owner: schedules can be
changed in the UI too, and Upkeep isn't tied to Ansible.

- **Deployment and registration: files.** The server and the agents are
  installed from packages and read files: certificates (decision 15), each
  agent's config, and the server's list of agents. No button, API call or
  join token adds an agent.
- **Upkeep doesn't know what writes those files.** The owner uses Ansible, so
  the collection in `ansible/` comes with Upkeep and is tested with it.
  Someone else may use Puppet or an editor. No text in the UI, the API,
  `upkeepctl` or the agent names such a tool. Everything the collection sets
  is documented as a file.
- **Jobs: the agent's config.** A job's commands stay in that file
  (decision 6). The API lists them and never changes them.
- **Schedules: the UI, `upkeepctl` or the API.**
  - They are one document on the Upkeep server, with a revision number.
    `PUT /api/v1/schedules` replaces it, and only if the revision it names is
    still the current one. The UI's editor makes the same call.
  - Every change is audited with who, why and what changed.
  - Pausing is kept apart from the document, so a change never resumes a
    paused schedule.
- **Day-to-day work: the UI first.** Everything an operator does has a place
  in the UI: see what is going on, run a job now, abort, pause, quarantine,
  read output, change a schedule. The UI is a client of the API, so each of
  these is also in `upkeepctl`.
- **Root on the machine** keeps what only root may do: `upkeep unblock`,
  `upkeep lease clear` and overriding the reboot limit (decisions 4, 9, 11).
- **Why:**
  - What Upkeep may run, and on which machines, is decided in files that root
    on each machine controls. Someone with only the UI can't add a machine or
    change what runs.
  - Timing changes more often and is harmless to get wrong, so people change
    it where they see it.
  - One document with a revision stops the UI, `upkeepctl` and other programs
    from silently overwriting each other.
- **Proposed, for your OK:**
  - An installation that runs every night must not undo what someone changed
    in the UI. So `upkeepctl schedules seed` loads a file only into a server
    that never had schedules, and the Ansible role uses that. `upkeepctl
    schedules apply` is refused if the file is older than the server's
    revision, unless `--force` says that the file wins.
  - Operators may change schedules, not only admins. They can run any job at
    once already, and timing is never safety (decision 6).
- **Rejected:**
  - Schedules in `server.yaml`, with no API.
  - A create, update and delete call per schedule: programs would drift apart
    one schedule at a time.
  - Schedules that only a file or the API can change, as this decision said
    at first.

### 19. Each way in takes one kind of credential

Decided 14 December 2026.

| Way in | Who | Credential | Checked against |
|---|---|---|---|
| Agent port, 8443 | agents | a client certificate from the Upkeep CA, for client use only | the CA, the CRL, the server's list of agents, quarantine |
| People port, 443 | people in a browser | OIDC sign-in, and a second factor for changes | the OIDC provider; the role from its groups |
| People port, 443 | Ansible, scripts | an API token with a role and an expiry | the token's SHA-256 in `server.yaml` |
| Local socket on each machine | root | the caller's user ID | uid 0 |
| Local socket on the server | root | the caller's user ID | uid 0, the break-glass way in |

- The agent port serves only the agents' stream. The people port never asks
  for a client certificate, so an agent's key can't call the API or sign in.
- Agents' certificates are for client use only (extended key usage
  `clientAuth`), and the Upkeep server's for server use only (`serverAuth`).
  A stolen agent key can't pose as the server.
- An agent with a valid certificate whose name isn't in the server's list is
  refused, and that alerts. A certificate alone isn't enough.
- API tokens are written into `server.yaml` by Ansible as a name, a role, an
  expiry and the token's SHA-256. The token itself stays in Vault.
- **Why:** with the CA alone, any certificate it ever issued was a way in.
  The list ties every agent to the inventory, which Ansible keeps
  (decision 18).

### 15. Ansible issues the agents' certificates, so there's no join token

Decided 14 December 2026: it follows from decision 18.

Ansible runs a small CA for Upkeep. On each machine it creates the agent's
key, which never leaves it, and installs a certificate for `agent_name`. The
Upkeep server's certificate comes from the same CA, and nothing else is
trusted. Lease messages are signed with the agent's own key.

- **Is a join token needed on top of mTLS?** No. A join token only exists to
  get an agent its first certificate, and Ansible already reaches every
  machine over SSH.
- **Why:** Ansible already has root everywhere, so the CA gives it no new
  power. The Upkeep server can't create an identity. Each agent has one key.
- **Rejected:** the Upkeep server runs the CA and agents enrol with a code,
  as Holdfast does. Then the server could issue itself any name.
- **Cost:** the CA key lives in Vault on the Ansible controller. Certificates
  last a year, Ansible renews at 60 days left, and an alert fires at 30.

## Proposed: waiting for your OK

### 16. Revoking a compromised agent

1. **At once:** an admin quarantines the agent in the UI. The Upkeep server
   drops its stream and refuses it.
2. **Then:** a playbook adds the certificate to the CRL, signs it and writes
   it everywhere. The Upkeep server passes it on at once; it can't forge one.
3. **After:** keepers refuse its lease requests and members refuse its
   grants. A lease it holds stays held until root on the keeper clears it.
4. **Rebuild:** a new key and certificate under the same name.

Until it is revoked, a stolen key can block its group but not take it down,
because every other member checks its peers' services directly.

### 21. A job is the owner's list of steps, and the owner says which need the lease

Direction from the owner, 15 December 2026: the owner names the steps, and
says which of them need the lease. The points marked **OK?** follow from that
and still need an answer. Not in the agent yet; the demo shows it, with a
failover on db01 and db02 and a work queue on wrk01 to wrk05.

A job is one list of steps, run in order. There are no fixed phases. A
PostgreSQL pair under repmgr:

```yaml
jobs:
  patch:
    steps:
      - name: pre-check
        run: [/usr/local/libexec/pg-ready]
      - name: failover
        lease: true
        undo: failback
        run: [/usr/local/libexec/pg-failover]
      - name: post-failover-check
        lease: true
        run: [/usr/local/libexec/pg-cluster-ok]
      - name: patch
        lease: true
        run: [/usr/libexec/upkeep/jobs/dnf-patch]
      - name: reboot
        lease: true
        reboot: if_requested
      - name: failback
        lease: true
        run: [/usr/local/libexec/pg-failback]
      - name: post-check
        lease: true
        run: [/usr/local/libexec/pg-cluster-ok]
        retry: {every: 30s, for: 1h}
```

- **Names** match `[a-z][a-z0-9-]{0,31}` and are unique in the job. The
  output, the journal, the API and the UI show them.
- **`run`** is one command, or a list of commands that run in order.
- **`lease: true`.** The agent takes the group's lease before the first such
  step and releases it after the last one has passed. In between it never
  lets go. On a single there is no lease to take, but the mark still means
  that the machine may be down or half changed from here.
- **Upkeep keeps two things of its own:** taking and releasing the lease, and
  `reboot`, because no script can carry on after its own reboot.
- The peer checks run before the lease is taken and before a reboot, and the
  shared checks before it is released, as now.

Three rules that the phases gave for free need a place now:

1. **What a failure means. OK?** Before the first step with the lease:
   Failed, and nothing was changed. From there on: Blocked, and the lease
   stays held.
2. **What puts things back. OK?** `undo: failback` names a later step that
   also runs when the job stops early, on exit 12 ("not now") or an abort.
   A run can be aborted until a step with the lease and without an `undo` has
   started, other than that of a check.
3. **What is retried. OK?** Only a step with `retry`.

- **The risk, and what limits it.** With fixed phases, `run` always needed
  the lease. Now a forgotten `lease: true` on `patch` lets two members patch
  at once, and Upkeep can't know that a script is dangerous. So
  `check-config`:
  - refuses a `reboot` without the lease in a group;
  - refuses a step without the mark between two that have it;
  - prints each job's steps with the stretch that holds the lease, and the UI
    underlines the same stretch in yellow.
- **Why:** the owner knows which steps are dangerous, and the output says
  "failover", not "drain". A phase nobody needs is gone.
- **Rejected:** the owner's names inside Upkeep's own sections (`drain`,
  `run`, `undrain` and so on), as this decision first said. Safer by default,
  but the owner has to learn Upkeep's words to describe their own work.
- **Cost:** the parser of increment 1, its checks, `docs/agent.yaml` and the
  Ansible role, before that increment merges. After 0.1 it would be a new
  config version.

### 22. A run keeps its facts from before and after the change

Direction from the owner, 15 December 2026: facts are in two groups, before
and after, and can be inspected per job.

- **Before** is what steps report ahead of the first step that needs the
  lease. **After** is what they report from that step on. The last value of a
  fact in each group counts.
- The run's page and the job's page show the two side by side, with what
  changed on top. A job with no step that needs the lease has one group.
- The agent's page keeps the latest value of each fact.
- **Why by the lease:** Upkeep doesn't know which step is the patch. It does
  know where the machine starts to change, as the owner marked it.
- **What it asks of the owner:** a script that reports facts, in a step
  before and in one after. `dnf-facts` is the part of `dnf-check` that does
  that, as a script of its own.

## Still open

1. **How the agent updates itself:** only from Ansible, or also as a job.
2. **Ceph jobs only from the local socket?** `remote: false` on a job makes
   that possible. Should Ceph's `patch` use it?
3. **How people sign in with `upkeepctl`:** OIDC's device flow, or a
   personal API token made in the UI.
