# Upkeep: architecture

This is what Upkeep does, and the spec every change keeps to. What is
decided, and why, is in [decisions.md](decisions.md). The complete agent
config is in [agent.yaml](agent.yaml). What is built so far, and in which
order the rest comes, is in [roadmap.md](roadmap.md). The demo, which is
the server's own web interface on a made-up API, is in [../website/demo/](../website/demo/).

## In short

Upkeep runs the maintenance jobs you define on each Linux machine, one group
member at a time, and does not let the next one start until the last has passed
its checks. "One at a time" goes for the steps that you mark with `lease: true`:
only you know which ones take a machine down. Every machine runs an agent,
which keeps a connection open to the Upkeep server.

- The Upkeep server decides **when**: schedules, and people pressing Run.
- Each agent's config, written by whatever deploys the machine, configuration
  management or an editor, decides **what** a job does and
  **whether** it is safe right now.

Upkeep knows no package manager, kernel or cluster. A job is a list of steps,
named by whoever writes it, and each step runs a script. The agent owns the parts no script can do safely on
its own: taking the group's lease, rebooting, and carrying on after the
reboot. Nobody logs in to a machine to patch it, and no agent opens a port for
it. The Upkeep server listens, on 8443 and 9443.

## Words

- **Upkeep server.** The program `upkeep-server`, or the server for short: schedules, web interface, run history.
- **Server's machine.** The computer that it runs on.
- **Web interface.** Everything that the Upkeep server shows in a browser. A **page** is one view in it, such as the Schedules page.
- **Machine.** A computer that Upkeep runs jobs on.
- **Agent.** The program `upkeep-agent` on a machine. It goes by the machine's name. Always
  shown by its full name, ldap01.infra.example.com, as in its config.
- **Group.** Machines that must never be down at the same time, such as the two
  LDAP servers. Any number of members. It comes from the agents' own configs. It
  is about what fails together, not about which service runs where.
- **Single.** An agent in no group.
- **Lease.** Permission to take a member of a group down: a yes from every other
  member. One member has it at a time.
- **Job.** A named list of steps in the agent's config, such as
  `find-updates`, `patch` or `reboot`.
- **Step.** One part of a job, such as `pre-check`, `failover` or `patch`. It
  has a name, and commands to run or a reboot. The names are the owner's.
- **Run.** One job on one agent, numbered per agent and job, like a Jenkins
  build: `ldap02.infra.example.com › patch #15`. On the machine the same run
  is `patch-15`: its folder, its systemd units and its lines in the journal
  have that name.
- **Fact.** A `key=value` a script reports, such as `updates.pending=12`.
  Upkeep shows facts but never acts on them.
- **Schedule.** A job, a list of groups and agents, the days, an exact time or
  a time window, and how many run at once. A schedule run is one firing of a
  schedule, numbered per schedule: *schedule apps #10* is one, while a bare
  *#10* is always a job's run.
- **Blocked.** A run failed in a step that needs the lease, so the machine may
  be down or half changed. The agent takes no more jobs that need the lease
  until root on the machine clears it.

## The parts

```
        Upkeep server          schedules, web interface, runs, output
              ^
              |                gRPC stream, always opened by the agent
     +--------+--------+
   agent    agent    agent     one on every machine
     |
  job scripts and checks       on the machine, installed by the deployment
```

- **Upkeep server.** Holds the schedules, the web interface, and every run with its
  output. It can ask an agent to run a job by name. It cannot say what the
  job does, and it cannot make the agent run it.
- **Agent.** Dials the Upkeep server and keeps one gRPC stream open. It runs
  each command in its own transient systemd unit, never through a shell,
  streams its output, owns the lease and the reboot, and never listens on a
  port. Its metrics, for whoever wants them, are handed out by a program that can do
  nothing else, `upkeep-metrics`.
- **Scripts.** The actual work, installed by the deployment and versioned
  with it: `dnf-check`, `dnf-patch`,
  `k8s-drain`, `ceph-maintenance`, the checks. This is the only place that knows dnf,
  Kubernetes, Ceph or ZFS. Those of the first deployment are in [lab.md](lab.md).

## Jobs and steps

A job is defined in the agent's config. The Upkeep server gets that config and goes
by it, but cannot change it, and can only ask for a job by its name.

```yaml
patch:
  steps:
    - name: pre-check
      lease: false
      run: *checks
      timeout: 2m
    - name: patch
      lease: true                       # only with the group's lease
      run: [/usr/libexec/upkeep/jobs/dnf-patch]
    - name: reboot
      lease: true
      reboot: if_requested              # if an earlier step exited 10
    - name: post-check
      lease: true
      run: *checks
      timeout: 2m
      retry: {every: 30s, for: 1h}
```

The steps run in this order ([decision 21](decisions.md)). There are no fixed
phases: a database pair has a `failover` before its patch and a `failback`
after it, and a machine with nothing to drain has no step for it.

| Key of a step | Meaning |
|---|---|
| `name` | A lower-case letter, then up to 31 lower-case letters, digits and hyphens; its own within the job. Shown everywhere |
| `run` | One command, or a list of commands that run in order. The step fails at the first that fails |
| `reboot` | Instead of `run`: `always`, or `if_requested`, when an earlier step exited 10 or a reboot of an earlier run is still pending. At most one in a job |
| `lease` | Every step has it. `true`: the machine may be down or half changed in this step, or the step checks that it is healthy again. `false`: none of that |
| `timeout` | For one try of the step, all its commands together. 1 hour. With `retry`, give it a much shorter one, such as `2m` for a check: a try that hangs takes all of it, and `check-config` warns if that leaves no time for another |
| `retry` | Try the step again when it fails, from its first command, such as `{every: 30s, for: 1h}`: 30 seconds after the last try ended, and no new try later than an hour after the step began. Left out, a failure is final. It also says that the step may run more than once. The first step after a reboot needs it: services may still be starting. With `stable: 5m` beside them, the step also has to go on passing for that long: see below |

**The lease is the owner's to mark.** Only the owner knows which steps take
the machine down. The agent takes the lease before the first step with
`lease: true` and holds it until the last one has passed, so every step in
between has the mark too. A reboot always needs it. Upkeep cannot know that a
script is dangerous, so every step has to say `lease: true` or `lease: false`, and
`check-config` refuses one that does not ([decision 93](decisions.md)). It cannot find a wrong
answer: with `lease: false` on a step that takes the machine down, two members can go down at
once. `check-config` and the web interface show each job's steps and which of them hold the lease. On a single there is no lease to take, and the
mark says the same: from here the machine may be down. Below, a single "has
the lease" from its first step with the mark until the last one has passed.

**What the agent adds**, around the owner's steps:

| When | What happens | If it fails |
|---|---|---|
| Before the first step with the lease, in a group | It asks every other member for the lease. Once it has it, the peer and shared checks | Deferred, and the lease is over. No step with the lease has started |
| Before a reboot | The reboot limit, and whether another program keeps the machine from shutting down. In a group, the peer checks again | Only the reboot is skipped. The steps after it run as usual, and the result is "reboot pending" |
| After a reboot | In a group it first asks every member for the lease again. Then it carries on with the next step. Back later than `boot_timeout`: a warning | Another member has the lease: Blocked. Nobody answers: see [After a boot](#after-a-boot). Still up `boot_timeout` after the agent asked for the reboot, and the agent still runs: Blocked |
| In the last step with the lease, in a group | The shared checks, as part of that step and tried again with it. Then the lease is over | Blocked |

**The last step with the lease,** such as `post-check`, decides whether the next member
may go, because the lease is over once it has passed. Let it be a check, with `retry`.
It is a step like any other: Upkeep cannot tell what it does. `check-config` warns if it
does not look like a check. In a group it refuses a reboot as that step, because nothing
would check the machine after it ([decision 37](decisions.md)).

**A check that has to stay well** ([decision 36](decisions.md)). A service may come
up, pass its check and fail a moment later. So `retry` has `stable`: after a pass the
step is tried again, every `every`, until it has passed every time for that long.

- **How often that is:** with `{every: 30s, for: 1h, stable: 1m}`, three times in a
  row. The passes are counted, not timed, because the clock may be set right just
  after a boot.
- **A failure in between** starts the count again. No new try begins later than `for`
  says, except to finish a count that has begun.
- **The default** is 1 minute for the last step with the lease in a group, if it has a
  `retry` and is not the only one, and nothing for any other step and for a single.
  `stable: 0s` is for one pass.
- **At most** `1d`, because the whole group waits. `check-config` warns if `for` is too
  short to start the count again: then one failure after a pass may be final.
- **It shows** in `upkeep-agent status` and in the job log: "passed 2 of 3 times in a row", and
  `check-config` says for how long each step has to stay well.

**One job at a time.** An agent that is running a job refuses another.

**A run keeps the job it started with.** If the agent gets a new config while a
job runs, the run goes on with the steps, commands and timeouts it began with,
which it keeps in its folder. The next run uses the new config, and so does one that
goes on with a blocked run.

- **The scripts are not kept.** A run starts each program as it is on the machine
  at that moment, with the arguments it began with, and checks its file right
  before. So give a script whose arguments change a new name, and remove the old
  one when no run uses it any more.
- **The reboot limit is the new config's** at the moment of the reboot.
- **The group is the new config's** until the run has started its first command
  with the lease. If the machine is not a single any more by then, the run needs
  that group's lease. After that command the run goes on: see
  [Changing a group](#changing-a-group).

**Jobs the server cannot start.** A job with `remote: false` beside its steps
can only be started by root on the machine. Use it for a job that does harm
at the wrong moment, such as restoring a backup.

**When the server may start the others** ([decision 35](decisions.md)) is
`remote_limit`, also beside the job's steps. Without it, that is at any time, at most
ten times an hour.

```yaml
jobs:
  patch:
    remote_limit: {window: "22:00-06:00", min_interval: 16h}
    steps: [...]
```

- `window`: the server starts it only then, in the machine's local time. It may cross
  midnight, as the one in `reboot_limit` may.
- `min_interval`: no sooner than this after the job's last run began, whoever started
  it. A run counts once it has started a command, also if it was aborted or has failed,
  and so does one that resumed a blocked run.
  Otherwise the server could start and abort a job without end, and the steps before
  the lease with it. Only a run of a job with the lease that ended as Deferred or
  Nothing to do before its first step with it does not count, so a schedule can try that
  again the same night. If what the
  agent kept of the job's last run is gone, it takes it that the run counted.
- For a job that runs every night, take no more than 24 hours less the window, such as
  16h with 22:00-06:00. The agent may have its turn at 05:00 one night and at 22:00 the
  next. The longest is `runs.keep`, because the agent goes by the runs that it still has.
  It never deletes a job's last run that counts, however old that is by its clock.
- **Ten an hour.** The Upkeep server starts at most ten runs an hour on a machine: of the
  jobs with a step that needs the lease together, and of each other job by itself. Each of
  them counts, whatever it did and however it ended, also of a job with a `min_interval`.
  Runs that root started do not. The agent keeps the count in `agent.json`. It is for whoever
  gets into the server, and no person should ever meet it ([decision 52](decisions.md)).
- The agent refuses anything else, whoever asked the server for it, and says why and
  that root can: "the config does not let the Upkeep server start patch now: it is 14:02
  by this machine's clock, and remote_limit.window is 22:00-06:00". If it cannot read the
  machine's time zone, it refuses a job that has a `remote_limit` or needs the lease. If it cannot read the last
  runs of a job with a `min_interval`, it refuses that too.
- **Root on the machine is never bound by it.** `sudo upkeep-agent run patch` starts the job
  at any time. So after a repair, start the patch that failed there.

**Three windows** can have a say in one patch:

| Window | Whose clock | What it decides |
|---|---|---|
| A schedule's, on the Upkeep server | the server's time zone | when the next agent may start |
| `remote_limit.window`, in the agent's config | the machine's local time | when the server may start this job, also for a person in the web interface |
| `reboot_limit.window`, in the agent's config | the machine's local time | when the agent may reboot the machine, also in a run that root started |

Each is only asked when something is about to begin, and a run that has begun goes on
after it. A patch from 05:59 runs to its end. If the window for reboots has closed by
then, the run ends as "reboot pending". `check-config` warns about a job with a reboot
step whose last two windows do not overlap.

**The script contract.**

- Every command is an argv list, never a shell string, in a root-owned file
  that nobody else can write.
- Exit codes, the same in every step:
  - `0`: ok.
  - `10`: ok, and a reboot is needed. The job's reboot step does it. If there
    is none, or it has passed already, the run ends as "reboot pending". A 10
    from any command counts, at any try.
  - `11`: nothing to do, so skip the rest of the job, its reboot step too. A
    script that finds nothing to do on a machine that still needs a reboot
    exits 10.
  - `12`: not now, try the job again later.
  - Anything else, a signal or a timeout: failed.
- With `11` and `12` a command says that it changed nothing itself. What they do
  depends on where the run is, as described below.
- So a command is a script that keeps to this. A tool whose own exit codes mean
  something else, such as rsync's 10, 11 and 12, needs a script around it.
- **A check prints one line of what it saw, also when it passes:** `ldap02 answers, 3 of 3
  replicas in sync`. It is what a person sees who wants to know what was checked. Of a
  command that passed and printed nothing, the run says just that, and how long it took.
- A peer check or a shared check passes only with `0`. It belongs to the run, so its
  output is there too, and `UPKEEP_STEP` is the step that it is run for.
- Scripts never reboot the machine themselves. They exit 10, and the agent
  reboots it. If a script reboots it all the same, that is an unexpected reboot,
  as described below.
- Scripts get `UPKEEP_RUN`, `UPKEEP_JOB`, `UPKEEP_STEP`, `UPKEEP_PEER` and
  `UPKEEP_FACTS`. Nothing the Upkeep server or a person typed ever reaches a
  script. It does not hear which machine is next either.
- Each step has a timeout. At the timeout every process the script started
  gets SIGTERM, then SIGKILL after 30 seconds.

**When a step fails, or somebody aborts the run,** one thing counts: whether the first step
with the lease has begun, which it has once its first command has started
([decision 85](decisions.md)).

| | Before that | From then on |
|---|---|---|
| A step fails or runs into its timeout, at its last try | Failed | Blocked at that step. After the last step with the lease: Failed |
| Exit 12, not now | Deferred, at once | A failure like any other |
| Exit 11, nothing to do | Nothing to do, and no other step runs | The run goes on |
| Somebody aborts the run | Aborted. A command that runs is stopped | Refused |
| The run stands still for more than 15 minutes | Deferred | The run goes on, however late it is |

So a failure from the first step with the lease to the last leaves the agent blocked. After the
last one the lease is over, and a failure blocks nothing on the machine: the other members no
longer wait for it. So what decides whether the machine works belongs in a step with the lease,
and `check-config` warns when the last of them does not look like a check.

**Upkeep reverts nothing.** It does not know what a script did, and a step that was meant to
revert it may fail as well.

- Put what can say "not now" or "nothing to do", such as a download, into a step before
  the lease.
- A step whose command could never be started, as when its script is missing, has not begun.
  If it is the first with the lease, the run has Failed, says that the step has changed
  nothing, and the lease is over.
- A reboot that is skipped has not begun either.

**How a command runs.** The agent starts each command of a step as a
transient systemd unit over D-Bus, as `systemd-run` does
([decision 17](decisions.md)):

| | |
|---|---|
| Unit | `upkeep-<run>-<n>.service` in `upkeep.slice`, such as `upkeep-patch-15-04.service` for the fourth command of `patch #15` |
| Command | the argv from the config, as it is, `$VAR` included. No shell. It is in a file, and the unit starts `upkeep-agent unit run`, which becomes the command. Right before each start the agent checks the program's file again, as `check-config` does |
| Input | `/dev/null` |
| Output | stdout and stderr, in order, to `/var/lib/upkeep/runs/patch-15/04.out` |
| Exit | `upkeep-agent unit ended`, the unit's `ExecStopPost=`, writes the result and exit status to `04.exit`. 10, 11 and 12 count as success for systemd too (`SuccessExitStatus=`) |
| Timeout | `RuntimeMaxSec=` is what is left of the step's timeout; `TimeoutStopSec=30s` |
| Environment | `UPKEEP_RUN`, `UPKEEP_JOB`, `UPKEEP_STEP`, `UPKEEP_PEER` (empty outside a peer check), `UPKEEP_FACTS`, `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin`, `HOME=/root`, `USER=root` and `LOGNAME=root`. systemd adds `LANG` and a few of its own |
| Directory | `/` |
| Signals | `IgnoreSIGPIPE=no`, so a pipe in a script ends as it does in a terminal |

**What a script can count on.**

- It runs as root, as a service does: in its own control group, and on a
  machine with SELinux as `unconfined_service_t`. It can be in any directory
  that only root can write.
- It ends when its own process ends. What it left running in the background
  is stopped then, the same way as at a timeout, so the step can take up to
  30 seconds longer. Its exit code counts as usual. A script that should
  leave something running starts a systemd unit for it.
- It is started once. If it is stopped (an abort, a shutdown, `systemctl stop`
  or `restart`), the step has failed, also when the script catches SIGTERM and
  exits 0, and nothing starts it again.
- Programs read root's settings in `/root`, as in a root shell: a login that
  somebody once did by hand there makes a job work, until the machine is
  rebuilt. Let the deployment write what a job needs.
- The run's folder is root's alone (mode 0700).

**Its files.** In `/var/lib/upkeep/runs/patch-15` for the fourth command:

| | |
|---|---|
| `04.todo`, `04.cmd`, `04.stopped`, `04.done` | the argv, in one file whose name says how far it got: not started; started; stopped before it was done; ended by itself with exit code 0, 10, 11 or 12 |
| `04.out` | what it wrote |
| `04.exit` | how it ended, written when its last process is gone |
| `04.facts` | the facts it reported |

**Lost output.** If the agent cannot read all of a command's output, the exit code
still decides. The run keeps a warning with the step, and the job log and whoever
watches get it too. The run's last line and `upkeep-agent status` say which step has
one: "succeeded, with a warning at step dump". The same goes for a process that
such a command left behind and that had to be killed.

**Following it.** The agent reads the output file as it grows, stamps each
line and sends it. A line longer than 16 KiB is sent in parts. If the agent
restarts, the command carries on, and the agent picks up where it stopped: it
follows the file of a unit that still runs, and reads `.exit` for one that has
ended. Lines written while nobody read them get the time they are read, marked
as caught up.

systemd itself may be updated in the middle of a command, and the D-Bus bus
restarted: the command carries on, and the agent asks again. The agent needs
systemd 240 or newer and the D-Bus system bus. It is tested with systemd 252
(AlmaLinux 9), 255 (Ubuntu 24.04) and 257 (AlmaLinux 10 and Debian 13).

`needrestart`, which Ubuntu runs after each apt install, also those of
`unattended-upgrades`, restarts services that use a library that was replaced.
That would kill a command that is running at the time.
`/etc/needrestart/conf.d/upkeep.conf`, in the agent's `.deb`, tells it to leave
the units of commands alone.

A command with neither a unit nor an `.exit` has failed, and the name of its
argv file says how:

- *Cut off* (`.cmd` or `.done`): most often a reboot nobody asked for. A full
  disk, where `.exit` could not be written, looks the same, and then
  `journalctl -t upkeep-agent _UID=0` says so.
- *Stopped* (`.stopped`).
- *Never started* (`.todo`): the agent or the machine went down first, or
  systemd could not run `upkeep-agent`, and then
  `journalctl -u upkeep-patch-15-04`
  says why. The agent takes the argv file away before it says so, so the command
  cannot start late.

`<n>` counts every command the run starts, retries included.
The agent never uses a number again, so an old `.exit` is never read twice.

**Where a run is.** The agent writes down what it is about to do before it does
it, so it can carry on after a restart. Its files are in `/var/lib/upkeep` on
every machine ([decision 27](decisions.md)):

- `run.json`, in the run's folder: the steps it started with, the step and the
  try it is at, what became of each step, its facts, and how it ended and why.
- `agent.json`: the number of each job's last run, the run that is going on,
  whether the agent is blocked, since when and by which runs, and the reboot that
  the machine still needs.
- `lease.json`: whether the machine has the lease, and what it knows about the
  others': see [Groups and leases](#groups-and-leases).

**A full disk.** If one of them cannot be written, or a command's own files cannot
be made, the run waits and the agent says so in the journal. Nothing more starts
until it can, and then the run goes on, if it has not been held up for too long.
It can be aborted meanwhile. If the agent restarts before it could write down
even that the run goes on, the run ends as Aborted and has run nothing. A command that is running
when the disk is full has failed if its end cannot be written down: see *cut off*
above.

**Whether a command was started** shows in the run's folder. While that cannot be
read, the run waits. A command that was never started is not started right after
such a wait either: first an abort, the 15 minutes of
[decision 28](decisions.md), the lease and the peer checks count again, as for any
other ([decision 56](decisions.md)).

**Time that the agent lost.** When the agent was away, or the run waited for
room on the disk, that time does not count for a step's `timeout`; only the
command that ran meanwhile has used its own. Once the first step with the lease has
begun, it does not count for a `retry` either: the run goes on to its end, and that is
as good an hour later. Before that it counts, and a step that misses its last try for
that reason ends the run, as Deferred if the job needs the lease, or else as Failed.

**A run that was held up.** If a run stood still for more than 15 minutes in all
before its first step with the lease had begun, because the agent was away or the disk
was full, it ends as Deferred. Its checks are old by then, and it may be the middle of
the day. After that it goes on however late it is ([decision 28](decisions.md)). So does
the run of a job without the lease, unless it has not started any command yet: nobody
expects that run any more, so it ends as Deferred too.

**Files that cannot be read.** If the agent cannot read back the run that was going
on, it is blocked, because nobody knows whether the machine is half changed. If
a command of that run is still running, no other job starts before it has ended.
If `agent.json` is gone, the agent finds out what it said from each job's last
run. If it is there and cannot be read, the agent does not start, and says what to
do. The same goes for a file with something in it that this version does not
know, which a newer version wrote: it might be a lease.

**Facts.** A script may write `key=value` lines to the file in `$UPKEEP_FACTS`.
Each command has a file of its own, such as `04.facts` in the run's folder.
For example, `dnf-check` writes `updates.pending=12`, `updates.security=3` and
`reboot.required=0`. Even `reboot.required=1` asks for no reboot: exit code 10 does.

- Keys match `[a-z][a-z0-9_.]{0,63}`, values are plain text of at most 256
  bytes, and a run reports at most 128 facts, where the same key of two steps counts
  twice. The agent reads at most 128 KiB of one command's facts. A line that breaks
  these rules is left out, and the run says why. It does not fail the step. In a full run the last
  value of a key takes the place of its oldest.
- The agent sends the facts with the run's events, so the server has them for
  each run. A fact belongs to the job that reported it: two jobs that report
  one of the same name each keep their own ([decision 57](decisions.md)). The
  web interface shows with each of an agent's jobs what it last reported, and finds agents
  by it. The server keeps the latest 512 facts of an agent.
- A run keeps its facts by the step that reported them, the last value of each
  ([decision 84](decisions.md)), and the web interface shows them under those steps. To
  see what a patch changed, run a script that reports facts in a step before it
  and in one after it. Where one value has to stand for the run, as in the
  search, it is the last one, whichever step reported it.
- Upkeep never interprets a fact, and a fact never changes what the agent
  does. Swapping dnf for apt changes the script and nothing else.
- One key is shown specially: `summary`, a line the web interface shows as the run's
  summary, such as "15 packages installed; reboot needed".

**Reboots.** The agent owns them, because no script can hold a lease across
its own reboot:

1. It checks its reboot limit. In a group it runs the peer checks again, unless the
   reboot is the first step with the lease: then they have just passed. If more than a
   minute goes by before it can ask for the reboot, as with a full disk, it does all this
   again.
2. It writes the run, the step and its boot ID to disk.
3. It asks systemd for the reboot, as `systemctl reboot` does, so every service is
   stopped in order.
4. On start, it reads that note before it dials. A new boot ID means it
   carries on with the step after the reboot.

A new boot ID without that note is an unexpected reboot, whatever the agent
was doing. Nothing is tried again. If the agent has the lease or has asked for
it, it is blocked. Otherwise the run has failed.

**The reboot limit** is `reboot_limit` in the config:

- `min_uptime`: no reboot sooner than this after the last boot. 2 hours unless the
  config says otherwise.
- `window`, such as `02:00-05:00`: no reboot outside it. It is in the machine's
  local time, may cross midnight, and ends at its second time. Another time zone counts
  at once, without a restart of the agent. None unless the config has one.
- The agent checks both again right before it asks for the reboot. If the disk was
  full or the agent was away until the window had closed, the machine does not reboot.
- Root can ignore the limit for one run, with
  `upkeep-agent run <job> --ignore-reboot-limit` ([decision 30](decisions.md)). The job log
  says so. The Upkeep server cannot ask for that.

**A reboot that cannot be now is skipped**, whatever the reason, and the steps after it
run. Besides the limit, that is so when:

- another of root's programs keeps the machine from shutting down: a `block` lock of
  `systemd-inhibit` for `shutdown`. apt holds one while it installs something. rpm, and
  so dnf, does only with the package `rpm-plugin-systemd-inhibit`, which a small install
  leaves out, so Upkeep's `.rpm` requires it. The run says which program it is, and
  `--ignore-reboot-limit` does not change it. Another user's lock does not count. Only
  somebody at the machine's own console can still hold up the reboot, with so many locks
  that the agent cannot read the list of them, and the run says that it cannot;
- systemd refuses, or it or its logind cannot be reached for a minute.

**How long a reboot may take** is `boot_timeout`, 15 minutes unless the config says
otherwise, and at most a day ([decision 30](decisions.md)):

- If the machine is back later than that, the run goes on, with a warning that says
  how long it was away. The steps after the reboot say whether the machine is well. In a
  group it first needs [the lease again](#after-a-boot).
- If it is still up that long after the agent asked for the reboot, the agent is
  blocked: the machine may be half shut down. `upkeep-agent status` says so while it waits.
- systemd stops the agent early in a shutdown. If that hangs later, because another
  service does not stop, nothing is blocked: `upkeep-agent status` says that the agent does not answer,
  the line with `running` in `systemctl list-jobs` is what systemd waits for, and the run
  goes on after the boot.
- If the agent restarts meanwhile, and the machine is on its way down, it goes on
  waiting. If it is not, the run is back at right before the reboot: the limit, the lease
  and the 15 minutes of [decision 28](decisions.md) count again, and then it asks again,
  three times in all. Then it is blocked. Some containers have the boot ID of their host,
  and would reboot for ever.
- If it cannot tell which of the two it is, because systemd or its logind does not answer, the
  reboot may still come. The run keeps the lease, asks every five seconds, and `upkeep-agent status`
  says so ([decision 56](decisions.md)).
- A restart of the agent does not start `boot_timeout` anew. A minute of it is always left.
- If one request for the reboot got no answer, and the next is refused, the machine may go
  down all the same, so the agent waits for that too.

**A pending reboot is the agent's,** not the run's
([decision 29](decisions.md)). When a run ends and a reboot that was asked for
has not happened, the agent writes down in `agent.json` which step of which run
asked for it, when, and the boot ID. It is pending until the machine has another
boot ID, whoever rebooted it.

- `upkeep-agent status`, the metrics and the web interface show it by itself, beside how each job
  ended last. If more than one run asked, they show the first. Once the machine has
  rebooted, a run that ended as reboot pending shows as "rebooted since", and no other
  says any more that it needs one.
- `reboot: if_requested` reboots for it too, as if a step of this run had exited
  10.
- A run of a job with a reboot step that would end as Succeeded or Nothing to do
  ends as "reboot pending" as long as it is there. So a patch that finds nothing
  to install does not hide it.
- Exit 11 skips the reboot step all the same: only exit codes decide.

**Results.**

| Result | Meaning |
|---|---|
| Succeeded | Everything passed. In a job with a reboot step, also no reboot is pending |
| Succeeded, reboot pending | A step asked for a reboot, but the machine could not reboot now, or the job has no reboot step left. Or, in a job with a reboot step, an earlier run asked for one, and the machine has not rebooted since. The next run that gets to its reboot step tries again |
| Nothing to do | A script exited 11 before the first step with the lease had begun, and ended the run. In a job with a reboot step, also no reboot is pending |
| Deferred | Not now: a peer is unhealthy, the run cannot have the lease (another member has it, does not answer, or has another group block), a script exited 12, or the run was held up for too long, all before the first step with the lease had begun |
| Refused | Not started: no such job, offline or quarantined, another job is running, blocked (for a job that needs the lease), `remote: false` or `remote_limit` does not let the Upkeep server start it now, or the server started ten runs within the hour |
| Aborted | Stopped by a person before the first step with the lease had begun |
| Failed | A step without the lease failed, or the first one with it could never be started. The agent takes other jobs |
| Blocked | A step with the lease failed, so the machine may be down or half changed. Or the machine was put in a group during the run, and [nothing checked it](#changing-a-group). The agent keeps the lease, alerts and takes no more jobs that need it until a run that root [resumed](#going-on-after-a-block) has got past the last step with the lease |
| Lost | Only on the Upkeep server: the run's end never came, and nobody can know it any more, as the machine was rebuilt or restored from a backup, or what the agent kept of the run is gone or damaged |

### Going on after a block

A blocked agent waits for a person. That person looks at the machine, repairs what is
wrong, and then has the job go on, as root on the machine ([decision 85](decisions.md)):

```sh
sudo upkeep-agent resume                          # the step that failed again, and then every step after it
sudo upkeep-agent resume --from-step post-check   # begins at the step that the person names
```

- **It is a run of its own,** such as `patch #16`, with the job as the config has it now, because
  the owner may have had to repair that. Restart the agent after such a repair:
  `upkeep-agent status` says so if the config on the disk is another one. `patch #15` stays
  Blocked in the history. The first message of `patch #16` says which run it goes on with,
  from which step, and which steps the person left out.
- **Once the last step with the lease has passed,** the agent is not blocked any more, and
  the lease is over. The steps after it run too, as in any run.
- **If the run stops before that,** whatever the reason, the agent stays blocked, now at the
  step where this run stopped. If it ran no step, the reason of the block still begins with why
  the run before it stopped. It cannot be aborted, and exit 12 is a failure in it from its start.
- **`--from-step`** takes any step with the lease. Without it, `resume` is refused if the agent
  does not know from which step to go on: on a machine that was restored or rebuilt and heard
  of its lease from the others, or that was away for longer than `boot_timeout` and could not ask
  them, after a run that could not be read back, after one of version
  0.1.0, and when the config has no such step with the lease any more. Naming
  the reboot step asks for the reboot, as the step that would have asked for it is left out. It is
  refused while `reboot_limit` says no: without the reboot the run would end the block of a machine
  that still needs one. If it says no only once the others have answered, the run goes on without the
  reboot, as every run does, and ends as "reboot pending".
- **In a group it asks every other member for the lease again,** as [after a boot](#after-a-boot),
  and runs nothing until all have said yes. Then it runs the peer checks, and again before a
  reboot. If one member does not answer within a minute, says no or is not well, the agent stays
  blocked. Only `--from-step` with the last step with the lease does without both, and only if that step
  looks like a check: it has `retry`, and is not the job's only one with the lease. Without that, two
  machines that each say that they have the lease could never go on.
- **It is refused while the machine is going down,** or while systemd does not say whether it is.
- **`reboot_limit` counts,** unless root gives `--ignore-reboot-limit`.
- **It counts as a run of the job:** for `min_interval`, as its last success, and for a
  schedule that the failure had blocked, which goes on at its next time. It never starts
  anything on another machine.
- On a machine that was restored or rebuilt (see [Groups and leases](#groups-and-leases)),
  the run that blocked it is not there: the machine only heard of it from the
  others. The number of the resumed run is past that run's, so that the two never have
  one name. A run that the machine starts before it hears of the lost one may
  still have that one's number. A lease message for a run numbered outside 1 to
  2^53 is dropped, as no machine can have made it; a job whose last run has the
  highest number cannot have another.
- Two jobs can have blocked the agent, if a run could not be read back. Each is resumed by
  itself, and the agent takes every job again after the last one.
  `upkeep-agent status` shows them all, and `upkeep-agent resume` takes the first.
- **If the agent knows nothing of the job but its lease, and the config has no job that can have had
  it,** there is nothing to resume. Once somebody has looked at the machine, `upkeep-agent lease forget` with the
  machine's own name ends that block: see [Groups and leases](#groups-and-leases).

**Output.** The agent sends each event of a run, as its job log says it, and
every line the commands write, stdout and stderr together in the order they were
written, as they happen. It keeps them first in `server.jsonl` in the run's
folder, numbered from 1, and sends them from the first one that the Upkeep server
has not acknowledged: after a lost stream, a reboot or a restart of the agent, and
when an acknowledgement does not come within 30 seconds. So the server may get one
twice, and keeps it once. `server.acked` in the folder says up to which one the
server has them, and the agent syncs `server.jsonl` to the disk before it sends.
The server stores a batch only after the ones before it, and each acknowledgement
says how many it has on its disk. If that is fewer than it acknowledged before,
as after a crash, the agent sends the rest again, up to 20 times an hour. Of the output, the server
gets at most `runs.max_output` of each run, from the start, counted as
`server.jsonl` has it, so the folder holds at most that twice; a message says
in each step where the first is missing, the run's end says how many it did not get, and the machine keeps what it can of them. A
message that the agent cannot write, as on a full disk, is lost, and the next one
that it can says how many were. The Upkeep server keeps runs and their output
for a year, at most 1,048,576 messages of a run, and of the rest only its end;
the agent keeps them for 30 days. The server never deletes the last run of a job, for
the 256 jobs of an agent that ran last, nor a job's last that may have changed the machine, nor its last success, nor one that a job's latest value of a fact is
from.

**Of one agent in a day,** the server keeps 512 MiB of messages, each counted with 100
bytes for its place in the database, and takes 10,000 new runs, so that one agent cannot
fill the server's disk in hours. A day begins with the first message that is counted,
and anew when the server restarts. After 512 MiB, all is acknowledged as before, and of
each run the server keeps the end, when the lease was taken and over, and one note in
place of the rest: the output is in the run's folder on the machine. The server's log
and Activity say so once. A new run after 10,000 is not acknowledged, and the agent sends
it again until the server takes it. With `runs.max_output` as it comes, an agent does not
get there, not even with a run every hour that writes all that it may.

**Two runs of one name.** A machine that was rebuilt counts from `patch #1` again, and
one that was restored from a backup from what it had then. The server tells a run from
an older one of its name by when it began, by the agent's clock, which the agent sends
with its answer to a request and with all of the run's messages. The older one is then
`patch #1.1`, `patch-1.1` in the API, the next one `patch #1.2`, with all that the
server has of it; if its end had not come, it is *lost*. A machine that was restored in
the middle of a run sends other messages under numbers that the server has: that is
another run too, and the server gets all of it again. On the machine, a run's number is
counted from what the machine did itself. What another member says of a run, as when it
tells the machine of a lease that it had forgotten, names that run: the next one does not
take the name, and nothing is counted from it.

**How much the agent keeps** is `runs.max_output`, 5MB unless the config says
otherwise, for all that the commands of one run write. The run keeps the first
half of that and the last half, and the middle is cut. The last 4KB of every
command stay too, beyond the limit, so that one that failed still says why:

- **While a command writes,** the agent gives the disk back the blocks of its
  middle, a few times a second. What has to go of the commands before it goes when
  the next one starts. So a script that loops does not fill the disk, and does not
  notice. Somebody who looks into a file then may find zeros in the middle.
- **Once the run has ended,** the files are plain text, with a line where something
  is missing: `[upkeep: 1.2GB of output was cut here: see runs.max_output]`. The
  job log says how much it was. It is not a warning.
- Whoever watches sees every line, unless the script writes faster than the agent
  can read. Then what is cut is left out, with the same line in its place.
- While the agent is down, nothing is cut. On a file system that cannot free the
  middle of a file, such as an old NFS, that only happens once the run has ended.
- A run keeps the limit that it started with. If its `run.json` cannot be read any
  more, the config's counts, and if that was raised meanwhile, zeros may stay.

**How long** is `runs.keep`: 30 days unless the config says otherwise, and at least
one. When it starts, and then every hour, the agent deletes the runs in whose
folders nothing has changed for that long, and the job log has a line for each. It
never deletes:

- the run that is going on;
- one that blocks the agent;
- a job's last one, also if the job is not in the config any more.
  `upkeep-agent status` shows those;
- a folder that is not a run's own, such as a copy of one under another name.

## On the machine

**The agent is a service,** `upkeep-agent.service`, which runs
`upkeep-agent daemon`:

- **It checks its config when it starts,** as `check-config` does, and refuses one
  that anybody but root could have written. Then it does not run, says why in the
  journal, and systemd starts it again every 30 seconds: once the file is
  repaired, it comes up by itself. The same goes for files of its own that it
  cannot read.
- **It reads the config only then.** After a change, restart it. That is safe at
  any time: a command that is running carries on in its own unit, and the agent
  picks the run up again. `upkeep-agent status` says when the agent runs with an older
  config, program or service than the ones on the disk.
- **Only one runs on a machine.** A second one, such as one started by hand, finds
  the lock in `/var/lib/upkeep` and stops.
- **It waits for its disk,** if one is mounted at `/var/lib/upkeep` or at `runs` in
  it, and does not start without it.
- **When the machine shuts down, the agent stops before its commands do.** Else it
  would see its command end, and go on with its run on a machine that is
  going down. After the boot it finds the same as after a power cut.

**Root asks it with `upkeep-agent`** ([decision 26](decisions.md)), which is the agent's own
program, so the two are never of different versions ([decision 80](decisions.md)):

| Command | What it does |
|---|---|
| `upkeep-agent run <job>` | Starts a job, and shows its output until it ends. With `--ignore-reboot-limit`, this run may reboot the machine whatever the reboot limit says |
| `upkeep-agent watch` | Shows the run that is going on until it ends, with what it did before: the last 4 MB of it, and after a restart of the agent only from then on |
| `upkeep-agent abort` | Aborts that run. Refused once its first step with the lease has begun |
| `upkeep-agent resume` | Goes on with the job that blocked the agent, from the step that failed, or with `--from-step` from another one: see [Going on after a block](#going-on-after-a-block). With `--ignore-reboot-limit` as for `run` |
| `upkeep-agent status` | What is running, why it does not get on if it does not, whether the agent is blocked and why, whether it is connected to the Upkeep server, whether the machine still needs a reboot, and how each job ended last |
| `upkeep-agent lease` | Whether this machine has its group's lease, since when and for what, and which other member may have it |
| `upkeep-agent lease take`, `upkeep-agent lease release` | Take it and give it back, to [work on the machine by hand](#working-on-a-member-by-hand) |
| `upkeep-agent lease forget <name>` | Forgets the lease of a member that is gone for good, which this machine said yes to: see [Changing a group](#changing-a-group). Without such a note it changes nothing, and says what it has noted. With the machine's own name, it ends the block of a lease that the machine [knows only from another member](#groups-and-leases), of a job that is not in the config |
| `upkeep-agent check-config [file]` | Checks the config, as the agent does when it starts, also of a file that is not in place yet |
| `upkeep-agent key` | Prints this machine's line for the lists of the others, and makes its key if there is none. With `--new` it makes another: see [Keys and the list of machines](#keys-and-the-list-of-machines) |
| `upkeep-agent check-key <file> <hash>` | Says whether a file that is not in place yet would be this machine's key, with that hash, and changes nothing: for a key that its owner made |
| `upkeep-agent register --server <name> <hash>` | Puts the Upkeep server's line into this machine's list, makes the machine's key if there is none, and prints the command for the server's machine that lets the agent in. With `--new` also if that server has another key here, which goes, or another server is here, whose line stays |
| `upkeep-agent add [line]` | Puts a line into this machine's list, such as that of another member of the group, or any number of them from standard input. With `--new` also one that takes the place of every other one of its name |

- Ctrl+C, or a dropped connection, only stops the watching. But if that comes
  before the job has started, because the agent hangs or its disk does, the job
  does not start any more: the run ends as Aborted and has run nothing.
- The exit code is 0 if that went well: the job succeeded, also with a reboot
  pending or nothing to do, or the abort aborted it. It is
  1 if it did not or was refused, 2 if the agent could not be asked or stopped
  answering, and 130 after Ctrl+C. The agent has 30 seconds to begin its answer, so
  that a program that asks is not held up by one that hangs.
- A terminal that is too slow for a command's output misses lines of it, and is
  told so. The run never waits for whoever watches; the whole output is in the
  run's folder.

**The local socket** is `/run/upkeep/agent.sock` on every machine
([decision 27](decisions.md)). It is root's alone, and the agent asks the kernel
for the caller's user ID on every connection ([decision 19](decisions.md)). A
request says what to do, one of eight words, and for `run` the job's name and
whether it may ignore the reboot limit, for `resume` that and a step's name, and for `forget` a member's name. It has no field for anything else, and one
with an unknown field is refused. Who asked is what the kernel says too: the person
who logged in, also after `sudo`, such as "ann as root".

**The job log** is the systemd journal ([decision 20](decisions.md)):
`journalctl -t upkeep-agent _UID=0` shows every run, each of its steps and
commands, how it ended and why, who asked for it or aborted it, and every request
to change something that was refused. Any user on the machine may write to the
journal, also under the agent's name. `_UID` is who wrote a line, and the journal
has that from the kernel, so `_UID=0` leaves out what others wrote. An entry's message
is always one line: `; ` stands for a line break in what a script, a person or another machine
said, and `?` for a character that cannot be shown. The fields have it as it came. Each line has
fields to search by, such as
`journalctl _UID=0 UPKEEP_JOB=patch UPKEEP_RESULT=failed`:

| Field | |
|---|---|
| `UPKEEP_RUN`, `UPKEEP_JOB`, `UPKEEP_STEP` | the run, such as `patch-15`, its job, and the step it is about |
| `UPKEEP_BY` | who asked for it |
| `UPKEEP_RESULT` | on a run's last line, how it ended |
| `UPKEEP_RESUMES` | of a run that `upkeep-agent resume` started, on the lines about its start, its steps and its end: the run that had blocked the agent |

**What is counted, and not written line by line.** What was asked for and what was done has
its line each time, on the agent and on the server. What somebody outside can cause without
end has ten lines a minute, and then every 30 seconds one that says how many more there were:
a refused connection or request, an agent whose stream comes and goes, messages that cannot be
stored. Each agent, token and person is counted for itself, so nobody hides another's. The
agent takes 60 job requests of the server at once, and then 20 a minute, and as many aborts. It
drops and counts the rest, and an honest server sends a request again after 10 seconds without an answer
([decision 40](decisions.md)).

What the commands write is not in the journal, only in the run's folder. While the
journal itself is stopped, the agent goes on, and its lines of that time are lost.

**A reboot empties the journal** on distributions that keep it in memory, such as
AlmaLinux, unless the machine has a directory `/var/log/journal`. Then the job log of
what led to the reboot is gone. How every run ended is still in `/var/lib/upkeep/runs`.

## The connection

- The agent dials the Upkeep server over TLS 1.3 on port 8443 and opens one
  bidirectional gRPC stream. The Upkeep server never dials an agent.
- **The part that talks to the network is not root**
  ([decision 32](decisions.md)). It is a process of its own, `upkeep-connect`, with
  a user of its own. The agent's root process has only local sockets, and systemd
  does not let it open another kind (`RestrictAddressFamilies=AF_UNIX`), nor load code, make a
  namespace or use a capability that it has no need of. `upkeep-connect` cannot see
  `/etc/upkeep` or `/var/lib/upkeep`, and gets at most 256 MB of memory.
  `upkeep-connect` hands requests, output and lease messages over a local
  socket that takes nothing else. It reads no file of Upkeep's: the agent gives it the
  server's address, the keys that the server may have and this machine's public key when it starts. So whoever breaks into it through the network can do what
  a hijacked Upkeep server can, and no more.
- **`upkeep-connect` has no key.** For each connection it asks the agent for a signature. It sends the hash of the handshake so far, 32 or 48 bytes, and the
  agent signs only what [RFC 8446, 4.4.3](https://www.rfc-editor.org/rfc/rfc8446#section-4.4.3) puts around that for a client. So it gets no signature that means anything
  else, such as one of a lease message, and nothing that it could keep: once it is thrown out and the agent has connected again, it is out. It gets as many signatures as the agent takes job
  requests, 60 at once and then 20 a minute.
- **The socket for `upkeep-connect`** ([decision 40](decisions.md)) is
  `/run/upkeep/connect.sock`, `root:upkeep-connect` and mode 0660, in
  `/run/upkeep`, mode 0711. The agent takes a caller there only with the user ID
  of `upkeep-connect`, and without that user and group it makes no socket. It
  looks them up again for each caller, and after a change refuses it, and
  `upkeep-agent status` asks for a restart. It gives `upkeep-connect` its settings as
  it read them when it started. After a change of the key or of the list of machines, `upkeep-agent
  status` asks for a restart too. Who is refused is logged with the PID, the
  first 10 a minute; the rest are counted.
- **The agent seals each lease message it sends:** the message, its public key, and its signature over the message, which begins with a label that no other signature has.
  A message names the key of its receiver too, so an old one is worth nothing to a machine that was rebuilt since. The receiver looks the sender's key up in its own list of machines,
  checks the signature, and only then reads, 20 a second at most after a
  burst of 100. One that does not open is dropped, and every 30 seconds the
  journal says how many were dropped and why the last one was. `upkeep-agent status` and `upkeep-agent lease` say so of two kinds, and what to do if one of the two machines has an old line: a message for this machine that says it is from a member and is
  signed with another key than the list has for that member, and one that is a member's and names another key as this machine's. Both count for nothing, and may be old ones that somebody sent again.
- **`upkeep-agent status` says whether the agent is connected,** since when, and if
  not, why: "Server:   not connected since 2026-12-18 09:00:00: the Upkeep server
  at upkeep01:8443: dial tcp ...: connection refused". When the server refused this machine's key, it has the command that lets it in.
- A request names a job. It has no field for a command or an argument, so the
  protocol cannot express "run this".
- **Who connects** ([decisions 39 and 82](decisions.md)). Both ends use TLS 1.3 alone, with a key exchange that a quantum computer does not break
  (`X25519MLKEM768` or `SecP384r1MLKEM1024`) and without session tickets, so each connection shows both keys again. Each side wraps its key in a certificate that it signs itself, as TLS wants
  one. Nothing in that counts but the key, and the name of the agent, which is a claim until the handshake is over. The server takes a connection only if its [list of machines](#keys-and-the-list-of-machines) has
  that name with that key and nobody has quarantined it. On each stream the first message must be a `Hello` with that name, within 30
  seconds. `upkeep-connect` takes only a server with a key that the agent's list has for `upkeep_server.name`.
- **Limits.** One connection for each agent: when a newer one takes its place, the older one has a second to hear why. At most 4 of one agent keep their place.
  There is room for 4 for each agent in the list in all, or 64 if that is more. At most half of those have not shown a key that counts
  yet, and half of that half are from one address. One too many
  is not refused: the oldest that has not shown one goes, so connections that say
  nothing keep no agent out, and neither do another agent's, if they come from another address. Headers of at most 16 KiB. A connection
  without a stream is closed after 5 minutes. The journal says where each
  refused connection came from and why, for the first 10 each minute, and counts
  the rest. An agent in the list has its own: each reason and address once, and then once an hour with how often it was, 30 lines a minute for all of them. From the ninth address on, those of one name are counted together, with the last of them. What is counted and not said yet is said when the agent connects, at most once an hour. So neither a stranger nor another agent hides it. In the same way it says when somebody ended a handshake because they do not take the server's key, as an agent with an old `server` line does: they never gave a name, so it goes by the address, and from the 21st on they are counted together. Only there does it say that somebody showed an agent's name and key and did not prove that they have the key: a cut network looks the same. The server passes on only the parts of a lease message that it
  knows.
- **While it is connected.** The server looks at its list of machines every 30 seconds, and takes a changed one once a second look, a second later, sees the same. Root's
  `upkeep-server add` has it look at once. A connection ends, with all that is on it, when its agent is quarantined, when the list no longer has its key for its name, and when
  a newer one of that agent has finished its handshake: the older one may be what a cut network left behind. The newer is the one that began later: a handshake that began before it and ends after it counts for nothing. A list that is missing, cannot be read or has no line that counts changes nothing: the
  server goes on with the one that it had, which is an error in its log, at the foot of every page of the web interface, in `upkeepctl agents` and in its metrics. One that has started with such a list knows nobody, and says so of each agent that it refuses, in its log and in the web interface.
- **Lease messages.** The server passes each one on to the agent named in `to`,
  if that agent is connected, and reads nothing else of it. It drops one for an
  agent that is not connected or is not in its list, one for its sender, one that
  is too long, and what an agent sends beyond 20 a second after a burst of 100,
  counted under its name, whichever of its streams it sends on. At most 64 wait
  for an agent that does not take them. Every 30 seconds the journal says how
  many of each agent's were dropped, and why the last one was. One for an agent
  that is not connected is dropped without a word: that is how it is while a
  member reboots, and the lease asks again.
- **`upkeep-connect` tells the agent whether it is connected,** and if not, why,
  in words, such as "the Upkeep server at upkeep01:8443: dial tcp ...: connection
  refused".
- Keepalive pings, every `connection.keepalive`, hold the stream open. After a
  dropped stream, `upkeep-connect` waits at random between `reconnect_min` and a
  limit that is twice that at first and doubles each time, up to
  `reconnect_max`, so that agents that lost the server together, as when it
  restarts, do not all come back together. After a stream that lasted a minute,
  it starts again from the first limit. New settings from the agent connect
  again at once. When the agent's socket is not there, or the agent ends the
  connection, as when it restarts, `upkeep-connect` tries it again every 2
  seconds.

```proto
service Upkeep {
  rpc Session(stream AgentMsg) returns (stream ServerMsg);
}
// AgentMsg:  Hello{name, boot_id, version, last_seq, config}, LeaseMsg,
//            Answer{seq, job, run, started_ms, refused, last_seq},
//            RunMsgs{run, first, began_ms, msgs: RunMsg{at, RunEvent{step, text, bad, result, by,
//                                                             unblocks}
//                                              or OutputLine{command, text}}, config_sha256},
//            AgentStatus{blocked: Blocked{run, step, why, since, then}, more_blocked,
//                        reboot{run, step, since}, lease{run, held, since, waits, checks},
//                        rebooting_since, again: StartsAgain{job, from, run}, no_lease}
// ServerMsg: Welcome{takes_status}, LeaseMsg, JobRequest{seq, job, boot_id, requested_by, reason},
//            Abort{run, requested_by, reason}, Ack{run, upto, unended}
```

The agent numbers its runs, because root can start one while the server is
down: `Accepted` says which run a request became. The number of the last request
is in `agent.json`, with the answer, and is written there before a run starts.
One that the agent refused counts too. `Hello` says that number, and the next
request has the one after it, also from a server that was restored from an older
backup. The same number again, because the answer was lost or the agent
restarted, gets the same answer, also after a reboot, with the job that it was
for. So nothing starts twice. An answer for another job than the one asked for
means that the number was taken by a request whose answer the server did not get:
it asks once more, with the next number. The agent gives `upkeep-connect` each
answer even while the stream is down, so that its next `Hello` has the number.
When the server does not get an answer, the next request for the same job within
10 minutes has the same number again, so that it gets the run the first one
started, if it did, rather than a second.
Any other number is refused and not written down, or a hijacked server could use
them all up. Each answer says the agent's last number, so a server that is behind,
as after a restore, catches up and asks once more with the next one. A new request with an older boot ID is refused too. `Ack` tells the
agent which output the Upkeep server has stored, so the agent can drop it from
its spool.

`requested_by` is what the Upkeep server says, and the agent cannot check it. So its
job log says "asked for by the Upkeep server, for ann", also if the name is `root`. The other
way round, the web interface and the API do not take the agent's word for whom the server asked: the server notes
which run came of each of its requests, and for whom ([decision 59](decisions.md)). An agent that says it of
another run is shown as "the agent, which says: the Upkeep server, for ann".

**What the agent says of its config** ([decision 44](decisions.md)). `Hello` has
`config`: the group and its members, and for each job whether the server may
start it (`remote`), whether a step needs the lease or reboots, its
`remote_limit`, and its steps, each with its name, whether it needs the lease and
whether it reboots ([decision 49](decisions.md)); and `boot_timeout` and the
machine's time zone. The server goes by nothing else. The file itself comes too, up to 64 KiB, and what the group's
members check on each other, only to be shown ([decision 50](decisions.md)): so no secret belongs in it. So does `reboot_limit.window`, to say when a pending reboot can come; an
agent that is too old to send it looks like one that may reboot at any time. The server keeps the last one, shows
it, and goes by it for when, never for what an agent does: the agent decides each
request. One that does not parse is dropped, and the journal says why; a time
zone that cannot be loaded by name is left out. `file_sha256` is the hash of the file, also of one that is too long to send. An agent with more than 256 jobs
or members, or 1024 steps, says only that and the hash, so that its `Hello` stays within what the server
reads. The warnings and `upkeepctl config` say why the server has nothing of an
agent's config.

**Which config a run began with** ([decision 76](decisions.md)). Each `RunMsgs` has the hash of the
file that the agent went by then. The agent keeps it with the run's first message, and if it stops before it could write
that one, the hash is not known. The server keeps each version of an agent's file by its hash as long as it has a run of that agent
that began with it, and for a year without one, at most 200 of an agent: of more, those without a run go first. It takes a text only if the hash is its own, and 20 new ones of an agent a day. Where it does not
know which one a run had, it says so, and never shows the agent's last one instead.

**What the agent says of its state** ([decision 47](decisions.md)).
`AgentStatus` has what only the agent knows: at most 16 runs that block it, with
the step where it stopped, why and since when, and how many more; the reboot that waits; its lease in its
group, held or asked for, with what it waits for, and of root's lease by hand whether the checks of the
other members still run or were cut off; since when it is rebooting,
sent before it asks systemd for the reboot; from when on it lets the server start
each job again; and why no run may have the lease now, if that is so ([decision 72](decisions.md)). The agent sends it after
each event of a run and every 30 seconds, only when it changed, to
`upkeep-connect` also while the stream is down, and again each time
`upkeep-connect` connects. `upkeep-connect` keeps the latest and sends it after
each `Welcome` whose `takes_status` is true, so that an older server, which
would end the stream, never gets one. The server checks it strictly, keeps it in
memory for the stream it came on, and shows it; it decides nothing by it. One
that does not check out is dropped with a warning, and the stream goes on, as for
a config that cannot be used. What an agent that is not connected said last stays,
marked as said then; a connected agent whose state the server does not know is
*state unknown*, and one whose runs it cannot read from its database *runs unknown*,
where it would be *online*, each with why, and is marked so beside another
status. Both need attention, also while the agent is paused or a run goes on. An
agent and `upkeep-connect` must be the same version: an older `upkeep-connect`
ends the connection when a newer agent sends its state, so `upkeep-connect`'s
unit stops and restarts with the agent's, which starts it.

`unblocks` is only in a run of `upkeep unblock` of version 0.1.0, which checked the machine and no more. The server
does not count its success for a schedule ([decision 23](decisions.md)).

The Upkeep server does not dial because then every machine, those that only
store data included, would listen on a port, and the Upkeep
server would need a way into every VLAN.

## Who decides what

- **The Upkeep server:** schedules and windows, the order of agents, how many
  run at once, which agents are paused. Also the runs, the web interface and the audit
  log.
- **The agent config:** the agent's name, its jobs and their scripts, its
  group, its reboot limit, and for each job whether and when the Upkeep server may
  start it.

The agent sends its config when it connects. The Upkeep server shows it but
cannot change it. A request for a job the config does not have is refused and
logged on both sides.

**The config is checked before it is used.** `upkeep-agent check-config`
reads it strictly. The deployment runs it on every new version before putting
it in place, so a config the agent cannot use never reaches it, and again each
time it runs, so a machine that changed under an unchanged config is found.

- **Refused:** an unknown or duplicate key, a key with no value, a second YAML
  document, a YAML tag such as `!secret` or `!!binary`, a value that does not parse, a
  command written as a string, a step that does nothing, has another step's name or does not say whether it needs the lease, a
  reboot without the lease or with nothing that could ask for it, a step without the lease between two
  that have it, a second reboot in a job, a reboot with a `timeout` or a `retry`, a job of a group whose last step with the lease is a reboot, a
  job named `lease`, which `upkeep-agent lease` has for itself, an `undo`, which version 0.1.0
  had, `{peer}` outside the peer checks, a `remote_limit` that limits nothing, and
  a group this agent is not in.
- **Files:** a command's program, and every directory above it, must be root's
  and writable by root only. Symbolic links are followed as the kernel follows
  them, and checked the same way. A script's `#!` line is read as the kernel
  reads it, and its interpreter is checked too, and so is a file that the line gives
  to the interpreter, as in `#!/usr/bin/bash /usr/lib/job/lib.sh`. For
  `#!/usr/bin/env name`, so is the program env would find on the units' `PATH`, and
  every directory env looks in before it; env with options is refused.
  The key and the list of machines must be root's, and the key readable by root only.
  Where the agent writes as root (`/var/lib/upkeep` and its socket), every
  directory that exists must be root's and writable by root only. A file
  already there must be what the agent makes, a regular file or a socket, and
  never a symbolic link. Every directory on the commands' `PATH` must be
  root's and writable by root only, since scripts run programs by name. So
  must `/root`, the commands' `HOME`.
- **Programs that run another one** are refused as a command's program: a
  shell, an interpreter such as `python3`, or a launcher such as `env`,
  `nice` or `sudo`. The agent checks the program, and could not check what it
  is told to run. The script's own path goes there, and its `#!` line says
  what runs it. This catches mistakes. Root can still write any script. A
  second command written as one string is refused too. No list has all programs that run
  what they are given, so an argument of any program that is a file which others than root
  can write or replace gets a warning ([decision 24](decisions.md)).
- **Warnings:** no key yet, or one that cannot be used, as it was made for another name; a list of machines that cannot be read, and each line of it that counts for nobody or looks like a
  mistake; and no line for the server, or for a member of the group. Each says
  what does not work until it is repaired, the connection or the lease, and the command. Also that there is no user or group
  `upkeep-metrics`, a directory above the
  installed config that others can write, and an argument that is a program,
  which may have been meant as a second command, or a file that others can write. Also a
  step with one try right after a reboot. And a last step with the lease that
  does not look like a check: one without `retry`, the only one, and on a single a reboot. And a
  group without a `peer_check`, or with one that has no `{peer}` and so checks no
  member; `peer_check: []` says that there is none on purpose. And a `retry` that is too
  short for its `stable` or for the step's `timeout`, and a `remote_limit.window` that does not overlap with the
  window for reboots. The agent still runs local jobs, and says what it cannot do.
- **Every problem names the field,** such as
  `jobs.patch.steps[post-check].run`, what is wrong
  and what is expected, with the line for problems in the YAML itself. A
  program used in several commands is reported once.
- **YAML 1.1.** A deployment tool that reads YAML 1.1 takes `22:00` as a
  number and `on` as true. When `check-config` writes a command back, it quotes
  each part that could be read so.

So someone with access to Upkeep alone can start the jobs an agent has, see
status and output, and change schedules. They cannot run anything else, change a
script, take an agent out of its group or give the lease to two members of it at once. But
timing alone can do harm too: they can start a job at a bad moment, reboot all the
single agents on one night when their limits allow it, abort runs before their first step with
the lease, or let nothing run at all. What each agent allows is its `remote_limit`
and `reboot_limit`, and those are on the agent. A job without a `remote_limit` can be
started at any time, ten times an hour. So can the steps before the lease of one with a
`min_interval`, by a server that holds back the lease's messages.
A job that has not succeeded for days shows as an alert.

**Set up with files, scheduled and run from the web interface or the API**
([decision 18](decisions.md)):

| What | Where it is done | Who cannot |
|---|---|---|
| Installing the server and the agents, their keys, the list of machines | files on the machines | Nobody adds an agent from the web interface or the API |
| What a job does: its commands, checks, group and reboot limit | the agent's config | The API and the web interface can show it, never change it |
| When jobs run: schedules | the web interface, `upkeepctl` or the API, whichever suits | Viewers |
| Day to day: status, run now, abort, pause, quarantine, output | the web interface first; also the API and `upkeepctl` | |
| Resume a blocked job, take the lease for work by hand and end it, ignore the reboot limit | root on the machine | The Upkeep server never can |

**Upkeep does not know what writes those files.** Configuration management does,
or an editor. The web interface, the API and every message name the file and the problem,
never a tool.

**Upkeep comes as three packages,** `.rpm` and `.deb`, each named after its program
([decision 48](decisions.md)): `upkeep-agent`; `upkeep-server`, which requires `upkeepctl`; and `upkeepctl`.
The first two have their services, and make their users. `upkeep-agent` also has `upkeep-connect` and `upkeep-metrics`, which
nobody types: they are in `/usr/libexec/upkeep-agent/` ([decision 80](decisions.md)).

- Installing starts and enables nothing, also in an image whose first boot sets every
  service as systemd's presets say. The config and the key come first.
- An upgrade restarts what runs, the agent together with `upkeep-connect`. The
  command of a job that is running carries on, also when that job is what
  upgrades the agent. The metrics' sockets stay open: what changed in their units
  counts from the next boot, or once root restarts them. Only one whose address
  changed is restarted, as systemd has closed it already.
- A config that the new version cannot use does not fail the package, which says
  what is wrong. The agent does not run then, so in a group nobody goes down.
- `upkeep-agent` cannot be removed while the command of a job runs: nothing would
  write down how it ended. Nor in the middle of a run, as between two tries of a check, or while the
  machine has its group's lease: no other member gets that before this agent says that it is over. It is
  refused too when systemd does not say whether a command runs. The agent is stopped first, so that no job
  begins meanwhile, and started again if the removal is refused then. An agent that is stopped already can be removed: whoever
  stopped it knows.
- Removing one leaves `/etc/upkeep`, `/var/lib/upkeep`, `/var/lib/upkeep-server`
  and the users, also when it is purged.
- `/etc/upkeep` has the mode 0755, and an `.rpm` sets that again on each upgrade.
- A unit in `/etc/systemd/system` is used in place of a package's, and the
  package says so. `upkeep-agent status` watches the one that systemd uses for the
  agent, and the places that come before it.

**Schedules** live on the Upkeep server, as one document with a revision
number ([decision 44](decisions.md)). Every change, from anywhere, makes a new
revision and is logged with who, why and what changed.

- A change names the revision it started from, and is refused if the document
  has changed since. So the web interface, `upkeepctl` and other programs never silently
  overwrite each other. The web interface tries again by itself when the other change
  was to another schedule.
- The API is the only way in, and the web interface and `upkeepctl` are its clients. The
  server reads no file with schedules, and a new server has none.
- A paused schedule stays paused when it is changed. A removed one's pause and
  block go with it, and so a rename, which removes one and adds another, starts
  the new one without them.

```json
{
  "revision": 7,
  "schedules": [
    {
      "name": "lb-nightly",
      "job": "patch",
      "targets": ["group:lb", "ci01.infra.example.com"],
      "days": ["mon", "tue", "wed", "thu", "fri"],
      "window": "02:00-05:00",
      "at_once": 1,
      "wait": "10m",
      "stop_on_failure": true
    }
  ]
}
```

- `targets`: agents, and groups as `group:NAME`, in the order they go in. A
  group is its members, in the order of `members`, as its agents last said. Each
  member has to say itself that it is in the group, with the same members as the
  others: otherwise a change that names it is refused, and a run skips it and
  says who says what. Each agent goes once.
- `days`: `mon` to `sun`; left out, every day.
- `at` (such as `"02:00"`) or `window` (such as `"22:00-02:00"`), one of them.
- `at_once`: how many agents may run at once, 1 if left out, at most 100. Whatever it
  says, in a group the next agent waits until the previous one's turn has ended: otherwise the lease
  would defer it, and a deferred agent is not asked again in that run. A lost turn has ended too, so if the
  schedule continues if an agent fails, two may run. An agent's group is here the one
  that the schedule names, or for an agent that it names by itself the one that it is in. An agent that says it is in
  a group whose members do not have it, waits for none of them, and none of them for it. Nor does an agent wait for one that only names
  it: what others say of an agent counts only if it is quarantined, or the server has nothing of its config.
- `wait`: from one agent's end to the next one's start, at most 24 hours. With
  `at_once` above 1 each of the places waits by itself, and two members of one
  group always have the wait between them.
- `stop_on_failure`: filled in when it is left out ([decision 23](decisions.md)).

Beside `schedules` the document may have `freezes` ([decision 75](decisions.md)): whole days on which no schedule
starts anything by itself, at most 100 of at most 366 days, such as
`{"from": "2026-12-23", "to": "2027-01-03", "reason": "Christmas"}`, both days included. A change without `freezes` is
refused while there is one. One that is over is not shown any more, and
the next change drops it, also from the database. In a change it is left out with a warning that says which day it is by the server's clock.
A change that removes a freeze says which of its days another one keeps, and one that freezes today which runs it ends, with the agents that they skip then.

A change is refused with each problem at its schedule, such as "schedule 2
(ldap): targets has group ldap, and the members of group ldap do not agree on who
is in it". What an agent will likely refuse at its turn is a warning, and saved
all the same: an agent without the job, one whose job only root may start, a
time outside its `remote_limit` by its own clock, a `min_interval` longer than
the time between two starts, an agent that has not said what it has, one that says
it is in the group and that none of its members names, and an agent
in two schedules of the same job. So is a start in the very minute that an
agent's `remote_limit` opens ([decision 45](decisions.md)): the server starts on
the second, and an agent whose clock is a moment behind is still in the minute
before, and refuses.

**When a schedule runs.** On chosen days of the week, in the Upkeep server's
time zone, and either

- **at an exact time**, such as 02:00: it starts then, and goes on until every
  agent has had its turn; or
- **in a time window**, such as 01:00–02:00: it starts when the window opens,
  and no agent starts after it closes. Those that are left are skipped. A
  window may cross midnight.

An agent whose `remote_limit` does not let the job start at its turn refuses it, and the
schedule run says why. It is not tried again in that run.

A start that was missed, because the server was down or the schedule blocked,
is not made up. Nor is one that somebody had it not make, by a pause or a skip,
which is not a missed one. After a restart the server looks back a week for the last one. It
writes a run down before it asks any agent. While it cannot, it starts nothing, says
so in its log, and tries again every ten seconds as long as the start is not too late.
An exact time counts for a minute after it, and a window's start
until it closes, also when the server starts again in that time. One run of a
schedule goes on at a time: a start while it does is missed too. The last
missed start is kept with why, and `upkeepctl schedules` shows it. On the night
the clocks go forward, a time that the night does not have is the end of the gap,
such as 03:00 for 02:30, and a window that lies in it is missed. A run keeps the settings it started
with, and its agents are the targets as they were then.

**If the server's clock is set** while it runs, it notices within half a minute.
Set back, a start that the schedule has made is not made again, and the next one
is worked out anew. A run whose window is not open any more starts nobody until
it opens again, and ends if that is more than a day away. The window is looked
at right before each request, so one that had to wait does not go out after it.

Each agent's turn ends with its run's result, or as **skipped**, when it is not
connected, somebody paused or quarantined it or paused the job on it, or the run stopped or its window closed before its turn; **refused**,
when the agent said no; or **lost**. A lost agent was away for longer than its
`boot_timeout` while its run went on, or its answer to the request did not come.
The server cannot tell a reboot that does not come back from a cut network, so it
waits as long as the agent would, and lost counts as a failure. A run that
ended is **succeeded** if every agent passed, **failed** if one failed,
**stopped** if a person stopped it, and **incomplete** if some were skipped or
refused, or a group could not be expanded. The wait follows a run: after an agent
that refused or was not asked, the next starts at once.

**When the Upkeep server restarts** during a run, it follows the agents whose
runs it had started to their end, and they count. One that it was asking then
may have started the job, and is lost. It starts no other agent in that run.

**Run now** starts a run at once, outside the days and the window. In a pause or a
freeze it does so only if the request names that ([decision 94](decisions.md)), and while
the schedule is blocked it does not. The agent's job log says "asked for by the Upkeep
server, for schedule lb-nightly", or "schedule lb-nightly, run now by ann", for
"schedule lb-nightly #12".

**What a person can change about the next starts** ([decision 74](decisions.md)), each with a reason, and
each by the server's clock:

- **A pause may have an end,** a schedule's and an agent's. A schedule's is for the starts before that, whenever the server
  looks at them, so none of them is made up. One at the end is made. A block stays when a pause ends. An agent's is for
  its turns before that, also in a run that began earlier: one that comes later is made. Whether a pause is over goes by the
  clock at each look, so a clock that was ahead for a moment does not end one.
- **One job can be paused on one agent** ([decision 95](decisions.md)): every schedule skips that job there, and goes on with the
  agent's other jobs and with its other agents. A pause of a schedule, of an agent and of a job on it, and a freeze, stand beside each other, and the end of one
  ends no other. Only a person who resumes an agent that is paused ends the pauses of its jobs with it. A pause that ends by
  its own time does not.
- **The next start can be skipped,** one at a time. The request names the start, and is refused if that is not the
  next one any more. It can be undone until then. A change of the days or times after which it is not a start any more
  drops the skip, and says so. When the server's zone changes, the skip stays with the start at that time by its clock.
- **A run at a time of one's own,** one for each schedule, as *Run now* at that time: "schedule lb-nightly, asked for by
  ann". It passes a pause or a freeze that is there when somebody asks for it only if they name that. A pause over its time that was made after it was asked for stops it, and so does a failure of the schedule's job that blocks it after that, a freeze of that day, or a run that still goes on. It
  counts for a minute, like an exact time, and is tried again in that minute if it cannot be written down. When it is not made, that is a missed start, with `by` for who had
  asked, and Activity has an alert. A change of the schedule's job drops it, and says so, as the person asked for another job; so does removing the schedule.

**In a freeze** no schedule makes a start of its own, which is not a missed one, and `next` is the first one after it. `frozen` is there until it is over,
and then Activity has an entry. A run that a schedule
started by itself ends when the freeze begins, as when its window closes: agents that run finish, and those that wait are skipped. So of
a window over midnight the part before the freeze is used. A run that a person started ends then too, unless they named the freeze when they asked for it.

A schedule can **wait between two agents**, such as 10 minutes from when one has ended
until the next starts. That is for what a check cannot see, such as memory that fills
up, and gives a person the time to stop the run. It is the server's, so no
safety rests on it: what the next member goes by is the job's last step with the lease.

**When an agent fails** ([decision 23](decisions.md)), the schedule stops,
unless it is set to continue. Stopping is the default for a job with a step that
needs the lease; for others, such as a backup, continuing is. Agents that
already run finish, the rest of that run is skipped, and the schedule is
**blocked**: it keeps its settings but starts no run. That ends once
the job has succeeded on every agent that failed, resumed or in a new run, when a person
resumes the schedule anyway, or when a change gives it another job, takes those agents out, or has it
continue if an agent fails. It starts then at its next time, and not at once. Nothing to do and
reboot pending are not enough: they do not say that the update is good for the next agent. A run that ended Failed or Blocked counts as a failure, and
so does a lost agent, such as one that is not back from its reboot within its
`boot_timeout`. Deferred, Refused and Aborted do not.
So paused means that a person stopped it, and blocked that a failure did. A
schedule can be both.

A run that failed **without changing the machine** only ends that run of the
schedule ([decision 92](decisions.md)): the rest is skipped, the schedule is not
blocked, and its next run tries again. That is a run that ended Failed, of which
the agent said with its end that it did not change the machine, as for the last
change in the list of agents, and of a job that has a step with the lease on that
agent, by the config that the server has of it, with which the run also began.
Mostly it failed at a pre-check. A run whose steps with the lease had nothing to
do, and that failed after them, is one too. An end that does not say whether the
machine was changed blocks. The agent's turn and the server's log say that the
failure does not block the schedule. A job without such a step changes nothing as the agent counts it, so
its failure blocks a schedule that is set to stop.

A person can also stop one run of a schedule: agents that run finish, and no
other starts. After that, a person can have the server wait no more for the agents that
still run, as when one never says that its run has ended: each is lost, which
counts as a failure, and its run goes on on the machine. That is another request, so
that nobody does it by stopping the same run twice. Removing a schedule
stops its run as a person's stop does, and `upkeepctl schedules` shows the run
until it ends.

The success of a run that began before the one that failed clears nothing: an agent can hand in
an end late. Neither does that of an `upkeep unblock` of version 0.1.0, which only checked the machine.

**Schedules and groups are kept apart.** A schedule decides when. A group
decides who may be down together. If ldap01 and ldap02 end up in schedules
that run at once, nothing breaks: the lease still lets only one of them go.
A mistake on the Upkeep server can start a job at a bad time. It cannot give two
members of a group the lease at once.

## Groups and leases

The group block is identical on every member, written from one place for all
of them:

```yaml
group:
  name: ldap
  members:
    - ldap01.infra.example.com
    - ldap02.infra.example.com
  peer_check: [...]              # run directly against every other member
  shared_check: [...]            # the service as clients see it
```

- `agent_name` comes from the deployment's list of machines, not from `hostname -f`. The
  agent refuses to start if its name is not in `members` exactly once, and
  uses no key that was made for any other name.
- Every lease message has a hash of the sender's `group` block and of the keys by which it knows the members. If someone
  changes either on one member, it and the others say no to each other, so
  no member goes down until they agree again. The alert
  `UpkeepMembersDisagree` says so, from the agents' metrics.

**What belongs in one group:** machines that must not be down together, whatever
runs on them. If Kubernetes nodes keep their disks in Ceph, and a node of each
cannot be down at once, all of them are one group. Two groups whose scripts check
each other do not do that: both can look at the same moment, see that all is well,
and go.

**Every other member must agree before a member gets the lease** ([decision 31](decisions.md)). No
machine keeps it for the others.

1. The agent writes down that it wants the lease. From then on it says no to
   everybody else.
2. It asks every other member, through the Upkeep server.
3. A member says yes only if it neither has the lease nor wants it, and knows of
   no other member's lease that may still be on. It first writes down whom it says
   yes to. Any other says no, and why.
4. With a yes from every other member, the agent has the lease.
5. It runs the peer checks and the shared checks, one after the other. If one fails,
   the lease is over at once, and the run is Deferred: nothing was changed with it. If the first
   step cannot start within a minute after them, they run again.
6. After the last step with the lease the agent writes down that its lease is over, and tells
   the others.

What follows from that:

- **No message can strand the lease.** If the last one is lost, as when the Upkeep
  server is down, the run has ended all the same. A member that has noted a lease
  asks the machine that had it, when it connects and then every five minutes, until
  it hears that it is over.
- **Every member has to answer.** If one is off, nobody gets the lease. That is
  right, because a member is down already. So a machine that is down or blocked
  holds up its group until somebody has looked at it.
- **Nobody else can end a lease:** no other machine, not the Upkeep server, and no
  timer. Only the machine that has it can, after its last step with the lease.
- **A no ends the asking at once,** when the other member has the lease, or asks for
  it too and comes first in `members`. The order means nothing else.
- **Silence is waited for, up to a minute,** because a member may just be restarting
  its agent. Then the run is Deferred, and says who did not answer. If this machine
  noted that one of them has the lease, it says that too, since when and for what:
  that one may be down in the middle of its run, and not gone for good. Then it
  says to bring that one back and look at it. Only if it will never come back:
  forget its lease on every member that is left, then take it out of the group. If
  this machine has no connection to the Upkeep server itself, it says that
  instead. A job that needs the lease is not even started then.
- **Asking and checking do not count as being held up** ([decision 28](decisions.md)):
  what the steps before found is at most that much older. An abort is taken at any
  moment of it, and stops the check that runs.
- **If the agent restarts meanwhile,** it waits for the check that was running, asks
  again, and runs all the checks again.

**What each machine writes down** is in `/var/lib/upkeep/lease.json`: the lease
that it has or wants, who said yes to it, the IDs of its last ones that are over, and for each other
member the last lease that it said yes to, until it hears that this is over. It is
written before anything is sent, to a temporary file, with fsync and a rename. If
it cannot be written, nothing has happened, and nothing is sent. So a member with a
full disk holds up its group, and `upkeep-agent status` on it says so.

It is also written before the first command with the lease runs. A lease is only over
once the run's own file says so, and after a resumed run once `agent.json` says that the
agent is not blocked any more. So wherever the agent stops in between, what is left says
that the machine may be down. When the agent starts, the two have to agree: if the
machine has a lease, and no run and no block explains it, or the run never ended well,
the agent is Blocked. If the agent is blocked and `lease.json` is gone, the machine says
no to everybody and asks for the lease again. A single does all this too, with nobody to
ask, so that it says no if somebody puts it in a group while it is down.

**A machine that has lost its files.** If ldap01 is rebuilt or restored from a
backup while it has the lease, it does not know that any more, and may be half
changed. ldap02 does know, and asks about that lease within five minutes after ldap01
is back. Then ldap01 asks for the lease again and is Blocked. Somebody looks at
ldap01, and has the job go on there with `upkeep-agent resume --from-step`. Until then nobody else gets
the lease, because ldap02 says yes to nobody, and neither does ldap01.

It also happens if the lease was over already and ldap02 had not heard that yet. ldap01
cannot tell the two apart. So a hijacked Upkeep server that kept old questions can have
a machine that was rebuilt blocked, once for each of its old leases. That stops jobs,
and never takes two machines down.

**A lease of a job that ldap01 does not have.** The machine blocks for it all the same: the
job may have left the config since, or have another name now. But a member that somebody has broken
into can make up as many leases as it likes ([decision 88](decisions.md)). So a job that the config has, with
a step that needs the lease, blocks the agent once, and so do all other leases together, however many they are.
The first of those stays, and the block also names the last one that each other member told of, five at most, as one of them
may be real. The log has all. As there is no job to go on with, root ends that block on the machine itself, with its own name,
once they have looked at it:

```sh
sudo upkeep-agent lease forget ldap01.infra.example.com
```

Until then the machine keeps the lease, also over a boot. `upkeep-agent status` and
the web interface say which member told of it, if one did, and give this command. It ends the lease first and then the block, so
if one of the two cannot be written down, the block is still there. It ends nothing else: not
the block of a job that can be resumed, not a lease that root took, and it is refused while a job runs. If the
job is put back into the config, it is a block like any other, and `upkeep-agent resume` goes on with it. An `agent.json`
with many such blocks, as 0.1.0 wrote them, has one after the agent's next start.

#### After a boot

A machine's files may be from a backup of a moment when it had the lease, and others may
have had the lease since. So after a boot it is not sure of a lease any more, whatever it
was for. It says no to everybody, as before, and asks every member for the lease again:

- **Everybody says yes.** It has the lease, and the run goes on. That takes a moment.
- **Another member has it.** The agent is Blocked and says who. Somebody looks at both.
- **Nobody has it, and somebody does not answer within a minute.** The run goes on all the
  same if the machine was back within `boot_timeout`, so an Upkeep server that is down
  does not keep a patched node out of service. It goes on asking meanwhile, and starts no
  other command once it hears that another member has the lease. A member whose group
  block is another does not say that, so it counts as one that does not answer. If the
  machine was away for longer, or its clock is behind what it was before the boot, the
  run waits for the answers for up to `boot_timeout` more, and is Blocked without them.
- **A member knows of a third one's lease that may still be on.** That one may be down
  now. The run waits for up to `boot_timeout` more, and is Blocked if that lease is not
  over by then.

It asks with a new ID, so a yes from before the boot does not count, and names the old one
too. A member that has noted the old lease puts the new one in its place. The old one
is not over before the new one is: until then, such a note may be all that is left if
the machine loses its files, and a machine that was taken out of the group has nobody
else to wait for ([decision 43](decisions.md)).

After a boot that the agent did not ask for, the agent is Blocked anyway if a run had the
lease. So it is if the machine only wanted the lease when it went down: it may be a
backup from that moment.

**What it relies on.** While these hold, two members that have the same group block never
have the lease at the same time:

1. A message is from the machine that signed it.
2. From when a machine asks for the lease until that is over, no second member loses
   its files or gets older ones back. So if several members are restored from a
   backup, pause their schedules, and look at each before the next job runs.
3. A machine that gets older files back boots when it does, and has another boot ID
   then. Putting a virtual machine back to a snapshot with its memory goes unnoticed,
   and so does restoring a container that has the boot ID of its host.
4. A member that is taken out has no lease then, as [Changing a group](#changing-a-group)
   says. `check-config` refuses a config that takes out a member whose lease this machine
   said yes to, and an agent that has one all the same does not use the lease until it
   hears that that lease is over, or root forgets it ([decision 43](decisions.md)).
5. Nobody restores a machine, within `boot_timeout`, from a backup of the moment when
   the agent rebooted it. Nothing tells that boot from the one that the agent asked for.
   An older backup of such a moment counts as that too if the machine's clock is behind when
   it boots, so that the reboot seems to have been a short one: the clock is all that
   says how old the files are. It only matters while another member has the lease and
   nobody who knows that answers.

**A member that comes in** may have the lease of the group that it was in.
`lease.json` says who said yes to a lease. An agent that starts with a member in
its group that is not among them is not sure of its lease, as after a boot: it says no
to everybody, and asks that member too. The lease keeps its ID, and the yes of the
others counts ([decision 58](decisions.md)).

Messages may be lost, late, doubled or in any order, because the Upkeep server
passes them on, and that may be in somebody else's hands. The tests try every order
of events for two and three members that ask once or twice, with the code that the
agent runs (`internal/lease`): also with one that boots, that loses its files or that
gets older ones back at any moment, and with one that joins, alone before or from another
group with that one's lease. They also check that from every one of those moments a
member can get the lease again.

Another test (`internal/jobs`) has three whole agents run jobs at random: with a server
that loses, delays, doubles and repeats their messages, scripts that fail, full disks,
agents that stop between two writes, machines that go down, one that is restored, and
root who takes the lease by hand. No two are ever down at once, and in the end each of
them gets the lease.

The container trial (`make trial`) does the same with the real programs, installed from the packages
in containers with systemd: the Upkeep server and a group of three, whose job stops a
service and starts it again. It kills members and shuts them down, restores them from
older copies of their disks, cuts them off from the server and from each other, and
kills their agents and the server: each case of this chapter once, and then at random.
The job's scripts write to a file outside the machines when a member goes down and when
its last step has passed, and each machine when it boots and shuts down. After each
of those acts the trial reads that file: no two members were down at once, and no
machine rebooted unless it was down. It keeps to what the lease relies on, above.

The lease cannot know everything. It is only as good as:

- **The marks.** A step that takes the machine down and says `lease: false` asks
  nobody.
- **The checks.** Upkeep only knows that a machine is healthy from the checks you
  wrote.
- **The people.** Whoever works on a member by hand takes the lease first.

### Working on a member by hand

`sudo upkeep-agent lease take` gets the lease as a job does, with the peer and shared
checks, and says why if it cannot ([decision 33](decisions.md)). It is a run like any
other, such as "lease #3": one at a time, in the job log with who asked, and
`upkeep-agent abort` stops it. If the agent is blocked, the machine has the lease already, and
keeps it until a resumed run has passed, unless it has booted since: then `upkeep-agent lease` says
whether it still has it.

- **The machine has it** until `sudo upkeep-agent lease release`. Every job that needs the
  lease is refused on it meanwhile, and Deferred on the other members: "ldap01 has it
  since 14:02, to work on it by hand, asked for by ann as root".
- **After a reboot** it asks for the lease again, as [every machine does](#after-a-boot).
  Do not go on before `sudo upkeep-agent lease` says that it has it: the machine may have been
  restored, and another one may have the lease by now. Until it has heard from all,
  it says that it is not sure, and who has not answered.
- **The release** runs the shared checks first. If one fails, the machine keeps the
  lease, and the command ends with exit code 1. No job ran, so the agent has no check of its own for the machine.
- **If the machine goes down while it takes or ends the lease,** it keeps it, and root
  releases it later. Nothing is blocked. If the machine has no record that the checks of
  the other members passed, `upkeep-agent lease` and the agent's page say so: release it and take it again before you go on.
- **If the machine is rebuilt or restored meanwhile,** it hears of that lease from the
  others, and only `upkeep-agent lease release` ends it then too. No run's end does, also not
  that of a later `upkeep-agent lease take` with the same number.
- **If a job blocked the agent as well,** resume that first. The release is refused
  until then, because only the job's own steps say whether the machine is well.
- **If the machine is taken out of its group meanwhile,** root still has the lease, and
  no job that needs it runs there until `upkeep-agent lease release`. Its own config names no
  members then, so the release tells nobody: those that said yes to it wait until root
  forgets that lease on them, or it is put back in the group, and answers them.
- **If somebody forgets it,** an alert says that a member has had the lease for long.
- **`sudo upkeep-agent lease`** shows what this machine knows: whether it has the lease, since
  when and for what, and which leases of others it has noted. Who has it is in the web interface,
  from what each agent says about itself.

### Changing a group

- **Change it while no member has the lease,** and on all members in one go. The group's
  page and `sudo upkeep-agent lease` on each member say whether one has it. Until their blocks
  are the same they say no to each other, and no member goes down.
- **If a member has the lease all the same** when another comes in, its agent asks that
  one too ([decision 58](decisions.md)). If the new member has no lease, the run goes on,
  and nobody notices. If it has the lease of the group that it was in, as when two groups
  become one, neither is sure of its own any more. A run waits up to a minute for the others' word
  before its next command or reboot, and goes on if nobody says no. One that has started nothing with it
  is Deferred. One in the middle of its steps is Blocked before its next command, because
  two members of one group are down. Look at both. Neither says yes to the other, so on the one that is well
  run `sudo upkeep-agent resume --from-step` with the last step with the lease, and then resume the other.
- **A new member:** its agent first, then its name in `members`. From then on it has to
  answer, or nobody gets the lease.
- **A member that is gone for good:** if it had the lease, first run
  `sudo upkeep-agent lease forget <name>` on every member that is left. Then take it out
  of `members` there. Nobody gets the lease until then. In a group of two, take
  the whole group block out of the one that is left. It is a single then, without peer
  and shared checks. Put the block back when the other is there again. `lease.json`
  stays as it is.
- **A config that takes out a member whose lease this machine said yes to** is refused
  by `check-config` ([decision 43](decisions.md)): that member may be down in the
  middle of its run, and the agent cannot tell. The refusal names it, since when it has
  had the lease, for what, and the command to run. An agent that gets such a config
  all the same, as by hand, starts with it. Until it hears that the lease is over, or
  root forgets it, it runs no job that needs the lease, also as a single, and says no
  to every member that asks. A blocked run goes on only at the last step with the lease, by its name.
  `upkeep-agent status`, `upkeep-agent lease` and the journal say why.
  It asks that machine every five minutes, as it asks a member, and that one says when
  its lease is over if it still has this machine among its members. If that one is not
  in the Upkeep server's list of machines any more, the server drops those questions, and
  logs a warning that names this machine, until root forgets the lease. Put back in the
  group, it counts like any other member.
- **Forgetting the lease of a member that is still in the group** ends this machine's
  note only. That member is asked all the same, so nobody gets the lease while it
  does not answer.
- **A member that still runs** is only taken out, or put in another group, while it has
  no lease: the others do not ask it any more.
- **A member that is renamed** is taken out under its old name, which never answers
  again, and comes in under the new one. Rename it while it has no lease.
- **A single that joins while a run has the machine down** says no to the others until
  that run has ended, and asks them for the lease that it has. The run goes on
  meanwhile. If another member has the lease, both are down already, and both are
  Blocked before their next command. If the single is rebuilt or restored at that
  moment, nobody knows of its lease.
- **A single's job may end with a reboot, a member's may not.** A run that began with such a
  job, on a machine that is in a group by now, is Deferred before its first
  command with the lease. If it has the lease already, it goes on to its last step
  with the lease and is Blocked there, as nothing checked the machine. `upkeep-agent resume` then
  goes on with the job that the config has now ([decision 55](decisions.md)).
- The peer and shared checks, and the members they look at, are those of the config
  that the agent has when they run, also in a run that began before. If the agent
  restarts with other shared checks during the last step with the lease, that starts again, and the
  times that it had passed do not count.

### What stops what

Agents never connect to each other. Lease messages travel over the streams
that are already open, and the Upkeep server only routes them. Peer checks do
reach the peers' services directly, such as LDAP or HAProxy, on those
services' own ports.

| Scenario | What stops it |
|---|---|
| The Upkeep server asks ldap01 and ldap02 to reboot at once | Each needs the other's yes, and neither says yes while it wants the lease itself |
| The same request arrives twice | The agent knows its sequence number, also after a restart, answers the same as the first time, and starts nothing |
| ldap02 has the lease and never comes back | It does not answer, so nobody gets the lease until root on the others forgets that lease and takes ldap02 out of `members` |
| ldap02 is restored from last night's backup while it has the lease | ldap01 has noted that lease. It says yes to nobody, and ldap02 is blocked until somebody has looked |
| In the same change, ldap03 joins and asks for the lease | ldap01 says no to it as well, for the same reason |
| ldap03 comes into the group with the lease of the group that it was in, while ldap01 has the lease | Neither has the other's yes, so neither is sure of its lease. Each asks, hears that the other has one, and does not go on |
| ldap02 is restored from a backup of when it had the lease, while ldap01 has it | ldap02 asks for it again after the boot, hears that ldap01 has it, and is blocked |
| The agent program crashes in the middle of a run | `lease.json` still says that it has the lease, and the command carries on in its unit |
| The agent program stands still | It tells systemd every 2.5 minutes that it goes on, as long as it gets its own locks. After 10 minutes without that, systemd ends it and starts it again. The command carries on in its unit |
| The Upkeep server goes down in the middle of a run | The run goes on to its end, and its lease is over. Nobody gets the next one until the server is back |
| A hijacked Upkeep server forges a yes | Each member checks the signature by the keys in its own list of machines, which only root there can write |
| It keeps an old yes and sends it again | A yes names the one lease that it is for, by a random ID that is never used again |

## What keeps it safe

1. **Jobs by name only.** The Upkeep server can pick a job the agent's config
   has, and nothing else. Scripts, checks and the agent itself come from
   the deployment. A hijacked Upkeep server can at worst start those jobs, when and as often
   as each job's `remote_limit` lets it. Without one that is at any time, also at a bad
   moment, ten times an hour.
2. **The agent's config decides.** Its jobs, its group and its peers come
   from the deployment, so the Upkeep server cannot split a group into singles. Whoever
   has the deployment, or anything else that writes these files as root, has every machine.
   Upkeep does not protect against that. It only keeps the part that is always on
   from having the same power.
3. **Checks run on the agent,** against its peers' services directly, never
   through the Upkeep server.
4. **The agent only connects out,** from a process that is not root. The only port on its
   machine is the one for Prometheus, if somebody enables it, where the metrics can be
   read and nothing asked. No password is shared between machines.
5. **Each machine has its own key,** which it makes itself, or which its owner makes and keeps for it ([decision 91](decisions.md)). Whose key is which stands in a file on each machine that needs to know, and the Upkeep server
   can write none of them. So it cannot create an identity or claim to be ldap02.
6. **Every member protects itself.** A machine goes down only with a yes from each
   other member, signed with that member's key, which only root there can read, or whoever can read the secret store that has it, and checked
   against this member's own list and `members`. The Upkeep server passes messages on and cannot
   make one up, and no member can say yes for another.
7. **Requests cannot be replayed.** Each comes on the agent's own stream, and carries the
   agent's boot ID and a sequence number. Each lease has a random ID, which every message about it
   names.
8. **A local reboot limit** on each agent, so nobody can reboot it over and
   over.
9. **An audit log on both sides.** The Upkeep server records who asked for
   what, and why. The agent records every job it ran in the systemd journal, with
   the run, the job and the result as fields ([decision 20](decisions.md)), and who
   asked: for root on the machine what the kernel says, and for the rest what the
   Upkeep server says.

**What a stolen key can do.** Whoever was root on one member may have its key.
With it they can connect as that member while it is down, and say yes for it. Then
only the peer checks keep one more from going down. They can also keep the group from
getting the lease, and have the other members blocked, by asking about leases that
never were. They cannot say yes for a third, call the API or pose as the server. No key ends by itself, so nothing but another key for that machine ends this: see
[Putting a machine out](#putting-a-machine-out). A key that nobody knows to be stolen works until then. Whoever can read a store in which the owner keeps keys has each
of them.

**What the server's key can do.** Whoever has it, and can answer at the server's address, is the server for every agent whose list has it: they can start the jobs that each allows, as a hijacked server can. So its copy is
kept like a password, and after a break-in its line goes from every agent.

**What the output gives away.** Upkeep cannot know whether a script prints a password.
The output of every job, for a year, and every agent's config, also the older ones that runs began with, are on the Upkeep server,
for whoever gets into it. So a script reads its secrets from a file that only root can
read, and never prints them.

## When something fails

- **The Upkeep server is down.** No schedule starts anything. Root can still start
  jobs on a machine, but in a group none that needs the lease. A running job finishes,
  a rebooted agent carries on by itself, and output is spooled until the
  server is back. Alerts still fire, because Prometheus asks each machine itself.
  A run that has the lease ends as usual, and then the lease is over. Nobody gets
  the next one until the server is back.
- **An agent loses its connection.** The web interface shows it as lost at once. A
  reboot that the agent asked for shows as down until `boot_timeout` has passed
  since it said so, if that got out before the network went, and as lost
  after that. The job carries on, and its output arrives when it reconnects.
- **The agent itself restarts mid-job.** The command keeps running in its
  own unit. The agent finds it again when it starts, and carries on.
- **A machine does not come back.** It answers nobody, so no other member goes
  down too. An alert says after 20 minutes that Prometheus gets no answer there, and if it had the lease, the
  others alert after 4 hours that they wait for that to end. If it is gone for good,
  forget its lease on the others, then take it out of the group: see
  [Changing a group](#changing-a-group).
- **A machine is rebuilt.** It makes a new key, and its new line takes the place of the old one on the server's machine and on
  each member of its group, whose agents are restarted. With its key from a secret store it has that key again, and another one is made with `upkeepctl key` and put into the store before the deployment tool runs again, because its next run puts the store's key back ([decision 91](decisions.md)). If it had the lease
  when it was lost, it is blocked within minutes after it is back, until somebody has
  looked: see [Groups and leases](#groups-and-leases). Its runs count from 1 again, and
  the older ones are kept as `patch #1.1`: see [Two runs of one name](#jobs-and-steps).

## One Upkeep server

There is one Upkeep server. Who may be down together does not depend on it: jobs,
groups and keys come from the deployment, leases live on the members, and alerts come from
the agents. When it is down, jobs wait and nothing breaks. It runs its own
`patch` job like any single agent, in its own schedule.

If Upkeep ever needs HA, it will be three nodes with a quorum store (etcd or
Raft), never two. Two nodes cannot tell a dead peer from a cut network.

Its config is `/etc/upkeep/server.yaml`, read as strictly as the agent's.
`upkeep-server check-config` checks it. So far it has:

```yaml
version: 1
name: upkeep01.infra.example.com    # the server's name, as in its line in the
                                    # agents' lists of machines
listen: ":8443"                     # where agents connect: an IP address, or
                                    # none for all, and a port
people:                             # the port for people; without it, none
  listen: ":9443"                   # this unless it says otherwise (decision 78)
  tls:                              # a certificate that browsers can check, and
                                    # its key; without it, the server makes
                                    # one of its own key, which upkeepctl
                                    # knows by the key's hash
    cert: /etc/upkeep/people.pem    # root's, 0644; read again when it changes
    key: /etc/upkeep/people.key     # the server's user's, readable by it only
  tokens:                           # API tokens, by the SHA-256 of each
    - name: ann-laptop              # who has it, as the log says it
      role: operator                # viewer, operator or admin
      sha256: "<what upkeepctl token prints>"
      expires: "2027-06-30"         # it works until the day before, in UTC
  sign_in:                          # the sign-in to the web interface; without it, nobody can
    issuer: https://auth.example.com          # the OIDC provider, as it names
                                              # itself, to the last slash
    client_id: upkeep
    client_secret_file: /etc/upkeep/sign-in.secret  # this unless it says
                                              # otherwise; the server's user's,
                                              # only it may read it
    url: https://upkeep.example.com:9443      # the web interface, as browsers reach it;
                                              # its port may be a proxy's
    groups_claim: groups                      # this unless it says otherwise
    roles:                                    # the groups that give each role
      viewer: [staff]
      operator: [ops]
      admin: [sysadmins]
```

Who may connect is in [the list of machines](#keys-and-the-list-of-machines). The tokens and the sign-in are read when the server starts; the
people port's certificate, `people.tls`, again when its files change. The server checks the OIDC
provider's certificate with the system's CAs. The server keeps
its data in `/var/lib/upkeep-server/upkeep.db`, a SQLite database that its own user
owns ([decision 42](decisions.md)).

**Backing it up** ([decision 53](decisions.md)). Without the database the
schedules are gone, who is paused or quarantined, and all runs and their output.
Everything else is files that the deployment writes, the list of machines among them, and the server's key, which has [a copy of its own](#keys-and-the-list-of-machines). The agents, the leases and what is
safe do not depend on it.

- `upkeep-server backup FILE` writes a copy, also while the server runs. It is of one
  moment and checked, and replaces an older `FILE` only once it is whole. Only its owner
  can read it, and nobody else should: it has a year of output. The server's machine
  needs as much free space in `/var/lib/upkeep-server` as the database has, and as much
  again where `FILE` is. `server.key` and the list of machines are not in it, and `backup` says so.
- `upkeep-server restore FILE` puts a copy in place, while the server is stopped, and keeps
  what was there beside it as `upkeep.db.old-DATE-TIME`, such as `upkeep.db.old-20261222-153000`.
  No restore replaces or deletes what an earlier one kept: after the wrong copy and then the right one, the
  first one kept is what the server had. Each is as large as the database was, so `restore` says how
  large, and how to delete it. The server and a restore each lock the data directory,
  so neither works beside the other. A restore that is cut off anywhere leaves a database that
  the server starts with. A copy that is broken, cut short, from another format, or has
  schedules or quarantines that this version does not understand, is refused, and nothing changes.
- `-` as `FILE` is stdout or stdin. As root, both work on the database as the user
  `upkeep-server`, never as root. Root takes only a `FILE` in a directory that nobody
  else can write, such as `/root` or `/var/backups`; for any other, use `-`.
- **To undo a restore,** put the old one back: `upkeep-server restore
  /var/lib/upkeep-server/upkeep.db.old-DATE-TIME`. What is in that directory, the server's user
  opens, and not root.
- **After a restore, nothing starts by itself until somebody has looked.** Every schedule is
  paused, by `upkeep-server restore` where no person had paused it, and each is resumed by a
  person. Whoever was quarantined or paused in the database that was replaced still is, and so is
  whoever was in the copy. A schedule that was blocked there says so in its pause's reason. A pause of a schedule that had an end has none
  any more, and a run that was asked for at a time is not made. A start that somebody had it skip, in the copy or
  after it was made, is still skipped, also if somebody undid that after the copy, or of two the one that was asked for last. If the schedule has other times in the copy, its start nearest to that one is, within 12 hours.
  The restore names each. Of two pauses of an agent, or of the same job on it, the longer one counts. A freeze that only one of the copy and the replaced database has is named, as every change of the schedules after the copy is lost, and so is that the replaced one's cannot be read. The restore
  says all that, the Activity page has it, and so has the server's journal at its first start. If the
  database that was there is gone or cannot be read, nobody can know who was quarantined and which days were frozen after the copy
  was made, and the restore says that too: whoever is not in the list of machines stays out, as that is a file.
  If only some of it cannot be read, the rest still counts, and an agent of which it says something that
  this version does not understand is quarantined, with that as the reason. The keys that the agents had by both databases are kept, and one that
  a quarantine put out in either stays out. The restore names those that only the copy has as put out and that the list still had. Of two quarantines of an agent the one in the database that was replaced counts.
  A name that somebody got after the copy was made stays theirs ([decision 59](decisions.md)).
- What else happened since the copy is not there: runs that agents had handed in, and changes of the
  schedules. The server's journal still has all of it, if it is kept on disk.
- **The server makes a new database only where none has been.** If `upkeep.db` is empty, or is gone and its
  log, what a restore kept or half a backup is still there, it was lost: the server does not start, and says
  so, as a new one would let in everybody who was quarantined. When it does make one, its journal says so. A data directory
  that is empty altogether cannot be told from a first start.
- **A run that went on when the copy was made** has no end there, though its agent has handed
  it in since. At each connection the server says how many messages it has of each run
  without an end, and of each that a schedule waits for, as an `Ack`. An agent that has
  more sends the run again from its first message. One that does not run it and has no end
  of it says so, and the run is *lost*. An agent that stopped after a run and before it
  wrote its end for the server writes it when it starts, from the run's own record.
- **On another machine:** install the server, with the same `server.yaml`, list of machines and key; disable and stop the old one; back up there and restore
  here, which makes the data directory if the server has never run; point the name at
  the new machine; and resume the schedules.

**The people port** serves HTTPS with certificates that the server makes of [its two keys](#keys-and-the-list-of-machines), or the one that
`people.tls` names, TLS 1.3 alone, and asks nobody for a certificate. Each request has `Authorization: Bearer`
and an API token, or the session of somebody signed in to the web interface, which can change
things after a second factor ([decision 51](decisions.md)). A viewer can look, an operator can also run and
abort, pause agents and change schedules, and an admin can also quarantine an agent. Every action needs a reason, and the server's
log says which person or token asked, for what and why. A reason is one line of text, of at most 1024 bytes: one with a line break
or a character that cannot be shown is refused with a 400 that says where. The web interface is at `/`, its sign-in at
`/sign-in`, `/sign-in/done` and `/sign-out`.

**Its limits** ([decisions 46 and 90](decisions.md)). It speaks HTTP/1.1 only, so a connection has one request at a time, and that ends with it. It has 256 connections at once. At most half of them have not shown a good
token or session yet, and half of those are from one address. One too many does not wait: the
oldest that has shown nothing is closed, so strangers never keep out whoever has a good token or a session. From two
addresses or more they can keep others from signing in, for as long as they go on. Of one token or person,
32 connections keep their place, and the others give theirs to whoever comes. Whoever has
shown nothing gets 10 seconds for a request's body and a minute for the answer. One token or
person has 64 requests open at most. It asks for at most 300 changes at once, and then 120 a minute; and on one agent for 20
runs and aborts at once, and then 10 a minute. What is over that is not done, and the answer is a 429 that says so. The
schedules' own runs do not count. An API token shorter than 32 characters is never taken.

**Root's socket on the server's machine** is `/run/upkeep-server-root/server.sock` ([decision 79](decisions.md)), for root on the server's
machine alone: the server asks the kernel for the caller's user ID on every connection, and closes one of anybody else's, also
its own user's. It answers with the same API, without a token and also without `people` in `server.yaml`, but has no web interface and no
sign-in. Root has the role admin, needs a reason as everybody does, and has the same limits on changes. `upkeepctl` says who logged in, in the header `Upkeep-Login`, as the unit
hides other users' processes from the server. Without that header the answer is a 400. The record has "ann as root on the server's machine", or "root on the server's machine" without a
login. If the server cannot make the socket, it says so in its log and runs without it.

### The API

It is JSON:

| Request | What it does | Role |
|---|---|---|
| `GET /api/v1/me` | who asks, with which role, by what (`via`: `token`, `sign-in`, `upkeepctl` or `root`), until when (`until`, which root has none of), whether they can change anything now (`changes`), and whether they could after a second factor (`second_factor`) | viewer |
| `GET /api/v1/agents` | the agents: connected or not, and since when (`connected_since`), a status (quarantined, lost and since when, or `never_connected`, down and since when, blocked, config differs, running, reboot pending, paused, state unknown, runs unknown or online), who `paused` or `quarantined` it, when and why, and in `paused_jobs` that of each job that is paused on it, group, version and the names of its `jobs` as each last said, its `key` in the list of machines (the `hash`, `since` when it is there, and `out`, since when a quarantine has put it out; `before`, if it is the one from before the quarantine that goes on; `newer`, if an old list was put back: the `key` that the list had after it, and `until` when; `of`, if it is out because of a quarantine of another agent, whose key it was too: which one, and `first`, if the end of that one as a false alarm lets it in again; `also`, the other agents that the end of a false alarm lets in with this one), or that the list has none (`no_key`), and who said last that they are this agent and was refused (`refused`: when, from where and why), for about an hour, what runs now, when the schedules next start its jobs, by themselves or because somebody asked for a run at a time, or that they are paused or blocked, for one in a group when it was `last_out`, which is when it last ended the group's lease, and the last run: of each job's last run that passed, failed or was blocked, the newest that did not pass, or else the newest run that ended, and one in which root could not take the lease or give it back only while root has it, or the server does not know; `last_change`, the newest run that may have changed the machine, as its agent said, of the jobs that need the lease (`lease_jobs`), and `nothing_to_do`, the newest since that passed and does not count as a change, but in neither a run that was only to unblock the agent; and what it says of itself: the runs that block it, each with the `step` that failed, or with `then`, what to do if there is no run to resume, the reboot that waits, with the `window` in which it may come and its lease; for one that is not connected as it said last, at `said_at`; `state_unknown`, with why, when the server does not know what a connected agent says of itself; `runs_unknown`, with why, when the server cannot read its runs; `differs_in`, the group whose members' configs disagree, with `outside` if only this agent differs, as it says that it is in that group and none of its members names it. With `?job=NAME` only the agents whose config has that job, which the answer names as `job`: `last` is that job's newest run, `last_success` its newest that succeeded or had nothing to do, neither a run that was only to unblock the agent, `last_reboot` what became of the reboot that `last` left to do (`waits`, or `done` once the machine has rebooted; missing while the server does not know), `next` has only that job, and `last_change` and `nothing_to_do` are not there; `without` are the agents that do not have it, and `unknown` those whose config the server does not know. Also `list_problem`, `list_lines`, `refused` and `also_quarantined`, as in `GET /api/v1/server` | viewer |
| `GET /api/v1/runs` | the runs of all the agents together, 300 at once, the latest first by when they began, without their steps, at most 150 of one agent in 24 hours; with `?number=55` those that are a job's 55th, also `patch-55.1` | viewer |
| `GET /api/v1/activity` | what happened, 200 things at once, the latest first: runs by when they ended, or began if they go on, connections, alerts and what people did, also what an agent refused or did not answer, at most 50 runs and 50 connections of one agent in 24 hours. A run that passed in a schedule's run is under that one once that has ended, and left out, but with `?agent=` or `?result=`. `/runs` has each. `dropped` says of which kind and agent the server had more than it keeps, with the time since when it has all, for at most 20. Of one `?kind=` (`person`, `run`, `connection` or `alert`) or one `?agent=` | viewer |
| `GET /api/v1/server` | the server itself: its version, since when it runs, its time zone, how many agents are connected, until when the certificate of `people.tls` is good, what is wrong with its list of machines (`list_problem`, or `list_lines` for each line that is not right or has a key that is put out), and whom it refused in the last hour or so by names that are not in it, or without one (`refused`), and who is quarantined and is not in it (`also_quarantined`) | viewer |
| `GET /api/v1/groups` | the groups, with their members as most of them say; when they do not all agree on the members or on what they check on each other, what each member's config says; `keys_differ`, the members for whom they do not all have the same key; and `outside`, the agents that say they are in the group and that no other one that says so names. What a quarantined agent last said counts for no group | viewer |
| `GET /api/v1/agents/{agent}/runs` | an agent's runs, 200 at once, the latest first, each with who asked for it, how it ended, its steps with their times, when it got its group's lease and when it ended it (`lease_taken`, `lease_over`), and its scripts' `summary`; with `?job=NAME` those of that job, and with `?each=N` the last N of each job | viewer |
| `POST /api/v1/agents/{agent}/jobs/{job}/run` | ask the agent to run a job, `{"reason": "...", "despite": ["pause", "freeze"]}`, where `despite` names what the start may pass; answers with the run, and in `frozen` the freeze that there is, or why the agent refused. A 409 with a `despite` of its own says which names are missing, as somebody has paused the agent or the job on it, or there is a freeze: then the agent was not asked | operator |
| `POST /api/v1/agents/{agent}/runs/{run}/abort` | ask the agent to abort a run, `{"reason": "..."}` | operator |
| `GET /api/v1/agents/{agent}/runs/{run}/messages` | a run's events and output, one JSON object a line, from `?from=N`, or only the last N with `?last=N`; with `?follow=1` also those that come, until it ends | viewer |
| `GET /api/v1/agents/{agent}/runs/{run}` | a run, as the list has it, the runs of its job right before and after it, `older` and `newer`, and in `schedule_run` the `schedule` and the number `n` of the schedule's run that it was a turn of | viewer |
| `GET /api/v1/agents/{agent}/runs/{run}/facts` | a run's facts, each with the `step` that reported it, in the order of the run | viewer |
| `GET /api/v1/agents/{agent}/runs/{run}/config` | the config file that the run began with, and its `sha256`; the agent's last one in `now`, and in `passed` that of the last run of the job before it that passed, if this one ended and did not pass: each with its `file` if that is another one, or `why` it is not known | viewer |
| `GET /api/v1/agents/{agent}/facts` | the latest facts of each of the agent's jobs, each with the job, the run and the step that reported it, when, and `old` if a later run of the job passed without it | viewer |
| `GET /api/v1/agents/{agent}/jobs/{job}/facts/{key}` | what the job's runs reported as that fact, 200 runs at once, the latest first: in `values`, one for each step that reported it | viewer |
| `GET /api/v1/facts` | the latest facts of every agent, by job: their values in `agents`, and in `from` the run, when, and `old` | viewer |
| `GET /api/v1/find` | the latest 8 runs with `?q=` in their output, at most 3 of one agent, each with the first line that has it. `q` is 3 to 200 bytes, and a to z are found whatever their case. `cut` when two seconds, or half a second in one run, were not enough, and `back_to` how far back it came; a 429 while two others look | viewer |
| `POST /api/v1/agents/{agent}/pause`, `resume` | have the schedules skip the agent, `{"reason": "..."}`, also until a time by the server's clock, `"until": "2026-12-30 08:00"`, or include it again. The answer has in `jobs` its jobs that are paused on their own too, whose pauses `resume` has ended with the agent's | operator |
| `POST /api/v1/agents/{agent}/jobs/{job}/pause`, `resume` | the same of one job on the agent. A pause gets a 404 if the agent's config has no such job, and a 409 while the server knows no config of the agent. The answer has the agent's own pause in `agent`, which stays | operator |
| `POST /api/v1/agents/{agent}/quarantine`, `quarantine/end` | drop the agent's stream and refuse it, or end that. Also for one that has left the list of machines, if it was in it. The answer has in `also` the other agents that had the same key. The end can have the `key` that the person was shown, or `none`, and `"same_key": true` for the one from before; it answers with the `key` that it lets in and `since` when that one is there, or `no_key`. A 409 if the list has another key than the one shown, or an old one, or still has the one from before and nobody said that it is to count, or cannot be used | admin |
| `GET /api/v1/agents/{agent}/config` | what the agent last said of its config, with the file as it is on the machine | viewer |
| `GET /api/v1/schedules` | the schedules document with its `freezes`, the one that there is now (`frozen`), the server's time zone, what goes on with each schedule and since when (`going_since`), its `next` start by itself, after a pause that has an end and past one that is `skipped`, the freeze that there is now or that it goes past (`frozen`), the run that was asked for at a time (`once`, and why that will not be made, `once_off`), how its last run ended and which agents did not pass in it (`not_passed`), and warnings | viewer |
| `PUT /api/v1/schedules` | a new document, `{"revision": N, "schedules": [...], "freezes": [...], "reason": "..."}`; a 409 if it is no longer at revision N, a 400 with each problem; answers with what changed, and warnings | operator |
| `POST /api/v1/schedules/check` | what a new document would do, without making it, `{"schedules": [...], "freezes": [...], "name": "..."}`: `what` would change, or the `problems`, and without a `name` all `warnings`; of the schedule called `name` its `warnings`, its `next` starts, why it would no longer be blocked (`unblocks`), and how long its run `usually` takes and `at_most` has taken, in milliseconds, by its agents' last 10 runs of the job | viewer |
| `GET /api/v1/schedules/changes` | who changed the schedules, when, why and what, 200 changes at once, the latest first | viewer |
| `GET /api/v1/schedules/coming` | the starts of the next seven days, the soonest first: the job, how many agents, how long it `usually` takes, `off` when the schedule is paused or blocked then, the day is frozen, or that start is skipped, `by` whoever asked for a run at that time, `until` when its window closes or, with `freeze`, a freeze ends its run, `late` when by past runs the last agents would start after that, with how long it takes at `most`, and in `overlaps` the earlier starts, and the runs that go on now, that share an agent with it, or a group whose lease both need, and usually still go on then. If that run is the schedule's own, the start is missed as long as it does. Of more than five overlaps, agents or groups there it gives the first four and how many more there are. A 429 while others ask, a 503 after 10 seconds | viewer |
| `GET /api/v1/schedules/{name}/now` | what a run would do if it started now: of each agent in the schedule's order its `turn`, which is `runs`, `may` where the server does not know enough, `skipped`, `refused` or `no lease`, with `why` and a `text` for people. With `no lease` its run starts all the same, and ends at the first step that needs the lease, unless it gets that within a minute. `off` says that the schedule is blocked, so that nobody starts a run, or paused, and `frozen` which freeze there is | viewer |
| `GET /api/v1/schedules/{name}/first` | which time `?from=2026-12-30 08:00` is, by the server's clock, and the schedule's `first` start from then on, whether it is paused or not, the freeze that `first` goes past (`past`), and the one which that time is in (`frozen`) | viewer |
| `GET /api/v1/time` | which time `?at=2026-12-30 08:00` is, by the server's clock, as Unix milliseconds in `at`; a 400 if it has passed, or no day has it | viewer |
| `GET /api/v1/schedules/{name}/runs` | a schedule's runs, 100 at once, the latest first, with each agent's turn | viewer |
| `GET /api/v1/schedules/{name}/runs/{n}` | one of them, and with it the agents' runs that it started, with their steps | viewer |
| `POST /api/v1/schedules/{name}/run` | start a run now, `{"reason": "..."}`, a 201 with its number; or once at a time, `"at": "2026-12-30 23:00"`, a 202 with its `start`; and in `frozen` the freeze in which that is. `despite` as for a job on an agent, for a pause of the schedule and a freeze at that time; a 409 without it if the schedule is blocked | operator |
| `POST /api/v1/schedules/{name}/run/undo` | undo that somebody asked for the run at that `start`, `{"reason": "...", "start": 1798160400000}` | operator |
| `POST /api/v1/schedules/{name}/skip`, `skip/undo` | skip the next start, which `start` names as `/schedules` has it, or make it after all; a 409 if it is not the next any more | operator |
| `POST /api/v1/schedules/{name}/runs/{n}/stop` | stop a run: agents that run finish, and no other starts | operator |
| `POST /api/v1/schedules/{name}/runs/{n}/stop-waiting` | of a run that is stopped: wait no more for the agents that run, each lost | operator |
| `POST /api/v1/schedules/{name}/pause`, `resume` | pause the schedule, also `"until"` a time, or end its pause | operator |
| `POST /api/v1/schedules/{name}/resume-anyway` | end its block without the job's success | operator |

**Lists that go on** ([decision 66](decisions.md)). When there is more than one answer has, it says `more`, and the same request with that as `?before=` gives
what comes after it: `/runs`, `/activity`, `/agents/{agent}/runs`, `/agents/{agent}/jobs/{job}/facts/{key}`, `/schedules/changes` and `/schedules/{name}/runs`. `?before=` also takes a time in Unix
milliseconds, for what was before it, or for a schedule's runs a run's number. `?result=failed,blocked` gives what ended so, in the first three;
`unknown` is each result that the server does not know. A run of an agent's that says it ended as `waiting`, `asking`, `running`, `skipped`, `refused`, `stopped` or `incomplete`, which only the server says, is stored as `unknown`. An answer can have few things, or none, and still say `more`.
`left_out` says of which agents there is more in between than an answer has, and how much: `/agents/{agent}/runs` and `/activity?agent=` have all of one agent's. In `/activity` a run
moves when it ends, so whoever wants each run once reads `/runs`.

`upkeepctl` learns the address of the web interface from the redirect of `GET /sign-in`, and signs somebody in with
`POST /api/v1/sign-in` and `{"code": "..."}`, without a token: it answers with a `token` for `Authorization: Bearer`, the
`name`, the `role` and `until` when. The web interface gets the code with `POST /api/v1/sign-in/code`, for whoever is signed in to
it, and `POST /api/v1/sign-out` ends what `upkeepctl` got
([decision 54](decisions.md)). `upkeepctl` follows no redirect, as its token would go along: it stops, and says where to.

A change by somebody signed in to the web interface is a 403 with `"second_factor": true` until the provider has said, at a sign-in
to that session, that they used a second factor, and a 403 if it does not come from the web interface itself.

A run that the server does not have is a 404, and one that is followed is waited
for 30 seconds first, as a run that was just asked for may not have sent
anything yet. One token, or one person signed in, follows at most 16 runs at once. A follow ends after six
hours, and `upkeepctl` asks again from where it was, waiting longer each time
that nothing came, up to 30 seconds.

`upkeepctl` is its client: `agents`, `runs AGENT`, with `--job` and `--result` as the API has them, `run AGENT JOB --reason TEXT [--despite-pause] [--despite-freeze]`,
which follows the run and exits 0 if it succeeded, had nothing to do or waits for a
reboot, `watch AGENT RUN`, `abort AGENT RUN --reason TEXT`, `config AGENT` or `config AGENT RUN`, `facts [AGENT]`, with `--job`,
`agent pause AGENT [--job JOB] [--until TIME]`, `agent resume AGENT [--job JOB]` and `agent quarantine AGENT [--end [--same-key]]`, each with `--reason TEXT`, and
`token NAME`, which writes a new token to a file that only its owner can read and
prints what `server.yaml` needs. `key agent NAME` and `key server NAME` ask no server: they make
[a key that its owner keeps](#keys-and-the-list-of-machines). For schedules: `schedules`, with each one's next
start and whether it is paused, blocked or running; `schedules get`, which writes
the document to change; `schedules check FILE`, which says what sending it back would change;
`schedules put FILE --reason TEXT`, which does that and says what changed; `schedules changes`; `schedules coming`; and `schedule runs NAME`,
`schedule now NAME`, `schedule run NAME [--at TIME | --undo] [--despite-pause] [--despite-freeze]`, `schedule skip NAME [--undo]`, `schedule stop NAME RUN`, `schedule stop-waiting NAME RUN`, `schedule pause NAME [--until TIME]` and
`schedule resume NAME [--anyway]`, each with `--reason TEXT` but `runs` and `now`. `runs`, `schedules changes` and `schedule runs` take
`--before`: a run's number for a schedule's runs, else a day such as 2026-12-17, by the clock that the list's times are in, or what the last part of
the list said. If there is more, or nothing of what was asked for, they say so on stderr. It
finds the server in `UPKEEP_SERVER`
and the token in `UPKEEP_TOKEN_FILE`, never on its command line, or else in
`~/.config/upkeep/`: `server` and `token`. Behind the server's address, on the same line, goes the hash of its key: then it sends
nothing to a server with another one. Without a hash the system's CAs decide, as for `people.tls` or a proxy. That `token` is for that `server`, and is sent to no other that `UPKEEP_SERVER`
names; and an `UPKEEP_SERVER` or `UPKEEP_TOKEN_FILE` that is set and empty is refused. Root who names no server asks the one on its machine, over root's
socket, once the kernel says that the server's own user answers there; but not with `UPKEEP_TOKEN_FILE`, which says that somebody else asks. Root who names one is told so at a terminal, if there is one on this machine too.
Without `HOME` the account's own directory counts. An answer of more than 64 MB, or with more than 100,000 entries in a list, is not read: whoever has the server's process must not be able to take the memory of root's machine. A run that is followed may be longer. Whatever the server answers is shown as text, as `upkeep` does with what
scripts write: without colours, control characters and those that turn the direction of the text, and each on its line. `sign-in` asks for a code from the web interface and keeps
what it gets in `session` there, which is used before `token`; `sign-out` ends it.

**Its files are checked as the agent checks its own.** `server.yaml` and the
list of machines must be root's and writable by root only, in
directories that are root's and writable by root only. The key must belong to
the user the server runs as, which is not root, and be readable by it alone
(0600). `check-config` reads them as the server would. Another config than
`server.yaml`, such as a new one checked before it is put in place, is
checked by itself, not the directories above it, and a file that is not root's
is a warning there. A file that is not there
yet is a warning, though the server does not start without its key, and so is all that is wrong with
the list. It exits 2 if `server.yaml` is not there
or cannot be read.

**The server's unit has no capability,** so a port below 1024 needs one of the machine's owner
([decision 78](decisions.md)). `check-config` asks systemd whether the unit may open the ports in the
config. If not, the config cannot be used, also one that is not in place yet. It is a warning where there is no
`server.yaml` yet, or if systemd does not say. A server that had the right from 0.1.0's unit, and has such a port in
`server.yaml`, gets it from the package as a file beside the unit.

## Keys and the list of machines

By these the machines know each other ([decisions 81 and 82](decisions.md)). There is no CA, and nothing is signed, renewed or revoked.

- **Each machine has one key:** `sudo upkeep-agent key` makes `/etc/upkeep/agent.key`, root's, and `sudo upkeep-server key` makes `/etc/upkeep/server.key`, the server's user's, both with mode 0600. Neither the
  package nor a service makes one. The key is ML-DSA-87.
- **A key is made on its machine, or by its owner** ([decision 91](decisions.md)). `upkeepctl key agent NAME --out FILE` and `upkeepctl key server NAME --out FILE` make one anywhere, and ask nobody. The file is
  what the machine's own program would have written, is its owner's alone from the start, and takes the place of no other file: if one is there, nothing is written. Standard output has the key's line and nothing else.
  `--pem FILE`, for a server, also writes what `upkeep-server key --pem` prints for that key. The owner keeps the file in a secret store, and a deployment tool puts it on the machine, which so comes back after a rebuild
  with the key that the others know. Whoever can read the store has every key in it. No program of Upkeep's sends a key anywhere, and the Upkeep server never makes, gets or sends the key of another machine.
- **`upkeep-agent check-key FILE HASH` and `upkeep-server check-key FILE HASH` check such a file before it is put in place,** as `check-config FILE` checks a config: whether it is a key of that program's kind, for
  the name in this machine's config, with that hash. The exit code is 0, with one line, if it is; 1 if not, with the reason, which has the name and the hash of the key in the file and nothing else of it; and 2 if the file or the config cannot
  be read. They change nothing, and look at what is in the file, not at whose it is: `check-config` does that once it is in place. For a server, HASH is the hash of the first of its two keys: a file with that key and the second key of another file is taken, and a proxy then refuses the server, as the `--pem` file that was kept does not fit it. A tool that puts a key in place is not held back as `--new` is, below.
- **Of the server's key, keep a copy where your passwords are,** unless a store has it: if the server is rebuilt without it, every agent needs a new line. To put it back:
  `sudo install -o upkeep-server -g upkeep-server -m 0600 server.key /etc/upkeep/server.key`.
- **The file begins with whose key it is,** such as `agent app01.infra.example.com`. The name comes from the config, `agent_name` or the server's `name`, and
  never from the host. If the config has another name, the machine was copied or renamed: the key is not used, and the command says so.
- **The command prints one line,** and nothing else on standard output: `agent`, the name, and the SHA-256 of the public key in base64. It is not secret. What to do with it is on standard error.
- **`--new` makes another key,** for a machine that was renamed, or whose key somebody else may have. On an agent's machine it is refused while the agent runs, while a run goes on,
  while the machine has its group's lease or asks for it, and until it has heard that the last lease of another member is over: until the others have its new
  line, they would believe nothing that it says about a lease. It is also refused if the agent's own files, which say so, cannot be read.
- **`/etc/upkeep/machines` says who belongs, and by which key.** The server's has each agent. An agent's has the server and the other members of its group. More lines change nothing, so all machines may have the same.

  ```
  server upkeep01.infra.example.com sha256//cPB4j3+jJibWX47j93iMoMqdI7PDLEVbZscegbwmAl0=
  agent  app01.infra.example.com    sha256//ycXLu20u81LGFsaAnmUwkXeOBHLOEEEn+vBqfVvlRdU=
  agent  app02.infra.example.com    none
  ```

  - With `none` the machine belongs there, and no key of it counts: it is not set up yet, or was put out. A server cannot have `none`.
  - A name and a key count only as a pair.
  - A line that cannot be read counts for nobody. An agent with more than one line has none that counts, also if one of them cannot be read or has the name in capitals: somebody may have wanted to put it out with that one. Nor does an
    agent's line with the server's key count. All other lines do. A server may have two, as when its key is to change.
  - A key that two agents have is a warning, as after a machine was copied.
  - Only root may write the file, and it is no longer than 1 MB, which is about 12,000 machines.
- **`sudo upkeep-agent add` and `sudo upkeep-server add` put lines into it,** as arguments or from standard input, all of them or none. `sudo upkeep-agent register --server NAME HASH` is `add` for the one line that every agent needs first. They change no line of another name, and no remark.
  The same line again changes nothing. Refused without `--new`: another key for a name that is there, `none` for one that has a key and a key for one that has `none`, unless it is this machine's own and no server runs beside its agent, whatever takes the place of a line that cannot be read, a third key of a server, any key of an agent that has two lines, and a second server. With `--new`, the line that is given is then the only one of that agent or that server, and it says which keys are out.
  Without it, a server's line that is there beside another one is no error, but it names the other key, which is believed too, and the command that takes it out. Refused always: this
  machine's own name with another key than it has, its own key under another name, the server's key for an agent, one agent's key for another, one name with two keys at once, and a new line that cannot be read. Whoever edits the file by hand may do all of that.
- **A list that was lost is not begun again by accident.** If the file has no line that counts, `add` refuses new lines without those of agents that the server knew, and names them. It asks the server for them, and its database if the server does not answer, as when it cannot start without its key. That has the keys of the last list that could be used. If neither can tell, `add` refuses too. `--new` does it all the same.
- **Nor is a lost key.** `sudo upkeep-server key` refuses to make one without `--new` when there is none, but the list has agents or the server's own line, or the server knew agents before, or nobody can tell: the copy may still be where the passwords are.
- **A line that a program fetches from another machine goes to standard input,** as in `ssh app01 sudo upkeep-agent key | sudo upkeep-server add`. As an argument without quotes, whatever that machine prints would count, also `--new`.
- **On an agent's machine, `register` and `add` make the key too,** if there is none and the config has the name. `key`, `register` and `add` say the same about what comes next, with the commands to copy: the one for the server, the one
  for each member of the group, and the one that starts the agent. They ask nobody, write no config and start nothing.
- **One command at a time** works on these files, and another waits for it, by a lock on `/run/upkeep-machines.lock`, which only root can open.
- **`check-config` warns** about all that is wrong with the key and the list: a line that does not count, this machine's own with another key, `none`, a key that is there twice, no key, a member of the
  group or the server without a line, and on the server's machine a key that a quarantine put out. None of that makes the exit code 1: a tool that checks before it deploys would otherwise hold back
  the whole list for one line. On the server's machine it is 1 for what would keep the server from starting again, or from letting anybody in: its key is lost, cannot be used or is another machine's, its user cannot read the key or the list, or the list has no line that counts and an earlier one had.
  So `check-config && systemctl restart` does not take down one that still works.
- **The server has a second key in its file,** P-384, for programs that are not Upkeep's and cannot check ML-DSA yet, such as a proxy on AlmaLinux 9. It is never in a line, and no agent takes it.
  `sudo upkeep-server key --pem` prints a certificate for each of the two keys, which such a program trusts the server by.
- **The certificates around the keys** are made from them when they are needed, with the same bytes each time, so there is nothing to renew and no file to keep but the key.

## Putting a machine out

- **Quarantine works at once.** An admin quarantines the agent in the web interface or with `upkeepctl`, or root on the server's machine does without a token. The server ends its connection and refuses it. Lease messages
  only travel through the server, so nobody in its group gets the lease from then on.
- **The list of machines is what lasts.** Once the server's list has another key for the name, or none, the old key is let in no more, and once the members of its group have the new line and are restarted, they believe nothing that is signed with the old one. No other
  machine is touched.
- **The order:** quarantine it; rebuild it, which makes a new key; put the new line in place of the old one on the server's machine and on each member of its group; end the quarantine. In any other order the old key stays out too, but for the case below. With keys from a secret store, the new key is made with `upkeepctl key` and put into the store before the deployment tool runs again, because its next run puts the store's key back ([decision 91](decisions.md)).
- **The server remembers which keys were put out** ([decision 83](decisions.md)). It notes each key that a name has had in its list, and a quarantine puts all of them out, also one that came into the file a moment ago: the server reads it at both ends of a quarantine. The end lets in one key at most, the one that the list has at that moment. The web interface and `upkeepctl agents` show it, with since when it is there.
  - **The key that the list had when the quarantine began** comes back only if whoever ends it says that nobody else can have it, as after a false alarm: a box to tick in the web interface, `--same-key`, `same_key`. Once that quarantine has ended without it, it never does.
  - **All others stay out for good,** also when an old list is put back. Such an agent finishes its handshake and then hears that on its stream, as one that is quarantined does, so `upkeep-agent status` says why. The log, the web interface, `upkeepctl agents`, `add` and `check-config` name the line, and if the old one took the place of a key that counts, that one: then the list is wrong, and not the machine. If the agent had left the list meanwhile, they name none, as nobody should let a retired machine in again.
  - **Under each name:** the server refuses such a key also if the list has it for another agent, as whoever may have it is the same. The answer to the quarantine names the others (`also`), and so do the log and *Activity*. The end of a false alarm lets it in for those again whose line had it when the quarantine began, unless another quarantine has put it out too. Two agents with one key are a mistake in the list: `add` refuses it, and the log and `check-config` name it.
  - **A restore** joins the keys of the copy with those of the database that it replaces, and one that either has put out stays out. The one from before a quarantine that goes on can come back only if neither says that a quarantine without it has ended.
  - **A machine that has left the list** can still be quarantined. `upkeepctl agents` and the page *Upkeep server* name those that are.
- **Each line of the server's list that comes, goes or changes** is in its log and in Activity, with the beginning of the key, and with when it had that key before, if it did. What changed while the server was off is there once it starts, but for lines with `none`, which it does not note. The tab *Connection* of an agent's page has its key, and since when.
- **For good:** its line goes, on the server's machine and on each member of its group. `none` in place of the hash does the same and keeps the name in the list. If its line is the last one in the server's list, only `none` puts it out, as a list without a line that counts changes nothing.
- **The server itself:** it is turned off, and the agents go on by themselves. A rebuilt one makes a new key. The old `server` line has to go from every agent, in one go: an agent that keeps it takes whoever has the old key for the server. With two `server` lines from the start, of which one is of a key that
  is kept elsewhere, the agents know the new server already, and only the old line has to go. With the server's key from a secret store, the new one is made with `upkeepctl key server` and put into the store before the deployment tool runs again, because its next run puts the store's key back.

## Sign-in, monitoring and web interface

- **Sign-in.** Each way in takes one kind of credential
  ([decision 19](decisions.md)):

  | Way in | Who | Credential |
  |---|---|---|
  | Agent port, 8443 | agents | the key that the server's list of machines has for the agent's name |
  | People port, 9443 | people in a browser | OIDC as viewer, operator or admin; for changes, the provider's word in the ID token that there was a second factor |
  | People port, 9443 | `upkeepctl` and scripts | an API token with a role and an expiry; its SHA-256 is in `server.yaml` |
  | People port, 9443 | `upkeepctl`, for a person | a session of its own, for a code that the web interface showed that person; it has their name and role, and ends with their session in the web interface: when they sign out there, sign in again, or get another role |
  | Local socket on each machine | root | the caller's user ID |
  | Local socket on the server's machine | root | the caller's user ID; an admin there, also without `people` ([decision 79](decisions.md)) |
  | The agent's socket for `upkeep-connect` | that service | the caller's user ID |
  | Metrics, 9138 and 9139, each off until it is enabled | Prometheus | none: they can only be read, and a firewall says by whom |

  The agent port serves only the agents' stream, and the people port asks
  nobody for a certificate.
  - **The sign-in to the web interface** ([decision 46](decisions.md)): OIDC's authorization
    code flow with PKCE, a state and a nonce, at the provider that
    `people.sign_in` in `server.yaml` names, with a file for the client's secret
    that only the server's user can read. The role is the highest that the
    person's groups give, by `people.sign_in.roles`, from the ID token or else the
    user info; somebody in none of them cannot sign in. The server keeps nothing
    for a sign-in on its way: the browser's cookie has it, under an HMAC. A
    session lives in the server's memory for 12 hours at most, 20 for one
    person. Signing out ends it, and the runs it
    follows. When the provider confirms the same person with another role or none, at a
    sign-in or a second factor, their sessions with the older role end. A request whose
    body comes after its caller's session has ended changes nothing. A restarted server
    signs everybody out. The server asks the provider only over HTTPS, for eight sign-ins at a
    time, and each sign-in comes back once. Another site that sends the browser to
    `/sign-in` leaves the session that there is as it is. Browsers should see a
    certificate that they can check, from `people.tls` or a proxy in front. One of `people.tls` that has
    expired is shown all the same, as it must not keep the server from its agents.
  - **The second factor** ([decision 51](decisions.md)). A session **can only look**
    until the ID token of a sign-in to it says that its person used a second factor:
    `mfa` in `amr`, or the `acr` that the setting names. With `people.sign_in.second_factor`,
    the first change sends them to the provider again, as the client that is named
    there or the same one, unless their sign-in already said it. The server does not ask
    when the second factor was used: how long one counts is the provider's to decide, by
    the length of its own session, and one that it remembers counts. It has to be the same person, the session gets a new
    cookie, and it ends when it would have. Then they say yes to what they asked for, which
    the browser's tab kept. A change by a session also has to come from the web
    interface itself, by its `Origin`. Without the setting, people can only look there.
- **Monitoring** ([decisions 41, 45 and 62](decisions.md)). Prometheus scrapes each
  agent and the Upkeep server, in the same way. Each writes its metrics to a file in
  `/run` when it starts, after each event of a run or a schedule, and every 30
  seconds, and a small program answers with that file:

  | | The agent | The Upkeep server |
  |---|---|---|
  | File | `/run/upkeep-metrics/metrics` | `/run/upkeep-server/upkeep-server.prom` |
  | Answers | `upkeep-metrics` | `upkeep-server metrics` |
  | Its user | `upkeep-metrics` | `upkeep-server-metrics` |
  | Units | `upkeep-metrics.socket`, `.service` | `upkeep-server-metrics.socket`, `.service` |
  | Address | `127.0.0.1:9138` | `127.0.0.1:9139` |
  | Prometheus's job | `upkeep-agent` | `upkeep-server` |

  - **Off until its socket is enabled,** and then for this machine only. A drop-in for
    the socket gives it another address. systemd opens the port and starts the
    program at the first connection. `check-config`, of the agent and of the server, and
    `upkeep-agent status` say where it answers and whom systemd was told to let in, and also when what
    answers cannot start, or when somebody has changed the unit since the port was opened. A
    change that came with the package does not show.
  - **It answers GET and HEAD of `/metrics` and nothing else,** over HTTP, without a sign-in:
    5 seconds to ask and 10 to be answered. Of 256 connections, one more ends the oldest. A
    firewall says who gets in. The metrics have no reasons, commands, output or people in them.
  - **It never says what is old.** When the file is over 90 seconds old, or cannot be
    read, the answer is `upkeep_agent_up 0`, or `upkeep_server_up 0`, and nothing else. Otherwise it
    is 1.
  - **It can read its file and no other.** It cannot see the machine's other files, share
    memory with its programs, or connect to anything, also when somebody has broken into it.
  - **Metrics:**
    - since when each job has blocked the agent, or 0 while it does not;
    - when each job last succeeded or had nothing to do, and when the agent
      first had it, kept in `jobs.json` in its state directory. A run that
      ends as reboot pending is not a success;
    - since when a reboot is pending, and for which step of which job;
    - the step that runs now, since when, and its limit by its `timeout` and
      `retry`, or for a reboot by `boot_timeout` and the peer checks;
    - in a group, since when the machine has the lease, and the leases of
      others that it has said yes to and has not heard are over;
    - whether the agent is connected to the Upkeep server, since when, and how
      many times it was cut off since it started;
    - its name, version, server, group, and the hash of its group block and of the members' keys.

    A job's label is `upkeep_job`, as Prometheus keeps `job` for its own.
  - **Alerts:** `monitoring/alerts.yml`, Prometheus rules that read these
    metrics, so they work while the Upkeep server is down, and some of them the
    server's, below. Prometheus's jobs have to have the names above:
    - the Upkeep server is down: none of its agents is connected to it;
    - an agent is lost: it is not connected while others are, or it has stopped
      writing its metrics for more than 5 minutes;
    - an agent was cut off more than 10 times in an hour: a copy of the
      machine may have its name and key, as the server lets the newer
      stream of a name count;
    - a run is stuck in a step: 30 minutes past the step's limit;
    - an agent is blocked. This stays for 3 days when the machine says nothing any more;
    - a job has not succeeded for 14 days, or since the agent first had it;
    - a machine has needed a reboot for more than 8 days;
    - a group's members disagree: their group blocks or the keys that they have for each other differ. It names each
      member and its hash;
    - a member has had the lease for 4 hours, such as after work by hand;
    - members have waited 4 hours to hear that a lease is over, while the
      member that had it does not say that it has it: one alert for each lease;
    - the certificate of `people.tls` expires within 14 days;
    - the Upkeep server has stopped writing its metrics for more than 5 minutes;
    - nothing of Upkeep's answers Prometheus on a machine for 20 minutes;
    - the Upkeep server has not been able to use its list of machines for 5 minutes;
    - an agent in the server's list, or the server that the agents name, is not among
      Prometheus's targets, or has given it no metrics for 14 days;
    - a schedule is blocked, once for each agent that its job failed on. This stays as
      that of a blocked agent does.

    The numbers are in the file, to change there.
  - **The Upkeep server's metrics,** for what only it knows: its version; the agents in
    its list, and whether it can use the file; for each schedule, with its name and job, and each agent that the job has to succeed on, since when a
    failure there has blocked it, and 0 for an hour after that, or until it restarts; when it wrote the file; and until when the certificate of `people.tls` is good. Its unit
    makes the directory, and keeps it when the server stops.
    `upkeepctl schedules` says which run blocked a schedule, and why.
- **Web interface.** Names, colours and times instead of sentences, and each kind of
  page looks like what it shows. Four lists in the side rail: Agents, Groups,
  Schedules, Activity.
  - **Built so far** ([decisions 46, 49, 50 and 51](decisions.md)): the web interface is in the
    server's program and uses the same API as `upkeepctl`. All that is below is there. An agent's status is the first of those below that is true, without
    refused, which the server does not keep
    ([decision 47](decisions.md)); beside it, what the agent says: the runs that
    block it and why, the step that waits for a reboot, its part in the lease.
  - **Search**, from every page with `/` or Ctrl+K: agents, groups, schedules, jobs,
    each with how many agents have it, runs, the text in their output, and "Run patch on ldap01". It looks in
    the output of the latest runs first, for two seconds, and says how far
    back it came. When no agent matches by name, group or
    status, facts count too: `kernel` lists every agent with its kernel, and
    the run that reported it, with its age. Before anything is typed it shows what needs attention, what runs, and what one can look for, with names and
    facts that this server has. What is typed is split at spaces, and each word
    is looked for by itself, in an agent's facts, name, group and status. A key
    with a value has to be a whole word of a fact, apart from capitals:
    `updates.pending=1` does not find 10, and `os=AlmaLinux` finds
    `os=AlmaLinux 9.5`. With `*` for any text, `>`, `>=`, `<` and `<=` between numbers, `!=`, and `!key` for the
    agents that do not report it, or not any more. `find-updates:updates.pending=0` asks only for what that job reported. `version 0.1.0` finds the agents of that version, and not of 10.1.0. The filter on Agents finds in the same way. The
    search and Activity also find a run by its result, and by the words that the
    web interface had before: "failed" finds what is blocked too, and "passed" what ended well. A run's number, as in `patch #55`, finds it however old it is.
  - **Agents**, the landing page: one table, sorted by name. A click on a
    column's title opens the values in that column, with how many agents have
    each, to tick and untick: "Blocked" and "Running patch" under Status, days
    under Next change. Nothing ticked shows everything. The same menu sorts,
    and nothing in it moves while it is open. What is ticked stands beside the
    search box and in the address, and so does the order, so a filtered list can be
    bookmarked. An address of 0.1.0, with `last=failed-patch`, opens with Failed
    and Blocked ticked.
    Each agent has **one** status, the first of these that is true:
    quarantined, down, lost, blocked, config differs, running,
    reboot pending, paused, state unknown, runs unknown, online. Beside it are the last run that may have changed the machine (decision 69), or
    *never*, *unknown* where the server does not know the agent's jobs, and *none* where none of them needs the lease;
    and the next job that needs the lease. Below the last change stands what has had nothing to do since. A run that failed or blocked the agent
    comes before it until that job ends well, so a
    later check does not hide it. **Needs attention** has the agents that wait for a person (decision 92): one that is quarantined, lost,
    blocked or whose config differs, and one whose state or runs the server does not know. A run that failed does not count there, and neither
    does a machine that is down for its reboot, which is in the colour of a run, or a reboot that is pending, which is not in a warning's colour. One that blocked the agent stays as the last change once the agent is unblocked. Each leads to its run, as does a
    status that a run caused. Blocked says at which step, and Reboot pending when the machine may reboot. One of the connection leads to
    the agent's connection, and the next time to its schedule.
    With one job chosen above the list, which the address has too, it has only the agents with that job (decision 70): its last run, whatever became of that; its last
    success, by the age of which one can filter; and its next. A last run that left a reboot to do says so, and once the machine has rebooted, *rebooted since*; while
    that reboot waits, *reboot pending* stands below the last success. One that never succeeded is the oldest. Above the list is on how many agents the job is, who
    does not have it, and who may, as the server does not know the config. What needs attention is the same as without a job. A run of another job that failed, and has not passed since,
    stands below the status.
  - **An agent:** a table of its jobs, like a Jenkins server's: each job with
    its steps under its name, its last run, what it last reported, with the way
    to its facts, the runs before that, when each schedule runs it
    next, and Run. The runs in which root takes the lease or gives it back are of no job and not in it (decision 92). On top it says that root has the lease, what blocked it, with the last lines that the check printed, what a reboot waits for, or why the server refused it, and leads to that part of the guide. Then *Activity*, with what the Activity page has, for this agent only, but not the turns that a schedule skipped, as it says; its connection; and
    its config. *Pause all jobs*, which has the
    schedules skip it, and for an admin Quarantine. A job that is paused on its own is named on top, and has that in the place of its next start. It is no status of the agent.
  - **A job on an agent** has a page of its own: its steps in order, with the
    part that needs the group's lease underlined, and its runs. A run is a bar
    of those steps, as wide as each one's share of that run's time. Any number of steps fits. The runs go on with *Older*, and have the choices of Activity. The text
    box finds who asked for one, the schedule and a step. On top are *Run patch…* and *Pause patch…*, for that job alone.
  - **A run:** its steps on the left, with their time, and the output on the
    right, live, with search in it. It opens at the step that failed,
    or at the one that somebody chose, which is in the address. Abort is there until
    the job's first step with the lease has begun, and not in a resumed run. Steps that root left out
    of such a run say so. One line says what went wrong, and what to do. Its facts, by step, are beside the output. Abort and
    Run again. *Older* and *Newer* lead to the job's runs beside it on the
    same machine, and stay on the step that was chosen, on all output or on the
    facts. The facts of a run that is not the latest with any say so, and those of the latest name what earlier runs reported and it did not.
  - **A fact:** its value in each run of that job on the agent, with a column for each step that reported it, at most 12.
  - **A group:** on top, whether something is running now: which job, what
    each member is doing, who holds the lease and who waits for it, or when
    the next run is, and the schedules that run something on it, or that skip it as
    the server cannot tell who is in it. Below it, the past runs over the group, each named by its job, with
    its schedule or who asked for it. Each is a small time line with a line for
    every member: its steps as bars, yellow while it held the lease, so one
    sees who was out when. Time in which none of them ran, such as the
    schedule's wait between two, is drawn short and says how long it was. The bars of all runs in the list have one scale. A run that
    would be too short to read on it is drawn longer, and a line above says below which length. A reboot step that had nothing to do
    has no bar.
    Below its bars each member has its steps by name, with their times; in
    a run over more than five members, only those that failed. A step or
    its bar opens that member's run at that step, and a member's name its
    run. The job opens the whole run: the large time line, where a name leads
    to the agent and its run stands beside it, and a log of what happened in order. There a button
    shows the wait to scale. A member's run names the schedule's run that it
    was in, which leads back.
    The lease's log says which member had the lease and when. Each run in which root asked for it by hand or gave it back is in it, with who that was, and why one did not succeed.
    The web interface has the last 50 runs of each job of a member and the last 100 of a schedule. It says since when its past runs, and the lease's log, are
    complete, if the server has more.
    In the list of groups, those come first that need attention: their configs differ, or a member needs it or is not in the server's list of machines. Then come those that run.
  - **Schedules:** those that are blocked first, then those that run, the others by their next start, and last the paused ones. If a last run
    did not pass everywhere, it says on which agents. Above them are the freezes that are not over, and *Freeze…* asks for the days and says which runs that somebody asked for are not made then. Below them are the starts of the next seven days, by `/schedules/coming`. The web interface asks for those
    again when a schedule has changed or has started, and a minute after it did not get them.
  - **A schedule:** its agents against its last runs, as a grid, and who
    changed it, when and why. An agent's turn that has no run, such as one
    that was skipped, leads to its line in the schedule's run. *Older* adds runs to the grid, and more of its changes. With more than 40 agents, a
    choice there and on a run shows only those that did not pass. *Run now* says
    on which agents, where only the steps before the lease, and why not on the others, by `/schedules/{name}/now`. A start in a pause or a freeze says so in bold, and its button is *Run anyway*; while the schedule is blocked there is none, and beside each agent that failed is *Run patch…*, if it would take the job. Pause, resume, skip next, run now, edit and duplicate are here.
    Pausing says what it does to a run that is going on. No end of a pause is chosen before a person does, and the dialog says which start is
    the first after it, by `/schedules/{name}/first`. A blocked schedule
    says which agents failed, where, and what has to happen before it goes
    on. A run of a schedule can be stopped.
  - **The schedule editor:** the job, the groups and agents in order, the
    days, an exact time or a window, how many at a time, the wait between two, and whether a
    failure stops it. Beside it are the
    next runs, how long past runs say it takes, and warnings: an agent
    without the job, an agent that another schedule has too, a window that may
    be too short, a time outside an agent's `remote_limit`. Saving shows what changes and asks why. Leaving with changes
    that are not saved asks first. A deleted schedule keeps its page, with its
    runs, its changes, and who deleted it. What stands beside the form comes from the
    server, by `/schedules/check`, so the web interface has none of the rules.
  - **Activity:** one feed of runs, connections, alerts and what people did. *Older* goes on to the first thing that the server has, and
    beside it stands how far back the list goes. The server applies the choice of a result and of the last day to show, and the web interface the filter
    by text, so that finds only what is loaded, and says so. A run that passed in a schedule's run is on that one's page once it has ended, and in its agent's own list. It has a year, and of each agent at most 5,000 of each kind. For who has scrolled down, what is new waits behind a button. An agent of which there is more in that time than the list has is named. All choices are in the address.
  - Every action asks for a reason, for the audit log. A button that cannot do anything now is
    grey and says why.
  - A status that a run caused says which run it was and which rule
    applied, such as "patch #11 asked for a reboot, but it may only reboot at
    02:00–05:00".
  - A schedule skips an agent that is paused, quarantined or not connected, or on which its job is paused. One that is blocked is
    asked, and refuses a job that needs the lease. The schedule's run says which.

## What Upkeep will not do

The reasons are in [decision 25](decisions.md).

- Know packages, kernels, package managers or clusters, or read a tool's
  output. Scripts do.
- Update containers. Your own patch script can, in the same run. No script comes with
  Upkeep.
- Revert anything. It does not know what a script did. A blocked agent waits for a person.
- Run a command it was sent. There is no remote shell.
- Take a parameter, a file or a secret when a job is started. A job is always
  run as the agent's config has it.
- Run a workflow across machines, where one machine's job starts another's or
  passes something on to it.
- Let a fact decide anything. Only exit codes do.
- Start a job because something happened. Schedules start jobs, and people do,
  in the web interface, with `upkeepctl` or through the API.
- Have checks, jobs or groups defined on the server.
- Keep an inventory or report vulnerabilities.

## What it is built from

- The agent of Holdfast, another program of the owner's: a pinned server, OIDC, metrics and
  packaging. Not its long-poll transport, and not its enrolment.
- The steps and checks of the Jenkins job that patched the first machines, which became
  [scripts](lab.md).
- kured's "reboot when the script says so" for the reboot.

**What others do,** as of December 2026. None of the parts is new. What Upkeep adds is
all of them together on plain Linux, without a server that has root everywhere.

| | What it does | Why not here |
|---|---|---|
| Ansible with `serial: 1`, its `reboot` module and a lease directory on a member | One at a time, with a check. Enough for whoever patches by hand | The controller has root everywhere, and a run stops with it |
| kured | Reboots Kubernetes nodes one at a time | Checks no service before the next one goes, and only Kubernetes |
| syseleven/rebootmgr | Reboots a group one at a time, with checks after the boot | Needs Consul, and only reboots |
| Windows Cluster-Aware Updating | Drains, patches and reboots one node at a time | Only Windows clusters |
| NRPE, Chef Push Jobs | Jobs by name, with the command in the machine's own config | No groups and no reboots |
| Foreman, Uyuni/Salt, Rudder, AWX, Rundeck, Jenkins | Inventory, approvals, any command on many machines | Run what the central server sends |
| SSM, Azure Arc | The same, in a cloud | Need the cloud |
