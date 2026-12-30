# Upkeep: decisions

14 December 2026. The design is in [architecture.md](architecture.md), and the
complete agent config is in [agent.yaml](agent.yaml).

## In one paragraph

Upkeep is a generic job runner for the maintenance of machines that must not
all go down at once. The Upkeep server decides **when** a job runs. The
agent's config, written by whatever deploys the machine, decides **what** the job does and
**whether** it is safe: a job is a list of steps that run scripts, and the
Upkeep server can only ask for it by name. Upkeep knows no package manager, kernel or cluster. It knows
steps, exit codes, output, groups, leases and reboots. Scripts may report
facts, which Upkeep shows but never acts on. There is no rollback: an agent
that ends unhealthy blocks until a person clears it. Each agent dials out and
keeps a gRPC stream open, so no agent has to listen on a port. Its metrics can have
one ([decision 62](#62-prometheus-scrapes-each-agent-and-the-server-and-a-program-of-its-own-answers-it)).

## Decided

### 1. Upkeep is a generic job runner

Jobs are defined in the agent config as steps that run scripts
(decision 21). Everything that names a tool (dnf, kubectl, ceph, zpool) lives
in scripts that the deployment installs, versioned and tested with it.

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

### 2. The agent owns the lease and the reboot

Exit codes: `0` ok, `10` ok and reboot needed, `11` nothing to do, `12` not
now, anything else failed. Scripts never reboot; the agent does, after its
reboot limit and peer checks, and carries on after the boot. It takes the lease
before the first step that needs it, and gives it back after the last.

- **Why:** this is the part that is hard and the same everywhere. The lease is
  held across the reboot, until the machine has passed its checks, and an
  unexpected reboot is noticed.
- **Changed by decision 21:** the agent had a fixed set of phases (Pre-check,
  Drain, Run, Reboot, Undrain, Post-check). The steps and their names are the
  owner's now.

### 3. Scripts may report facts, which Upkeep never acts on

A script writes `key=value` lines to `$UPKEEP_FACTS`, such as
`updates.pending=12`. The agent forwards them, and the UI shows them with the
run and the time they came from.

- **Why:** it keeps the useful view ("12 updates pending", "reboot required")
  without Upkeep knowing dnf. Swapping dnf for apt changes only the script.
- **Rule:** a fact never changes what the agent does. Only exit codes do.

### 4. No rollback

When a step with the lease fails, the agent is **blocked**. It keeps the
lease, alerts, and takes no more jobs that need it until root on the machine
has the job go on with `upkeep-agent resume`, and it has got past its last step with the
lease ([decision 85](#85-a-blocked-run-is-resumed-and-nothing-is-reverted)). A lease that belongs to no
job here is the one exception ([decision 88](#88-a-lease-that-nobody-here-knows-blocks-the-agent-once-and-roots-word-ends-it)).

- **Why:** a real rollback is not available on these machines. `dnf history
  undo` fails once the mirrors drop old versions, scriptlets and data
  migrations do not reverse, and snapshots are dangerous for LDAP, Ceph and
  etcd members. A person decides what to undo.
- **Rejected:** a rollback step of Upkeep's own, and a trial boot of a new
  kernel. The trial boot was a rollback too, and is dropped with it.

### 5. The agent dials out and keeps a gRPC stream open

Each agent dials the Upkeep server over mTLS on port 8443 and keeps one
bidirectional gRPC stream open. A request names a job and has no field for a
command or an argument.

- **Why:** no machine listens on a port, Ceph and storage01 included.
  Requests arrive at once, output is live, and a lost agent shows at once.
- **Rejected:** the Upkeep server dialing agents, which puts a port on every
  machine. Long-polling, which has no live output.
- **Since decision 62** a machine can have a port for its metrics, where nothing can be asked but
  them.

### 6. The Upkeep server decides when, the agent config decides what and whether

The Upkeep server holds schedules, the order of agents, how many run at once
and which agents are paused. The agent config holds the agent's name, its
jobs, its group and its reboot limit.

- **Why:** whoever controls the Upkeep server, a person or an attacker, can
  get the timing wrong but cannot run anything new or have two members of a group
  down at once. This said that they cannot make a job unsafe, which is too much: a job at
  the wrong moment does harm as well.

### 7. Schedules and groups are different things

A **schedule** is a job, a list of groups and agents, the days, an exact time
or a time window, and how many run at once. A **group** says who may never be
down together, with any number of members. An agent is in a group or
**single**.

- **Why:** the Upkeep server can put two members of a group in schedules
  that run at once, and nothing breaks, because the lease lets only one go.

### 8. Agents are named and shown by their full name

`agent_name` in the config is the FQDN, from the deployment's list of machines. The same
name is in the list of machines, the UI, URLs, metrics and the audit log. The
group block is identical on every member, and each agent sends its hash.

- **Why:** one name everywhere. If someone changes the group block on one
  member, the hashes differ, and no member gets the lease until they agree.

### 9. The lease is one file on the group's keeper

Replaced by [decision 31](#31-the-lease-is-every-other-members-yes). The keeper was
the first agent in `members`, and its file said who had the lease.

### 10. Agents never connect to each other

Lease messages travel over the streams that are already open, signed by their
sender, and each names the one lease that it is about by a random ID. Peer checks
reach the peers' services directly, on their own ports.

- **Why:** no port is opened for Upkeep. The Upkeep server can delay a lease
  message, which only stops jobs, but cannot forge one.

### 11. The reboot limit lives in each agent's config

A minimum uptime of 2 hours by default, or a window, plus a boot timeout.
Root can ignore it for one run (decision 30).

### 12. The agent writes its metrics for node_exporter

Blocked since, last success per job, the step it is in and since when, and since when it
has the lease. Decision 41 says what else, and the alerts.

- **Why:** alerts work without the Upkeep server, and Upkeep opens no port.
- **Replaced by decision 62:** Prometheus scrapes each agent. The alerts still work without the
  Upkeep server.

### 13. One Upkeep server. HA only ever as three nodes with a quorum

- **Why:** who may be down together does not depend on it. When it is down, jobs wait and
  output is spooled.
- **Rejected:** two equal servers. Two cannot tell a dead peer from a cut
  network, and every agent would see every request twice.

### 14. Runs are shown per agent, like Jenkins builds

Runs are numbered per agent and job (`ldap02.infra.example.com › patch
#15`), by the agent. On the machine the same run is `patch-15`, in the names of
its folder and its units and in the journal. An agent's page is its jobs, each with its runs. A run shows its
steps, the time in each, and every line of output, live. The agent spools
output while the stream is down. The Upkeep server keeps a year.

- **Why:** this is what the Jenkins jobs give today, and the earlier global
  list of runs was hard to follow.
- **Rejected,** by the owner, 16 December 2026: a second number on the
  machine, such as 1187, that counts all jobs together. Somebody who reads
  "patch #15" in the UI would have to look it up before they could find its
  files.

### 17. Each command runs in its own transient systemd unit

Decided 14 December 2026. The agent never runs a command as its own child
process, and never through a shell. For each command of a step it starts a
transient unit over D-Bus, as `systemd-run` does, and watches it.

- **The unit:** `upkeep-<run>-<n>.service` in `upkeep.slice`, such as
  `upkeep-patch-15-04.service`. Input is `/dev/null`. `PATH` is
  `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin`, the one the config
  check uses for `#!/usr/bin/env`. `HOME` is `/root`, and `USER` and
  `LOGNAME` are `root`.
- **The argv:** the agent writes it to a file in the run's folder, `04.todo`.
  The unit starts the agent's own program, `upkeep-agent unit run`, which
  opens the output file, renames `04.todo` to `04.cmd`, and becomes the
  command (`execve`, with the argv as it is). Nothing of Upkeep's is left in
  the command's process or beside it.
- **Never twice:** only one process can rename the file, and the command
  runs only after it. Whoever starts the unit again, such as Ubuntu's
  `needrestart` after an update of a library, starts nothing.
- **Output:** stdout and stderr go to one file in the run's folder,
  `/var/lib/upkeep/runs/patch-15/04.out`, so their order is kept. The agent reads
  the file as it grows, stamps each line and sends it. The file is the spool.
- **Exit code:** at the unit's end (`ExecStopPost=`) `upkeep-agent unit
  ended` writes its result and exit status to `04.exit`.
- **Stopped:** when systemd stops a command that still runs (`ExecStop=`),
  for an abort or a shutdown, `upkeep-agent unit stopping` first renames
  `04.cmd` to `04.stopped`. Such a command has failed, also when it catches
  SIGTERM and exits 0, and so has one that was stopped at its timeout.
- **Timeout:** `RuntimeMaxSec=` is what is left of the step's timeout. Then
  systemd sends SIGTERM to every process in the unit, and SIGKILL 30 seconds
  later.
- **When the agent restarts:** it finds each unfinished command in the run's
  folder. If the unit is still running, it carries on reading the file from
  where it stopped. If the unit has ended, it reads `.exit`. If there is
  neither a unit nor an `.exit`, its step has failed: the machine rebooted
  under the command, unless the argv file's name says that it was stopped or
  never started.
- **Why:**
  - A command must outlive the agent. The agent will restart while jobs run:
    when it crashes, when the deployment changes its config, and when it is updated.
    A patch that has started cannot be aborted, so an agent restart must not
    kill it either.
  - A timeout stops the whole process tree, dnf's scriptlets included, not
    just one process.
  - Everything a command leaves behind is in one folder, which survives the
    agent and the reboot.
  - A script that worked by hand as root works here. Without `HOME`, `git`,
    `restic` and `kubectl` fail or leave out their settings, and `rm -rf
    "$HOME/.cache"` means `/.cache`.
- **Cost:** stdout and stderr are one stream, so the UI cannot show stderr in
  another colour. Lines written while the agent was down get the time the
  agent read them, marked as caught up. And root's own files in `/root`,
  which the deployment may not manage, can change what a job does.
- **Decided 15 December 2026,** by the three reviewers of increment 2, whom
  the owner asked: the argv in a file, unanimously, and `HOME`, `USER` and
  `LOGNAME`.
- **Rejected:**
  - Running commands as the agent's own child: an agent restart kills or
    orphans them.
  - A fixed template unit, `upkeep-job@.service`: one more file to install
    and keep in step with the agent, and it cannot have each step's own timeout.
  - Output to the journal: the run folder is already the spool, and keeps 30
    days whatever the machine's journald limits are.
  - The argv in the unit's `ExecStart=`, as this decision first said. systemd
    writes a unit to a file and reads it back at every `daemon-reload`, which
    each update of a service does. With the `no-env-expand` flag
    (`ExecStartEx`), systemd 252, AlmaLinux 9's, cannot read it back and
    forgets the helpers, so the exit code is lost. Without the flag `$` must
    be doubled, and a reload just before the start gives the command other
    arguments than the config's. Tests against a real systemd showed both.
    Refusing `$` and `;` in the config would do, as far as four versions of
    systemd were tested. But it is a rule for every job's author, a unit that
    is restarted runs its command again, and with SELinux systemd cannot start
    a script everywhere.
  - No `HOME`, or a setting for it: the script would have to know, or the
    config's author. A script can still set its own.
  - `User=root` in the unit, for the same variables: it also sets `SHELL`, to
    another path on each distribution.
  - A small wrapper that stays while the command runs, like Podman's conmon,
    and would also tag stderr and stamp lines while the agent is down: more of
    Upkeep's own code in the path of every command. Not now.

### 18. Files deploy, the API configures, the UI operates and edits schedules

Decided 14 December 2026, changed 15 December by the owner: schedules can be
changed in the UI too, and Upkeep is not tied to Ansible. Changed 18 December by
the owner: Upkeep does not know Ansible at all, and its collection is gone.

- **Deployment and registration: files.** The server and the agents are
  installed from packages and read files: each machine's config, and the list of
  whose keys count (decision 15). No button, API call or
  join token adds an agent.
- **Upkeep does not know what writes those files.** Configuration management
  writes them, or an editor; the lab's own roles live with the lab. Upkeep
  comes as packages (decision 48). Every file is documented. No text in the UI, the API, `upkeepctl`
  or the agent names such a tool.
- **Jobs: the agent's config.** A job's commands stay in that file
  (decision 6). The API lists them and never changes them.
- **Schedules: the API, and nothing else.**
  - The UI, `upkeepctl` and any other program are its clients. The server
    reads no file with schedules, and a new server has none: you make them
    in the UI.
  - They are one document on the Upkeep server, with a revision number.
    `PUT /api/v1/schedules` replaces it, and only if the revision it names is
    still the current one. The UI's editor makes the same call.
  - Operators may change them, not only admins.
  - Every change is audited with who, why and what changed.
  - Pausing is kept apart from the document, so a change never resumes a
    paused schedule.
- **Day-to-day work: the UI first.** Everything an operator does has a place
  in the UI: see what is going on, run a job now, abort, pause, quarantine,
  read output, change a schedule. The UI is a client of the API, so each of
  these is also in `upkeepctl`.
- **Root on the machine** keeps what only root may do: `upkeep-agent resume`,
  taking the lease by hand and ignoring the reboot limit (decisions 4, 30, 33).
- **Why:**
  - What Upkeep may run, and on which machines, is decided in files that root
    on each machine controls. Someone with only the UI cannot add a machine or
    change what runs.
  - Timing changes more often, and a mistake in it runs nothing new, so people
    change it where they see it.
  - One document with a revision stops the UI, `upkeepctl` and other programs
    from silently overwriting each other.
- **Rejected:**
  - Schedules in `server.yaml` or any other file that the server loads, also
    once into a new server. Then there are two places to change them, and a
    rule for which one wins.
  - A create, update and delete call per schedule: programs would drift apart
    one schedule at a time.
  - Schedules that the UI only shows, as this decision said at first.

### 19. Each way in takes one kind of credential

Decided 14 December 2026.

| Way in | Who | Credential | Checked against |
|---|---|---|---|
| Agent port, 8443 | agents | the machine's own key (decision 82) | the server's list of machines, quarantine |
| People port, 9443 | people in a browser | OIDC sign-in, and a second factor for changes | the OIDC provider; the role from its groups |
| People port, 9443 | `upkeepctl`, scripts | an API token with a role and an expiry | the token's SHA-256 in `server.yaml` |
| Local socket on each machine | root | the caller's user ID | uid 0 |
| Socket for `upkeep-connect` on each machine | that service | the caller's user ID | its own user (decision 32) |
| Local socket on the server | root | the caller's user ID | uid 0, the break-glass way in ([decision 79](#79-root-on-the-servers-machine-needs-no-token)) |
| Metrics, 9138 and 9139, each off until it is enabled | Prometheus | none: they can only be read | a firewall (decision 62) |

- The agent port serves only the agents' stream. The people port never asks
  for a client certificate, so an agent's key cannot call the API or sign in.
- A line of the list says whether its key is an agent's or the server's, so
  a stolen agent key cannot pose as the server.
- An agent is taken only by its name and its key together, as one line has
  them. Who was refused, and why, is in the server's log and on the page.
- API tokens are written into `server.yaml` by the deployment as a name, a role,
  an expiry and the token's SHA-256. The token itself stays with whoever uses it.
- **Why:** each way in has its own list of who may use it, and a credential for one is worth nothing at another.

### 20. The agent's job log is the systemd journal

Decided 14 December 2026.

The agent records every job it ran, who asked (a person through the server,
a schedule, or root on the machine), and how it ended, in the journal, as
`upkeep-agent` with fields such as `UPKEEP_RUN`, `UPKEEP_JOB` and
`UPKEEP_RESULT`. A run's output stays in its own files in the spool.

- **Why:** journald already rotates, keeps, and can forward logs, so the
  agent writes no log file of its own: no path to check, no rotation to set
  up. It is where an admin looks first, and the agent already runs every
  command through systemd (decision 17).
- **The message of an entry is one line,** the agent's and the Upkeep server's. Names, reasons and what a script
  or another machine said are in it, and a line break in one of them would look like another entry to whoever
  reads the log. So the part that writes to the journal puts `; ` for a line break and `?` for what
  cannot be shown, in every message, and no other code has to think of it. The fields keep what came.
- **The cost:** how long records are kept follows journald's settings on
  each machine, not the agent's.
- **Rejected:** a file, `/var/lib/upkeep/jobs.log`. It needed its own
  rotation, and `/var/log`, where logrotate looks, can be written by
  syslog's group on Ubuntu, so the agent cannot safely write there as root.
- **What was asked for and what was done is always written, line by line,** by the agent and
  by the server. What somebody outside can cause without end, such as a refused
  request or a connection that comes and goes, is written ten times a minute for each who causes
  it, and then counted: every 30 seconds a line says how many more there were, and of whom.
  - **Why:** journald takes so many lines of a service in 30 seconds, 10,000 unless it is set
    otherwise, and drops the rest, whatever they say. And it keeps only so much. So lines without end
    would push out the record of who did what, which is what somebody who broke in would want.
  - Where a line is itself the record, its cause has the limit: see decision 40 for what the
    server asks of an agent.
  - **Rejected:** a limit where the lines are written to the journal, which cannot tell the
    record from the noise. And a setting in the services' units: with these limits no service
    comes near journald's own, and that one still helps against a mistake of Upkeep's.

### 15. The deployment says whose key counts, so there is no join token

Decided 14 December 2026: it follows from decision 18. Changed 25 December by
[decision 82](#82-the-connection-and-the-lease-go-by-the-keys-and-there-are-no-certificates): until then the deployment had a CA, which signed what the
machines asked for. Now it carries one line from each machine to those that have to know it. Changed 28 December by
[decision 91](#91-a-key-is-made-on-its-machine-or-by-its-owner): the owner may make a machine's key, and keep it.

Each machine makes its key and prints a line with its name and the key's hash, or its owner makes the key for it and has the line from then. The
deployment, or a person, puts that line in `/etc/upkeep/machines` on the Upkeep server and on the other members of the
machine's group, and the server's line on every agent. Nothing else is trusted.

- **Is a join token needed on top?** No. A join token only exists to get an agent known the first time, and the
  deployment already reaches every machine.
- **Why:** the deployment already has root everywhere, so this gives it no new
  power. The Upkeep server cannot create an identity.
- **Rejected:** the server writes the list and agents enrol with a code,
  as Holdfast does. Then the server could let in any name.

### 21. A job is the owner's list of steps, and the owner says which need the lease

Decided by the owner, 15 December 2026.

A job is one list of steps, run in order. The owner names them, and marks the
ones that need the group's lease. There are no fixed phases. A PostgreSQL pair
under repmgr:

```yaml
jobs:
  patch:
    steps:
      - name: pre-check
        lease: false
        run: [/usr/local/libexec/pg-ready]
      - name: failover
        lease: true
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
        timeout: 5m
        retry: {every: 30s, for: 15m}
      - name: post-check
        lease: true
        run: [/usr/local/libexec/pg-cluster-ok]
        timeout: 2m
        retry: {every: 30s, for: 1h}
```

- **`lease: true`** means that the machine may be down or half changed in this
  step. The agent takes the lease before the first such step and releases it
  after the last one has passed. In between it never lets go. On a single
  there is no lease to take, and the mark still decides what a failure means.
- **Upkeep keeps two things of its own:** taking and releasing the lease, and
  `reboot`, because no script can carry on after its own reboot.
- **Why:** the owner knows which steps are dangerous, and the output says
  "failover", not "drain". A phase nobody needs is gone.
- **The risk, and what limits it.** With fixed phases, a patch always needed
  the lease. Now a step that takes the machine down without `lease: true` lets two members
  go down at once, and Upkeep cannot know that a script is dangerous. So `check-config` refuses
  a reboot without the lease, a gap between two steps that have it, and since
  28 December 2026 every step that does not say whether it needs the lease
  ([decision 93](#93-every-step-says-whether-it-needs-the-lease)). It warns when nothing checks the
  machine before the lease goes back. It prints each job's
  steps with those that hold the lease, the deployment can show that whenever a
  config changes, and the UI marks them.
- **Rejected:** the owner's names inside Upkeep's own sections (`drain`,
  `run`, `undrain` and so on), as this decision first said. Safer by default,
  but the owner has to learn Upkeep's words to describe their own work.

**What the phases gave for free** needed rules of its own. The owner confirmed
them on 15 December 2026, and changed 1 to 4 on 26 December 2026
([decision 85](#85-a-blocked-run-is-resumed-and-nothing-is-reverted)). The full text is in
[architecture.md](architecture.md), "Jobs and steps".

1. **What a failure means.** In a step with the lease: Blocked, and the lease
   stays held. In one without it: Failed, and the agent takes other jobs. The owner added on
   16 December 2026: the same goes for the first step with the lease if its first command
   certainly never started. It has changed nothing, so nobody has to log in because a script
   was missing.
2. **Nothing is reverted.** Until 26 December 2026 `undo: failback` named a later step that also
   ran when the run ended early.
3. **How a run ends early.** Until the first step with the lease has begun, a script can end it
   with exit 11 or 12, and a person can abort it. From then on 11 means go on, 12 is a failure,
   and an abort is refused.
4. **The last step with the lease** decides whether the next member may go. The lease ends once it
   has passed, and in no other way that a job can take.
5. **What is tried again.** Only a step with `retry`.
6. **A reboot that is not allowed now** is skipped alone. The steps after it
   run, and the result says "reboot pending" (decision 29).
7. **One job at a time.** An agent that runs a job refuses another.

### 22. A run keeps its facts from before and after the change

Decided by the owner, 15 December 2026: facts are in two groups, before and
after, and can be inspected per job. Which steps need the lease is decision
21. Changed by decision 84: a fact belongs to the step that reported it, and
there are no groups.

- **Before** is what steps report ahead of the first step that needs the
  lease. **After** is what they report from that step on. The last value of a
  fact in each group counts.
- The run's page and the job's page show the two side by side, with what
  changed on top. A job with no step that needs the lease has one group.
- The agent's page keeps the latest value of each fact. Changed by decision 57: each job keeps its own.
- **Why by the lease:** Upkeep does not know which step is the patch. It does
  know where the machine starts to change, as the owner marked it.
- **What it asks of the owner:** a script that reports facts, in a step
  before and in one after. `dnf-facts` is the part of `dnf-check` that does
  that, as a script of its own.

### 23. A failure stops the schedule

Decided by the owner, 15 December 2026.

- **When the job fails on an agent, the schedule stops.** Each schedule has a
  switch for it.
- **The default depends on the job.** The switch is on if the job has a step
  with `lease: true` on any of the schedule's agents, and off if it has none,
  such as a backup. The Upkeep server fills it in when the schedule is saved
  without it, and the UI shows it before that. It is on when an agent has not
  sent its config yet. A later change of the config does not change it.
- **What stops.** Agents that already run finish. No other agent starts in
  that run. A failure is a run that ended Failed or Blocked, or an agent that
  is not back from its reboot within its `boot_timeout`: the schedule does not
  wait for it any longer. Deferred, Refused and Aborted are not: nothing broke.
- **The schedule is then blocked, not paused.** It stays enabled, with the
  same settings and revision, and starts no run. Changed by decision 92: a run
  that failed before it changed the machine ends that run of the schedule, and
  does not block it.
  - **Paused** always means that a person stopped it, and only a person
    resumes it. Changed by decision 74: or its end does, if that person chose one.
  - **Blocked** always means that something failed, as it does for an agent.
    It says which run caused it. By decision 94 nobody starts a run of it
    either, until the block has ended.
- **What clears it:** the job succeeds on every agent that failed, in any run.
  Or a person presses Resume anyway, with a reason. Taking the agent out of
  the schedule, or turning the switch off, clears it too. Starts that were
  missed are not made up.
- **A resumed run counts,** as the owner decided on 26 December 2026
  ([decision 85](#85-a-blocked-run-is-resumed-and-nothing-is-reverted)). `upkeep unblock`, which it replaced, did
  not: it only looked at the machine.
- **What does not,** decided by the owner on 17 December 2026: a run
  with nothing to do or with a reboot pending. They say that the machine is
  healthy, not that the update is good. Somebody who holds a bad package back on
  ldap01 would otherwise send that package to ldap02 with the next run. Upkeep cannot
  know what was updated (decision 1), so a person says it with Resume.
- **What Succeeded proves:** that the job did its work there, and that the machine
  passed its checks afterwards. Not that it installed the same update. So whoever
  holds a package back on one member holds it back on the others first, before the
  job runs there again.
- **Run now** works on a blocked schedule, because a person asks for it.
- **Stop this run** is a button on a schedule's run. Agents that run finish,
  and no other starts. The next run is not affected.
- **Why:**
  - A bad update should reach one agent, not all of them.
  - One backup that fails says nothing about the others, and stopping them
    makes it worse.
  - If a failure paused the schedule, nobody could tell it from a pause that
    a person meant, and somebody would have to remember to resume it. Blocked
    goes away once the job succeeds there.
- **What it does not do:** it is timing, so it is not what keeps a group safe.
  That is still the lease.

### 24. A command's program is never a shell, an interpreter or a launcher

Decided by the owner, 15 December 2026.

`[/usr/bin/python3, /srv/backup.py]` and `[/bin/sh, -c, "..."]` are refused,
as are `env`, `nice`, `sudo` and their like. The script's own path is the
program, and its `#!` line says what runs it.

- **Why:** the agent checks that root alone can write the program and the
  interpreter of its `#!` line. It cannot check what an interpreter finds in
  its arguments: `python3` is root's, and `/srv/backup.py` may be anybody's.
  `sh -c` is also the shell string that Upkeep never runs.
- **What it is not:** a defence against root. It catches a mistake, from a list
  of the usual programs. An argument that is a program itself gets a warning,
  which says so if others can write that file.
- **A script of your own** may have such a name, such as a check called `time`:
  the agent checks the interpreter in its `#!` line.
- **An argument that others can write gets a warning,** since 22 December 2026. The list misses programs, and a
  script outside the system's directories may have any name: pyenv's `python3` is one. So whatever the program is,
  `check-config` warns about each argument that is a file which others than root can write or replace, also as the
  value of an option. It is a warning, because a job may rightly read a list that somebody else writes.
- **The list has more names since then:** those with a version, such as `node-20` and `zsh-5.9`, `bash-static`,
  `pkexec`, `run0`, `fakeroot` and `numactl`. A program that runs files of its own kind, such as a build
  tool, is not in it. Jobs use them with files that are root's, and the warning is enough for the others.
- **A file that a `#!` line gives to its interpreter is checked too.** The interpreter runs it before the script.

### 25. Upkeep is for maintenance, and what it will never do

Decided by the owner, 15 December 2026.

> Upkeep runs the maintenance jobs you define on each Linux machine, one group
> member at a time, and does not let the next one start until the last has passed
> its checks.

It said "is proven healthy" until 17 December 2026. Upkeep cannot prove that: it knows what
the owner's checks say.

Since decision 21 a job can be anything: a certificate, a deployment, a
backup. That is fine, but it does not make Upkeep a general automation engine.
What it adds to a script is a lease that survives the reboot and the failure,
and a check before the next member may go.

**The test for a new feature:** does it make it safer to take a machine out of
service and put it back? If not, it belongs in a script or in another tool.

Upkeep never gets:

- **Commands, parameters or environment variables typed when a job starts.** A
  job runs as the agent's config has it, or not at all.
- **Files or secrets sent with a job.** Scripts read their secrets from files
  that the deployment wrote on the machine.
- **Workflows across machines**, where one machine's job starts another's or
  passes something on to it.
- **Conditions on facts.** A fact never starts, skips or fails anything. A
  script's exit code can hold a job back (12), but never start one.
- **Jobs started by an event**, such as a webhook. A program with an API token
  may ask for a job by name, as a person does.
- **Parsers of a tool's output** (decision 1) and **rollback** (decision 4).

- **Why:** most of it follows from decisions 3, 4, 6 and 21, and from the
  rule that nothing a person or the server typed reaches a script. It is
  written down because each of these is a normal feature elsewhere, and
  somebody will ask for it. Rundeck, Semaphore, AWX and Jenkins do them well.
- **The old sentence**, "never on two members of a group at once", was only
  true for jobs that take the lease.
- **Later:** optional limits on a job, such as once a day or only at night,
  which the agent enforces itself. A restore or a failover at the wrong moment
  does harm, and whoever controls the server can start one. Until then
  `remote: false` lets only root on the machine start such a job.

### 26. Root on the machine runs, watches and aborts with `upkeep-agent`

Decided by the owner, 16 December 2026. The command was called `upkeep` until 26 December ([decision 80](#80-the-agents-command-is-called-upkeep-agent)).

- **`upkeep-agent run <job>`** starts a job through the local socket and shows its
  output until it ends. Ctrl+C only stops watching, and so does a dropped SSH
  connection: the job carries on, and `upkeep-agent run` says so and how to abort it.
- **`upkeep-agent abort`** stops the run that is going on, with the same rules as Abort in the
  UI. It is refused once the first step with the lease has begun.
- **Why:** a command lives in its own unit (decision 17), so a lost terminal
  never stopped one. Ctrl+C that does would make two ways to leave behave
  differently, and people press it out of habit.
- **`upkeep-agent watch`** shows the run that is going on again, after Ctrl+C or from
  another terminal. **`upkeep-agent status`** says what is running, whether the agent is
  blocked and why, and how each job ended last. Until the UI is there, nothing
  else shows that in one place.
- **`upkeep-agent resume`** goes on with a job that blocked the agent, in a run of its own
  ([decision 85](#85-a-blocked-run-is-resumed-and-nothing-is-reverted)). If `patch #15`
  blocked the agent, `patch #16` goes on with it, and says so. `patch #15` stays Blocked in the history.
- **Rejected:** Ctrl+C aborts the job. Going on inside `patch #15`: a run
  that had ended would change afterwards.

### 27. The agent's files and its socket are always in the same place

Decided by the owner, 16 December 2026.

- **No setting names another place.** The agent's state, its runs and what it
  knows about leases are in `/var/lib/upkeep` on every machine. `paths.state` and
  `runs.spool` are gone from the config. So is `local_socket`, also on 16
  December 2026: the socket is `/run/upkeep/agent.sock`.
- **Another disk** is mounted there, or at `runs` in it. The agent's unit waits
  for either (`RequiresMountsFor=/var/lib/upkeep/runs`), or the agent would start
  with an empty directory. A disk that is mounted over files in
  use hides them in the same way, so they are copied to it first.
- **Why:** those files say whether the machine is blocked and which run is going
  on. With a setting, a change of config could make the agent lose a run that was
  going on, or forget that it was blocked and patch again.
- **Why the socket:** the command took its place from the config on the disk, which
  the agent may have refused or not read yet. Then it asked in the wrong place.
  And a path that was too long passed `check-config`, but the agent could not
  listen on it.
- **Rejected:** keep the settings, and let a run finish where it started. If both
  had changed on a blocked machine, the agent would still have forgotten it.

### 28. A run that was held up does not patch later

Decided by the owner, 16 December 2026.

- **More than 15 minutes** of standing still before the first step with the lease has begun, in
  all, ends the run as Deferred, and the next run
  starts with fresh checks. Standing still means that the agent was away or that
  the disk was full. The time that commands take does not count, nor the wait
  between two tries.
- **Why:** a run that passes its checks at 02:00, and then waits until 10:00 for
  room on the disk, would patch and reboot the machine in working hours.
- **A missed retry.** A step that failed, and has no time left for another try
  only because the run stood still, ends the run in the same way: a short while of
  standing still would otherwise end worse than a long one.
- **From that step on the run goes on,** however late it is: the machine may be half
  changed, and finishing is the way back. For the same reason the time that it stood still
  does not count for a `retry` any more.
- **A run of a job without the lease goes on too,** unless it has started nothing yet.
  Nobody expects that one any more.
- **No setting,** until somebody needs another time.
- **Rejected:** patch as soon as it is possible again.

### 29. A pending reboot is the agent's, until the machine reboots

Decided by the owner, 16 December 2026.

- **The agent writes it down** with the boot ID when a run ends and a reboot that
  was asked for has not happened. It is gone once the machine has another boot ID.
- **A later run does not hide it.** With nothing to do, or when all else passed, a
  run of a job with a reboot step ends as "reboot pending". Jobs without one,
  such as a backup, end as they would.
- **`if_requested` reboots for it too.** Exit 11 still skips the reboot step, so a
  script exits 10 as long as the machine needs a reboot, also if it found nothing
  to do. `dnf-patch` does.
- **Why:** it was a part of the run's result. `patch #15` ended as "reboot
  pending", `patch #16` found nothing to install, and nothing said any more that
  the machine still ran the old kernel.
- **`reboot:` is Upkeep's own operation,** like the lease, because no script can
  carry on after its own reboot (decision 21). A step or a job that is called
  `reboot` is only a name.
- **Rejected:** go on to the reboot after an exit 11. That code means that nothing
  after it runs, and a second meaning would make it depend on an earlier run.

### 30. A slow boot is not a failure, and root ignores the reboot limit for one run

Decided by the owner, 17 December 2026.

- **A machine that comes back after its `boot_timeout`** goes on with the run. The
  steps after the reboot run and say whether the machine is
  healthy, and the run has a warning that says how long it was away. Until it is
  back it counts as down: alerts fire, and the schedule stops (decision 23).
- **Why:** this said Blocked at first. Then a person would have to repair a
  machine that is well, only because a firmware update
  took 20 minutes. And the agent can only measure it by the machine's clock, which
  may be wrong right after a boot.
- **What is blocked:** a machine that is still up `boot_timeout` after the agent
  asked for the reboot, if the agent still runs. Nobody knows what state it is in.
- **`upkeep-agent run <job> --ignore-reboot-limit`** is how root reboots sooner than the
  limit allows. It counts for that run only, and the job log says who asked for it.
  The Upkeep server has no way to ask for it.
- **Rejected:** `upkeep reboot-limit override`, a command of its own. It would stay
  in force until the next reboot, and a scheduled run could be the one to use it.

Decisions 31 to 34 come from a review of the whole product on 17 December 2026. The owner
said then that coordinated groups are the main point of Upkeep: if they cannot be done
safely, it should not exist, and if they can, what the review found is to be fixed. How
it is fixed is the proposal of increment 4b, and the owner confirms it by merging that.

### 31. The lease is every other member's yes

It replaces decision 9. An agent that wants the lease writes that down and asks every
other member. A member says yes only if it neither has the lease nor wants it, and first
writes down whom it says yes to. After its last step with the lease, the agent writes down that its
lease is over. Until a member has heard that a lease it has noted is over, it says yes to
nobody, and keeps asking the machine whose lease it is. How it works in full is in
[architecture.md](architecture.md#groups-and-leases).

- **What was wrong with the keeper.** Its file was the only place that said who had the
  lease. A search through every order of events found three ways to two machines down:
  - the keeper is restored from last night's backup while another member has the lease;
  - root clears the lease while its holder is cut off, but still at work;
  - `members` is put in another order, and the new keeper has no file.

  And one way to a lease that nobody has and nobody can get, without any fault: a member
  stops waiting just before the keeper's yes arrives.
- **Why this is better:**
  - Every machine protects itself. It goes down only if it has heard from each of the
    others, and no third machine's file can make it do otherwise.
  - One machine may lose its files at any moment, also when a member joins in the same
    change. The others have noted its lease, and tell it soon after it is back.
  - Nothing gives a lease back, so nothing can be lost on the way, and a run does not wait
    for the Upkeep server to end its lease.
  - No command clears a lease on another machine, so nobody can clear the wrong one.
  - No machine differs from the rest.
- **What it costs:** every member has to answer before one goes down. With a keeper, only
  that one had to. But the peer checks ask that every member is healthy anyway. A member
  that is gone for good has to be taken out of the group.
- **What it does not survive:** a second member that loses its files while one has the
  lease, a virtual machine that is put back with its memory, and a holder that is taken
  out of `members` while it still works. No protocol with two machines could do the first.
  For a member that comes in with a lease of its own, see [decision 58](#58-a-machine-is-sure-of-its-lease-only-among-those-that-said-yes-to-it).
- **The same machine, restored from a backup of when it had the lease,** believes that it
  still has it. So after every boot it asks the others for the lease again, whatever the
  lease was for, and is blocked if another one has it. If nobody answers, the run goes on
  only if the machine was back within `boot_timeout` by its own clock: a patched node
  must not stay out of service as long as the Upkeep server is down. But if a member that
  answers knows of a third one's lease, the run waits for the end of that. At first it asked only
  after a slow boot. A review found three ways around that: a clock that is behind, a
  container with the boot ID of its host, and a lease taken by hand.
- **"Several sources of truth"** was the reason to reject a record on every member. There
  is still one: whether ldap01 has the lease is for ldap01 to say. The others' notes only
  count when it has forgotten.
- **Rejected:**
  - The keeper, and a question to every member before its yes is used. Safe as well, but
    then the keeper adds only another file that can be wrong.
  - Votes of a majority, as in etcd or Raft. Most groups here are two machines, and two
    have no majority when one is down. And a majority's yes is not enough: the member that
    did not answer may be the one that is down.
  - A lease that runs out. A machine that hangs in the middle of a patch is still half
    changed after an hour.

### 32. The part of the agent that talks to the network is not root

`upkeep-connect` is a process of its own, with a user of its own. It keeps the stream to
the Upkeep server, and hands messages to the agent over a local socket,
`/run/upkeep/connect.sock`. The agent takes from it what the Upkeep server may say and
nothing else: start this job, abort this run, this output is stored, and a lease message
from another member.

- **Why:** the agent runs as root. If it also spoke TLS, HTTP/2 and protobuf to a server
  that may be hijacked, one hole in any of those would be root on every machine, and "the
  server can only name a job" would rest on that code. Now it rests on one small parser,
  and systemd refuses the root process any socket but a local one
  (`RestrictAddressFamilies=AF_UNIX`), as it has since increment 3b.
- **Neither part listens on the network.** The only thing on an agent's machine that does is
  `upkeep-metrics`, which can read the metrics and nothing else (decision 62).
- **systemd takes from the root process what it has no need of,** 22 December 2026: new
  privileges, all capabilities but the four for reading and writing other users' files, namespaces and
  memory that is written and then run. The commands of jobs have none of these limits, as
  systemd starts them in units of their own. It is not a wall: whoever has the agent can ask systemd
  for a unit. It takes away what most holes need for their first step.
- **`upkeep-connect` cannot see `/etc/upkeep` or `/var/lib/upkeep`,** and has at most 256 MB of
  memory, of which it uses 10. So the server cannot use up a machine's memory through it.
- **The machine's key stays in the root process,** which signs what `upkeep-connect` needs for a connection, and nothing else (decision 82). So whoever broke
  into `upkeep-connect` cannot say yes to a lease, and has nothing left once they are thrown out.
- **`upkeep-connect` reads none of Upkeep's files.** The agent gives it the server's address,
  the keys that the server may have and this machine's public key over the socket when it starts. So everything in
  `/etc/upkeep` stays root's alone, and it works with any systemd that the agent does.
- **Cost:** a second service and user on each machine, which the package brings.
- **It is decided now** because it is cheap before the connection exists, and expensive
  after.

### 33. Root takes the lease to work on a machine by hand

`sudo upkeep-agent lease take` gets the lease as a job does, with the peer and shared checks.
The machine has it until `sudo upkeep-agent lease release`. After a reboot it asks for it again,
like any other (decision 31). `sudo upkeep-agent lease` shows whether this machine has it, and
which leases of others it has noted. Who has it is in the UI: a note may be of a lease
that is over.

- **Why:** people will always patch some machines by hand. Without a way to take the lease,
  the next member's job starts in the middle of that, and the group's promise is gone
  without anybody noticing.
- **The release** runs the shared checks first, and is refused if they fail. The closing
  check belongs to a job, and no job ran.
- **Meanwhile** every job on that machine that needs the lease is refused, and says who took
  it and when. So are those on the other members.
- **Only root on that machine** can do either. The Upkeep server cannot ask for it.
- **If a job blocked the agent too,** the release is refused until that job has been resumed and has passed.
  Otherwise it would let the next member go while this machine is half changed.

### 34. Groups come first, and have to prove themselves on one pair

The roadmap had groups after the server's API, the UI, schedules and packages. Now they
come right after what they need: the keys, the connection and the metrics. Then one
real pair uses them before anything else is built.

- **Why:** they are what Upkeep is for, and the part that could turn out not to work. For
  single machines `dnf-automatic` and a timer do almost as well.
- **The trial:** the lab's load balancers, with real patches, and on purpose:
  1. restore one from last night's backup while it has the lease, and while the other does;
  2. stop the Upkeep server in the middle of a run;
  3. change `members` in the middle of a run;
  4. let a check pass once and then fail;
  5. switch off the machine that has the lease.
- **The comparison:** a playbook with `serial: 1`, the `reboot` module and a lease directory
  on a member does the same in 35 lines. It goes through the same trial. If Upkeep is not
  clearly better there, only the agent is kept, for single machines and by hand.

Decisions 35 and 36 are from the same review. They are the proposal of increment 4c.

### 35. The agent limits when the Upkeep server may start a job

`remote_limit` beside a job's steps has a `window` in the machine's local time, and a
`min_interval` since the job's last run began. The agent refuses a start by the
Upkeep server that does not fit. Root on the machine is not bound by it.

- **Why:** the server can only name a job, but nothing on the machine kept it from naming
  `patch` at noon, or every ten minutes. `reboot_limit` is only about reboots, and a patch
  restarts services too. A mistake in a schedule does the same as a break-in.
- **It binds people in the UI too.** The agent cannot tell them from a hijacked server. A
  person who must start it now does that as root on the machine.
- **What counts:** every run that has started a command, also one that was aborted or has
  failed. Only a run that ended as Deferred or Nothing to do before its first step with the
  lease does not, so a schedule can try again the same night. At first, no run that ended
  before that step counted. The security review started a job and aborted it 50 times in a
  row, and the steps before the lease ran each time. A server that holds back the lease's
  messages can bring a Deferred about, so `min_interval` alone does not say how often those
  steps run. The ten an hour of decision 52 do.
- **A limit that limits nothing is refused,** such as an empty one from a deployment's
  variable that is not set. Whoever wrote it thinks that there is a limit.
- **No file of its own.** The agent finds that run among those it keeps. So `min_interval`
  cannot be longer than `runs.keep`, and a machine that was rebuilt starts anew. `agent.json`
  says when each job's last run began. If what the agent kept of that run is gone, it takes it
  that the run counted, until `min_interval` after it began.
- **Not for a lease.** A limit does not decide who may be down together. That is the group's.
- **Rejected:**
  - A limit on the server. That is the part it is meant against.
  - One limit for the whole agent. `find-updates` may run by day, and `patch` may not.
  - Refusing the server until root has run the job, when a run's files are gone. A clean-up
    that was cut off locked the job for good.

### 36. The last step with the lease has to stay well, and a group without checks gets a warning

`retry` has `stable`: how long a step has to go on passing. The last step with the lease in a group has
1 minute unless the config says otherwise, if it has a `retry` and is not the job's only one with the lease.

- **Why:** that step is all that the next member goes by. One pass right after a
  restart says that the service came up, not that it stays up. A service that crashes every
  20 seconds passed, and the next member went down.
- **Counted, not timed.** With a try every 30 seconds, 1 minute is three passes in a row. The
  clock may jump right after a boot, and a count cannot.
- **A failure starts the count again,** and `for` still says when to give up.
- **What it costs:** at least one more try per member and run, so a minute, or `every` if that
  is longer. A single has no next member, so there it is off.
- **`check-config` warns** about a group without a `peer_check`, and about a peer check without
  `{peer}`. Without one, the lease keeps two members from being down for a job at once, but
  nobody looks whether the other one serves. `peer_check: []` says that there is none on
  purpose.
- **A wait between two agents** in a schedule is for what a check cannot see within minutes. It is
  the server's, so no safety rests on it. It comes with the schedules.
- **Rejected:** a number of passes as the setting. People know for how long something has to be
  well, and the number follows from `every`.

### 37. In a group, a reboot is not the last step with the lease

`check-config` refuses a group's job whose last step with the lease is a reboot. Until 26 December 2026 it
also refused one without a `retry`, one that was the change itself, and one that reverted something
([decision 85](#85-a-blocked-run-is-resumed-and-nothing-is-reverted)). It warns now where that step does not look like a check.

- **Why:** the lease is over after that step, and the next member may go. After a reboot nothing has
  looked at the machine. That is the one thing a group is for.
- **Why it is no more than that:** Upkeep cannot tell what a script does. It took the last step for a check
  because it had a `retry`, which says nothing of the kind.
- **The shared checks run with that step** and are tried again with
  it: right after a machine is back, the service as clients see it may need a moment. A reboot has
  neither a timeout for them nor a second try.
- **Rejected:** running the shared checks on their own after the last step. The agent would
  have to make up how often and how long to try.

## Proposed: waiting for your OK

### 16. Putting out a machine that somebody else has

Changed 25 December 2026, with decision 82: before, its certificates were revoked, and every machine got a new list of those.

1. **At once:** an admin quarantines the agent. The Upkeep server
   ends its connection and refuses it, and nobody in its group gets the lease, as
   lease messages only travel through the server.
2. **Then:** rebuild it. It makes a new key.
3. **After:** its new line takes the place of the old one on the server and on each member of
   its group, whose agents are restarted. No other machine is touched.
4. **Last:** end the quarantine.

Until the old line is gone everywhere in the group, whoever stole the key can say yes for that one
member while it is down, unless it is quarantined, and then only the peer checks stand between one more member and
its patch. They can also keep the group from getting the lease, and have its members
blocked.

### 38. The machine makes its key, and a lease message is taken only as an agent writes it

Proposed with increment 6, as "Each certificate is good for one thing". The rest of it was how `upkeep-ca` signed two certificates for each agent, and revoked them. That is gone since 25 December 2026 (decision 82), and here is what still holds.

- **The machine makes its key.** Keys that are made where the deployment runs, and copied, would be in two places, and in whatever the deployment logs.
  Since [decision 91](#91-a-key-is-made-on-its-machine-or-by-its-owner) its owner may make it too, at that price.
- **A key that is missing or cannot be used is a warning,** not a refused config.
  The agent still runs root's jobs. It just cannot connect, and the others do not take its
  lease messages. A key that others can read is not used at all.
- **A key is for one machine.** A virtual machine that was copied after Upkeep was set up went on with the first one's keys, and each could
  speak for the other. The agent does not delete the key itself: the copy has the first one's
  runs and lease too, or it was renamed, and a person should know which.
- **A lease message is taken only as an agent writes it.** Its body must be exactly what
  the sender's agent would write for what it says. A reader in another language could
  otherwise read another sender out of the same signed bytes.

### 39. The Upkeep server passes lease messages on, and the newer stream counts

Proposed with increment 7a. It answers open question 5.

- **The server passes a lease message on to the agent named in `to`,** if that agent is
  connected, and reads nothing else of it. It cannot make one: each is sealed by its sender
  (decision 38).
- **A message is dropped, not kept,** when its agent is not connected. The protocol asks
  again (decision 31), and a kept message would only be older when it arrived. The server
  also drops a message for an agent that is not in its list or for its sender, one that is
  longer than an agent takes, and what an agent sends beyond 20 a second after a burst of
  100, counted under its name, whichever of its streams it sends on. At most 64 wait for
  an agent that does not take them, and the rest are dropped. Every 30 seconds the journal
  says how many of each agent's were dropped, and why the last one was. One for an agent
  that is not connected is dropped without a word: that is how it is while a member
  reboots, and the lease asks again.
- **Limits on connections.** One for each agent (decision 82), and room for 4 for each agent in the
  list in all, or 64 if that is more. Headers of at most 16 KiB, and a connection without a
  stream is closed after 5 minutes. The journal says where each refused connection came
  from and why, for the first 10 each minute, and counts the rest.
  - **At most half of them have not shown a key that counts yet, and at most half of those are
    from one address.** One too many is not refused, and does not wait: the oldest that has not
    shown one goes. Until December 2026 it waited, so a few connections that said nothing, made
    again every 10 seconds, kept every agent out. The quarter for one address is at least the
    number of agents, so all of them can connect again at once from behind one address.
  - Whoever opens hundreds of connections a second can still push agents out before their
    handshake is over. No program on the port can stop that, so the port is open to the agents
    alone.
- **The same for what an agent or a person can cause in the log** (decision 20). Of each agent, ten lines a
  minute about its runs' messages that cannot be stored, and ten about its connection and what it
  says of itself; of each token and each person, ten about what they were refused; and ten about everybody who has
  shown nothing on the people port. Two kinds for an agent, so that one that comes and goes does not hide
  that its messages cannot be stored.
- **The server's files are checked as the agent's are.** `server.yaml` and the
  list of machines are root's and writable by root only. The key belongs to the user the
  server runs as, which is not root, and only that user reads it.
- **The newer connection counts.** A second one under the same name ends the first, which
  may be what a cut network left behind. The journal says so.
- **Who connects is checked at the connection and while it lasts,** by the list of machines (decision 82). The first message on each stream is a `Hello` with
  the name that the connection has, within 30 seconds.
- **`upkeep-connect` tells the agent whether it is connected,** and if not, why, in words:
  "the Upkeep server at upkeep01:8443: dial tcp ...: connection refused".
- **gRPC with protobuf, and the generated Go code is checked in.** A build needs no
  `protoc`. `make proto` makes the code again with a pinned `protoc` and its plugins, and
  CI checks that it is what `proto/` makes.
- **Why:** none of this is about safety. A server can delay, drop or repeat a lease
  message, as a network can, and the lease allows for that. The limits keep one agent,
  broken or hijacked, from keeping the server busy for all the others. They count by name,
  not by stream or connection, as a new one costs an agent nothing.
- **Rejected:**
  - Keeping messages for an agent until it connects. They would be stale.
  - The older one counts, or the second one is refused. Then an agent whose network
    was cut would stay out until the server's keepalive gave up on the old stream, up to
    80 seconds.
  - JSON messages over gRPC, without generated code. Simpler to build, but not the usual
    way to write a gRPC service, and the next reader expects that.

### 40. The agent's socket for upkeep-connect

Proposed with increment 7b. The owner agreed to its three choices on 2026-12-18: the
socket and how its caller is checked, its files read when the agent starts, and a lease
message that does not open dropped and logged. The rest came from the reviews of 7b, and is
proposed until 7b is merged.

- **`/run/upkeep/connect.sock`, `root:upkeep-connect`, mode 0660,** in `/run/upkeep`, mode
  0711. Others can go through the directory, but not list it, and only root and the group
  can open the socket. Root's own socket stays 0600 beside it.
- **The caller's user ID is the credential** (decision 19). The agent takes a caller only
  if the kernel says that it is user `upkeep-connect` (`SO_PEERCRED`). One that is only in
  the group is refused, and the journal says so. The file modes are a second fence.
- **Without that user and its group there is no socket,** nor when either has ID 0, which
  is root's. The agent runs root's jobs all the same, and `upkeep-agent status` and the journal
  say why it cannot connect. It looks for them when it starts, and again for each caller:
  one that was made anew may have other IDs, and its old ones another user. Then the caller
  is refused, and `upkeep-agent status` asks for a restart in its `Changed:` line.
- **The agent gives `upkeep-connect` its settings** when it connects: the names, the
  address, the timings, the keys that the server may have and this machine's public key, as the
  agent read them when it started. After a new key or list of machines, `upkeep-agent status`
  asks for a restart in its `Changed:` line, as after a new config.
- **`upkeep-connect` never gets a key.** It asks for a signature for each connection (decision 82).
- **The agent seals each lease message it sends,** with its key, and opens each one
  it gets, by its list of machines. One that does not open is dropped. Every 30 seconds the
  journal says how many were dropped, and why the last one was. So a hijacked server or
  `upkeep-connect` can drop, delay or repeat lease messages, as decision 31 allows for,
  and cannot make one. The agent opens 20 a second at most, after a burst of 100, as the
  server takes from each agent; the rest are dropped unopened.
- **A caller that is refused is logged,** with its PID, for the first 10 a minute. The rest
  are counted, and the journal says how many every 30 seconds. The same goes for lines about a
  connection that comes and goes, and the count then says how it is now.
- **The agent takes 60 job requests at once, and then 20 a minute, and as many aborts.** Each is a
  line in the job log that says who asked, so what is over that is dropped before it is one, and
  counted. An honest server sends a request again with the same number after 10 seconds without an answer, up to
  the 30 that it waits, and for 60 different jobs in one moment only if as many schedules start then. So nothing
  is lost, and dropped is not refused, as the same number has to
  get the same answer. Aborts have an allowance of their own, or requests could use it up. An abort has no answer, and one that is dropped
  has to be asked for again. So that nobody uses up either for the others, one token or person gets 20 runs and aborts of an agent at once
  from the server, and then 10 a minute.
- **A newer connection of `upkeep-connect` takes the place of the older one,** as after it
  restarts. The journal says so with both PIDs: if it repeats, two of them run.
- **Why:** the socket is the one way from `upkeep-connect` into the root process. A user
  ID is checked by the kernel, and cannot be passed on as a file's group can.
- **Rejected:**
  - systemd's `DynamicUser` for `upkeep-connect`. There is no user to make, but its user
    ID changes, so the agent would have to look at the caller's unit instead.
  - Trusting the group alone. Any process that is given the group could then pose as
    `upkeep-connect`.
  - Reading a new key or list while the agent runs. That is more code in the
    root process for something that happens about once a year, and a restart is safe at
    any time.

### 41. The agent's metrics, and the alerts as Prometheus rules

Proposed with increment 8. Since
[decision 62](#62-prometheus-scrapes-each-agent-and-the-server-and-a-program-of-its-own-answers-it) Prometheus scrapes the agent, and what is
said here of where the file is, who may read it and how it is removed does not hold any more.

- **What the metrics say,** beyond decision 12: whether the agent is connected to the
  Upkeep server, since when, and how many times it was cut off since it started; its group block's hash; when it first had each job; the step's limit
  by its `timeout` and `retry`, or for a reboot by `boot_timeout` and the peer checks; and
  the leases of others that it has said yes to and has not heard are over. Each is there for
  an alert that the spec names, or that decision 39 asked for. A pending reboot is there
  because the spec says that the metrics show it. Nothing else: no reasons, commands,
  output or people, as the file is 0644 for node_exporter.
- **A success** is a run that succeeded or had nothing to do. Reboot pending is not one, as
  the job is not done until the machine has booted. Nor is a run of 0.1.0 that only unblocked the
  agent. `jobs.json` in the state directory keeps when each job last succeeded, as the runs
  that say so may have been deleted, and when the agent first had the job, so that one that
  never succeeds alerts too. If it is lost or damaged, the agent takes the dates from the
  runs that it still has, and logs why.
  - **Why not in `agent.json`:** a new field there is one that an older agent refuses, so
    going back to it would need a hand at the file. And `agent.json` is what blocks the
    agent: no date for an alert belongs in it.
- **Written when the agent starts, after each event of a run, and every 30 seconds,** as a
  new file put in place of the old one. A file whose time stops says that the agent has
  stopped.
- **Where it may write:** a directory that only its owner can write, and all above it the
  same, as node_exporter's often belongs to its own user. That user can write metrics there
  anyway. A link on the way must be in a directory of root's alone. The agent opens each
  directory from `/` without following a link, and makes the file new beside the old one,
  so it never writes through a link or outside the directory.
- **The file it wrote before is removed** when the setting is taken out or names another
  file, if it is still a file. `metrics.json` in the state directory notes which file it
  wrote. Otherwise node_exporter would serve the old numbers for ever, and the alerts would
  read them.
- **A job's label is `upkeep_job`.** Prometheus gives every series the `job` of its scrape,
  and would rename the agent's.
- **The alerts are `monitoring/alerts.yml`,** Prometheus rules with their numbers in them,
  tested with `promtool`. They read only the agents' metrics: "the server is down" is that
  none of its agents is connected. The collection does not install them, as Prometheus runs
  elsewhere.
- **Why:** decision 12 keeps alerts working while the Upkeep server is down. The agent
  knows its own state best, and a file is all that it needs to write.
- **Rejected:**
  - A `/metrics` port on the agent. The agent never listens on a network port.
  - Metrics from the Upkeep server only. They stop when it does, and it does not know
    whether a member is blocked or has the lease.
  - The reason for a block as a label. Reasons are long, and each new one would be a new
    series.
  - A number of days without success for each job in the agent's config. It is about
    monitoring, not about what is safe, so it belongs with the alerts.
  - A file's own directory of any owner, under directories of root's only. Debian's
    packages put node_exporter's directory, root's, under one of Prometheus's user.

## Still open

1. **How the agent updates itself.** Answered by decision 48: it does not. Its package is
   upgraded like any other, by whatever deploys the machine or by a job that patches it.
2. **Ceph jobs only from the local socket?** No: a schedule on the server starts Ceph's `patch`
   as any other. The server can only name the job; the node's own checks decide whether it can be
   spared, `remote_limit` keeps it to the night, and the lease to one node at a time. With
   `remote: false` a timer on each node would start it, which no schedule, page or
   `stop_on_failure` would know of. A machine whose owner wants that can still have it.
3. **How people sign in with `upkeepctl`:** Answered by decision 54: with a code that the page
   gives to somebody who is signed in to it.
4. **The runs of a machine that was rebuilt.** Answered by decision 52: the time at which a run
   began tells it from an older one of its name.
5. **Two connections under one name.** Proposed in decision 39: the newer one counts. An
   alert when it happens again and again is `UpkeepConnectionUnsteady` (decision 41).
6. **The two certificates in `agent.yaml`.** Answered by decision 82: there are none.
7. **A `remote_limit` unless the config says otherwise?** Answered by decision 52: ten runs an
   hour of the jobs that need the lease.

### 42. The Upkeep server keeps its data in SQLite

One database, `/var/lib/upkeep-server/upkeep.db`, owned by the server's own user: the
runs and their messages now, and later the schedules with their revisions, the audit
log and the index for search. The library is `modernc.org/sqlite`, which is Go alone, so
the program stays static, and it and what it links are under BSD and MIT licenses.

- **Why:** a year of runs and their output has to be listed, filtered and searched, and a
  schedule changed only from the revision it was read at. A database does that in a
  transaction; files, as the agent keeps them, would mean reading every one. One file is
  also one thing to back up, while the server runs, with SQLite's own backup.
- **Not:** files, as the agent has them, which are simple to read by hand but slow to search,
  and a server of its own, such as PostgreSQL, which is one more service to run, while
  nothing about safety depends on the Upkeep server (decision 13).
- The database has a format number, and a server refuses one with another, rather than
  read it wrong. A run's messages are stored in one transaction for each batch, and only
  after the ones before them, with `synchronous=FULL`, so the agent's acknowledgement
  means that they are on the disk.

### 43. A member taken out while this machine noted its lease: refused until it is over or forgotten

When a config takes a machine out of the group, or the group out of the config, while
this machine has said yes to that one's lease and has not heard that it is over,
`check-config` refuses the config. It names the machine, since when it has had the lease,
for what, and the command to run: `sudo upkeep-agent lease forget NAME`, on every member that is
left, for a member that is gone for good.

An agent that starts with such a config all the same, after a hand edit, runs: it cannot
refuse to start, or `upkeep-agent lease forget` would have nobody to ask. Until it hears that
the lease is over, or root forgets it, it runs no job that needs the lease, also as a
single, and says no to every member that asks. `upkeep-agent status`, `upkeep-agent lease`, the run's
reason and the journal say why and what to run.

- **Why:** in the trial on the first pair, lb01 went on as a single as soon as the
  group was taken out of both configs, and rebooted at once while lb02 had the lease.
  Had lb02 been down in the middle of its patch, both would have been. An agent cannot
  tell a member that is gone for good from one that is down in the middle of a run, so a
  person who knows says so.
- **Not a warning:** a warning goes by in a deployment's output, and then the machine acts
  on the new config at once. This happens rarely, and costs one command on each member
  when it does.
- **Forget first, then take it out.** The lease of a member that is still in the group can
  be forgotten too. That one is asked all the same while it is a member, so nobody gets
  the lease while it does not answer.
- **Heard from that machine itself.** One that was taken out while it was down in the
  middle of its run could not get the new config, so it still has this machine among its
  members. When its run is over, it says so, as to any member, and this machine goes on
  without root. This machine asks it every five minutes, as it asks a member, in case that
  was lost. Only the end of the very lease that was noted counts, and the message is
  signed, so only that machine can send it. One that has a new config without this
  machine does not answer: then root forgets it.
- **Over means that the run is over.** A machine that asks for its lease again after a
  boot gives it a new ID. The old ones used to count as over once it had the new one,
  because every member had noted that in their place. A machine that was taken out of
  the group has not noted it, and has nobody else to wait for: if the holder was alone for a while
  in its run, and then back in the group, it would have said "over" of the old ID in the
  middle of its run. So they stay until the run is over. A member with an old note then
  waits for that too, which is no longer than the lease lasts.
- **Put back in the group,** the member counts like any other, and its lease is over when
  it says so.
- **A machine that comes into the group meanwhile** hears no from those that still have
  such a note, with the name of the machine whose lease they wait for, though that is not
  a member of its group. A name in a no is shown, so it has to be one that a member can
  have.
- **What it changes in decision 31:** a holder that is taken out of `members` while it
  still works no longer lets the others go on: they wait until it says that its lease is
  over, or for root. And the IDs that a lease had before a boot are over when the run
  is, not when the machine has the lease again.
- **Rejected:**
  - A warning, as above.
  - The agent refusing to start with such a config: then nobody could tell it to forget.
  - Forgetting by itself after a time: only a person knows whether that machine will come
    back.
  - Not hearing the end of the lease from a machine that is no longer a member: that is
    the word that settles it, and only that machine can say it.

### 44. How the Upkeep server runs schedules

Decided by Claude, 19 December 2026, as the owner asked.

The server runs each schedule as a person would press Run on each of its agents in turn:
it asks for the job by name, and the agent decides, as for any request. What follows is
what the spec left open. What a run that a person starts passes, such as a freeze, is in
[decision 94](#94-a-persons-start-does-not-pass-a-block-a-pause-or-a-freeze-unseen).

- **The agent says what the server needs of its config, in its `Hello`:** its group and
  members, and for each job whether the server may start it, whether it needs the lease or
  reboots, and its `remote_limit`; and its `boot_timeout` and time zone. The server decides
  by nothing else of it; the file itself comes too, to be shown (decision 50, which
  changed this: it was names and timing only). The server keeps the last one in
  its database, shows it, and uses it to expand `group:NAME`, to fill in
  `stop_on_failure` (decision 23), to wait for a reboot, and to warn. It never changes what
  an agent does, and one that does not parse is dropped, with a warning in the journal, as
  if the agent had sent none. So is one of a group that the agent is not a member of. A
  time zone that the server cannot load by name is left out as unknown, and the rest kept.
  An agent with more than 256 jobs or members says only that, so that its `Hello` stays
  well within the 256 KiB that the server reads: a longer one would cost it its stream,
  and with it the lease. The server says why it has nothing of an agent's config, in the
  warnings and in `upkeepctl config`.
  - **Why:** the server cannot expand a group, or know whether a job needs the lease,
    without it, and the other way is a second copy of every agent's config on the server,
    written by the same deployment, which can disagree with the first.
- **The document** is JSON: a list of schedules, each with a name, a job, its targets
  (agents, and groups as `group:NAME`, in order), days, `at` or `window`, `at_once`,
  `wait` and `stop_on_failure`. A change is checked as a whole and refused with every
  problem at its schedule: a name twice, an agent that is not in the server's list, a group
  that no agent says it is in or whose members disagree, a time that does not parse. Each
  revision is kept with the whole document, who, when, why and what changed, a line each.
- **Warnings, not refusals,** for what an agent will likely refuse at its turn: an agent
  without the job, one where only root may start it, a time outside its `remote_limit` by
  its own clock, a `min_interval` longer than the time between two starts, an agent that
  has not said what it has, and an agent in two schedules of the same job. A config can
  change after the schedule is saved, and the agent decides at its turn, so these do not
  stop a change. The API says them; the UI and `upkeepctl` only show them.
- **A group is expanded in the order of its members,** at each start, from what the
  agents said. Each agent is in a run once, also if two targets name it.
  - **Each member says it itself.** Every agent that says it is in the group must list
    the same members, and every member must say that it is in the group: one agent's
    word counts for no other. Otherwise a change that names the group is refused, and a
    run skips the group and ends incomplete, saying who says what. The server cannot tell
    whose list is right.
  - **One agent alone cannot hold up a group that it is not in.** One that says it is in the
    group, and that none of the others that say so names, is left out: by a wrong config,
    or because it was broken into. The members need no yes from it, and give it none, so
    the server does as the lease does. The page, `upkeepctl` and the schedules' warnings show it. Changed on
    22 December 2026: such a machine held the group's schedules until it was fixed.
  - **Two that name each other still can,** as two groups with one name do: nothing tells the server which of them
    is the group. Quarantine one of them, and the other is left out. If only one member of a group is
    heard, and the others are quarantined, two such agents even have the name: the schedule then
    asks them for their own job, and the member is shown as outside. That takes two machines, does no harm on any, and
    a list of groups on the server, which would close it, is a second copy of every config.
- **At most `at_once` agents at once, and never two members of one group,** whatever
  `at_once` is. The lease would defer the second member anyway, and a deferred agent is not
  asked again in that run, so without this it would be skipped each time. The lease is
  still what keeps the members apart: this is timing. An agent has the group of the target that it
  came from, and not what it says itself: a member that is quarantined as the run starts may have said nothing, and
  its quarantine may end before its turn. One that is named by itself has the group in which it counts, and an
  outsider none, so that nobody waits for it. What another agent says of it counts only while it is quarantined, or the server has nothing of
  its config: any agent could hold up any other by naming it. Members that do not agree still wait for each other.
- **Each turn ends as one of:** the run's result; skipped, when the agent is not connected,
  or the run stopped or its window closed before its turn; refused, when the agent said
  no; or lost.
  - **Lost** is an agent that is away for longer than its `boot_timeout` while its run
    goes on, or one that was asked and whose answer did not come. The server cannot tell a
    reboot that did not come back from a cut network, so it waits as long as the agent
    would itself. Lost counts as a failure, as not back within `boot_timeout` does in
    decision 23. The run goes on on the machine, and its success clears the block. A lost
    turn has ended. So if the schedule goes on after a failure, the next member of the
    group starts, and the lost one's run may still go on. The lease keeps the two apart.
  - **Stop, and Stop again.** Stop is decision 23's: agents that run finish. A run whose
    end the server never hears of, from a hung job, a machine restored from an older disk
    or one that was broken into, would hold the schedule for good: a second Stop makes the
    server stop waiting for the agents that still run, and each is lost. That is a
    failure, not a pass, because the server does not know how those runs end. Removing a
    schedule stops its run as a first Stop does, and the run stays in the status until it
    ends. Changed by decision 51: the second is a request of its own.
  - **The wait follows a run,** or a lost agent, which may have started one. After an
    agent that said no, or was not asked, the next one starts at once.
  - **A run that asked nobody,** as when a group cannot be expanded, is incomplete, never
    succeeded.
- **One run of a schedule at a time.** A start while one goes on is missed, and says so.
  Missed starts are not made up: an exact time counts for a minute after it, and a
  window's start until the window closes, also when the server starts again in that time
  and has not made it yet. A schedule added or changed while its window is open first
  starts at its next window. The last start that a schedule missed is kept, with why, and
  shown. On the night the clocks go forward, a time that the night does not have is taken
  after the gap, and a window that lies in it is missed, and says so.
- **Run now** starts a run at once, outside the days and the window, and also while the
  schedule is paused, as decision 23 has it for blocked: a person asks for it. Decision 74 has it at a
  time of their own too.
- **After the server restarts,** a run that went on is followed for the agents whose
  runs it had started, to their end, and they count. One that it was asking may have
  started the job, and is lost. The rest are skipped: the server does not know what
  happened while it was down.
- **The time zone is the server machine's.** Each agent's `remote_limit` is by its own
  clock, which it says, and the warnings compare the two.
- **What the agent's job log says:** asked for by `schedule NAME`, or `schedule NAME,
  run now by WHO`, for `schedule NAME #N` (decision 67), with the person's reason after it.
- **A run of `upkeep unblock` was marked as one on the wire,** so that its success did not clear a
  block. That command is gone (decision 85), and the server still knows the mark of an agent of 0.1.0.
- **What else clears a block,** besides decision 23: changing the schedule's job, since
  the block was for the old one. A failure blocks only a schedule of the run's job.
  Removing a schedule drops its pause and its block, and one added under another name
  starts without them: a rename is a removal and an addition, and the change log says
  both.
- **Kept:** the last 1000 runs of each schedule, and every revision. A removed schedule's
  runs stay, and a schedule added again under its name goes on with its numbers.
- **Rejected:**
  - Schedules in a file on the server: decision 18 has them in the API.
  - Trying a deferred agent again later in the run: a deferral says that something else
    goes on, and the next start comes soon enough.
  - Making up a missed start: a patch at 14:00 because the server was down at 02:00 is
    the wrong time, which is why the schedule had one.
  - Refusing a schedule for what an agent will likely refuse: its config can change first.

### 45. The Upkeep server writes metrics of its schedules, and warns of a start at the edge

Decided by Claude, 19 December 2026, as the owner asked.

The first schedule in the lab showed two things that the server should say itself. Since
[decision 62](#62-prometheus-scrapes-each-agent-and-the-server-and-a-program-of-its-own-answers-it) Prometheus scrapes the server's metrics, and node_exporter has no
part in it. The file stays where it is.

- **The server writes its metrics for node_exporter, as the agent does** (decisions 12
  and 41), to `/run/upkeep-server/upkeep-server.prom`: when it starts, soon after a
  schedule's state changes, and every 30 seconds. What they say: since when a failure has
  blocked each schedule that it blocks, with its name, its job, and once for each agent
  that the job has to succeed on first; when the server wrote the file; and until when
  the people port's certificate is good, if `people.tls` names one. Alerts: a blocked schedule at once, naming the agent; a file
  that is over 5 minutes old; no file at all while the server's agents say its name; and
  that certificate, 14 days ahead. Nothing else: no reasons, runs or
  people, as the file is 0644. Agents' names are in every agent's own file already.
  - **Why:** a blocked schedule is a failure that nobody sees otherwise. The run that
    blocked it may have failed before the lease, such as in its first check, so no agent
    is blocked and no agent's metric says anything; only `UpkeepNoSuccess` came, 14 days
    later. Only the server knows that a schedule is blocked. Changed by
    [decision 92](#92-a-problem-is-what-is-wrong-now-and-waits-for-a-person): a run
    that failed without changing the machine blocks no schedule any more, so that
    `UpkeepNoSuccess` alone tells of a job that fails like that each time.
  - **Why a fixed file in `/run`:** the server is not root, and its unit lets it write
    only its own directories. systemd makes `/run/upkeep-server` for it
    (`RuntimeDirectory=`, 0755), so nothing else has to give the server a directory, and
    node_exporter, whose `--collector.textfile.directory` may be given more than once, is
    given it after the agent's: where both name a metric, node_exporter goes by the first,
    so the server's user cannot hide what the agent on that machine says. A metric that
    both write has one help text, or node_exporter keeps only the first file's series of
    it (1.9.1 skips the other's, and logs it). A second directory needs node_exporter
    1.9.0 or later. The directory is
    kept when the server stops (`RuntimeDirectoryPreserve=yes`), so the file's time says
    that it has, as the agent's does; `systemctl clean --what=runtime upkeep-server`
    removes it when the server is stopped for good.
  - **Why an alert for no file at all:** node_exporter without the directory, a unit from
    before this, or a reboot before the server writes, and every other alert would be
    quiet while a schedule is blocked. The agents' metrics name the server, so the rule
    can tell that one is missing.
  - **Why it does not replace the agents' metrics:** decision 41 holds. "The server is
    down" is still that no agent is connected, and every alert of a machine still comes
    from its agent, also while the server is down.
- **A schedule that starts in the very minute that an agent's `remote_limit` opens is a
  warning.** The server starts on the second, and the agent goes by the minute on its own
  clock: if that is a moment behind, it is still the minute before, and the agent
  refuses. The warning says to start a minute or more later. The agent stays as it is: it
  is the authority, and it is the server that can move.
- **Rejected:**
  - A `/metrics` page on the people port: Prometheus would need an API token, and a way
    to that port, and the server's metrics would differ from the agents' in kind.
  - A setting for where the file goes: it would need a second writable directory in the
    unit, which a drop-in for each machine would have to give.
  - Paused schedules as a metric: a person paused it, and `UpkeepNoSuccess` comes if
    nobody resumes it.
  - The agents of a block in one label, as a list: a series for each agent is what
    Prometheus expects, and one ends when that agent's success clears its part.
  - Starting a moment after the minute, by the server's own choice: it would hide what
    the agent would do with a clock that is further off.

### 46. The page, and how people sign in to it before the second factor

Decided by Claude, 20 December 2026, as the owner asked.

The Upkeep server serves a page on the people port: the agents, the groups, and each run
with its output, live while it runs. It changes nothing yet.

- **People sign in with OIDC, now, as decision 19 says.** The roadmap had OIDC later, but
  a page needs a way in, and an API token kept in a browser is the credential decision 19
  gives programs, not people. `people.sign_in` in `server.yaml` names the provider, the
  client, a file with its secret, the page's address and the groups that give each role.
  The flow is the authorization code flow with PKCE, a state and a nonce; the ID token is
  checked by issuer, audience, expiry, nonce and signature, with the keys that the
  provider's discovery document names. Somebody in none of the groups cannot sign in.
  - **Why the groups from the user info too:** Authelia, which the lab has, gives the ID
    token only the standard claims unless it is told otherwise; the user info has the
    groups. The user info counts only if it is for the same subject as the ID token.
  - **Why the provider is read in the background at start, and again at a sign-in if it
    failed:** the server serves agents, and their lease, while the provider is down, and
    its log says at once whether people can sign in. A failure stands for ten seconds, so
    that visitors cannot make the server ask the provider again and again. The log says
    whether the issuer differs from what the provider calls itself, or what it answered,
    in short; a visitor only reads that the server cannot use the provider now.
  - **Every address of the provider has to be `https`,** as the issuer has: the ones in its discovery document, and where they
    redirect to. A provider behind a proxy may name `http://` addresses by mistake, and sign-ins would work, with the client's secret
    and the keys that prove who somebody is in the clear. Nobody can sign in then, and the log says which address it is.
  - **Only eight sign-ins ask the provider at once,** the others wait their turn for up to ten seconds, and a sign-in on its way comes back
    once. Somebody who is not signed in could otherwise have the server ask the provider without end, until that one shuts Upkeep out. The states that
    came back are remembered for their ten minutes, at most 10,000: past that the oldest is forgotten, and nobody is shut out.
  - **Why nothing is kept for a sign-in on its way:** whoever reaches the port could
    otherwise fill that memory, and shut out everybody's sign-in. The browser's cookie
    (`__Host-upkeep-sign-in`) has the state, when it ends and where on the page it goes
    back to, under an HMAC with a key the server makes when it starts; the nonce and the
    PKCE verifier are HMACs of the state. The provider takes a code once, and without the
    verifier a stolen code is no use.
  - **Who a person is:** the provider's subject, which the audit log says beside their
    user name or address, as those may change. A person has at most 20 sessions; a 21st
    ends their oldest, and at 10,000 in all a new one ends the oldest of all, so a sign-in
    is never refused for being one too many.
  - **The page's address,** `people.sign_in.url`, is where the provider sends browsers
    back. A browser that came by another name is sent there first, once, as its cookie has
    to be there. Its port may differ from `people.listen`'s, as a proxy in front may have
    the page on another; `check-config` warns when it does. Changed by decision 78: not when
    the server listens on its own machine alone.
- **A session can only look.** Every change on the API refuses a session, whatever its
  role, and says to use `upkeepctl` with an API token. The page cannot change anything
  until it asks for a second factor, so there is nothing for a forged request to do, and
  no CSRF token yet. Changed by decision 51: after a second factor it can.
- **Sessions are in the server's memory,** for 12 hours at most, by the SHA-256 of a
  random cookie (`__Host-upkeep`: Secure, HttpOnly, SameSite=Lax). A restarted server
  signs everybody out. Signing out ends the session at once, and a run followed with it
  stops within 30 seconds; so does one followed with an API token when the token expires.
  - **A session's role is what the provider last said.** Added on 22 December 2026, after the security review. When the provider confirms the
    same person with another role, or none, at a sign-in or a second factor in any browser, their sessions with the older role end,
    `upkeepctl`'s too. Before, the server went on for up to 12 hours with a role that it had just been told was gone. Somebody who does not
    sign in again keeps their role until the session ends; a restart of the server ends it at once. An answer of the provider that was asked for
    before another one, and comes after it with another role, is refused.
  - **A request is looked at again once its body is there.** The body has ten seconds. Before, a change could be held open and done
    under the name of somebody who had signed out since.
  - **Another site cannot end a session** by sending the browser to `/sign-in`, where a provider that remembers the person would have
    sent them straight back to a new one, without the second factor.
- **A certificate that browsers can check.** The people port shows the server's own key, in a certificate
  that no browser trusts, unless `people.tls` names another and its key, such as one from the
  organisation's web CA; the server reads them again when they change, so a renewal needs
  no restart, and its metrics say when it expires. One that has expired is a warning, and
  the port shows it until it is renewed: only browsers use it, and the server goes on
  serving agents, as it does while the provider is down. A proxy in front, with the
  organisation's certificate, that trusts the server's own as a file (decision 82), does as well.
- **The people port has limits.** Added on 22 December 2026, after the security review: it had none, and both ports are one process, so
  whoever only reached it could take what the agents' port needs.
  - **256 connections. At most half have not shown a good token or session yet, and half of those are from one address.** Each has one
    request at a time ([decision 90](#90-the-people-port-offers-no-http2)). One too many
    is not refused and does not wait: the oldest that has shown nothing goes. An honest one shows who it is at once, so the old ones are those
    that only sit there. A plain limit would have let strangers keep everybody off the page.
    Now they cannot keep off whoever has a good token or a session. From two addresses or more they can keep others from signing in, for as long
    as they go on.
  - **A stranger has ten seconds for a request's body and a minute for the answer.** Both end once the server knows the caller, as a run
    is followed for hours. `http.Server`'s own time limits would end that too.
  - **One token or person keeps 32 connections.** The others give their place to whoever comes, as a viewer's token could otherwise take all 256
    and keep out whoever has to quarantine an agent.
  - **One token or person asks for 300 changes at once, and then 120 a minute.** Each is a line in the log that is always written, and journald
    drops what a service says beyond 10,000 lines in 30 seconds, others' records too. What is over that is not done, so nothing is
    done without its line.
  - **One token or person has 64 requests open,** of which 16 follow a run, and a change of the schedules is read no further than 500 of them.
  - **Behind a proxy** all of its connections are one address, and one that has carried a good request keeps its place. Telling
    strangers apart is the proxy's work then: only it sees where they come from, and `X-Forwarded-For` is what somebody typed.
  - **An API token of fewer than 32 characters is never taken,** wherever its hash came from. `server.yaml` has only the hash, so
    the server cannot see before that a token could be guessed. `upkeepctl token` makes 43.
  - **Every answer says that a browser keeps nothing of it and runs nothing in it;** the page's own files say so in their own way.
- **The page is in the program:** one HTML file, its script and its style, read from the
  same API as `upkeepctl`, so the logic stays behind the API. It loads nothing from
  elsewhere (a strict Content-Security-Policy says so), uses the system's fonts, and writes
  what agents and scripts say as text, never as HTML. `upkeepctl` does the same in a terminal: it takes out
  what a terminal would take for more than text as it reads an answer, not where it prints one, so that no command can forget it.
- **What an agent's status is, for now:** only what the server knows for sure: lost (not
  connected, since when), running (its latest run has not ended), or online, with its last
  run beside it, green or red. The last run is, of each job's last run that passed,
  failed, was blocked or was deferred, the newest that did not pass, or else the newest run,
  as the spec says, so that a check that passed later does not hide a failed patch, and an
  aborted run of the job does not either. Changed by decision 92: a deferred run does not stay. Blocked, reboot pending and the rest of the
  spec's statuses need the agent to tell the server its state; that is the next piece of
  work, so the page claims nothing that it cannot back up.
- **A group** is as its members say in their configs: its members are as most of them
  say. When they do not all agree, every member is named with what its own config says,
  also one that a config names and that says it is in no group, or in another, as they
  refuse each other the lease.
- **The page says when it is old.** It looks again every 15 seconds; when that fails, it
  says since when it shows what it shows, and when the session is gone, it stops and asks
  to sign in again.
- **Rejected:**
  - An API token typed into the page and kept in the browser: decision 19, and a script
    in the page could read it.
  - Sessions in the database: a restart that signs people out costs a sign-in, and a
    table of sessions is one more thing to keep safe.
  - Pages made by the server from templates: the page would then not be a client of the
    API like `upkeepctl`, and logic would creep into the server's HTML.
  - A web font: it would come from elsewhere, or under a licence that is not on the list.
    Changed by decision 49: the page brings its own.
  - Sign-ins on their way in the server's memory, with a limit: anybody could use up the
    limit, and nobody could sign in.
  - Strict-Transport-Security: it would hold for every port of the page's name, for a
    year, in every browser that opened the page, and nothing on the server could undo it;
    the cookies are Secure and the port speaks only HTTPS, so it would add little.
  - `upkeepctl` trusting the system's CAs beside the server's hash: any CA that the system knows
    could then stand in for the server. It takes the one or the other: the hash, if there is one behind the address.

### 47. The agent tells the server its state, and the page shows the spec's statuses

Decided by Claude, 20 December 2026, as the owner asked.

The agent sends the server what only it knows: the runs that block it, a reboot that
waits, its part in the group's lease, and that it asked for a reboot. The server keeps it and shows it, on the page, in
`GET /api/v1/agents` and in `upkeepctl agents`. It decides nothing by it.

- **What it says:** at most 16 runs that block it, each with why and since when, and how
  many more; the reboot that waits, with its run and step; the lease, when the agent is in a
  group and has it or asks for it, with the run and, for one that asks, what it waits for;
  and since when it is rebooting. Names, times and the agent's own words,
  never a command or a config. Text is at most 1 KiB, with what cannot be printed replaced.
- **When:** after each event of a run and every 30 seconds, and only when it changed. The
  agent gives it to `upkeep-connect` also while the stream is down, as it does answers, and
  again whenever `upkeep-connect` connects. `upkeep-connect` keeps the latest, and sends it
  after each `Welcome`. So the server has it within a moment of a change, and right after
  the agent connects.
- **Why `Welcome` says `takes_status`:** an older server ends a stream with a message it
  does not know. `upkeep-connect` sends the state only to a server that says it takes it, so
  a new agent works with an older server, without the statuses.
- **The agent and `upkeep-connect` are one version,** as they come from one build. An older
  `upkeep-connect` ends the connection of a newer agent when it sends its state, and the
  agent shows as not connected until both are upgraded. A version check between the two
  would add a step to their protocol for a mistake that installing both together avoids;
  and an older `upkeep-connect` could not make it anyway. But `upkeep-connect` does not end
  when the agent restarts: it dials the socket again. So its unit is now `PartOf=` the
  agent's, which `Wants=` it: restarting the agent after an upgrade restarts both.
- **Upgrade the server first.** A newer agent with an older server only says nothing of its
  state; an older agent with a newer server shows as *state unknown*.
- **The server keeps it in memory only,** for the stream it came on. A new stream clears
  it, and the state of an old stream that ends late is ignored. After a restart of the
  server it has the state again as soon as each agent connects.
- **What an agent that is not connected said last stays,** marked as said then, until it
  connects again or the server restarts. A member that has the lease and reboots, or does not
  come back, still shows that it has it: the group page must not say that nobody has the
  lease while a member that is not connected may, as that is when somebody might forget a
  lease that is still held. When the server does not know a member's state, the group page
  says that whether it has the lease is not known.
- **State unknown:** a connected agent that has not said its state on this stream, as an
  older one, or whose state the server could not use, has its status only as the server
  knows it. The list, the group page and `upkeepctl` say so, and why, so that a green
  "online" is never more than the server knows. Since decision 67 that is a status of its
  own where it would be *online*, and *own state unknown* stands beside another one. Each has why as its tooltip.
- **A state that does not check out is dropped, and the stream goes on** (a run's name that
  is not one, text too long or not printable, a time before 1970).
  The server's log warns once on each stream, so that an agent cannot fill it with reports
  that fail one way and then another, and the page and `upkeepctl agents` say that
  the agent's own state is unknown, and which part could not be used, beside the status that
  the server knows of its own. That never repeats the agent's text, which may be anything.
  The whole state is dropped, not just the part: a state with a part left out could say
  "online" of an agent that is blocked, and fail closed means saying what is not known. So it is for a config that cannot be used (decision 44), for the same reason: the
  lease runs through the stream, and the server decides nothing by the state. A newer agent
  that says more than this server takes must not lose its
  group's lease for it.
  - **Why not end the stream,** as for a run's output that does not check out: output is
    kept, and a run that cannot be kept must not be acknowledged; a state is only shown.
- **Each agent's status,** the first of these that is true: lost or down, blocked, config
  differs, running, reboot pending, paused (decision 51), state unknown,
  runs unknown (decision 67), online. Config differs is each
  member of a group whose members' configs do not all say the same members, as the group
  page has it (decision 46): they refuse each other the lease. An agent that says it is in a group
  whose members do not name it has that status alone.
- **Down, not lost, while it reboots:** an agent that is not connected, whose last state
  said it was rebooting, is down until its `boot_timeout` has passed since then, and lost
  after that. Since then is when the agent asked, by its clock, but never later than when
  the server heard it, so that a clock ahead cannot keep a machine that is gone from being
  lost. The agent sends that state before it asks systemd for the reboot, but
  whether it gets out before the network goes is best effort: when it does not, the agent
  shows as lost while it boots, which is what the page said until now.
- **Left out for now: quarantined, paused and refused.** They are what people do on the
  page, which can only look so far (decision 46). They come with the actions. Quarantined and
  paused came with decision 51. The server does not keep a refusal beyond Activity, so it is no status.
- **Rejected:**
  - Keeping the state in the database: it is the agent's, and it says it again whenever it
    connects. Kept, it could only go stale.
  - The server working out the state from the runs it has: a blocked run that somebody went on with
    on the machine, or a lease from before the server had the runs, would be wrong, and
    the agent knows.
  - The whole list of runs that block it: 16 tell the operator what to look at, and the
    number says how many more there are; `sudo upkeep-agent status` on the machine has them all.
  - Statuses by facts, such as a kernel that differs from the running one: facts never
    change what the agent does, and a status that the agent's own checks do not back would
    say more than Upkeep knows.

### 48. Upkeep comes as three packages, and installing one starts nothing

Decided by Claude, 21 December 2026, as the owner asked. It answers open question 1. There was a fourth, `upkeep-ca`, until decision 82.

`make packages` makes an `.rpm` and a `.deb` of each: `upkeep-agent`, with
`upkeep-connect`; `upkeep-server`; and `upkeepctl`. Each is named after its
program, and goes where that program runs. `upkeep-agent` and `upkeep-connect` are in one
package, as they must be one version (decision 47).

- **Installing starts and enables nothing,** on Debian too, where packages usually start
  their services. An agent without a config only starts again every 30 seconds, and where
  the config was written first, it would begin before its key is there. A preset says the
  same to systemd: Debian and Ubuntu enable every service that no preset names when an image boots
  for the first time.
- **An upgrade restarts what runs,** but not the metrics' sockets (decision 62). That is safe at any time: a command has a unit of its
  own (decision 17), and the agent picks its run up again. So a job that runs `dnf upgrade`
  may upgrade the agent that runs it, and the install test does just that. Upkeep has no
  updater of its own: its packages are upgraded like any other, by the deployment or by a
  job, once they are in a repository that the machines use.
- **A config that the new version cannot use does not fail the package.** The agent is
  restarted all the same, does not run, and shows as lost; the package says what is wrong,
  and the agent starts once that is repaired. In a group nobody else goes down meanwhile.
  - **Why not fail:** dpkg would leave the package half configured, and every later run of
    apt on that machine would fail for it.
  - **Why not leave the old one running:** the new one would start at the next boot
    anyway, which may be in the middle of a run that has the lease, and until then nothing
    would show it.
- **Removing keeps what the package did not bring,** also when dpkg purges it, against
  Debian's custom: `/etc/upkeep`, `/var/lib/upkeep`, `/var/lib/upkeep-server` and the users.
  An agent that is installed again must still know that it is blocked, and which member's
  lease it said yes to. And with another key, the machine would need a new line everywhere.
- **The agent is not removed while a command of a job runs.** The agent's program writes down
  how a command ended, so without it that would be lost, and the agent, installed again,
  would be blocked by a command that may have ended well. If systemd does not say what
  runs, that is not a no, and the removal is refused. The agent is stopped before the last look, since a job could
  begin between a look and the stop, and is started again if there is one.
- **The needrestart setting is not a conffile,** though it is in `/etc`: dpkg would ask
  which to keep where one with other text is there already, and without a terminal it fails,
  with every later run of apt. The package's replaces it.
- **The services are in `/usr/lib/systemd/system`.** One in `/etc/systemd/system`, from an
  install by hand, is used in its place and would stay old for good, so the package says
  so. It does not remove it: somebody may have written it on purpose. `upkeep-agent status` watches
  the one that systemd uses for the agent, and the places that systemd looks in before it.
- **The `.rpm` requires `rpm-plugin-systemd-inhibit`,** which was a line in the guide.
  Without it the agent may reboot the machine in the middle of a `dnf upgrade`.
- **Versions.** A release's is its own, such as 0.1.0. Any other build's is the commit's
  time and hash, `0~20261220163711.870c47a`: a later commit is an upgrade, and each release
  is newer than all of them. The same commit gives the same files, byte for byte.
  The build uses nothing but the commit and `go.sum`: a `go.work`, here or in a folder above, and a
  `vendor` folder are left out, as they could put other code in and the version would not say it.
  A package is made only of programs that say that same version. One that was built with
  something that is not in the commit is marked `dirty`, and a release is not made then.
- **The services have a limit where one is needed,** 22 December 2026. The server gets at most half of the
  machine's memory, and is started again if it wants more: with 13 agents it uses 20 MB. The agent
  has none, as a machine whose agent is ended for its memory is a lost machine. The agent has a
  watchdog of 10 minutes in place of it: a standstill was found that only a restart ended, and nobody can say
  that it was the last. A disk that hangs for a minute must not end it. No service leaves a core
  dump, which would have its keys.
- **The licences go with them:** what is linked into the programs asks for its notices to
  come with the program. A module without a licence file stops the build.
- **nfpm makes them** (MIT), from one definition for both formats. It is pinned, checked by
  Go's checksum database, and linked into nothing.
- **Not signed, and in no repository, yet.** Whoever serves them from a repository signs
  them there.
- **Rejected:**
  - rpmbuild and debhelper: two descriptions of the same files, and the tools of two
    distributions for whoever builds.
  - One package for all: the server's program has no place on the other machines.
  - A config in the package: rpm and dpkg would then have a say in a file that the
    deployment writes, and ask about it on upgrades.

### 49. The page looks as the mockup does, and what the server tells it for that

Decided by Claude, 21 December 2026. The owner saw the first page in the lab and said that it
does not look like the mockup. It was a cut-down one: no schedules, no activity, no search, dots for icons
and the system's font. Now the page is made from the mockup, `website/demo/index.html`,
with everything in it that only looks. What changes something stays out until the page asks for a
second factor (decision 46), and so do its buttons: a button that can only refuse helps nobody. Decision
51 adds them.
Decision 64 turns it round: the demo is made from the page.

- **The font is Manrope, in the program.** The mockup's look is its font as much as its
  colours, and the system's differs on each computer. It is one file of 25 KB with the
  Latin letters, served by the Upkeep server like the page's script, so nothing comes from
  elsewhere, and the page's policy allows fonts only from the server itself.
  - **Its licence is the SIL Open Font License 1.1,** which is not on the list for what is
    linked into a program. The list keeps out licences that say something about Upkeep's own
    code. This one says nothing about it: a font may go with any program, as long as its
    licence goes too and it is not sold by itself. The licence is beside it on
    the server and in the package's notices, and the package `upkeep-server` says
    `Apache-2.0 AND OFL-1.1`. No code under that licence is linked in.
- **The agent tells the server the names of each job's steps,** which of them need the
  lease, and which reboot, always or if asked for. The page shows them under the job, and
  beside a run the steps that it has not come to. It is what the server already hears once a
  run gets there. An
  agent with more than 1024 steps says only that it has too many.
- **A run comes with its steps:** when each began and ended, whether it failed, who asked for the run
  and its last words. The server reads that from the run's events, which it has, so it is there
  for the runs from before this too. An index has the events, as they are few among much output.
- **The page's next run is what the server will do:** the schedule's own next start, or
  that the schedule is paused or blocked, or that the agent waits for its turn now.
- **Activity is a feed to look at, and no audit log.** It puts together the runs, the
  changes of the schedules, and what the server now keeps for it: what people asked for,
  schedules' runs and blocks, starts that a schedule missed, and agents that connect and go.
  The journal has each of these too, as before, and the server decides nothing by the feed.
  What an agent refused, or did not answer, is there too, as somebody asked for it.
  How long it keeps them, and which runs it has: changed by decision 77.
  - **One agent cannot fill it.** A person has to see what the others did, also when one
    agent is broken or in the wrong hands: the feed notes at most 20 connections an
    hour of one agent, and shows at most 50 of its runs and 50 of its connections among all, since decision 66 in each 24 hours.
    What an agent says is cut to a length and its times are kept to the server's clock, and
    a run shows at most 256 steps.
  - **Why not read the journal for it:** the server's user would have to be allowed to read
    the machine's journal, and it is thrown away by size and age, by rules that
    are not Upkeep's.
- **What a signed-in person sees:** any role sees who asked for what and why, as the
  schedules' changes already say. New to them is when agents connected and went.
- **An agent that never connected says so,** and not that it is lost since the server
  started, which is only when the server began to look.
- **Old runs show the steps they had.** The server knows an agent's config as it is now, not
  as it was. So with a step in the run that the config does not have any more, the page lists only the
  run's own, and a run that passed never lists a step as not reached.
- **Times are the reader's, and schedules' are the server's,** which is what a schedule goes
  by. Where the two differ, the page names the zone. The times inside an agent's own messages name
  the machine's zone.
- **Left out of the page, as the server could not tell it yet:** facts, a search in the output
  of old runs, what each member checks on the others, the lease's own log, and the log of a
  schedule's run. They came with decision 50.
- **Rejected:**
  - Buttons that are there and refuse: see above.
  - Fetching the font from its publisher: it would tell somebody else who opens the
    page, and the page would look different when that fails.
  - The page working out the steps and the next run itself, from the output and the
    schedules: `upkeepctl` and others would have to do it again (decision 46).

### 50. Facts, the config file and the rest of the mockup on the page

Decided by Claude, 21 December 2026, after the owner asked where the facts were: "It still
seems to deviate from the initial mockup". The page now has all of the mockup that only
looks. Left are the buttons, which wait for the second factor (decision 46), and came with decision 51.

- **Facts go to the server in the run's events.** When a command ends, the event that tells
  which facts it reported carries them: the key, the value, and whether it was
  before the first step that needs the lease (decision 22). So they arrive in the run's order, are sent again
  after a lost connection like the rest of the run, and stay when the machine is gone. The server keeps
  each run's, and of each agent the latest value of every key, and shows them: the agent's
  latest, a run's before and after with what changed on top, a run's `summary` beside its result,
  and it finds agents by them. It decides nothing by them, as before.
  - **An older server ignores them,** and an older agent sends none. A run from before the
    upgrade shows no facts, as nothing sends them again.
  - **What the server takes:** 64 facts of a run and the latest 256 keys of an agent, each value as an
    agent would send it, 256 bytes on one line. The time of a fact is never later than the server's
    clock, or one from a machine whose clock was ahead would stay the latest.
  - Changed by decision 84: a fact goes by the step that the event names, and a run has at most 128.
- **The agent sends its config file as it is, to be shown.** The mockup's Config tab is that file,
  and `docs/agent.yaml` has said from the start that the server shows it. Decision 44 kept commands and
  checks on the machine. That helped nobody: a run's output has said each command with its arguments since
  the server has runs, and somebody who looks at a failed run wants to see what the job is. The server
  shows it to whoever may see the agent, any viewer, and reads nothing out of it.
  - **So the file holds no secrets.** It never had a place for one: a script reads its own from a file that
    only root can read, as `argv` is in the journal and in every process list. `agent.yaml` says so now.
    The server and its backups have the text too.
  - **A file over 64 KiB is not sent,** so that the `Hello` stays well within the 256 KiB that the server
    reads. The page then shows what the agent says of its jobs, as it does for an older agent.
  - What the group's members check on each other comes as a list beside it, for the group's page.
- **The agent says when a run gets the group's lease and when the lease is over,** each as an event of the run that
  is marked as such. A run had shown taking the lease and never releasing it. A resumed run says it too, as it is
  what ends the lease of the run that blocked. The lease's log on the group's page, the part of a run's bar with the lease,
  and when a member last had the lease are all made from these two times. It is what happened on each machine as that machine said
  it, and nobody decides by it.
  - **Not worked out from the steps,** as the first try did: a run that waits for the lease when the agent restarts
    already names its first step with it, and a job may go on for long after its last one.
- **A group's members also have to agree on what they check on each other** for the page not to say "config differs".
  They refuse each other the lease over it, and the server can see it now that it has the checks.
- **Search in the output of old runs** reads the runs one after another, the latest first, until it has
  eight, at most three of one agent, for at most two seconds, two people at once, and says how far back it came. One run gets at most
  half a second, so that a very long one does not hide the others. Only a to z are found whatever their case, as that is what SQLite knows. It reads through a
  connection of its own that cannot write, so that a search holds up no agent.
  - **Why no index:** one that finds any part of a word is several times the size of the output, for
    something that is mostly asked of the last days. The page says when it did not get to the end, and a
    longer word or the run itself does the rest.
- **Activity has one line for one thing.** A restart of the server was two lines for each agent, and an
  agent's upgrade two more. Now an agent that is back within a minute has one, "reconnected after 2s", and the
  agents that connect in the server's first two minutes have one together, which names those that did not. A
  disconnect with a reason, such as a line that is gone from the list, keeps its line, and an agent's own page, under Connection, still has each.
- **On a group's page a member is "Online"** when nothing keeps it out ("in service" until decision 67), with when it last had the
  lease: when it last ended it.
- **Rejected:**
  - Facts in the `Hello`, or a message of their own: they would arrive without the run, and an older server
    ends the stream of an agent that sends a kind of message it does not know.
  - Taking the secrets out of a config before it is sent: no program can tell what is one, and the promise would
    be worse than none.
  - The facts on the agents' list as columns: each agent has others, and the filter finds by them.

### 51. The page changes things, after a second factor

Decided by Claude, 21 December 2026: the page has the mockup's buttons now. It asks for a run,
aborts one, pauses and quarantines an agent, and pauses, runs, stops, edits, adds and
deletes schedules. The API decides on each, as it does for `upkeepctl`. What it asks before a start in
a pause or a freeze is in [decision 94](#94-a-persons-start-does-not-pass-a-block-a-pause-or-a-freeze-unseen).

- **A session can change things once the provider has said that its person used a second factor.** With
  `people.sign_in.second_factor` in `server.yaml`, the first change sends the person to the
  provider once more, and back. Whether the provider asks them anything then is its own decision: one that
  remembers a sign-in with two factors sends them straight back. After that the session can do what the person's role
  allows, until it ends. Without that setting the page can only look, as before, and its buttons say so.
  - **The proof is the ID token,** and nothing else: its `amr` has `mfa` (RFC 8176), or its `acr` is
    the value that `second_factor.acr` names, which the server also asks for. A provider that says neither
    gets a page that names what it did say, and the session stays as it was. It says that there was a second factor,
    and the server does not ask when. The provider decides how long one counts, by the length of its own session, and
    Upkeep trusts it for that, as it does for who somebody is. Decided by kabsdk, 22 December 2026, after the security review.
  - **It may be another client of the provider** (`second_factor.client_id`, with its own secret in a file). Some
    providers, Authelia among them, decide by client whether a second factor is needed. So looking
    takes one factor, and a client that the provider lets nobody into without two is for changes.
  - **The same person:** the `sub` has to be the session's. The session gets a new cookie then, so that one that
    somebody else has seen earlier is worth nothing more, and ends when it would have ended.
  - Somebody whose first sign-in already said both factors is not sent to the provider again.
- **What was being done is not lost, and is not done by itself.** The browser's tab keeps what was asked for, the reason
  and an unsaved schedule while the person is at the provider, and opens the same question again when they
  are back. They still have to say yes.
- **A change has to come from the page itself.** The cookie is SameSite=Lax, so other sites'
  requests come without it. The second lock: a change by a session is refused unless its `Origin` is the page's address
  and the browser says that it is from the same origin. No token in a form is needed for that. A change with an API token
  is never a browser's, and is not asked.
- **An agent can be paused:** the schedules skip it, with that as the reason, until a person resumes it. A run that
  goes on is not touched, and a person can still ask for one. An operator can do it, like pausing a schedule. One
  job on it can be paused alone: [decision 95](#95-one-job-can-be-paused-on-one-agent).
- **An agent can be quarantined:** the server ends its stream and refuses it until an admin ends that. It is the first
  step after a break-in (decision 16), and only an admin can do it, as it takes a machine out of service: in a group, no
  other member gets the lease meanwhile, as each needs a yes from all the others, and those pass through the
  server. It takes the place of no other step: the machine's key is still in the list, and is taken again once the quarantine ends.
  - What it last said of its group counts for nobody either. If the others name it, it is a member, whatever it said, and its turn is
    skipped; if they do not, it is not one. So a quarantine ends whatever a machine held up by what it said.
  - The agent is told that it is quarantined, and not by whom or why, as somebody else may have its key. Nothing that it
    says counts from that moment, also on a stream that it opened before.
  - Both are kept in the database with who, when and why, and only a person ends them, also after a restart. (Changed by
    [decision 74](#74-a-pause-may-have-an-end-and-a-person-can-skip-one-start-or-ask-for-one): a pause may have an end that a person gave it.) An
    agent that is taken out of the list and put back is still what it was.
  - **The start of a quarantine counts also when it cannot be written down,** as on a full disk. Everything else that
    cannot be written down does not count. An agent that somebody broke into can fill the disk, and quarantine is what one
    reaches for then. The answer is an error, 507, that says both halves: it counts, and a restart of the server would
    forget it. The server tries again every 30 seconds, says in its log when it is written down, and gives Activity its
    entry then. Not a success with a word beside it, which no client would show.
- **A change of the schedules can be tried first:** `POST /api/v1/schedules/check` takes the document that would be put and
  answers with what would change, what is wrong, the warnings, when the schedule would start next, whether the change ends a
  block, and how long its run has taken so far. The editor shows that beside the form as one types. A viewer may ask, as
  nothing is changed. So the page repeats none of the rules, and another client can do the same.
  - **Two people at once:** the editor puts its one schedule into the document as it is now, and only if nobody
    changed that schedule since it was opened. The revision still guards the rest.
  - The mockup has no field for the wait between two agents. The page's editor has one: the document has it, and an
    editor that hides a value that counts would mislead.
  - `upkeepctl schedules check FILE` asks the same before `schedules put`.
- **Stopping a schedule's run, and waiting no more for it, are two requests** (`stop` and `stop-waiting`). They were one, sent
  twice (decision 44). Then two people who both press Stop, or one who got no answer and presses it again, would make a
  machine that is patching count as lost, which blocks the schedule. Now a second `stop` is refused, and says who stopped it.
- **The page does not offer an abort that the agent refuses:** the agent tells which steps need the lease, and the run
  whether one has begun. The agent still decides. When it refuses,
  the run's output says so, as whoever asked hears nothing else of it.
- **A reason is one line of text.** The API refuses one with a line break, a control character or one that turns the
  direction of the text, and says which. Others read reasons beside each other, in the log, on the page and in a terminal, and none
  may look like more than one. Refused and not cleaned, so that what is kept is what the person wrote. An agent refuses no such
  request yet: an older server may still send one, and it would be dropped without an answer. The agent's log shows it on one line.
- **The log says who asked for each change, whole:** `person` with the provider's `sub`, or `token`, and from which address, and
  then what was done, by name. One name never means two ([decision 59](#59-a-name-in-the-record-means-one-person-and-the-server-knows-whom-it-asked-for)).
- **Rejected:**
  - A second factor of Upkeep's own, such as a code from an app: it would be one more secret for each person, kept on the
    server, beside a provider that has it already.
  - Asking for it at every change: a person who puts three schedules right in a row would type three codes, and learn
    to do it without looking. Asking at every sign-in: most people only look, several times a day.
  - `max_age` or `prompt=login`, to have the provider ask again: that says that somebody typed the password again, not that
    there was a second factor.
  - Taking a second factor only with a fresh `auth_time`, asked for with `max_age`, as the security review proposed: with a
    provider that keeps the second factor in its session, that too shows no more than that a password was typed again.
  - Doing what was asked as soon as the person is back: what they looked at may have changed, and a page that acts when it
    is opened is one that another site can try to open.
  - Quarantine for an operator: pausing is enough for day-to-day work.

### 52. Runs told apart by when they began, ten an hour at most, and a word for a silent check

The limit of ten was set by kabsdk, 21 December 2026; the rest was decided by Claude, as the owner asked. It answers open
questions 4 and 7.

- **A run is told from an older one of its name by when it began, by the agent's own clock.** A rebuilt machine counts from
  `patch #1` again, and so does one that was restored from an older backup. The server took the new messages for ones that it
  had, dropped them, and a schedule read the old run's result as the new one's: it went on while the machine still patched.
  - The agent says when a run began in its answer to a request, before anybody looks at the run, and with all of its messages.
    The first message alone was not enough: once the server is put back from a copy too (decision 53), it can have as much of the
    older run as the agent believes it has of the newer one, and the newer one's success would have ended the older one.
  - **The older run gets another name, `patch #1.1`,** and keeps its output, facts and lease. What named it before that, in
    Activity and in schedules' runs that have ended, names it still. If it had no end, it gets one: *lost*.
  - **A machine that was restored in the middle of a run** sends other messages with numbers that the server has. The server
    compares what they say, puts what it has aside in the same way, and gets the whole run again.
  - **Never without a word.** The server's log and Activity say each time that an older run got another name. An agent that
    somebody has broken into could otherwise replace what a run said. It can still say that it was rebuilt, 20 times
    an hour; then the server takes no run of it until the hour is over.
  - An answer to a request puts nothing aside that began after the time in it: the new run's first message may have come first.
  - **What a run ended as stays,** with its facts, whatever its agent says later, but for *blocked*: a machine that does not know how its lease ended is
    blocked for a run that had ended.
  - The time that is compared is the one that the agent sent. The server shows its own time instead of one that is ahead of
    its clock, and that one is different each time that the same message comes.
- **At most ten runs an hour that the Upkeep server starts:** of the jobs that need the lease together, and of each other job by
  itself. Every run that it started counts, whatever the run did and however it ended, also of a job with a `min_interval`. Root is never
  bound by it, and what root or a timer on the machine starts does not count. Changed by Claude on 22 December 2026, after the security
  review: before, only jobs with the lease and without a `min_interval` had the limit, and a run that was Deferred before the lease
  did not count.
  - **Why:** without it, whoever has the server could patch or restart a machine without end, by a config that says nothing. The
    lease keeps two members from being down at once, and does not keep one from being restarted all day.
  - **Why so many:** a person who tries a job, sees it fail and tries again should never meet it. It is there for what no person
    does. A job that runs nightly should have a `min_interval` of its own.
  - **Why every run:** a server that holds back the lease's messages decides itself whether a run ends as Deferred, and the steps before
    the lease ran each time. A run that started nothing still keeps a folder for `runs.keep`, and 200 of them began within an hour.
  - **Why each other job by itself:** `find-updates` must not use up what `patch` needs.
  - **Why not root's runs:** every run counts now, so a timer that looks every few minutes would keep the server out.
  - **In `agent.json`,** written with the run's start: when the last ten of each job began. It was read from the runs, and then the clean-up
    deleted them when the clock was wrong, a hundred short runs hid them, and one that could not be read stopped every other job. A machine
    that was rebuilt has none.
  - **A wrong clock:** a start that the clock puts in the future counts as one of now. A clock that jumps ahead while the agent is stopped
    makes the ten look old, which gives ten more, once.
  - A machine without a group has the limit too.
- **A command that passed and printed nothing is said to have,** in the run's output, with how long it took. A page with a
  command and an empty space below it looks as if nothing had happened. The agent says it and not the page, as only the
  agent knows how a command ended.
- **A check says in one line what it saw, also when it passes.** That is now part of the script contract, as advice: the agent
  cannot check it, and refuses nothing for it.
- **The server deletes runs that began more than a year ago,** as the spec has said from the start and nothing did. Each day, and
  never the last run of a job, for the 256 jobs of an agent that ran last, as many as a config can have, nor one that a latest fact
  is from. Without that number, an agent that makes up jobs' names is kept for good. By when the server first heard of the run, as an
  agent can give any time, and nothing of the year before the newest run, as the server's own clock can be wrong too. The
  first time is an hour after the server's start, so that there is time to stop it.
- **Of one agent, the server keeps 512 MiB of messages a day, and takes 10,000 new runs.** Without that, one agent that somebody
  broke into fills the server's disk in hours, and with it goes what the server says of all the others.
  - **After 512 MiB it keeps how each run ends,** and one note in the run in place of the rest. So schedules go on, and the
    output is still on the machine. It acknowledges all of it, or the agent would send the same again for ever.
  - **Why 512 MiB:** each message is counted with 100 bytes for its row, as short lines take more of the disk than their text
    has. Counted like that, a job that runs every hour and always writes the 5 MB that `runs.max_output` lets it, in lines
    of 60 characters, comes to 340 MiB a day. 256 MiB would have been too few for it. An agent that raises
    `runs.max_output`, or that sends the runs of many loud days at once after it was away, can get there.
  - **Why 10,000 runs:** a job that runs every minute has 1,440. A run costs rows whether or not its messages are kept. One more
    is not stored and is not acknowledged, so nothing is lost: the agent sends it again.
  - **What it does not do:** it slows one agent down, and says so in the log and in Activity on the first day. A disk with 20 GB
    free still fills in five weeks if nobody looks.
  - Counted in memory: a restart of the server begins a new day. A table for it would be a write for each batch.
  - **Not a setting,** like the most messages of a run. The note and the log say the number.
  - Rejected: a limit on how many messages one batch has, or how long a line is. An agent of another version that packs
    them in another way would be refused for ever, and the next batch is free, so it bounds nothing.
- **More than half of the list of all runs, and of the runs in Activity, are one agent's only where the others have fewer.** Or one
  that has a run every few seconds hides that another's failed.
- **Rejected:**
  - A random ID of the agent's, made with its first file, as open question 4 had it: a machine that is restored from a
    backup has the ID that it had, and counts again all the same.
  - Counting on from the server's last number: the agent would take its numbers from the server, and has to work without it.
  - Refusing the new run's messages until somebody has looked: the machine does nothing wrong.
  - `min_interval: 1h` for every job with the lease, as proposed at first: it would keep a person from a second try after
    a mistake, and that is where people meet a limit first.
  - One count for the whole machine: ten runs of a harmless job kept the server from `patch`.

### 53. The server's database is copied and put back by the server's own program

Decided by Claude, 21 December 2026, as the owner asked.

- **`upkeep-server backup FILE` writes a copy of the database, also while the server runs.** It is of one moment, checked, and
  takes the place of the last copy only once it is whole. Copying the file itself gives one that may be broken: SQLite
  keeps the newest changes in a second file.
- **`upkeep-server restore FILE` puts one back,** only while the server is stopped, and keeps what was there as `upkeep.db.old-DATE-TIME`. By
  hand it takes four commands, and forgetting one, the removal of the old log, can break the database that was restored.
- **As root, both run SQLite as the user `upkeep-server`.** That user can write anything into its own directory, also a link
  to another file. The process that runs as that user gets pipes, and neither root's terminal nor a file that root has open: on a
  machine where a user may trace their own processes, whoever has that user could take them.
- **Root opens only the FILE that the person named, in a directory that only root can write.** In any other one, somebody could
  put a link in its place, and get what root read, or have root write over another file. For the rest there are stdin and stdout, which
  the person's own shell opens. What is in the server's directory, such as what a restore kept, that user opens, and not root.
- **When and where to is not Upkeep's:** it makes a copy, and what backs up the machine takes it. A job on the server's
  machine can make one each night, and then a failure shows like any other job's.
- **Whoever reads a copy reads all output of a year,** so only its owner can. It has no keys, no tokens and no sign-ins.
- **A copy has no newer pauses, quarantines or schedules than the day it was made,** and the server would start what is due and let everybody
  in within a second of its start. So the restore settles the copy before it takes its place:
  - It pauses every schedule, as `upkeep-server restore`, with what the copy has as the reason. A person's pause stays theirs. The cost is that
    somebody resumes each schedule, also after a planned move, and that is the look at them that a restore needs.
  - It carries over who is quarantined or paused in the database that it replaces, if that can be read, and never ends either: one that
    had been ended since the copy is back. A block is not carried over, as it names a run that the copy does not have. The pause's reason names it.
  - It reads each table of that database by itself, and each row: one that cannot be read must not cost a quarantine that can. A row that says
    something of an agent that this version does not understand held that agent back somehow, so it is quarantined, and the restore names it.
    The server's own start still refuses such a row: there nobody is looking.
  - It carries over the names that somebody first had after the copy (decision 59), or they could become another person's. Where the two
    databases differ, the replaced one did not come after the copy, such as one that began anew. Then the copy wins, as its record says those names.
  - If that database is gone or cannot be read, no design could know of a quarantine since the copy. The restore says so, and to take
    the line of a machine that somebody else may have out of the list, which is a file.
  - The feed has an entry of it, and the server's first start puts that in its journal, the audit log, which a restore's own process
    does not write to.
- **The server makes a database only where none has been,** and tells that by the files in its data directory alone. An empty database is a
  server that knows of no quarantine, so one that was lost has to be loud. `upkeep.db` is there at every moment of a restore: the old
  one gets a second name, and the copy takes the first one in one step. That second name has the time in it, and no restore
  replaces one: with one name for all, the wrong copy and then the right one lost what the server had, without a word. The cost is a file as
  large as the database for each restore, which only a person deletes; the restore says which, and how large. A data directory that was wiped clean cannot be told from a
  first start, and the log line that says that a new one was made has to do: a mark elsewhere would be one more thing to keep and to move.
- **The server and a restore lock the data directory,** the directory itself, so that no file is left. That the database is not open is still
  checked, for whatever else has it open.
- **What the rows say is checked when they are read:** a schedule by the rules for a change, apart from its agents, which may have left
  the list since; and a pause, a quarantine or a schedule's state with a key that this version does not know is an error. The server does not
  start with one, and a restore refuses it. An older server takes a newer one's database as long as the format is the same, so a later version
  that keeps something which matters for safety, and which an older one would pass over, raises the format.
- **A run that went on when the copy was made is sent again.** A backup made by a nightly job always has one: its own. The agent
  had handed in the run's end and forgotten that there was anything to send, so the restored server would have waited for it for
  ever, and the schedule with it. So at each connection the server says what it has of the runs that it knows no end of. The agent
  sends such a run again, at most 20 an hour, as each is read from its disk; or says that nobody can know its end any more, unless
  the run goes on. That can be a wrong *lost*, after which somebody looks at the machine. A wrong *succeeded* would let the next
  machine go down, so an end is only ever sent from the messages or the record of the run itself.
- **Rejected:**
  - A mark in the restored database, with which the server starts nothing until an operator ends it: one more state, with a request, a role
    and a button, for what a pause does already. It would do nothing about who is quarantined.
  - A copy made by the server itself every night: one more setting, a second place that says what failed, and still nothing off
    the machine.
  - A dump as text, such as JSON: a second format to keep readable, for the same content.

### 54. Somebody signs in to `upkeepctl` with a code from the page

Decided by Claude, 21 December 2026, as the owner asked. It answers open question 3.

- **The page gives a code, and the person types it into `upkeepctl sign-in`.** The server gives `upkeepctl` a session of its own for
  it. Until now a person who used `upkeepctl` did so with an API token, and the log had the token's name.
- **It can do what the person can on the page, and no more:** the same name, role and end. A code takes the second factor that a
  change takes, and on a server without one `upkeepctl` can only look, as the page can.
- **It ends with the page's session that it came from,** at the latest after its 12 hours, or when the person signs out there or signs
  in again, or when a sign-in anywhere says that their role is another. One sign-out ends all of it, and nothing that somebody planted through the page lives on after that. Only a second
  factor for the same role carries on the session that there is: otherwise `upkeepctl` could do what the page cannot any more.
- **The code** has 60 random bits, works once and for two minutes, and a new one replaces it. The server keeps none for somebody
  who is not signed in. `upkeepctl` reads it from stdin: an argument would be in the shell's history, and visible to others on
  the machine.
- **What `upkeepctl` keeps** is a token in `~/.config/upkeep/session`, which only its owner can read, with the address of the server
  that gave it. No other server is ever sent it, so `upkeepctl` follows no redirect. It is no cookie, and a cookie is not one: each is taken only where it belongs.
- **API tokens stay,** for scripts. `UPKEEP_TOKEN_FILE` comes before a sign-in, and a sign-in before `~/.config/upkeep/token`. A
  sign-in that has ended is an error, and `upkeepctl` does not go on with the API token: the log would have another name than the
  person thinks.
- **Rejected:**
  - OIDC's device flow. Not every provider has it, the server would need one more client there, and it starts at the
    command line: somebody who sends a colleague a link and a code gets the colleague's sign-in.
  - A listener on the person's own machine that the browser is sent back to. It does not work over SSH, where `upkeepctl` often is.
  - A personal API token made in the UI. It would outlive the person's groups at the provider, and the server's tokens are in a
    file, as everything that lets somebody in.

### 55. A run whose lease would end with a reboot does not give back a group's lease

Decided by Claude, 21 December 2026. An independent reviewer, an OpenAI model, found it with a test. Changed on 26 December 2026 with decision 37.

- **What was wrong.** A job of a group may not have a reboot as its last step with the lease, and `check-config` refuses one. A single's job may. If a
  machine was put in a group while such a job ran, the run went on with its steps as they were when it began, got the lease of the group,
  and gave it back after its last step with it. The next member could go down while nobody knew whether this one was well.
- **Before its first command with the lease, the run is Deferred.** The next run has the job as it is now.
- **With the lease it goes on, and is Blocked at its last step with it.** Stopping it sooner would leave the machine half changed.
  `upkeep-agent resume` goes on with the job that the config has by now. If no step of it needs the lease any more, that is
  refused: until then that had ended the lease unchecked too.
- **Rejected:** taking the last step from the new config into the run. Its other steps may have changed too, and a run does what
  was there when it began.
- The same reviewer found that what the lease relies on lacked something: the clock of a machine that is restored. Nothing else says how
  old its files are, so it is on the list now.

### 56. What the agent cannot tell is no answer

Decided by Claude, 22 December 2026. The same reviewer's seven tasks found these, each with a test.

- **What was wrong.** Where the agent could not find something out, it went on as if it had:
  - It asked whether the machine was on its way down for the reboot, got no answer, and took that for a no. The run could then skip the
    reboot, pass its checks on a machine that was about to go down, and give the lease back. The next member could go down with it.
  - It could not read a run's folder, and took it that the command might have been started. That is right, but once the folder could be
    read and the command had never been started, it started it there and then: without the lease on a machine that had just joined a
    group, with peer checks from before the wait, and after an abort.
  - It deleted old runs by a clock that was a year ahead, and with them the one that `min_interval` counts from.
- **Now an unknown stays one.** The run waits, keeps the lease if it has it, and says what it waits for. Only the loop that takes a run
  from step to step starts a command, never the code that follows one, so whatever may say no is always asked right before.
- **"The machine stays up" takes two answers:** logind's, which knows of a shutdown that waits for somebody's lock, and systemd's, which
  knows of one that has begun. Without a logind, systemd's is enough.
- **A reboot that nobody knows about ends in Blocked** after `boot_timeout`, as one that does not come does. A person looks at the
  machine, and the group waits: that is cheaper than two members down.
- **A job's name in the config has to be text to YAML.** `false:` is a boolean, and the decoder did not take it for the same key as the
  `false` that a merge brought in, so a job could be another than the one that `check-config` had looked at. Quoted it is fine.
- **The server writes a schedule's run and its count down together, before it asks an agent.** Apart, a server that stopped in between
  forgot the start without a word, or made it twice.
- **Rejected:**
  - Starting a run's agents after a restart, if none had been asked yet. The run says that the server restarted, and is incomplete, as
    any other that a restart cut short.

### 57. Facts belong to the job, and a group's past runs show what happened

Asked for by the owner, 22 December 2026, who saw a mockup of it first.

- **A fact is a job's, and not the agent's.** The server kept one value of each name for an agent, so the job that ran last took
  the place of what another had said: `updates.pending` was the patch's or the search's, by which had run later, beside values that only one
  of them reports. Now each job on an agent keeps its own, and the list of all of an agent's facts is gone from the page. An agent's
  jobs say what each last reported, and the job's page has the rest, run by run, as before.
  - The search still finds agents by facts, and says which job reported each.
  - A key with a value is exact there and in the filter on Agents (the owner, 23 December 2026): `updates.pending=1` also found 10, 11 and
    12, and nothing said so. It has to be a whole word of the fact, and not the whole fact, as what is typed is split at spaces. The price is
    that the start of a value is only found without its key, which the page says when nothing matches.
  - A database from before gets them by job when the server starts, out of the facts of the runs, which it had all along.
- **A group's past run names its job, and has a line for each member** with its steps as bars. Before, it had the schedule's name and
  one piece for each member, so nobody saw what ran or where the time went.
- **The time in which nothing ran is short, and says how long it was.** A schedule that waits ten minutes between two
  members had most of the line for the wait, and none for steps that take seconds. A button on the run's page shows it to scale.
  The page calls it the schedule's wait only if it is as long as the schedule says, and otherwise just says how long it was.
- **Every step has its name, and leads to its output.** The owner found, the same day, that only the longest bar had room for its name,
  and that a member's line led to the agent, with no visible way to its run. Now the steps are named below the bars, and on both
  time lines a step or its bar opens the member's run at that step, a member's name its run, and the job the whole run. In the list,
  a run over more than five members names the steps only of those that failed, or it would fill the screen. A mockup came first.
  - Changed by the owner, 24 December 2026: on the page of a schedule's run an agent's name leads to the agent, as everywhere, and its
    run, such as "patch #12", stands beside it. In a group's past runs a member's name still leads to its run.
- **A step takes as long on a run's own page as everywhere else.** That page counted a reboot until the next step began, and the server until the
  agent was back, so the same reboot took 11 and 10 seconds. It is the server's way now.
- **The log of a schedule's run has every step,** when each got and gave back the lease, and the wait. It is open from the start.
- **Rejected:** how often a check was tried, in that log. The server cannot tell a try that failed from a warning without another field from
  the agent, and a run's output says it already, try by try and with the reason. Each step in the log leads there.

### 58. A machine is sure of its lease only among those that said yes to it

From the security review of 22 December 2026, finding 23. The lease is every other member's yes (decision 31), but a machine that had
it stayed sure of it when its group got another member, and that one may have had the lease of the group that it was in. So when two
groups became one, a member of each could have a lease, and both could go down. That was among the things that the lease relied on,
where a person had to see to it.

- **`lease.json` says who said yes.** When the agent starts and a member of its group is not among them, the machine is not sure of its
  lease, as after a boot: it says no to everybody, and asks for it again. A run that has started nothing with it waits for the answer. In
  the middle of its steps, what is running goes on, and nothing more begins, a reboot above all, before the others have answered. A no blocks
  it. Without an answer it goes on after a minute, as after a boot in time: an Upkeep server that is down, or a new member whose agent is not
  there yet, must not keep a machine out of service. Two groups that become one in the middle of a run in each, while the server is down, is
  the case that is left, and the guide says to change a group while nobody has the lease.
- **The lease keeps its ID, and the yes of the others counts.** The machine has not booted, so nobody can have had the lease since, and those
  that said yes have noted this one. A new ID would have a run with the lease wait for members that have nothing new to say.
- **One that was taken out and is put back is asked too.** It may have let go of its note meanwhile.
- **No message changes,** so agents of two versions understand each other. The machine that has the lease is the one that asks, so this holds
  once every member has the new agent. A `lease.json` from before does not say who said yes: the agent asks them all once more.
- **Both are Blocked if both are in the middle of their steps.** Two members of one group are down then, and somebody should look at both.
  Before, nothing said so.
- **Rejected:**
  - An agent that refuses a config with a new member while it has the lease. The config is right, and an agent that does not start cannot
    carry its run to the end.
  - Asking everybody again at every start of the agent. A member that is down for a moment would hold up a run for nothing.

### 59. A name in the record means one person, and the server knows whom it asked for

Decided by Claude, 22 December 2026, after the security review (findings 38 and 39).

The log, Activity and a schedule's changes say who did something, by name. The names come from the sign-in provider, where two people may have
one, and where somebody may be called `root`. And who asked for a run was only what its agent said.

- **A name is one person's for good.** The first who signs in with it and has a role gets it, and the database keeps the provider's ID, `sub`,
  with it, which a copy of the database has too. It opens nothing. Another person with that name is "ann (2222aaaa)", with the beginning of their
  ID. Names that look the same count as the same: capital letters, spaces, and the other characters that Unicode has for a letter make no
  difference. Letters of two alphabets that look alike did, until [decision 89](#89-a-name-does-not-pass-for-another-by-its-letters).
- **A name that means something else gets " (signed in)":** an API token's, `root`, "… as root", "schedule …" and what the server says of itself.
  So does one that ends in a bracket, or somebody could take the name that another was given. A token cannot be called `root`.
- **The server notes whom it asked for,** with the run that came of it: by the agent's answer, or by the run's first message if the answer was lost.
  Where an agent says that a run came through the server and it did not, the page says "the agent, which says: …". The note goes for the run
  that began at that moment: a machine that is rebuilt or restored may give the name to another one.
- **What root started on the machine is the agent's to say,** as before: `root`, or "kabs as root", with a login name before it ([decision 89](#89-a-name-does-not-pass-for-another-by-its-letters)).
- **What is not noted is shown as the agent's word,** never as the server's: a run that the server asked for after the copy that was put back, or
  while its answer was lost and the server restarted. The runs from before this version keep what they had.
- **When the names cannot be read,** somebody signs in all the same, as "ann" with their whole ID.
- **Rejected:**
  - The `sub` with each entry in place of a name that is one person's: every place that shows a name would have to show both.
  - Refusing a sign-in whose name another person has. Whoever runs the provider would have to rename somebody before they can work.

### 60. The documentation is published from `main`, by a workflow

Decided by the owner, 22 December 2026: on GitHub Pages, as Holdfast's is.

- **The site is the folder `website/` as it is,** without a generator. It loads nothing from elsewhere, not even its font, as whoever publishes
  a font would learn who reads the page. A test looks at that, and at every link in the guide.
- **`.github/workflows/pages.yml` publishes it when `main` gets a change of it.** `main` gets `dev` at a release only, so the site is about
  the version that people have.
- **The tests run on GitHub too,** by `.github/workflows/ci.yml`: `make check`, the tests of the page, and those against systemd on all but
  AlmaLinux 10. The others are run by hand, as [CONTRIBUTING.md](../CONTRIBUTING.md) says.
- **They run for a pull request that is ready for review, and when `main` gets something.** The owner, 26 December 2026, wants no hundred failed runs. A draft
  starts none, and on a pull request a newer commit stops the run of the one before. A merge into `dev` starts none again, so a branch has all of `dev` when its tests run.
- **Each action is named by its commit** (the owner, the same day). A version such as `v5` can be moved to other code, which would then run here, and `pages.yml` may write
  the site. The price: GitHub does not warn of a flaw in an action that is named so, and a newer version is taken by
  hand, before a release.
- **With the free plan the repository has to be public.**
- **Rejected:** the site alone on a branch or in a repository of its own, put there by hand at each release. It is one more step to
  forget, and the site's links to the source would lead nowhere for others.

### 61. A schedule goes by its start, and a turn by when its run began

Decided by Claude, 22 December 2026. The outside review of decision 56 had 32 smaller findings, and most were still there. None could take two
members down. These changed what the server or the agent does:

- **A schedule notes which start a run was for,** and not only when it ran. A clock that is set back does not bring the same start again. The server
  looks at the clock every half minute, as a timer does not notice that it was set.
- **A run looks at both ends of its window, right before each request.** After a clock was set back, it waits until the window opens again. If that
  is more than a day away, the clock was wrong when the run began, and the run ends.
- **The wait between two agents also goes for two members of one group** when more than one agent may run at once. The second took the free place at
  once, and nobody had the time to see how the first was doing.
- **A turn follows the run that began when the agent said,** whatever that is called by now. By the name alone a schedule could take the success
  of another run for its own: after the server was put back from a copy and the machine was rebuilt, or rebuilt with a clock that is behind.
  If the first messages of a run were lost, the server takes it by when it first heard of it.
- **What named a run before its machine was restored in the middle of it names the older one,** as after a rebuild (decision 52).
- **The agent says that a run is lost until the server has it.** It said so once.
- **When `agent.json` and the file of a run are both lost, the last command of that run is waited for,** before any other job starts.
- **A command that never started, and whose files the disk cannot take back, could still start.** The run waits, and now says why.
- **Left as it is:** a machine that is restored in the middle of a run, and then reports another value of a fact that is not among the four in
  the step's line. The server keeps the first value until the job runs again. To notice it, the server would have to keep each message's facts.

### 62. Prometheus scrapes each agent and the server, and a program of its own answers it

23 December 2026. The owner asked why the metrics went through node_exporter, had the answer reviewed, and asked for this if most of the
three reviews agreed. All three did. It replaces decision 12 and the files of decisions 41 and 45. What the metrics say stays.

- **The agent and the server write a file, as before, and a small program answers Prometheus with it.** The agent's is
  `/run/upkeep-metrics/metrics`, and `upkeep-metrics` answers on port 9138. The server's is still `/run/upkeep-server/upkeep-server.prom`, and
  `upkeep-server metrics`, in a service of its own, answers on port 9139. So both are read in one way, and nothing else has to be installed.
- **Why not node_exporter:** every machine had to have it, with the right directory, two of them on the server's machine, in the right order. Root
  had to write safely into a directory of another user's. The agent's metrics came under the names and with the rules of another
  program's scrape. And after an agent stopped, its last values were served for ever as if they were new.
- **Why a program of its own, and not the agent, `upkeep-connect` or the server:** whoever breaks into what listens has what it has. The agent is
  root. `upkeep-connect` can ask the agent to start jobs, and has the connection's key. The server has the keys, the database and the
  sessions. `upkeep-metrics` has one file, which it can only read.
- **Why through a file:** it goes one way. Nothing that somebody sends to the port reaches the agent or the server, and neither ever waits for it.
- **systemd opens the port** (`upkeep-metrics.socket`) and hands it over. So the program needs no right to open one, and no other user can take the port
  while it is down.
- **What it can do is limited by its unit:** a user of its own that owns nothing, a root directory with the program and the metrics alone, no
  capabilities, no network, and only the system calls that it makes. Some of these matter more than they seem:
  - Without the filter for system calls, `PrivateNetwork=` and `RestrictAddressFamilies=` do not hold. `connect()` on the socket that systemd gives, or on a
    connection that it took, reaches the machine's own network, and io_uring goes round the filter for address families.
  - The filter is a list of what the program calls. `@system-service` without what is known to be bad left in the kernel's keyrings, which every user of the
    machine can share, and the next thing that nobody thinks of would be left in too.
  - It has no `/dev`, `/proc` or `/sys`. The usual settings, such as `PrivateDevices=` and `ProtectKernelTunables=`, bring the machine's own in, with its
    `/dev/shm` and message queues, which any user can share or fill.
  - What it logs is limited, or it could push the agent's job log and audit out of the machine's journal. systemd logs each child that crashes without
    that limit, and no setting of the unit takes children from a program and leaves it its threads. So the program does that itself when it starts.

  A test breaks into the service, lists every file that it can read or make, and tries the ways out that we know of, with the filter and without.
- **Nobody gets the port while it is in use.** It is over 1024, so any user of the machine can take it while it is closed, and answer Prometheus with what they
  like. So an upgrade restarts the program and not the socket, whose unit counts from the next boot if it has changed. When its address has changed, systemd
  has closed the old port by itself, and an upgrade restarts the socket too. The port is also closed before somebody
  enables it, and for a moment when root restarts the socket. If another program has it then, the socket fails, and `check-config` and `upkeep-agent status` say so.
- **Nobody keeps Prometheus out by being slow.** 256 connections may be open, and one more ends the oldest. What waits in the kernel for a slow client is
  limited in the socket's unit, as it counts as the service's memory, also for a while after a connection was ended. Whoever a firewall lets in can still keep
  Prometheus out with thousands of connections: then the service is out of memory, and starts again. The agent and the server do not notice.
- **Off until somebody turns it on,** and then for the machine itself alone. Whoever wants Prometheus on another machine to get in gives the socket's unit
  another address. There is no setting in `agent.yaml` or `server.yaml`: the port is systemd's, and one place says where it is. `check-config` and
  `upkeep-agent status` say what it is, as systemd has it.
- **No sign-in and no encryption.** It says nothing that is worth a password: names, versions, times and states, and no reasons, output or people. With TLS,
  every machine would have one more key, and the part that anybody can reach would have the most code. A firewall says who gets in, or a proxy in front, if the network
  between them is not trusted. systemd's own filter by address (`IPAddressAllow=`) is a second fence and not the first: where the kernel cannot do it, systemd leaves it out
  and goes on. So `check-config` and `upkeep-agent status` say what systemd was told, and that a firewall is what counts.
- **What was so before the program stopped is never said as new.** When the file is over 90 seconds old, or is not there, the answer is
  `upkeep_agent_up 0` and nothing else. It is not an error, so these stay apart: an agent that has stopped (`upkeep_agent_up` is 0), a port that is not
  open (refused), and no answer: the machine is off or behind a firewall, or what answers cannot start, which `check-config` and `upkeep-agent status` say there.
- **Alerts:**
  - They read the jobs `upkeep-agent` and `upkeep-server` and no others, and Prometheus must use these names. If it does not, the two alerts for
    missing metrics say so. An old file that something else still gives Prometheus counts for nothing.
  - `UpkeepBlocked` and `UpkeepScheduleBlocked` stay when the machine is gone, for three days, by what it said last: a machine that is blocked may well be
    down. For that the agent says 0 for a job that blocks nothing, or an alert could not tell a block that ended from a machine that says nothing. The server
    says it only for an hour after a block, and not after a restart, as each schedule with each of its agents can be more than Prometheus gets, 4 MiB.
  - The server says which agents are in its list. So an agent that nobody has told Prometheus of is found. One that is only down is not also called missing.
  - A machine on which nothing answers, or another program does, has an alert of Upkeep's, after 20 minutes.
- **`metrics.textfile` is gone at once,** as the owner said: a version in which both work is one more way to keep right. An agent whose config still has it
  does not start, and says why. The agent does not look for the file that 0.1.0 wrote: 0.1.0 removes it itself when the setting is taken out first.
- **Ports 9138 and 9139,** as the owner wanted them among the exporters', which begin at 9100. Every number from 9100 to 9999 is taken in Prometheus's list of default
  ports, so these are two that hardly anything uses: 9138 is a Heka exporter's, which cannot be found any more, and 9139 an Azure SQL exporter's, which has not changed for years.
  IANA has given them to nobody. 9100 itself is node_exporter's, which often runs on the same machine. Where something else has the port, the socket's unit takes another.
- **Cost:** a port on each machine whose metrics somebody wants, and a process there, which starts with the first scrape and needs 3 to 5 MB.
- **Rejected:**
  - The server as the only target, with the agents' metrics sent to it: every alert about a machine would end when the server does, and the server could hide what
    an agent says.
  - A port in the agent, in `upkeep-connect` or in the server: see above.
  - The program asks the agent over a local socket: it would be a way to root's process, for what a file does.
  - A push to a gateway or by remote write: every machine would need an address and a credential for it, and nothing would say that a machine is gone.
  - 503 when the program has stopped: Prometheus could not tell it from a machine that is off.
  - A port under 1024, which only root can take, also while it is closed: exporters are not looked for there, and `upkeep-agent status` shows when another program has the port.

### 63. The rules for whoever changes Upkeep are in `AGENTS.md`, with new ones for the page, its demo and the guide

23 December 2026, the owner. The rules were in `CLAUDE.md`, which only imports them now.

- **Why `AGENTS.md`:** most other coding agents read that file, and few read `CLAUDE.md`.
- **Why `CLAUDE.md` is still there, with one line:** Claude Code reads `AGENTS.md` by itself only since version 2.1.277, and only where there is
  no `CLAUDE.md` and no `CLAUDE.local.md`, which somebody may have for themselves. The import works beside both.
- **The demo is made from the page,** and not the page from the demo, as decision 49 has it. Decision 64 says how.
- **A difference between the two that a change makes is a must-fix. An old one gets an issue,** and holds up neither a merge nor a release:
  a fix to the lease should not have to repair the demo first. It is written down because a review looks at its change, so nobody had to
  see how the two drifted apart. The demo's Activity went back 13 weeks, as it left out most runs that passed, and the server's
  does not. The demo shortened the tries of a check, and the agent writes out each one.
- **The owner's word is what they tell the agent in its own session, or a decision on `dev`.** The repository is public, and agents post
  with the owner's account too, so neither a text on GitHub nor the account it is from proves that the owner said it.
- **Rejected:**
  - A symlink: in a clone on Windows it is a file with the other's name in it.
  - The rules in both files: they would drift apart too.

### 64. The UI demo is the server's own page, on a made-up API and in UTC

23 December 2026, the owner. The demo was a page of its own, from which the server's was made (decision 49), and each then got what the
other lacked: Back brought a person back only on the server's page, and any old run could be found by its number only in the demo.

- **The demo has nothing of its own that can drift.** `make demo` copies `internal/server/page/` to `website/demo/`, and adds two lines. One
  loads `demo.js`, which answers what the page asks for, from machines that it makes up. The other is the server's content security policy, which GitHub
  Pages does not send, and here it lets nothing out. The page does not know that it is in a demo. All
  that it needed was addresses without a slash in front, as the demo is in a folder.
- **The copies are in git, and a test in `make check` compares them with the page.** It fails when only one of the two was changed. A rule
  that said so had not been enough.
- **What the demo answers is still written by hand,** after the server's code. `make page-test` compares it with `test/page/api.json`, which is
  made from the types of the server's answers. It finds a field that is missing, or that has another name or type, and a path that the page asks
  for and the demo does not have. It does not find a value that the server would not give.
- **The demo says that it is one, in a bar of its own above the page.** It has the time, the speed, the role, and every way to break
  something, without a menu or a dialog to open (the owner, 26 December 2026; it was one button at the top of the sidebar, and nobody found the speed). What Upkeep is for shows
  only when a machine goes wrong.
- **The demo is in UTC:** its server, and the browser's clock on its page. It replays 13 weeks each time that somebody opens it. In the
  viewer's own time zone, a change to or from daylight saving in those weeks changed what happened: on one day patch #10 on `media01` was one run in
  UTC and another in Copenhagen. So a link into the demo showed different things to different people. The price: the demo does not
  show what the page does for somebody in another time zone than the server's.
- **It starts at 02:00, whenever somebody opens it, and runs in real time** (the owner, the same day; it ran ten times as fast before). Three schedules begin then. A patch with
  its reboot takes minutes, as on a machine, so the bar offers 10 and 60 times that speed. What each control has done is said below them, with what comes of it.
- **Rejected:**
  - Links in place of the copies, or `make demo` when the site is published: `website/` is published as it is, and only when something in it has changed (decision 60).

### 65. The page uses the guide's words for a result

23 December 2026, the owner. The page said "Passed" where the guide says Succeeded, and "Failed" where it says Blocked, so whoever looked up in the guide
what they saw on the page did not find it, or found the wrong row: after "Failed" an agent takes other jobs, and when it is Blocked it waits for root.

- **A run's result has the word that it has in the guide's table:** Succeeded and Nothing to do, which both were "Passed", Failed, and Blocked, which was "Failed". One that
  succeeded and waits for a reboot says so beside it, but in the filter both are Succeeded. Steps and checks still *pass*, and "4 of 5 passed" counts every good end.
- **The old words still find a result** in the search and in Activity. So "failed" finds a blocked run too, which is what most who type it want.
- **In the list of agents Failed and Blocked are two filters,** so that each can be had alone. The menu always has both when it has one, or a filter for what went
  wrong would miss an agent that is blocked later. The filter has another name in the address now: one with the
  old name, which may be a bookmark, opens with both, and Succeeded and Nothing to do for "passed".

### 66. Lists go on, a part at a time

24 December 2026, Claude. The server kept a year of runs, and the page could reach the last 200 of a job and the last 200 things in Activity, which with 100 agents is
two days. No list said that it stopped there.

- **An answer says where it stops, and the next begins right after it.** `more` is the time of the last thing, and what tells it from others at the same time. A page number
  or a count would skip or repeat some each time that a run ends meanwhile.
- **Activity goes by when a run ended,** as before, and the other lists by when one began. A place in one is a place only in that one.
- **One agent has its share of each 24 hours, not of the whole list** (decision 49): at most 50 runs and 50 connections in Activity, and 150 in all runs. Few agents do that much in a
  day, so all of their runs are there, and one that does more hides nobody's. The answer says of whom it left something out, and that agent's own list has all.
  - The hours count back from the newest thing in the answer. By the calendar one agent had two shares around midnight, which is the night that people look at in the morning.
  - An answer ends after it has read 20,000 things, whatever it has by then, as one agent can have that many in a day.
  - **Rejected:** a share of each part, 50 of 200: with three agents most of their runs could be reached nowhere in it.
- **The page asks for the newest part again, and each time for one of the older ones,** in turn. A run that an agent tells of late, as it was cut off, is in an older one.
- **A result that the server does not know,** such as a newer agent's, is found as `unknown`, and on the page by *Failed or blocked*.
- **The text filter stays in the page,** and says how far it looks. In the server it would have to read a year of runs with their last words for each key that one types.
- **It is not slower.** Measured with a year of 100 agents, 41,800 runs: Activity takes the server 33 ms, before 66, and anywhere in the year the same. With a choice of results it reads more: 68 ms for those that failed,
  and 111 ms with 129,400 runs. All runs take 1.4 ms, before 52. It costs two indexes.
- **A group's past runs and its lease's log do not go on.** The page puts them together from the last 50 runs of each job of each member and the last 100 of each schedule, which
  for a weekly patch are a year, and says since when all are there.
- **A run says which runs are beside it,** as the page cannot tell of one that is older than the list that it has.
- **Rejected:** loading more by itself when one scrolls to the end: nobody would get to what stands below, and one could not say when to stop.

### 67. One word for one thing, also between two pages

24 December 2026, the owner. The same state had two names, and one name stood for two things.

- **A bare number is a job's run.** A schedule may have its job's name, so its run is *schedule apps #10* wherever it stands: "find-updates #68" could be either. Only the schedule's own page heads its columns with
  the number alone.
- **A member of a group is Online, as on Agents,** and not "in service", with when it *last had the lease*. "Last maintenance" was asked for, and is not what the server knows: a run that is deferred right after it got the lease has maintained nothing.
- **An agent is *state unknown* when it does not say how it is.** It was "online" with a note, and may be blocked. The server gives that status, so `upkeepctl` has it too.
  It needs attention, as does one whose runs the server cannot read, whatever else its status says, and moves its group up: it may hold the lease.
- **An agent that refused a run, was skipped, or is lost has not finished,** and is counted by itself: "2 of 5 finished, 1 refused".

### 68. The page says what to look at next, from fields and not from sentences

24 December 2026, the owner. The first UI demo said more than the page: at which step an agent is blocked, what a reboot waits for, who did not pass.

- **The server gives each as a field:** the step that failed, the window of `reboot_limit`, since when an agent is connected and a schedule's run goes on, and which agents did not pass.
  - **Rejected:** taking the step out of the sentence that says why. It is written for people, and 9 of its 32 forms name no step.
  - Since when a group's configs differ is not there: the server knows only when it last heard each one.
- **One scale for a group's past runs,** so that a longer bar is a longer run. Beside one run of hours nobody could read the others, so a run below 60 pixels, or below a third of the line if most would be, is drawn longer, and a line
  says below which length.
  - **Rejected:** the longest run cut short: it is the one that somebody looks for.
- **Days are words:** "Wed, Sat" and "Mon–Fri". `M T W T F S S` has two T and two S, and the days that were off had too little contrast.
- **What is new in Activity waits while somebody reads further down,** and comes when they go back up. An entry in sight still changes in its place: a run that says *Running* and has blocked its
  agent would be worse than one that moves.
- **A line of output is one line, and of 16 KiB at most,** also from a hostile agent: the last ones of a check that failed stand on pages by which people act. A step has a step's name there, or the
  server does not take what the agent says of itself.
- **The search suggests only what this server has.** Fixed examples would find nothing on most servers.

### 69. The list of agents says when a machine was last changed

24 December 2026, the owner. It had each agent's last run (decision 46), which was *find-updates, 20h ago* on 25 of the demo's 26 agents, as that runs every night. When a machine was last patched
was not there.

- **Upkeep cannot know what a script did, so the last change is the last run that may have changed the machine.** Whoever writes the job says which can, by `lease: true` and exit code 11. A script that finds nothing to do and exits 0 counts as a change, and one that changes the machine in a step without the lease does not.
- **Only a job that needs the lease counts,** also on a machine that is in no group. A reboot is a change too.
- **The agent says with a run's end whether it may have changed the machine:** a step with the lease has begun and did not say that there was nothing to do. The last one of several does not count, as it only looks at the machine. A result cannot say it.
  A patch that had nothing to do ends as *reboot pending* as long as an earlier reboot waits, which would be a change each night, and one that patched and then failed at a step after the lease has *failed*.
  - An older agent does not say it, so there the server goes by the result, and by the words for a patch that had nothing to do.
  - A script that exits 10 as long as a reboot is needed, as the `dnf-patch` in the guide does, changed the machine each time, as far as the agent can tell.
- **A run that had nothing to change stands below the last change,** or a machine that is up to date would look like one that nobody patches.
- **A run that failed, was blocked or was deferred comes first,** of any job, as before: a check that failed is news too, until it passes. Changed by decision 92: a deferred run does not. The last change stands below it, and the list's order goes by that, or a machine
  whose search for updates fails each night would look like the one that was changed last. An aborted run is not there: it never began a step with the lease.
- **A resumed run is a change if it did more than the last step.** The run that blocked the agent is one too, and stays there as *Blocked, unblocked since*, with its own time, until another run changes the machine.
  A run of 0.1.0 that only unblocked the agent is none. The server keeps which those were, and finds it for older ones in what they said first.
- **Never, unknown and none are three words.** No run of the jobs in its config counts as a change; the server does not know its jobs, or cannot read its runs; and no step of them has `lease: true`.
- **The server keeps a job's last change for longer than a year,** as it does the job's last run, or the page would say *never*.

### 70. The list of agents can be of one job

24 December 2026, the owner. Who has not been patched for 30 days, who has the job at all, and where it never succeeded: the page answered none of these.

- **It is the same list with a choice above it,** and no page of its own. The status, the group and what was typed stay as they were chosen, and *Needs attention* means the same as without a job: a list that hid a failed search for updates behind *patch* would have
  fewer agents than the number above it says. Changed by decision 92: a run that failed does not count there any more. One of another job still stands below the status.
- **"Success" is the word of `UpkeepNoSuccess`:** a run that succeeded or had nothing to do. "Passed" is three results elsewhere, with *reboot pending*, and nobody has checked the machine after that one.
  - A run's result stays *reboot pending* also once the machine has booted. So the last success keeps its time, with *reboot pending* below it while the agent waits for that, and *rebooted since* beside the last run after it.
  - The server says which of the two, as `last_reboot`, or neither. An agent names only the run that asked for a reboot first, which may be another job's; and of one that it has not heard since it started, the server does not know.
- **A run of 0.1.0 that only unblocked the agent is neither a job's last run nor its success,** as in decision 69.
- **Who does not have the job and whose config the server does not know are two answers.** One that has never connected may have it.
- **The answer says which job it is for:** an older server ignores the question and gives all agents, and `upkeepctl` would show the last run of any job as this one's.
- **The server keeps a job's last success for longer than a year,** or the oldest of all would read *never*.

### 71. A run's page folds the tries that say the same

24 December 2026, the owner. A check that failed every 30 seconds for an hour was about 120 times the same text.

- **The same is the same output, and the same lines of the agent** but for their numbers and times. The first and the last of such tries show, with how many are between them. A try that says something else is never folded: that is the one
  somebody looks for.
- **An output with a time in it makes each try another one.** The page leaves out nothing of what a check wrote, as it cannot know which part of it matters. The guide says so to whoever writes a check.
- **From where output is missing, as the run had more than `runs.max_output`, nothing is folded.** The agent says it at the first line of each step that it leaves out, or tries whose output never came would look the same. One of 0.1.0
  says it only at the run's end, so there all is unfolded then. Nor is anything folded once messages were lost, as with a full disk.
- **What a script printed cannot pass for anything else:** the agent's own lines and its commands have a line at their left, and what is copied or downloaded has `==` and `$` before them and output set in. That text is without colours and control
  characters, as `upkeepctl` prints it, as people paste it into a terminal.
- **The page reads the agent's sentences for that,** as decision 68 avoids. A field for each would change the protocol for what only folds a text. A sentence that the page does not know folds nothing, and a test holds the page to what the agent says.

### 72. The server says what a run would do now, and what is coming up

24 December 2026, the owner. *Run now* asked for a reason and did not say on which agents the job would run; and that two schedules share a night showed only in the morning.

- **The server says it, and nothing is decided by it.** Each agent decides at its turn (decision 44), so the page and `upkeepctl` say "as it is now". The page had rules of its own for that before, which knew less.
- **Where the server does not know enough, it says `may`, and why.** Only the agent knows all of its runs, or how many starts it has taken in an hour. So it says for each job from when on it takes the job again, and why no run may have the lease now, if that is so. One of 0.1.0 says neither: then an interval is `may`, and `runs` leaves out the starts of the hour and that reason.
- **`no lease` is not "nothing happens there".** The run starts and does the steps before the lease, and the rest too if the lease comes within a minute. So the page and `upkeepctl` have it apart from the agents that do not start.
- **Two schedules overlap only where they share an agent, or a group whose lease both jobs need.** Others may run side by side. By how long the earlier one usually takes, which nobody knows of a job that never ran. A run that goes on now counts too, with the agents that still have their turn before them.
- **A window is too short when the last agent would start after it closes,** as the editor warns. A run may well end after it.
- **It is not part of `/schedules`,** which every refresh asks for: it reads runs of each schedule's agents, by an index and on a connection that only reads, so that nobody who writes waits for it. The page does not wait for it, and asks again when a schedule has changed or has started.

### 73. A fact says how old it is, and one that is reported no more stays

24 December 2026, the owner. A search gave each agent's last value of a fact without saying when it was reported, and a fact that the job had stopped reporting looked like the others.

- **It stays, and says *not reported since*,** with the run. Leaving it out would hide that an agent ever said it, and which script stopped. `!key` finds an agent on which no job reports it any more, and nobody if no agent ever did, as a mistyped one would find them all. A fact of a job that the agent does not have any more says so, and `!key` does not count it.
- **Only a later run that passed makes a fact old.** One that failed may not have come to the step that reports it. Later is by when the runs began, as a machine that was built anew counts from 1 again (decision 52), and no later than the server heard of them, as a machine's clock may be ahead.
- **Facts of two jobs stay two,** also under one key (decision 57): a filter finds an agent if either fits, and names the run. If the other job has said since that it is otherwise, that is said too: a patch reports 0 updates hours after another job found 14. With a job chosen above the list, only its facts count.
- **The page compares, and not the server:** it has every agent's facts for the search anyway. Only numbers are more or less than another. Versions are not compared: `9.10` counts as less than `9.9`.
- **A fact over time is a list and no chart,** as a kernel's version is no number, and the number of updates once a day is no curve. Who wants one has Prometheus.
- Nothing is started, skipped or decided by any of it (decisions 3 and 25).

### 74. A pause may have an end, and a person can skip one start, or ask for one

24 December 2026, the owner: yes to an end for pauses, to skipping one start, and to a run once at a time that somebody chooses. This changes decisions 23 and 51, by which only a person ended a pause, and adds to *Run now* of decision 44.

- **No end is suggested.** The dialog begins with none: an end that nobody chose would start a job on a machine that somebody still works on. It says which start is the first after the end that is chosen.
- **A pause counts by the start and not by when the server looks.** A start before the end is never made up, also when the server was down at that time and the window is still open. Activity has the end, once, with the name of whoever chose it.
- **Whether a pause is over goes by the clock at each look.** A clock that is ahead for a moment, as after a virtual machine's start, would otherwise end for good a pause that somebody still relies on. So one that goes back before the end has the pause again, and Activity says so.
- **A quarantine has no end.** It is for a machine that somebody else may have, and that does not get better by waiting.
- **Skipping names the start that is meant.** So of two people who press it at once one gets a 409, and no second start is lost. It is one start: for more, a pause with an end says it better than a list of skipped ones. It is that start by the server's clock, so it stays skipped when the server's zone changes.
- **A start that somebody had it not make is not a missed one,** in a pause as with a skip, and alerts nobody. One that the server could not make alerts, also when a pause has ended since.
- **A run at a chosen time is somebody's *Run now*, later.** So it starts outside the days and the window, and in a pause or a freeze that they named when they asked ([decision 94](#94-a-persons-start-does-not-pass-a-block-a-pause-or-a-freeze-unseen); until then it passed each that was there). Of a pause that came later they did not know, nor of a failure. Somebody may rely on that, so it stops the run, and the schedule's page and Activity say so. A change of the schedule's job drops the run too: it was asked for another one. A change of its agents only warns. It is not made up either. An agent's `remote_limit` holds as for any run. One for each schedule, and at most a year ahead.
- **After a restore no schedule's pause has an end, and no such run is made** ([decision 53](#53-the-servers-database-is-copied-and-put-back-by-the-servers-own-program)): nothing starts by itself until somebody has looked. An agent's pause keeps its end, as every schedule is paused then, and of the copy's and the replaced database's the longer one counts. A skip in either is kept, or the later one of two, on the night it was meant for also if the copy has other times for the schedule, and the restore names them, as somebody may have undone it since.
- **One word takes back both,** *Undo*, on the page, in `upkeepctl` and in the API.
- **Times are given as text, by the server's clock,** such as `2026-12-30 08:00`, as a schedule's are. The page asks the server which time that is. A time that a day has twice, as the clocks go back, is the second one, so nothing starts sooner than meant. One that a day does not have is refused.
- **Rejected:**
  - An alert for a pause without an end that is weeks old: a job that has not succeeded for 14 days already has one, also of a paused schedule, and decision 45 turned paused schedules down as a metric for that.
  - A run at a chosen time of a job on one agent, without a schedule: a schedule says on which machines, in which order and what a failure stops.

### 75. A freeze is whole days on which no schedule starts anything

24 December 2026, the owner: for all schedules, and whole days.

- **For all schedules.** With a list of names, a schedule that somebody adds would start in the freeze without a word. For one schedule there is a pause with an end ([decision 74](#74-a-pause-may-have-an-end-and-a-person-can-skip-one-start-or-ask-for-one)).
- **Whole days, first and last included, by the server's clock.** So a freeze is said, and a schedule's window has the times. Nothing starts from midnight on, also of a window that opened the day before: that run ends there as at the end of its window.
- **It is in the schedules document,** so with its revision, its log and its check, and not a pause of each schedule: those would have to be ended one by one, and a new schedule would have none.
- **A person can still start a run,** such as for an urgent update. Since [decision 94](#94-a-persons-start-does-not-pass-a-block-a-pause-or-a-freeze-unseen) they have to say that they pass the freeze, and a freeze that begins ends a run of theirs too if they did not. One that was asked for at a time before somebody froze that day is not made, as with a pause that came later, and the change says so before it is made.
- **A change that says nothing of the freezes is refused while there is one.** An older `upkeepctl`, or a page that was opened before the upgrade, drops what it does not know and sends the rest, and the server cannot tell that from a person who ended the freeze. An empty list ends them.
- **An older server does not start while there is one,** rather than start what is held back ([decision 53](#53-the-servers-database-is-copied-and-put-back-by-the-servers-own-program)). The document has its old form as long as there is none, and again with the first change after the last one is over: so a clock that is ahead for a moment ends none for good, as with a pause. Only a change made in that moment does, and its log says which it left out.
- **Nobody is alerted of a start in a freeze.** But `UpkeepNoSuccess` counts on, as it does not know the schedules: it says that a machine has not been patched for 14 days, which is so. With a weekly job a freeze of 8 days can be enough. The guide says to silence it.
- **Whatever starts later or not at all because of a freeze says so,** until the freeze is over, also when none of the schedule's starts is left in it. Whoever changes the freezes hears before that which runs it ends or drops, and which days another freeze keeps.
- **One that is over is left out of a change, and not refused,** as a file in Git may still have it. The answer names the day by the server's clock, and the page says that nothing was frozen: that clock may be wrong.

### 76. A run says which config it began with, by the file's hash

24 December 2026, the owner: yes, with a new field in the protocol.

- **The agent says it, and the server does not guess.** The config that an agent said last is not the one of a run that went on while it was edited, or that ran while the server was down. So each run's messages have the SHA-256 of the file as the agent read it when it started, as that is what it goes by.
- **What is not known is shown as unknown.** That is so for a run by an agent of 0.1.0, for one that a server of 0.1.0 heard of, and for one whose agent restarted before it had written the run's first message. A file of over 64 KiB is known by its hash alone. The page never shows today's config in its place.
- **An agent's word counts for itself.** The server keeps the versions by agent and hash, so no agent can put a text under a hash that another one says. It takes a text only if that hash is the text's own, a run's hash only as long as the run goes on, and never compares a run with one that it first heard of more than an hour after it: an agent that somebody broke into cannot change what its older runs show.
- **Kept as long as a run that began with it,** and for a year without one, as messages of a run may come late. At most 200 of an agent, or one that says another config each time it connects could fill the disk; those that no run began with go first. It takes 20 new ones a day, and says in Activity if there were more, or if one that a run has was dropped: so whoever broke into a machine needs ten days to push out the config of an older run, and is seen on the first.
- **The agent keeps the hash with the run's messages** and not in `run.json`, which an agent of 0.1.0 would not read any more, so that one can go back to it.
- **Compared with the last run that passed,** only for one that ended and did not pass: that is where the question comes up. A run of 0.1.0 that only unblocked the agent is no such run.
- **The page compares the texts,** and the server only keeps them. Whether two are the same, the hashes say, also when a text is missing.
- **Rejected:**
  - The hashes of the scripts that a run executed: the agent does not know which files a command reads.
  - A cleaned copy without what looks like a secret: it would miss some, and nobody would know which. The guide says that no secret belongs in the file ([decision 50](#50-facts-the-config-file-and-the-rest-of-the-mockup-on-the-page)).

### 77. Activity has the runs of a schedule's run as one, and keeps each agent's share for a year

24 December 2026, the owner. This changes decision 49. A nightly job on 100 agents was 100 lines that said the same, and the last 10,000 connections of all agents were a week of a large fleet.

- **A run that passed in a schedule's run is under that one.** Those that go on, that did not pass, or that a person asked for have a line of their own, so what is left to read is what somebody may have to do something about. The page
  says so below the list, and an agent's own list has all of its runs.
- **An agent cannot hide a run by a name.** What counts is that the server asked for this run for the schedule, and how it ended by its own messages: one that blocks its agent later has its line back, and so has that of a machine
  that was rebuilt since its turn and began another run with the same name.
- **It goes only when the entry of the schedule's run is on the disk,** both in one write. So no run is missing in both places, also if the disk is full just then. A schedule's run that the server had not heard the end of leaves its runs where they are.
- **A choice of the result looks in all runs. A text in the filter looks at what is loaded,** as before, and where it names agents, the page leads to their own lists.
- **Kept for a year, as the runs are,** and of one agent at most 5,000 of each kind: that is 13 a day. An agent whose connection comes and goes pushes out only its own, where it pushed out those of all the others. Of what has no agent there are at most 100,000.
- **Where something was dropped, the page and the API say so,** with the time since when all is there. A server that was 0.1.0 before does not know which agents' it dropped, and says it of the kind.
- **It is fast enough.** Measured with a year of 1,000 agents, 365,000 runs and 500,000 entries: 6 ms for the newest part, 10 ms for those that failed, 1 ms for a result that nothing has. The end of a schedule's run with 1,000 agents takes 0.1 s to write. The first start after
  the upgrade puts the old runs under theirs, which took 6 s.
- **The server has the last 1,000 runs of each schedule,** as before, which is six weeks of an hourly one. An older entry still says how it went, and its link where its agents' runs are.
- **A server of 0.1.0 would still start with this database** and delete what is past its 10,000 of each kind. [Decision 83](#83-the-server-remembers-which-keys-were-put-out) ended that: it starts with none of a newer server.
- **Rejected:**
  - Folding them in the page alone. It gets 200 things at a time, so one night of 1,000 agents would be five parts with nothing to see in them.
  - Asking the server for all runs once somebody types a text. The list was another one then, and what *Older* had loaded was gone.

### 78. The people port is 9443, and the server has no right to a port below 1024

25 December 2026, the owner. This changes [decision 19](#19-each-way-in-takes-one-kind-of-credential). The people port was 443, so the unit gave the server `CAP_NET_BIND_SERVICE`, on every machine and whether it used it or not.

- **9443,** because browsers and people know it as another port for HTTPS, and nothing that Upkeep or a usual web server on the machine has is there. A port of 443 is often taken by one, or by a proxy.
- **The unit gives no capability at all.** Whoever got into the server's process could otherwise open any port below 1024 that is free on its machine, and pose there as another service.
- **Port 443 is still possible:** by a file beside the unit with that one capability, or by a proxy in front. The guide has both, tried with SELinux in enforcing mode. The proxy has to trust the server's own certificate and nothing else.
- **`check-config` refuses a port that the service has no right to,** also in a file that is not in place yet: with it, the server would not start again. Where there is no `server.yaml` yet, that is a warning. It asks systemd, and says so if it gets no answer. Whoever deploys both puts the right there first.
- **An upgrade leaves the right to a server that uses it.** 0.1.0's unit had it for all. If the server had it and `server.yaml` has such a port, the package writes that file and says so. It goes by the unit from before the upgrade and by `server.yaml`, which are both root's: the server's user cannot get itself the right. Otherwise a machine that patches itself at
  night would take the server from all agents, with nothing to see but a run that passed. No server gets a right that it did not have.
- **A server without `people.listen` moves** when it is upgraded. The package says so, and so does `upkeepctl` where an address without a port is not answered. The server's log has both ports, and a warning when `people.sign_in.url` leads to another.
- **What the port costs:** any user of the machine can take 9443 while the server is down, as 8443 already. They cannot pose as the server without its key, but it does not start until they are gone. SELinux on AlmaLinux and RHEL has 9443 as
  `pki_ca_port_t`, for a CA's software. That does not stop the server, but nginx may only connect to it with `httpd_can_network_connect`.
- **The page's address keeps its meaning:** `https://upkeep.example.com` is 443, as everywhere. `check-config` warns when the server is not there, but not when it listens on the machine itself alone, as there has to be a proxy then.
- **Rejected:**
  - 8443 for people and another port for the agents: every agent's config and every firewall would have to change, to move one port.
  - 8444: next to 8443 it reads like a port for the agents, and it says nothing to anybody.
  - 443 by a socket of systemd's, `upkeep-server-people.socket`: the server would need no right, but the address would stand in the unit and in `server.yaml`, and the two would drift apart.
  - Keeping the capability in the unit, and using 9443: it would be there for those who do not need it.
  - Taking 443 when it is there, and 9443 otherwise: an address that depends on what else runs on the machine is none.

### 79. Root on the server's machine needs no token

25 December 2026, the owner. [Decision 19](#19-each-way-in-takes-one-kind-of-credential) had this socket from the start, and it was not built. So whoever set up a server first needed a token, a restart and a second machine to use it from; and with the sign-in provider down
and no admin's token at hand, nobody could quarantine a machine.

- **`/run/upkeep-server-root/server.sock` is root's alone.** The kernel says who connects. The file's mode keeps other users out, and the server looks at the user ID of each connection too, so that its own user, whose file it is, is not heard either.
  It has a directory of its own: the one with the metrics is given to whatever collects them, and a collector that runs as root in a container would be an admin through it.
- **It has the API and not the page,** without a token, and also without `people` in `server.yaml`. Root has the role admin. That gives away nothing: root there can read the server's key and change its database. Every action needs its reason there too.
- **The record says "ann as root on the server",** or "root on the server" if nobody logged in. An agent says "ann as root" of its own machine, so the one is not taken for the other, and no person and no token can have such a name.
- **`upkeepctl` says who logged in, and not the server.** The unit hides other users' processes from the server (`ProtectProc=invisible`), so it cannot look. Only root is heard there, who could log in as anybody. A request that does not say it is refused, so that
  "root on the server" always means that nobody logged in. Somebody from a central directory has their name from `sudo`; without that, it is "uid 4711".
- **`upkeepctl` uses it when root names no server.** An address in `UPKEEP_SERVER` or in `~/.config/upkeep/server` counts first, and at a terminal it then says so. Before it sends anything, it sees that
  the server's own user answers: the directory is that user's, who could put a link to another program's socket there.
- **It never stands in for something that was named.** With `UPKEEP_TOKEN_FILE` and no server it is refused: a script with a viewer's token, whose address is missing, would be an admin otherwise. Without `HOME`, as in a service of systemd's, `upkeepctl` takes the account's directory, or
  root's address file would count in a terminal and not in a timer. A service with `ProtectHome=` does not see that file, and has to name the server.
- **The usual token is for the usual server.** If `UPKEEP_SERVER` names another than `~/.config/upkeep/server`, the token beside that file is not sent, or production's would go to a test server. An `UPKEEP_SERVER` or `UPKEEP_TOKEN_FILE` that is set and empty is refused: a script whose
  variable is empty would ask another server than it means, or as somebody else.
- **The package `upkeep-server` requires `upkeepctl`,** of its own version or a newer one. This is the way in when nothing else works, and it is worth nothing without the command. So whoever removes `upkeepctl` there removes the server.
- **Without the socket the server still runs,** and says so in its log. No agent and nobody else waits for it.
- **Rejected:**
  - Letting the server see all processes, to look up who logged in: every process of the machine would be open to it, for one name.
  - A group whose members may use the socket, as Docker has. Each of them would be an admin without a sign-in or a second factor. For people there are both, and tokens.
  - The same commands in `upkeep-server`: a second client of the same API.
  - A socket that systemd opens: one more unit, and while the server is down a command would hang where it now says so.
  - A port on the loopback address: every user of the machine reaches it.

### 80. The agent's command is called `upkeep-agent`

25 December 2026, the owner, and changed by the owner on 26 December. A machine with an agent had four of Upkeep's programs in `/usr/bin`: `upkeep`, `upkeep-agent`, `upkeep-connect` and `upkeep-metrics`. On 25 December `upkeep` got every command, and `upkeep-agent`
took the same ones. Two names for one thing had to be explained wherever one of them stood, and `upkeep` beside `upkeep-server` and `upkeepctl` did not say which of the parts it was.

- **There is one name for each program:** `upkeep-agent` on a machine with an agent, `upkeep-server` on the server's, and `upkeepctl` for people. Each has all commands for its own part: the agent's are what root asks it for, `register`, `add`, `key`, `check-config` and `version`.
- **`upkeep` is gone,** without a link that goes on working. A name that still works is one that people go on using, and that the guide has to explain.
- **An agent registers, and the server adds it.** `sudo upkeep-agent register --server NAME HASH` says what it is for, and with whom. `add` takes any line of the list, also from standard input. The programs and the guide name it for the members of a group, and `register` for the server.
- **`upkeep-connect` and `upkeep-metrics` are in `/usr/libexec/upkeep-agent/`.** They stay programs of their own: the one talks to the network and is not root (decision 32), and the other is all that whoever breaks into it can start (decision 62).
- **A rule of sudo's has to name the commands,** such as `/usr/bin/upkeep-agent status`. One for the whole program gives `add` and `register`, which decide whom the machine believes, and what systemd calls for a job's commands.
- **Rejected:**
  - One program for all three. The part that talks to the network would then contain what root's part can do, and the other way round.
  - Links in `/usr/bin` to the two that moved: a unit that somebody copied to `/etc/systemd/system` calls them there, and the package says at each upgrade that such a unit cannot connect any more, and what to change.

### 81. A machine is known by its key, and a list says whose keys count

25 December 2026, the owner. What it is for is in [decision 82](#82-the-connection-and-the-lease-go-by-the-keys-and-there-are-no-certificates). Changed 28 December by
[decision 91](#91-a-key-is-made-on-its-machine-or-by-its-owner): an agent's key may have a copy too, in its owner's store.

A CA with a key to guard, a request, a signature and an installation for each machine, a renewal each year, and a list of what is revoked were most of what somebody had to do and to understand before the first job ran. Upkeep has one server and a list of its machines anyway, and a deployment that reaches all of them.
What the CA said, "this key is app01's", that list can say itself.

- **One key per machine, and one line per key** in `/etc/upkeep/machines`, as SSH has it in `known_hosts`. Whoever is not in the file is not let in or believed. Taking a line out is the revocation.
- **The server never says a member's key to another.** Each member has its group's lines from whoever deploys, so the server cannot speak for one, as before.
- **ML-DSA-87, from Go 1.27.** The list is what is hard to change later: with another kind of key, every line everywhere is a new one. So it is one that a quantum computer does not break. P-256 is being retired, and P-384 would be for a time only.
- **The server has a P-384 key too,** for the proxies and the `curl` of today's systems. It is only ever offered to people's programs, and is in no line.
- **The name comes from the config, and the key's file has it.** A copied machine would otherwise be app01 a second time, without anybody noticing. Now its key is not used once it has a config of its own.
- **`none` is a line too.** A machine that is off, or not set up yet, holds up no deployment, and whoever puts a machine out sees that it is out.
- **What is wrong with a line is a warning,** and stops no other line. A tool that refuses the whole file for one machine would keep a revocation from the others.
- **`register` and `add` instead of a join code.** That is one command on each side, with one line to copy: `upkeep-agent register --server NAME HASH` makes the agent's key too, and prints the server's command, `upkeep-server add agent NAME HASH`. Nothing in it is secret, so nothing in it can leak.
- **Another key for a name needs `--new`,** which is what a person sees who is about to let a stranger in under a known name. It leaves no other key of that name, or a stolen one would stay beside the one that takes its place. Each line is taken from the terminal of the machine that it is about.
- **Only the server's key has a copy elsewhere,** where its owner keeps passwords. Without it, a server that is rebuilt has another key, and every agent needs a new line. An agent's key had none until [decision 91](#91-a-key-is-made-on-its-machine-or-by-its-owner): a machine that is rebuilt without one makes another, and only the server and its
  group need the new line.
- **Neither the package nor a service makes a key.** An image with Upkeep in it would give all its machines one.
- **Rejected:**
  - A join code or token, once or for a while, by hand or in the environment. It is a secret that lets somebody in, and has to be made, sent, kept from logs, ended and explained. The server would have to write its own list, so whoever has the server could let in anybody, and would still not reach the members of the
    group, who believe nobody that only the server names.
  - Trusting the first key that comes, as SSH does by default. The first one may be somebody else's, and nobody looks at such a question at night.
  - The key's hash as the machine's name. Everything that people read has names.
  - Lines with an end date. That is the renewal again.
  - `.pub` files, one for each machine: a list in one file is read, compared and copied at once.

### 82. The connection and the lease go by the keys, and there are no certificates

25 December 2026, the owner. The connection and the lease messages go by the keys and the list of [decision 81](#81-a-machine-is-known-by-its-key-and-a-list-says-whose-keys-count). `upkeep-ca`, the CA, its CRL and `certificates` are gone, and `agents` in `server.yaml`, whose place the list took.

- **Who somebody is comes from the finished handshake, and from the list by name and key together.** Go's TLS has no way to send a bare key, so each is in a certificate that it signed itself, and nothing but the key is looked at. The name in an agent's is a claim: until the handshake is over the server may refuse somebody, and lets in nobody.
- **`upkeep-connect` has no key.** Root's process signs for it, and only what RFC 8446, 4.4.3 puts around the hash of a client's handshake. With the key, whoever broke into `upkeep-connect` could go on as that machine from anywhere, also after somebody had thrown them out. So one key is enough for both: root's process makes
  both signatures, and neither can be taken for the other.
- **A connection ends as a whole,** and not only its stream, when a newer one of that agent has finished its handshake, in a quarantine, and when its line goes. On one that stayed open, whoever was put out could begin another stream. The newer one is the one that began later, as whoever was in `upkeep-connect` may have a signed handshake left. There are no session tickets, with which a connection begins without showing the key again.
- **The agents' port takes only key exchanges that a quantum computer does not break.** Whoever records a connection today could read it then.
- **A lease message names the key of its receiver,** so an old one is worth nothing to a machine that was rebuilt since with another key. With the same key, from a secret store, it counts again ([decision 91](#91-a-key-is-made-on-its-machine-or-by-its-owner)). The group's hash is of the members and their keys, so two that have different keys for a third do not give each other the lease.
- **The server takes a changed list while it runs, and an agent only when it starts.** That puts a machine out within 30 seconds, and root's process stays without one more file to watch. The server takes it when two looks a second apart see the same, as whatever writes it may be in the middle. A list that is gone or has no line that counts changes nothing: a
  full disk would put out every machine at once. So an agent whose line is the only one in the list is put out with `none`.
- **Who is not let in is on the page,** with the reason and the address, and without a line to paste. Whoever reaches the port can show any name and key, and nobody should copy one from there. The machine itself prints its line.
- **The people port also has the server's P-384 key,** for programs that cannot check ML-DSA. A proxy trusts one file with both certificates. It is the same, byte for byte, each time, also from a newer version, or every proxy would need it again after an upgrade.
- **No time with both ways.** Whoever comes from 0.1.0 changes all machines in one go. The new programs name each old setting and say what takes its place. With both, an attacker would choose the older one, and nobody would know when the last machine has changed.
- **What is worse than with the CA:**
  - A stolen key that nobody notices works until somebody replaces it, and not for a year at most.
  - An old list that is put back lets an old key in again, unless a quarantine put that one out ([decision 83](#83-the-server-remembers-which-keys-were-put-out)). A CRL had a number.
  - Another key of the server's needs a new line on every agent. A second `server` line, of a key that is kept elsewhere, is the way out.
  - A member that was rebuilt needs its new line on the others.
  - Whoever deploys has to check what a machine prints, or a line could have another machine's name.
  - Nothing proves that a machine has the key that it prints. If it prints another's, nobody is let in by that. The CA refused such a request.
  - `upkeepctl` cannot be held to one CA any more. With `people.tls` and a CA of one's own, that CA has to be one of the system's, and all the others count too. So `upkeepctl` stops where the setting for one CA is left.
  - A stranger's handshake costs the server more: about 1 ms of one core and 100 KB for a moment, and not 0.1 ms and 33 KB.
- **Rejected:**
  - Keeping the CA and making its steps easier. Everything that makes it heavy stays: a key that can be any machine, renewals, a CRL everywhere, and a folder that must not be old.
  - The server as the CA, or handing out the members' keys, or a new machine accepted on the page. The server could then say yes for a member that it made up, and that it cannot is what the lease rests on.
  - Certificates of a few hours, which need no CRL. Somebody has to sign day and night, and a machine that was off for long is out.
  - A secret for each group, or for each agent. With the first, root on one member could say yes for another. With the second, whoever breaks into the server has all of them.
  - A second key for the connection. It needs no signing over the socket, but whoever breaks into `upkeep-connect` leaves with a key that has no end.
  - The machines' SSH host keys. A hole in Upkeep would then cost the machine's SSH identity too, and copied machines often share theirs.
  - SSH or WireGuard below gRPC. It is the same list of keys and one more thing to run, and the lease messages would need their signature all the same.
  - Keys in a TPM. A copied disk would be worth nothing, but many virtual machines have none. It can come later, and no line would change.

### 83. The server remembers which keys were put out

25 December 2026, the owner, as part of the design without certificates.

With the list alone, a key was out only for as long as its line was. A quarantine that ended before the line had changed, or an old copy of the file, let it in again, and nobody was told. So the order of the steps after a break-in mattered most when people have the least time to think of it.

- **A quarantine puts out every key that the agent's name has had,** and its end lets in one of them at most: the one that the list has at that moment. The server reads the list for that and shows the beginning of the key and since when it is there. If the list has changed since the page showed it, the end is refused.
- **Of the keys from before, only the one that the list had when the quarantine began can come back,** and only if a person says that nobody else can have it. That is for a false alarm. Once the quarantine has ended without that key, the machine needs another one, as nobody can say any more what the key went through. The refusal does not name that way, only the right one: another key. Whoever is in a hurry does what the message says.
- **All other keys of that name are refused for good,** also in an old list, and for each name that the list may have them for. The server says so in its log, on the page, and to root at `add` and `check-config`. If the old line took the place of one that counts, they say to put that one back: another key would be the third, and the old list would come again. If the agent had left the list before, they say to take the line out.
- **Another machine is cut off too if its line has one of those keys,** by a mistake in the list, now or before. The answer names it. Only the end of a false alarm lets it in again, and only if its line had that key when the quarantine began. The server never says to put back a key that two machines have had, as it cannot tell whose it is.
- **A machine that has left the list can be quarantined,** if the server has had a key for it. Somebody may notice later that it was broken into, and its line may come back with an old file.
- **Each line that comes, goes or changes is in the log and in Activity,** by root on the server, as nobody else can write the file. Whoever adds a machine unseen is seen. The server compares with what it noted, so what changed while it was off is there too, but for lines without a key.
- **It is all in the server's database,** in a table that an older version does not know: it would let the old keys in. So the database has format 2, and an older server does not start with it. A restore keeps the keys of both databases, and one that is out in either stays out.
- **Only the server knows it.** An agent goes by its own list, read when it starts. Lease messages come only through the server, which passes on nothing of whom it refuses.
- **A quarantine that cannot be written down,** as on a full disk, counts until the server restarts. The answer says so, and to make room and take the line out until then.
- **Not known:** which keys a name had before the server first noted them, or in a database that was lost.
- **Rejected:**
  - A number in the list that may only go up, as a CRL has. Whoever writes the file by hand or by a tool would have to keep it, and one mistake puts out everybody.
  - Refusing every key that ever left the list. A line that was taken out by mistake, or a file that was put back after a slip, would need a new key on the machine.
  - Keeping it on the agents too. They would need it from the server, which they do not believe about each other's keys.

### 84. A fact belongs to the step that reported it

Decided by the owner, 26 December 2026, who saw a mockup of it first.

"Before" and "after" said where a step stood in the job, and the owner had to know the rule to read them. "Facts belong to steps", with the step's name above its facts, says exactly where each one came from.

- **A run keeps the last value of each key in each step.** The same key of two steps is two facts. The page shows them under their steps, in the order of the run, and one fact over the runs of a job has a column for each step that reported it.
- **Nothing says what changed.** There is no mark, no count and no earlier value beside a fact: the step before it has that, some lines above.
- **Where one value has to stand for the run, it is the last one,** whichever step reported it: in the filter, the search, `upkeepctl facts`, the summary, and what a job last reported.
- **A run has at most 128 facts.** It had 64 keys, each with one value before and one after. In a run with more, the last value of a key takes the place of its oldest, as the last one stands for the run.
- **Nothing is lost of what 0.1.0 has.** The server puts the facts in its database by step when it first starts, also in a copy that is restored later. An agent reads the file of a run that began before its upgrade. Of a run from before, only two values of a key are known.
- **`run.json` keeps the form of 0.1.0,** in which each key has its step in front of it. 0.1.0 blocks the machine over a run with a field that it does not know, so it could not go back to it ([decision 76](#76-a-run-says-which-config-it-began-with-by-the-files-hash)).
- **The page gives one fact at most 12 columns,** the last steps of the latest runs, and says how many more there are. A server that takes any name from an agent would otherwise let one of them make a table that no browser can draw.
- **The protocol says only the key and the value,** as the event has always named the step.
- **Rejected:**
  - Keeping the groups beside the steps. Two orders for one thing, and the one that needs a rule would stay.
  - The value of the first step beside that of the last. It was in the mockup, and the owner took it out.

### 85. A blocked run is resumed, and nothing is reverted

Decided by the owner, 26 December 2026, after three reviews of the design.

`upkeep unblock` only ran the job's last check again. So whoever had repaired the machine had to do by hand what was left of the job, and nothing said so. The owner asked for a command that goes on with the job. And `undo` ran a later step to revert an earlier one: at best, the owner said, that is an attempt to repair something that is broken.

- **`sudo upkeep-agent resume` runs the step that failed again, and then every step after it.** With `--from-step` root says from which step with the lease to go on, and the run names the steps that were left out, and by whom. Naming the reboot step asks for the reboot, and is refused while the reboot limit says no. `unblock` is gone.
- **Upkeep reverts nothing, in no run,** and `undo` is gone. Upkeep does not know what a script did, so it cannot know what reverts it. A script that was written to do so is the least likely to work after something that nobody expected.
- **One rule in place of "point of no return" and "closing check".** A failure from the first step with the lease to the last leaves the agent blocked. Before that, a failure, exit 11, exit 12 or an abort ends the run. In a run that goes on with a blocked one, a step with the lease counts as begun from the start. The last step with the lease is a step like any other, and nothing in the config marks it.
- **What can say "not now" belongs in a step before the lease,** such as the download of a patch. From the first step with the lease on it would block the agent.
- **Where the agent does not know the step, root has to name it:** on a machine that was restored, also if another member had to remind it of its lease, and when the config has lost the step. The step in a restored file is that of an older moment.
- **In a group a resumed run asks every other member for the lease again, and runs the peer checks,** before its first step and before a reboot. Only the last step with the lease alone needs neither, if it looks like a check: otherwise two machines that both had the lease in their files after a power failure could never go on. Root names that step for the one that is well.
- **A resumed run that succeeds counts as a success of the job.** So it ends the block of the schedule, which goes on at its next time. If the next member fails too, the schedule is blocked again. Whoever wants it to wait pauses it. Decision 23 said that an unblock does not count, as that only looked at the machine.
- **It never starts a job on another machine.** The next member may have a window that is over, and `upkeepctl run` starts it for whoever wants that.
- **Only root on the machine can resume,** as with `unblock`: a person has to have looked at it.
- **An agent that finds an unfinished run of 0.1.0 at a step that reverted something, or at its last check, is blocked,** without a step to go on from. `run.json` has the form of 0.1.0 still ([decision 76](#76-a-run-says-which-config-it-began-with-by-the-files-hash)), and the server still knows the mark of a run that only unblocked an agent of 0.1.0, and does not count it.
- **A config with `undo` is refused,** and `check-config` says what to do. An agent that restarts with one does not start, keeps what it wrote down of its lease and its block, and nobody else gets the lease meanwhile.
- **Rejected:**
  - `resume` beside `unblock`. Two commands for one moment, and the wrong one leaves a machine half patched and in service. The command of [decision 88](#88-a-lease-that-nobody-here-knows-blocks-the-agent-once-and-roots-word-ends-it) is for another moment: it ends no block that can be resumed.
  - Going back to a state from before the run, with one step or with several. It is almost never one step, and it is not safe when something is broken.
  - A mark in the config for the steps that only check. Upkeep cannot tell whether it is true, and the steps' order says enough.
  - A choice with `resume` that keeps the schedule blocked. `upkeepctl schedule pause` does that, and says who and why.
  - Going on by itself once the checks pass again. Nobody would have looked at the machine.

### 86. The server, its machine, the web interface and a page

Decided by the owner, 26 December 2026.

"The page", "the web page", "the UI" and "the server" stood for the same thing by turns, and "the server" also for the computer. Whoever read "on the server" could not know which was meant.

| Term | What it is |
|---|---|
| **Upkeep server** | The program `upkeep-server`, "the server" for short. Nothing else has that name |
| **Server's machine** | The computer that it runs on |
| **Web interface** | Everything that it shows in a browser |
| **Page** | One view in the web interface, with its name: the Schedules page, the run's page |
| **Agent** | The program `upkeep-agent` on a machine. It goes by the machine's name |
| **Machine** | A computer that Upkeep maintains |
| **Web server**, **website** | Only nginx in the guide's example, and what it serves |

- **The full name comes first** in each section of the guide and the README, and in each text that is read by itself: a line of a log, an answer of a program or of the API, an alert. Somebody finds those between the lines of other servers.
- **The web interface says "the server".** Whoever reads that is looking at it.
- **What it applies to:** the guide, the README, the web interface, the programs, the alerts and the documents that are kept up to date. `TestWordsForTheServer` finds the old words there.
- **What stays as it is:** older decisions, the changelog of a release and the roadmap's past rows, where "the page" and "the UI" are the web interface. Comments in the code too: there "the page" is the one HTML page in `internal/server/page/`. And names: `people:` in `server.yaml`, the people port, and every `id` of the guide.
- **Rejected:**
  - "Dashboard" and "console". One can change things there, and it is not a terminal.
  - "Host" or "node" for a machine. Two words for one thing.
  - The full name everywhere. In a paragraph about the server it is noise.

### 87. The guide is several pages, with a search

How the pages are divided is replaced by [decision 96](#96-the-guide-has-a-page-for-each-topic). Everything else in it stays.

Made by Claude, 26 December 2026, after two reviews that the owner had asked for. On the same day the owner missed a search and a table of contents, and asked for more reviews: six agents
read the guide, and three looked for the answers to 28 questions. After the changes one read it afresh, three looked for the answers to 42 questions, and one looked for facts that had got lost.
On 27 December the owner asked whether it could be shorter without losing information. Three readers said yes, each with a list, and three others compared the old text with the new one.

The guide was one page of 41,000 words. How a job is written came after the whole example of a patch, and whoever looked for one thing scrolled past all others.

- **Fourteen pages in five groups,** each for one kind of question: what Upkeep is and getting started; jobs, groups, schedules and the web interface; installing, people, alerts and keys; what to do when something fails, or after a
  break-in; the reference and the upgrade from 0.1.0. The first page has the concepts, and nothing is installed before them. A page begins with what everybody needs, and what few need is under a heading that says so.
- **It leaves out what the programs say themselves** when it matters: the list of all commands is in `--help`, and what to do at an alert is in the alert. What somebody has to know before that moment stays.
- **The contents beside each page have the sections of all pages,** and mark the one that is being read. Each page leads to the next.
- **The search is in `guide.js`.** It reads the pages in the browser after the page has loaded, about 90 KB in all. So there is no index to make and to keep, and no service of
  somebody else that learns what is looked for. `data-find` on a section has words that people look for and that the text does not use, such as "cron".
- **Every old address still works.** `/#recover` leads to the page that has that place now, by a list in `guide.js`, which a test compares with the pages. So the web interface, the programs and the files that they write link to `/#ID`, and not to a page: they stay on machines for years, and a page may get another name.
- **`all.html` has every page in one,** to print. It reads the pages in the browser, so there is no second copy to keep.
- **Still no generator** ([decision 60](#60-the-documentation-is-published-from-main-by-a-workflow)). Each page has the same header and the same list of pages, and a test compares them. Without JavaScript all pages can be read, with the list of pages and their own sections beside
  them. Only the search, the old addresses, the other pages' sections and `all.html` do not work.
- **Rejected:**
  - One page with a better order. Readers with different questions want different things first.
  - A documentation site with a generator and versions. It is a tool to keep up to date, for fourteen pages.
  - An index for the search that a program makes. It would be wrong whenever somebody forgets to make it again.
  - The example on a page of its own. It goes on from the first job, and ends with the group and the schedule that a reader came for.

### 88. A lease that nobody here knows blocks the agent once, and root's word ends it

Made by Claude, 26 December 2026, on a finding of a security review.

A member that is told of a lease that it does not know blocks, and keeps the lease ([decision 31](#31-the-lease-is-every-other-members-yes)). That is right: it may have been rebuilt while it was half changed. But somebody who has broken into a member, and is root there, can tell the others of leases that never were. Each with another job's name was a block of its own, 500 messages were 500 blocks, and no command ended one: `resume` wanted the job back in the config, once for each name.

- **All such leases together are one block.** "Such" means that the config has no job of that name with a step that needs the lease, so no run can go on with it. The first stays, and the block also names the last one that each member told of, five at most: one of them may be real, and whoever makes them up must not hide it. The block says how many times the machine was told of others, and the log has each. A job that the config has can be blocked once, as before, so a liar gets no more blocks than there are jobs, and one.
- **A real one is worth as much as before.** The agent cannot tell a made-up name from that of a job that has left the config. So it blocks for both, takes the lease and keeps it over every boot, until root has looked.
- **`sudo upkeep-agent lease forget` with the machine's own name ends it.** That command is root's word that a lease is over, about another member ([decision 43](#43-a-member-taken-out-while-this-machine-noted-its-lease-refused-until-it-is-over-or-forgotten)); here it is about this one. `resume` says that a job goes on, and here is none. It ends no other block, and nothing while a job runs. The lease ends first and then the block, so a full disk leaves no lease without its block. If the machine is told of one more just then, the block stays.
- **The agent says who told it, if somebody did, and the whole command, with the machine to run it on,** in its status and in the web interface. On another member the same command does something else. The text begins with looking at the machine, and speaks of a break-in only if a member told of the lease, or if there were several.
- **It goes by the config that the agent has now.** Whoever puts the job back can resume it. An `agent.json` of before, with hundreds of blocks, has one after the agent's next start. The form of the file is the same. Such a block does not know who told of it, and the text says so. As a real one can be anywhere among them, it also says to look in the log.
- **As long as that member is connected, it can say so again,** and this machine blocks again. A signed message of a member counts, and the way out is to quarantine that member, as the messages go through the Upkeep server. Not blocking for the second one would let a real one through.
- **What is left:** an honest member can be named too. It has said yes to a lease that never was, as this machine had to ask for it, and says so later. And whoever has broken into a member can push out of the block what that member said before: then only the log has it.
- **Rejected:**
  - Dropping a lease of a job that the config does not have. A job is renamed, the machine is restored, and nobody would look at it.
  - A limit on how many messages a member can send. One is enough to block.
  - A new command. The one there is says what it does.

### 89. A name does not pass for another by its letters

Made by Claude, 26 December 2026, on a finding of a security review.

[Decision 59](#59-a-name-in-the-record-means-one-person-and-the-server-knows-whom-it-asked-for) has a name in the record mean one person. But somebody who chooses their own name at the sign-in provider could be called "root" with a character behind it that nobody sees, "root" with two Cyrillic letters, or "ann as root.", and the record showed that as it was. It gave no rights, and the log has the provider's ID of each sign-in. But a reader took one person for another.

- **A character that nobody sees is not in a name.** Unicode calls them default-ignorable, and a few are blank. Such a name is not taken, as one with a control character never was: the email address stands there, or the ID. In the name of a group the server writes "?" for it.
- **If the letters are of two scripts, the person's ID stands behind the name,** as with a name that somebody else has. So it does if there are symbols, or letters that hardly anybody writes a name with today: the scripts that Unicode's annex 31 does not recommend, and the Latin letters of phonetics. The letters of the Far East count as one script. A group's name of that kind is shown with the letters' numbers.
- **A name of one script stays as it is, in any of the usual scripts.** Letters that most fonts draw as a Latin one count as that one, also 1, 0 and a capital I. So a name wholly in Cyrillic that looks like that of somebody else, or like a token's, has the ID or " (signed in)" behind it, and any other has nothing.
- **For the words of the record only letters and numbers count,** without accents and marks. Anything else is a sign, and each sign is read in two ways: as a gap between two words, as in "root|" or "schedule: nightly", and as the letter that it looks like, as in "r⓪ot". Some letters are signs here, as they look like an apostrophe, a comma or a line: the modifier letters, and Latin letters without a case. A name with brackets gets " (signed in)", wherever they are.
- **"ann as root" from an agent counts only with a login name before it,** or with a user ID. Anything that ended in " as root" did, so an agent that somebody had broken into could say that a run was for "The Upkeep server, for ann as root". That has "the agent, which says: " before it now.
- **Nobody is refused for their name.** The names are marked, and the rest of the sign-in is as before. An ID with a character that nobody sees is refused: no provider makes one.
- **Whoever had a name before keeps it.** An older server's database has each in one form, and gets the other when it is opened. If two people had names that look alike, both keep theirs.
- **What is left:** two letters that look like one, such as "rn", and accents and strokes that are easy to miss, as in "røot". And after the upgrade a name that looks like one with a capital I, until its person signs in, as the database has all in lower case. The log has the ID with each sign-in.
- **Rejected:**
  - All 6,000 pairs of Unicode's list of letters that look alike. It would have to be kept up to date, and nearly all are of scripts that get the ID anyway.
  - Taking the characters out, and saying nothing. The record would have a name that the provider does not know.
  - Refusing such a sign-in. Some people do write their name in two scripts.

### 90. The people port offers no HTTP/2

Made by Claude, 26 December 2026, on a finding of a security review.

The limits of [decision 46](#46-the-page-and-how-people-sign-in-to-it-before-the-second-factor) count connections. But Go's server also spoke HTTP/2, which has up to 250 requests on one. So a stranger with 64 connections had the server at work on 16,000 requests at once. In the review that took 1.4 GB, where HTTP/1.1 took 41 MB, and the agents' lease messages go through the same process. It also filled the eight places for asking the sign-in provider.

- **The port offers no HTTP/2.** One connection is one request, and the numbers of decision 46 hold as they are. Browsers, `curl` and proxies take HTTP/1.1 then by themselves, but for a proxy that is set to speak only HTTP/2 to the server. A proxy in front can still give browsers HTTP/2: how many requests a stranger has there is the proxy's to say.
- **A request ends when its connection gives its place back.** Go ends a request when it reads that the client has left, and after one more byte from the client it does not read any more. So a stranger who sent that byte and left had the server at work on 10,000 requests that no place counted, and on 1.2 GB. Now the place ends them.
- **Nothing waits for somebody who has left:** not for the sign-in provider, for a turn to ask it, or for an agent that answers somebody else first. The provider's discovery document is read once for all who wait, and that goes on without them.
- **What the server remembers of a stranger's request is a copy.** For ten minutes it remembers which sign-ins came back, 10,000 at most. A piece of text that is cut out of a line of cookies keeps the whole line in memory, and a stranger could send 15 KB in it.
- **A tab that nobody sees does not follow its run.** A browser has about six connections to one server, for all its tabs, and following a run takes one until the run ends. We tried it: with six tabs that each followed a run, nothing of the server loaded any more, in no tab. So a hidden tab closes its stream, and goes on where it was when somebody looks at it. It asks for nothing else meanwhile, as before.
- **What is left:** six windows side by side, each with a run that goes on. The next one waits until one of the runs has ended or a window is hidden. Whoever needs that puts a proxy with HTTP/2 in front, or uses `upkeepctl watch`.
- **The agents' port stays with HTTP/2,** which its protocol needs. It takes two streams on a connection, and only from a key in the list.
- **Rejected:**
  - Fewer requests on an HTTP/2 connection. With 16 the review still filled the memory, as Go keeps a closed HTTP/2 connection for up to two minutes, and the places do not count those.
  - A count of all requests at once, beside the places. Strangers could then use it up, and keep people out: the places make room by closing the oldest connection, and a request cannot be closed like that.
  - One stream for all tabs, through a shared worker. It is much code for a case that a closed stream solves.

### 91. A key is made on its machine, or by its owner

28 December 2026, the owner. It changes a rule of [decision 81](#81-a-machine-is-known-by-its-key-and-a-list-says-whose-keys-count), by which an agent's key never left the machine that made it.

An owner who sets machines up with a deployment tool wants the key of a machine to be there before the machine is, and to keep it, encrypted, with the machine's other settings. Then the tool sets a machine up, or sets it up again after a rebuild, and nobody carries a line from that machine to the others.

- **Both ways count.** A machine makes its key with `register` or `key`, as before, and the guide leads with that. Or its owner makes the key anywhere, with `upkeepctl key agent NAME --out FILE` or `upkeepctl key server NAME --out FILE`, or takes the file of a key that a machine has made, keeps the file in a secret store, and has a tool put it on the machine. The file is what the machine's own program would have written, and the command prints the line that the machine would print.
- **`check-key FILE HASH` answers before the file is in place:** whether it is a key of this program's kind, for the name in this machine's config, with that hash. It changes nothing, so a tool asks it about a file in a directory of its own, as it asks `check-config`.
- **What it costs:**
  - Whoever can read the store has every key in it, and can say yes to a lease in each of those groups. A key on its machine is only root's there.
  - With `key server`, the Upkeep server's key is in the store too. Whoever reads the store can then be the Upkeep server for every agent, and start each job that a config allows, if they can answer at its address. With the members' keys they can also give themselves every yes, so "the server cannot give the lease" rests on the store then.
  - A key in a store outlives its machine. A rebuild does not end it, so after a break-in the store needs another one. A quarantine puts the old one out all the same ([decision 83](#83-the-server-remembers-which-keys-were-put-out)).
  - The key is in two places, and in whatever the tool shows or logs of the files that it writes.
  - The key is also on the computer on which `upkeepctl key` ran, until its file is deleted there.
  - An old lease message counts again for a machine that is rebuilt with the same key. The machine has lost what it knew of its leases, so it may take a lease of its own that was long over as open, say no to the others, and stay blocked until somebody looks. It stops jobs and never takes two machines down.
  - A tool that writes the file is not asked what `key --new` asks: whether a run goes on, or a lease is open. The guide says what its owner has to see to.
- **What stays:** the Upkeep server never makes, gets or sends the key of another machine, and never writes a list of machines. No program of Upkeep's sends a key anywhere: `upkeepctl key` asks nobody. Neither the package nor a service makes a key, and the list alone says whose keys count.
- **Why:** a machine that is set up again comes back with the key that the others know, and nobody carries a line. The owner asked for it.

### 92. A problem is what is wrong now and waits for a person

Decided by the owner, 28 December 2026.

Root had asked for the lease by hand on ldap02 while ldap01 had it. Five days later ldap02's row still said *Deferred* and counted under *Needs attention*, though the machine had been patched since. Only taking the lease by hand and giving it back ended that. An old result is history: it may be shown as failed, and nobody should need a command to make it go away.

- **A deferred run does not stay as an agent's last run.** Nothing broke, as [decision 23](#23-a-failure-stops-the-schedule) has it for a schedule, so the list of agents does not show it as the last run any more. One that failed or blocked the agent stays until its job passes, as in [decision 69](#69-the-list-of-agents-says-when-a-machine-was-last-changed): that says what the last try of the job came to. The deferred run is still among the agent's runs, in its schedule's run, in Activity, and as the last run in the list of one job.
- **Root's lease by hand is not one of the machine's jobs.** The owner asked for this on 29 December 2026: the same old run still had a row among ldap02's jobs, because the page took every name that a run has for a job's. The runs of `lease take` and `lease release` have the name `lease` ([decision 33](#33-root-takes-the-lease-to-work-on-a-machine-by-hand)), which no config can have, and they report no facts and have no schedule and no *Run*. They are in Activity and in the group's log of the lease, with who asked, how each ended and why.
  - While root has the lease, the agent's page says so, with the command that gives it back: no job that needs the lease starts there, and none gets it on another member, until then. That row was all that the page had about it.
    If the machine has no record that the checks of the other members passed, as when it went down meanwhile, it says that too, and what to do. The agent reports it, as `upkeep-agent lease` says it on the machine. The page cannot tell it from the last run: that may be a later one that did not give the lease back.
  - One that failed stays as the agent's last run only while root has the lease, or the server does not know whether root has it. A machine that was rebuilt meanwhile would otherwise say *Failed* until somebody took the lease and gave it back.
  - Their page keeps *Config*, as the checks that decide whether root gets the lease are in it.
  - A job that has left the config keeps its row, which says so. It was one of the machine's jobs, and its runs are found there.
- **An agent needs attention for its status, and not for a past run.** Lost, never connected, quarantined, blocked, config differs, state unknown and runs unknown, and a group's member that is not in the server's list of machines: each is wrong now and stays so until a person acts. A machine that is down for its job's reboot is not: it is in the colour of a run, and is lost once its `boot_timeout` has passed, which is a day at most, so that no config and no agent's word can put that off. A last run that failed is over. Its row says *Failed* in red as before, and the agent does not count: a number that includes what nobody has to do anything about is not read. The filter, the groups, the list of one job and the search go by the same.
- **A reboot that waits is not a warning.** It waits for its window or for the job's next run, and both come by themselves. The status still says *Reboot pending* and when the machine may reboot, in the colour of a turn that waits.
- **A run that failed without changing the machine ends that run of its schedule, and does not block the schedule.** The agent says with a run's end whether the run may have changed the machine (decision 69). One that ended *failed* without that, of a job that has a step with the lease on that agent, left the machine as it was, such as at its pre-check, so the next run tries again. So did one whose steps with the lease had nothing to do, and that failed after them. The rest of that run is skipped as before: what stopped one agent may stop the next. The agent's turn and the server's log say that the schedule is not blocked, and why.
  - A failure that may have changed the machine, a blocked agent and a lost one block the schedule as before. So does an end of which the agent does not say whether it changed the machine, and a run that began with another config than the agent has now: the server cannot tell.
  - So does a failure of a job that has no step with the lease, if its schedule is set to stop. The agent counts no change in such a job, so that says nothing of what the run did.
  - A block that the schedule already has stays.
- **An alert tells of a reboot that has waited too long:** `UpkeepRebootPendingLong`, after 8 days as it comes, for a job that reboots every week. No metric is new. A job that fails each time without changing anything, or is deferred each time, is told by `UpkeepNoSuccess`, after 14 days as it comes. Whoever has a job that runs every night can set a smaller number. **Rejected:** a block at the second such failure in a row, which is one more state to explain and to end.
- **What it does not do:** it hides no run that failed. That is in the list of agents, on the agent's page, in the schedule's run and in Activity. And the page does not say what has waited too long: an alert does, with a number that whoever runs Upkeep sets.

### 93. Every step says whether it needs the lease

Decided by the owner, 28 December 2026.

A step without `lease: true` ran without the lease, also if the key was only forgotten. `check-config` asked in two places where that could be guessed: at a step after the last one with the lease, and at a reboot that only steps without it could ask for. But a job of a group in which no step had the key passed with "ok", and so did a `drain` before the first step with the lease. Two members could then be down at once, and a group is there to prevent that.

- **A step says `lease: true` or `lease: false`, and `check-config` refuses one that says neither.** Only the owner knows the answer, so Upkeep asks for it. This also goes for a machine that is in no group: there the key decides whether a failure blocks the agent. And it goes for a step that is built from another one with a merge key (`<<`): it would take over the other's answer, and nobody would see that it was never asked.
- **The two guesses are gone.** They were warnings, which nobody sees when a tool deploys the config, and there is nothing left to guess.
- **What it does not catch** is a wrong answer. `check-config` prints each job's steps with those that hold the lease, as before.
- **What it costs:** a line for each step, and every config from before needs it. 0.2.0 reads `lease: false` already, so the line can be there before the upgrade.
- **Rejected:** `true` for a step that does not say. A failed `pre-check` would then block the agent, and a backup would ask every member of the group for the lease.

### 94. A person's start does not pass a block, a pause or a freeze unseen

28 December 2026, the owner asked for it.

*Run now* also started a schedule that was blocked or paused, or in a freeze. The page said so before, but `upkeepctl` said it of a freeze only afterwards, and of a block or a pause not at all. After a bad update had failed on app01 and blocked the schedule, a run by hand sent the same update to app02. And a run that somebody started before midnight went on into the freeze that began then.

- **Nobody starts a run of a blocked schedule,** now or for later. The answer names the two ways that there were already: the job on the agent that failed, whose success there ends the block, or *Resume anyway*, which takes a reason and is in Activity. **Rejected:** a third way, past the block. Such a run could pass everywhere and leave the block standing, or fail on the next machine as it had on the first.
- **A pause or a freeze is passed only by a request that names it,** `"despite": ["pause", "freeze"]`, or `--despite-pause` and `--despite-freeze`. That goes for a run of a schedule, now or at a time, and for a job on one agent. A request that does not gets a 409, which says who paused it, until when and why, or what the freeze is for, and in `despite` which names are missing. Nothing has started then.
- **Two names, and not one word for all.** A script that runs a paused schedule every week would otherwise pass the next freeze too. **Rejected** for the same reason: `--force`.
- **A name for what is not there does nothing.** Only a freeze of that day is passed, or one of the day after, which the run may reach. If somebody makes a freeze later, it ends the run also of whoever had named one.
- **A freeze that begins ends a person's run too,** for the agents that still wait, unless the freeze was named.
- **The page sends only what it has shown.** The dialog says in bold what is in the way, with who and why, and its button is *Run anyway*. If somebody pauses it while the dialog is open, the server refuses the start, and the dialog then has the pause too. There is no box to tick: a reason is needed anyway.
- **Activity and the server's log say what was passed,** "asked for a run, despite the pause by bob", with the reason. A schedule's run says that it goes on in a freeze.
- **What stays:** a run of a schedule skips an agent that somebody paused, whatever was named, so whoever wants the job there asks for it on that agent. A quarantine is not passed by anything. The agent decides on every request.
- **What it does not do:** it keeps nobody out. An operator can also end the pause or the freeze. It sees to it that nobody passes one without knowing. Root on the machine is not asked: an agent does not know of pauses and freezes.
- **After a restore a block is a pause,** whose reason names the failure (decision 53), and it is passed as one: whoever starts something has read that.
- **Rejected:** no run by hand in a freeze at all. A hole that somebody already uses has to be closed that day, and whoever then has to remove the freeze lets every schedule start.

### 95. One job can be paused on one agent

28 December 2026, the owner asked for it.

Somebody who did not want tonight's update on app01 had to pause all its jobs, and its backup with them, or the schedule, and all other machines with it. Or they had to change the schedule's list, and remember to put app01 back.

- **`agent pause AGENT --job JOB`,** and *Pause patch…* on the page of that job, with a reason and an end if one is wanted, as for an agent. Every schedule skips that job there, and says who paused it. A person's start of the job has to name the pause ([decision 94](#94-a-persons-start-does-not-pass-a-block-a-pause-or-a-freeze-unseen)). It is the same name as for the agent's pause, so whoever passes one of the two passes both, and Activity names both.
- **Pauses and freezes add up.** The end of one ends no other, as whoever resumes a schedule may not know why somebody else paused a machine.
- **One exception: whoever resumes an agent that is paused resumes all of it,** also the jobs that were paused on their own, because "resume all jobs" would else leave some that do not run. The dialog names each before, with who, until when and why. The answer, the log and Activity name them after, and `upkeepctl` prints how to pause such a job again. **Rejected:** a request that has to name each pause that it ends. Nothing starts at that moment, so whoever reads the answer can still pause the job again.
- **An agent that is not paused itself is not resumed.** The answer names the job that is, so that nobody ends a pause that they did not know of. A pause of an agent that ends by its own time ends none of a job either, as no person has looked.
- **A job's pause that ended by its own time is kept for a day,** in case the clock goes back, and then dropped: a server from before this does not start with one in its database.
- **It is kept with the agent's pause, by the job's name.** It is refused for a job that the agent's config does not have, and while the server knows no config of the agent. If the job leaves the config later, the pause stays until somebody ends it.
- **It is no status of the agent,** and nothing that needs attention: its other jobs go on. It is on the agent's page and the job's, in the place of the next start, and in what a schedule would do now.
- **Rejected:** the pause as an exception in the schedule. There can be several schedules with the same job, and a change of a schedule is a new revision that somebody has to undo.
- **Rejected:** a button in each row of the agent's jobs. The two did not fit beside each other in a narrow window, and an agent and a schedule have theirs on top of their own page too.

### 96. The guide has a page for each topic

30 December 2026. The owner found the guide hard to use, had it read by somebody from outside, and asked for this. It replaces how [decision 87](#87-the-guide-is-several-pages-with-a-search) divided the pages.

The pages were divided by the reader's situation, such as "something fails" or "I look after Upkeep". So one topic was on several pages, and each of them explained it again. Whoever had lost the server went from *When something fails* to *Installing and
upgrading*, from there to *Alerts*, and back.

- **Thirteen pages, each for one topic.** Fourteen of 122 sections have moved. How one uses the web interface is with the schedules, under *Running and scheduling*. `upkeepctl` is under *Sign-in and access*. What the alerts say, the restore, the move of the server
  and the audit log are with the backup, and what keeps Upkeep safe is with the keys. The states of an agent and the keys of a step are in the *Reference*, beside the results and the other settings.
- **Each topic has one home.** The table in [AGENTS.md](../AGENTS.md) names the section. Every other place has one sentence at most, and a link, or the explanations grow apart again. A warning that a reader needs
  where they are is repeated, and steps stay whole, as AGENTS.md says.
- **A break-in keeps a page of its own,** though its steps end in the keys. Whoever needs it is in a hurry, and looks for those words in the contents. The order of its steps matters, and most of them are not about keys.
- ***When something fails* stays too,** for whoever sees that something is wrong, and does not know yet which topic it belongs to. What is about one topic, such as an alert or a restore, is with that topic, and this page leads there.
- **Every old address of a section still works,** also on a page that is gone: GitHub Pages shows `404.html`, which has the same `guide.js`, and leads `using.html#upkeepctl` to where that is now. Without an `id`, or without JavaScript, it says where the sections of that page are, and has the list of all pages.
- **Rejected:**
  - A page with the old name that leads on. It would stand in no contents and be kept for ever, and one page does it for all.
  - The home of each topic by the page, in the table. Sections move, and their `id` stays.
