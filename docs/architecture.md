# Upkeep: architecture

This is what Upkeep does, and the spec every change keeps to. What is
decided, and why, is in [decisions.md](decisions.md). The complete agent
config is in [agent.yaml](agent.yaml). What is built so far, and in which
order the rest comes, is in [roadmap.md](roadmap.md). The UI demo, which is
the server's own page on a made-up API, is in [../website/demo/](../website/demo/).

## In short

Upkeep runs the maintenance jobs you define on each Linux machine, one group
member at a time, and doesn't let the next one start until the last has passed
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

- **Upkeep server.** The one central service: schedules, UI, run history.
- **Agent.** A machine Upkeep runs jobs on, and the program on it. Always
  shown by its full name, ldap01.infra.example.com, as in its config.
- **Group.** Agents that must never be down at the same time, such as the two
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
        Upkeep server          schedules, UI, runs and output
              ^
              |                gRPC stream, always opened by the agent
     +--------+--------+
   agent    agent    agent     one on every machine
     |
  job scripts and checks       on the machine, installed by the deployment
```

- **Upkeep server.** Holds the schedules, the web UI, and every run with its
  output. It can ask an agent to run a job by name. It can't say what the
  job does, and it can't make the agent run it.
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
by it, but can't change it, and can only ask for a job by its name.

```yaml
patch:
  steps:
    - name: pre-check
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
| `reboot` | Instead of `run`: `always`, or `if_requested`, when an earlier step exited 10. At most one in a job |
| `lease: true` | The machine may be down or half changed in this step, or the step checks that it is healthy again. `lease: false` says that a step doesn't need it, where `check-config` asks |
| `undo` | The later step that puts back what this one did, or `none` if it leaves nothing to put back |
| `timeout` | For one try of the step, all its commands together. 1 hour. With `retry`, give it a much shorter one, such as `2m` for a check: a try that hangs takes all of it, and `check-config` warns if that leaves no time for another |
| `retry` | Try the step again when it fails, from its first command, such as `{every: 30s, for: 1h}`: 30 seconds after the last try ended, and no new try later than an hour after the step began. Left out, a failure is final. It also says that the step may run more than once. The first step after a reboot needs it: services may still be starting. With `stable: 5m` beside them, the step also has to go on passing for that long: see below |

**The lease is the owner's to mark.** Only the owner knows which steps take
the machine down. The agent takes the lease before the first step with
`lease: true` and holds it until the last one has passed, so every step in
between has the mark too. A reboot always needs it. Upkeep can't know that a
script is dangerous: if the mark is forgotten on a step that takes the
machine down, two members can go down at once. `check-config` and the UI show
each job's steps and which of them hold the lease, and `check-config` asks
where a mark looks forgotten. On a single there is no lease to take, and the
mark says the same: from here the machine may be down. Below, a single "has
the lease" from its first step with the mark until the last one has passed.

**What the agent adds**, around the owner's steps:

| When | What happens | If it fails |
|---|---|---|
| Before the first step with the lease, in a group | It asks every other member for the lease. Once it has it, the peer and shared checks | Deferred, and the lease is over. No step with the lease has started |
| Before a reboot | The reboot limit, and whether another program keeps the machine from shutting down. In a group, the peer checks again | Only the reboot is skipped. The steps after it run as usual, and the result is "reboot pending" |
| After a reboot | In a group it first asks every member for the lease again. Then it carries on with the next step. Back later than `boot_timeout`: a warning | Another member has the lease: Blocked. Nobody answers: see [After a boot](#after-a-boot). Still up `boot_timeout` after the agent asked for the reboot, and the agent still runs: Blocked |
| After the closing check, in a group | The shared checks, as part of that step and tried again with it. Then the lease is over | Blocked |

**The closing check** is the last step with the lease, such as `post-check`.
It decides whether the next member may go, so it passes only with exit 0 or
10: there 11 and 12 are failures, in any job. It also runs when a run ends
early, and for `upkeep unblock`, so it needs `retry`. If the last step with the
lease has none, or is a reboot, the change itself or an undo step, there is no
closing check. On a single, `check-config` warns about that. In a group it
refuses it, because then nothing says that the next member may go, and the
shared checks would belong to no step ([decision 37](decisions.md)).

**A check that has to stay well** ([decision 36](decisions.md)). A service may come
up, pass its check and fail a moment later. So `retry` has `stable`: after a pass the
step is tried again, every `every`, until it has passed every time for that long.

- **How often that is:** with `{every: 30s, for: 1h, stable: 1m}`, three times in a
  row. The passes are counted, not timed, because the clock may be set right just
  after a boot.
- **A failure in between** starts the count again. No new try begins later than `for`
  says, except to finish a count that has begun.
- **The default** is 1 minute for the closing check in a group, and nothing for any
  other step and for a single. `stable: 0s` is for one pass.
- **`upkeep unblock` waits for it too,** so in a group it takes at least a minute.
- **At most** `1d`, because the whole group waits. `check-config` warns if `for` is too
  short to start the count again: then one failure after a pass may be final.
- **It shows** in `upkeep status` and in the job log: "passed 2 of 3 times in a row", and
  `check-config` says for how long each step has to stay well.

**One job at a time.** An agent that is running a job refuses another.

**A run keeps the job it started with.** If the agent gets a new config while a
job runs, the run goes on with the steps, commands and timeouts it began with,
which it keeps in its folder. The next run uses the new config. Undo steps and
a closing check only make sense for the steps that went before them.

- **The scripts aren't kept.** A run starts each program as it is on the machine
  at that moment, with the arguments it began with, and checks its file right
  before. So give a script whose arguments change a new name, and remove the old
  one when no run uses it any more.
- **The reboot limit is the new config's** at the moment of the reboot.
- **The group is the new config's** until the run has started its first command
  with the lease. If the machine isn't a single any more by then, the run needs
  that group's lease. After that command the run goes on: see
  [Changing a group](#changing-a-group).

**Jobs the server can't start.** A job with `remote: false` beside its steps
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
  it. A run counts once it has started a command, also if it was aborted or has failed.
  Otherwise the server could start and abort a job without end, and the steps before
  the lease with it. Only a run of a job with the lease that ended as Deferred or
  Nothing to do before its first step with it doesn't count, so a schedule can try that
  again the same night. The run of an `upkeep unblock` doesn't count either. If what the
  agent kept of the job's last run is gone, it takes it that the run counted.
- For a job that runs every night, take no more than 24 hours less the window, such as
  16h with 22:00-06:00. The agent may have its turn at 05:00 one night and at 22:00 the
  next. The longest is `runs.keep`, because the agent goes by the runs that it still has.
  It never deletes a job's last run that counts, however old that is by its clock.
- **Ten an hour.** The Upkeep server starts at most ten runs an hour on a machine: of the
  jobs with a step that needs the lease together, and of each other job by itself. Each of
  them counts, whatever it did and however it ended, also of a job with a `min_interval`.
  Runs that root started don't. The agent keeps the count in `agent.json`. It is for whoever
  gets into the server, and no person should ever meet it ([decision 52](decisions.md)).
- The agent refuses anything else, whoever asked the server for it, and says why and
  that root can: "the config doesn't let the Upkeep server start patch now: it is 14:02
  by this machine's clock, and remote_limit.window is 22:00-06:00". If it can't read the
  machine's time zone, it refuses a job that has a `remote_limit` or needs the lease. If it can't read the last
  runs of a job with a `min_interval`, it refuses that too.
- **Root on the machine is never bound by it.** `sudo upkeep run patch` starts the job
  at any time. So after a repair, start the patch that failed there.

**Three windows** can have a say in one patch:

| Window | Whose clock | What it decides |
|---|---|---|
| A schedule's, on the Upkeep server | the server's time zone | when the next agent may start |
| `remote_limit.window`, in the agent's config | the machine's local time | when the server may start this job, also for a person in the UI |
| `reboot_limit.window`, in the agent's config | the machine's local time | when the agent may reboot the machine, also in a run that root started |

Each is only asked when something is about to begin, and a run that has begun goes on
after it. A patch from 05:59 runs to its end. If the window for reboots has closed by
then, the run ends as "reboot pending". `check-config` warns about a job with a reboot
step whose last two windows don't overlap.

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
- With `11` and `12` a command says that it changed nothing itself. They end
  the run early, as described below.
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
  script.
- Each step has a timeout. At the timeout every process the script started
  gets SIGTERM, then SIGKILL after 30 seconds.

**When a run ends early.** A script can end it (exit 11 or 12), a person can
abort it, the lease may not be free, a step without the lease can fail, and the
run can be held up for too long. Then the agent puts back what was done:

1. After an abort, a step that has an undo step, or is one, finishes the try it
   is in: a whole failover is easier to put back than half of one. That can take
   as long as the step's timeout, and the UI says what the abort waits for. If
   that try fails, it isn't tried again; if it was the step's last try anyway,
   the step has failed, and what follows is what follows any failure: with the
   lease, the agent is blocked. Any other step is stopped at once.
2. The undo steps of all steps that have started run, in the job's order. One
   that has already passed in its own place doesn't run again.
3. If a step with the lease has started a command, the closing check and the shared
   checks run, and then the lease is over. If none has, there is nothing to check, and
   it is over at once.

Here only exit 0 or 10 passes, and nobody can abort it. If something fails and
the agent has the lease, it is blocked, and nothing more runs. Without the
lease the other undo steps still run, and the run has Failed, with the name of
the undo step that did.

**The point of no return** is the first step with the lease and without an
`undo`, such as `patch`. From there the run goes on to its end:

- Once one of its commands has started, an abort is refused, because the machine
  may be half updated. While the step waits because nothing could be started yet,
  the run can be aborted.
- Exit 11 or 12 from the first command that it starts still ends the run early.
  After that, 11 means that there was nothing to do here, and the run goes on,
  except in the closing check. 12 is a failure.
- A check that comes before it says `undo: none`, so that the check isn't
  taken for that point.

```yaml
- name: failover
  lease: true
  undo: failback                        # a later step of this job
  run: [/usr/local/libexec/pg-failover]
- name: post-failover-check
  lease: true
  undo: none                            # it only looks
  run: [/usr/local/libexec/pg-cluster-ok]
```

**When a step with the lease fails,** nothing more runs, no undo either: the
agent is blocked, and a person looks at it.

There is one exception: a step whose first command certainly never started, at
any try. Its script is missing or others can write to it, say, or systemd can't
be reached. Such a step has changed nothing, and the run says so. If it is the point of no return, or
comes before it, the run ends early: what the steps before it did is put back,
the closing check runs, and the result is Failed. If the closing check fails,
the agent is blocked after all. After the point of no return the machine has
changed, so there a step that never started blocks the agent like any other
failure.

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

**Lost output.** If the agent can't read all of a command's output, the exit code
still decides. The run keeps a warning with the step, and the job log and whoever
watches get it too. The run's last line and `upkeep status` say which step has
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
  disk, where `.exit` couldn't be written, looks the same, and then
  `journalctl -t upkeep-agent _UID=0` says so.
- *Stopped* (`.stopped`).
- *Never started* (`.todo`): the agent or the machine went down first, or
  systemd couldn't run `upkeep-agent`, and then
  `journalctl -u upkeep-patch-15-04`
  says why. The agent takes the argv file away before it says so, so the command
  can't start late.

`<n>` counts every command the run starts, retries and undo steps included.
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

**A full disk.** If one of them can't be written, or a command's own files can't
be made, the run waits and the agent says so in the journal. Nothing more starts
until it can, and then the run goes on, if it hasn't been held up for too long.
It can be aborted meanwhile. If the agent restarts before it could write down
even that the run goes on, the run ends as Aborted and has run nothing. A command that is running
when the disk is full has failed if its end can't be written down: see *cut off*
above.

**Whether a command was started** shows in the run's folder. While that can't be
read, the run waits. A command that was never started isn't started right after
such a wait either: first an abort, the 15 minutes of
[decision 28](decisions.md), the lease and the peer checks count again, as for any
other ([decision 56](decisions.md)).

**Time that the agent lost.** When the agent was away, or the run waited for
room on the disk, that time doesn't count for a step's `timeout`; only the
command that ran meanwhile has used its own. The closing check, and the steps
that put something back, also keep all the time of their `retry`: they bring the
machine back, and are as good an hour later. No other step is tried again later
than its `retry` says, because nobody expects it to change the machine then. From
the point of no return on, it has failed. Before that the run was held up.

**A run that was held up.** If a run stood still for more than 15 minutes in all
before its point of no return, because the agent was away or the disk was full,
it ends as Deferred, and what was done is put back. Its checks are old by then,
and it may be the middle of the day. As after an abort, a step with an undo step
finishes the try it is in first. The same goes for a step that has failed, and
that has no time left for another try only because the run stood still: otherwise
a short while of standing still would block the agent, and a long one wouldn't.
Past the point of no return, the run goes on however late it is
([decision 28](decisions.md)).

A job without a point of no return goes on too, unless it hasn't started any command
yet: nobody expects that run any more, so it ends as Deferred. If one of its steps with the
lease misses its next try, what was done is put back as well; a step without the
lease has failed.

**Files that can't be read.** If the agent can't read back the run that was going
on, it is blocked, because nobody knows whether the machine is half changed. If
a command of that run is still running, no other job starts before it has ended.
If `agent.json` is gone, the agent finds out what it said from each job's last
run. If it is there and can't be read, the agent doesn't start, and says what to
do. The same goes for a file with something in it that this version doesn't
know, which a newer version wrote: it might be a lease.

**Facts.** A script may write `key=value` lines to the file in `$UPKEEP_FACTS`.
Each command has a file of its own, such as `04.facts` in the run's folder.
For example, `dnf-check` writes `updates.pending=12`, `updates.security=3` and
`reboot.required=0`. Even `reboot.required=1` asks for no reboot: exit code 10 does.

- Keys match `[a-z][a-z0-9_.]{0,63}`, values are plain text of at most 256
  bytes, and a run reports at most 64 facts. A line that breaks these rules is
  left out, and the run says why. It doesn't fail the step.
- The agent sends the facts with the run's events, so the server has them for
  each run. A fact belongs to the job that reported it: two jobs that report
  one of the same name each keep their own ([decision 57](decisions.md)). The
  UI shows with each of an agent's jobs what it last reported, and finds agents
  by it.
- A run keeps its facts in two groups: those reported **before** the first
  step that needs the lease, and those from then on, **after**. The UI shows
  them side by side for each run, with what changed on top. To see what a
  patch changed, run a script that reports facts in a step before it and in
  one after it.
- Upkeep never interprets a fact, and a fact never changes what the agent
  does. Swapping dnf for apt changes the script and nothing else.
- One key is shown specially: `summary`, a line the UI shows as the run's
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
it, it is blocked. Otherwise the run has failed, and the undo steps run.

**The reboot limit** is `reboot_limit` in the config:

- `min_uptime`: no reboot sooner than this after the last boot. 2 hours unless the
  config says otherwise.
- `window`, such as `02:00-05:00`: no reboot outside it. It is in the machine's
  local time, may cross midnight, and ends at its second time. Another time zone counts
  at once, without a restart of the agent. None unless the config has one.
- The agent checks both again right before it asks for the reboot. If the disk was
  full or the agent was away until the window had closed, the machine doesn't reboot.
- Root can ignore the limit for one run, with
  `upkeep run <job> --ignore-reboot-limit` ([decision 30](decisions.md)). The job log
  says so. The Upkeep server can't ask for that.

**A reboot that can't be now is skipped**, whatever the reason, and the steps after it
run. Besides the limit, that is so when:

- another of root's programs keeps the machine from shutting down: a `block` lock of
  `systemd-inhibit` for `shutdown`. apt holds one while it installs something. rpm, and
  so dnf, does only with the package `rpm-plugin-systemd-inhibit`, which a small install
  leaves out, so Upkeep's `.rpm` requires it. The run says which program it is, and
  `--ignore-reboot-limit` doesn't change it. Another user's lock doesn't count. Only
  somebody at the machine's own console can still hold up the reboot, with so many locks
  that the agent can't read the list of them, and the run says that it can't;
- systemd refuses, or it or its logind can't be reached for a minute.

**How long a reboot may take** is `boot_timeout`, 15 minutes unless the config says
otherwise ([decision 30](decisions.md)):

- If the machine is back later than that, the run goes on, with a warning that says
  how long it was away. The closing check decides whether the machine is well. In a
  group it first needs [the lease again](#after-a-boot).
- If it is still up that long after the agent asked for the reboot, the agent is
  blocked: the machine may be half shut down. `upkeep status` says so while it waits.
- systemd stops the agent early in a shutdown. If that hangs later, because another
  service doesn't stop, nothing is blocked: `upkeep` says that the agent doesn't answer,
  the line with `running` in `systemctl list-jobs` is what systemd waits for, and the run
  goes on after the boot.
- If the agent restarts meanwhile, and the machine is on its way down, it goes on
  waiting. If it isn't, the run is back at right before the reboot: the limit, the lease
  and the 15 minutes of [decision 28](decisions.md) count again, and then it asks again,
  three times in all. Then it is blocked. Some containers have the boot ID of their host,
  and would reboot for ever.
- If it can't tell which of the two it is, because systemd or its logind doesn't answer, the
  reboot may still come. The run keeps the lease, asks every five seconds, and `upkeep status`
  says so ([decision 56](decisions.md)).
- A restart of the agent doesn't start `boot_timeout` anew. A minute of it is always left.
- If one request for the reboot got no answer, and the next is refused, the machine may go
  down all the same, so the agent waits for that too.

**A pending reboot is the agent's,** not the run's
([decision 29](decisions.md)). When a run ends and a reboot that was asked for
hasn't happened, the agent writes down in `agent.json` which step of which run
asked for it, when, and the boot ID. It is pending until the machine has another
boot ID, whoever rebooted it.

- `upkeep status`, the metrics and the UI show it by itself, beside how each job
  ended last. If more than one run asked, they show the first. Once the machine has
  rebooted, a run that ended as reboot pending shows as "rebooted since", and no other
  says any more that it needs one.
- `reboot: if_requested` reboots for it too, as if a step of this run had exited
  10.
- A run of a job with a reboot step that would end as Succeeded or Nothing to do
  ends as "reboot pending" as long as it is there. So a patch that finds nothing
  to install doesn't hide it.
- Exit 11 skips the reboot step all the same: only exit codes decide.

**Results.**

| Result | Meaning |
|---|---|
| Succeeded | Everything passed. In a job with a reboot step, also no reboot is pending |
| Succeeded, reboot pending | A step asked for a reboot, but the machine couldn't reboot now, or the job has no reboot step left. Or, in a job with a reboot step, an earlier run asked for one, and the machine hasn't rebooted since. The next run that gets to its reboot step tries again |
| Nothing to do | A script exited 11 and ended the run. What was done was put back. In a job with a reboot step, also no reboot is pending |
| Deferred | Not now: a peer is unhealthy, the run can't have the lease (another member has it, doesn't answer, or has another group block), a script exited 12, or the run was held up for too long. What was done was put back |
| Refused | Not started: no such job, offline or quarantined, another job is running, blocked (for a job that needs the lease), `remote: false` or `remote_limit` doesn't let the Upkeep server start it now, or the server started ten runs within the hour |
| Aborted | Stopped by a person, and what was done was put back |
| Failed | A step without the lease failed, or one up to the point of no return could never be started. What was done was put back, and the agent takes other jobs |
| Blocked | A step with the lease failed, so the machine may be down or half changed. Or the machine was put in a group during the run, and [nothing checked it](#changing-a-group). The agent keeps the lease, alerts and takes no more jobs that need it until root runs `upkeep unblock` |
| Lost | Only on the Upkeep server: the run's end never came, and nobody can know it any more, as the machine was rebuilt or restored from a backup, or what the agent kept of the run is gone or damaged |

Nothing takes a patch back: `undo` only runs a step of the job, when a run ends
early. A blocked agent needs a person, and that person decides what to do, and
does by hand what the steps that didn't run would have done, such as an uncordon. `upkeep unblock` then runs the closing check and the
shared checks, and the lease is over if they pass:

- It is the closing check of the config that the agent runs with now, because the
  owner may have had to repair it. Restart the agent after that repair:
  `upkeep run` and `upkeep unblock` say so if the config on the disk is another
  one. If it has no such job any more, the unblock is refused.
- Only the step that was the closing check when the job blocked the agent can
  unblock it. `agent.json` has its name. If that step isn't the closing check in
  the config any more, the unblock is refused, and says why: a `retry` that
  somebody took out mustn't end the lease unchecked, and a patch that has
  become the last step with the lease mustn't run as the check.
- Only if the job had no closing check when it blocked the agent is it unblocked
  unchecked, at once, and its run says so. If the config has one by now, that
  runs. In a group, a run that had steps with the lease, or that can't be read any
  more, isn't unblocked unchecked: the unblock is refused until the job has a
  closing check.
- If `agent.json` was lost, and the run can't be read, nobody knows. Then any
  closing check in the config will do, and without one the unblock is refused.
- It is a run of its own, such as `patch #16`, with that check as its only step
  ([decision 26](decisions.md)). `patch #15` stays Blocked in the history, and
  `patch #16` is marked as an unblock and doesn't count as a patch. If the check
  fails with its last try, or the machine reboots meanwhile, the agent stays
  blocked.
- On a machine that was restored or rebuilt (see [Groups and leases](#groups-and-leases)),
  the run that blocked it isn't there: the machine only heard of it from the
  others. The unblock's number is past that run's, so that the two never have
  one name, and `upkeep status` shows the unblock as the job's last run: "it
  unblocked the agent, which patch #15 had blocked. This machine has no record of
  that run". A run that the machine starts before it hears of the lost one may
  still have that one's number. A lease message for a run numbered outside 1 to
  2^53 is dropped, as no machine can have made it; a job whose last run has the
  highest number can't have another.
- It can be aborted at any time, because it only checks. The agent then stays
  blocked. No other job runs meanwhile.
- Two jobs can have blocked the agent, if a run couldn't be read back. Each needs
  an unblock of its own, and the agent takes every job again after the last one.
  `upkeep status` shows them all, and `upkeep unblock` takes the first.

**Output.** The agent sends each event of a run, as its job log says it, and
every line the commands write, stdout and stderr together in the order they were
written, as they happen. It keeps them first in `server.jsonl` in the run's
folder, numbered from 1, and sends them from the first one that the Upkeep server
hasn't acknowledged: after a lost stream, a reboot or a restart of the agent, and
when an acknowledgement doesn't come within 30 seconds. So the server may get one
twice, and keeps it once. `server.acked` in the folder says up to which one the
server has them, and the agent syncs `server.jsonl` to the disk before it sends.
The server stores a batch only after the ones before it, and each acknowledgement
says how many it has on its disk. If that is fewer than it acknowledged before,
as after a crash, the agent sends the rest again, up to 20 times an hour. Of the output, the server
gets at most `runs.max_output` of each run, from the start, counted as
`server.jsonl` has it, so the folder holds at most that twice; a message says
in each step where the first is missing, the run's end says how many it didn't get, and the machine keeps what it can of them. A
message that the agent can't write, as on a full disk, is lost, and the next one
that it can says how many were. The Upkeep server keeps runs and their output
for a year, at most 1,048,576 messages of a run, and of the rest only its end;
the agent keeps them for 30 days. The server never deletes the last run of a job, for
the 256 jobs of an agent that ran last, nor a job's last that may have changed the machine, nor its last success, nor one that a job's latest value of a fact is
from.

**Of one agent in a day,** the server keeps 512 MiB of messages, each counted with 100
bytes for its place in the database, and takes 10,000 new runs, so that one agent can't
fill the server's disk in hours. A day begins with the first message that is counted,
and anew when the server restarts. After 512 MiB, all is acknowledged as before, and of
each run the server keeps the end, when the lease was taken and over, and one note in
place of the rest: the output is in the run's folder on the machine. The server's log
and Activity say so once. A new run after 10,000 isn't acknowledged, and the agent sends
it again until the server takes it. With `runs.max_output` as it comes, an agent doesn't
get there, not even with a run every hour that writes all that it may.

**Two runs of one name.** A machine that was rebuilt counts from `patch #1` again, and
one that was restored from a backup from what it had then. The server tells a run from
an older one of its name by when it began, by the agent's clock, which the agent sends
with its answer to a request and with all of the run's messages. The older one is then
`patch #1.1`, `patch-1.1` in the API, the next one `patch #1.2`, with all that the
server has of it; if its end hadn't come, it is *lost*. A machine that was restored in
the middle of a run sends other messages under numbers that the server has: that is
another run too, and the server gets all of it again. On the machine, a run's number is
counted from what the machine did itself. What another member says of a run, as when it
tells the machine of a lease that it had forgotten, names that run: the next one doesn't
take the name, and nothing is counted from it.

**How much the agent keeps** is `runs.max_output`, 5MB unless the config says
otherwise, for all that the commands of one run write. The run keeps the first
half of that and the last half, and the middle is cut. The last 4KB of every
command stay too, beyond the limit, so that one that failed still says why:

- **While a command writes,** the agent gives the disk back the blocks of its
  middle, a few times a second. What has to go of the commands before it goes when
  the next one starts. So a script that loops doesn't fill the disk, and doesn't
  notice. Somebody who looks into a file then may find zeros in the middle.
- **Once the run has ended,** the files are plain text, with a line where something
  is missing: `[upkeep: 1.2GB of output was cut here: see runs.max_output]`. The
  job log says how much it was. It isn't a warning.
- Whoever watches sees every line, unless the script writes faster than the agent
  can read. Then what is cut is left out, with the same line in its place.
- While the agent is down, nothing is cut. On a file system that can't free the
  middle of a file, such as an old NFS, that only happens once the run has ended.
- A run keeps the limit that it started with. If its `run.json` can't be read any
  more, the config's counts, and if that was raised meanwhile, zeros may stay.

**How long** is `runs.keep`: 30 days unless the config says otherwise, and at least
one. When it starts, and then every hour, the agent deletes the runs in whose
folders nothing has changed for that long, and the job log has a line for each. It
never deletes:

- the run that is going on;
- one that blocks the agent;
- a job's last one, also if the job isn't in the config any more, and the unblocks
  after it. `upkeep status` shows those;
- a folder that isn't a run's own, such as a copy of one under another name.

## On the machine

**The agent is a service,** `upkeep-agent.service`, which runs
`upkeep-agent daemon`:

- **It checks its config when it starts,** as `check-config` does, and refuses one
  that anybody but root could have written. Then it doesn't run, says why in the
  journal, and systemd starts it again every 30 seconds: once the file is
  repaired, it comes up by itself. The same goes for files of its own that it
  can't read.
- **It reads the config only then.** After a change, restart it. That is safe at
  any time: a command that is running carries on in its own unit, and the agent
  picks the run up again. `upkeep status` says when the agent runs with an older
  config, program or service than the ones on the disk.
- **Only one runs on a machine.** A second one, such as one started by hand, finds
  the lock in `/var/lib/upkeep` and stops.
- **It waits for its disk,** if one is mounted at `/var/lib/upkeep` or at `runs` in
  it, and doesn't start without it.
- **When the machine shuts down, the agent stops before its commands do.** Else it
  would see its command end, and begin to put things back on a machine that is
  going down. After the boot it finds the same as after a power cut.

**Root asks it with `upkeep`** ([decision 26](decisions.md)), which is the same
program file under another name, so the two are never of different versions, and
takes the same commands under both ([decision 80](decisions.md)):

| Command | What it does |
|---|---|
| `upkeep run <job>` | Starts a job, and shows its output until it ends. With `--ignore-reboot-limit`, this run may reboot the machine whatever the reboot limit says |
| `upkeep watch` | Shows the run that is going on until it ends, with what it did before: the last 4 MB of it, and after a restart of the agent only from then on |
| `upkeep abort` | Aborts that run, and shows how it puts things back |
| `upkeep unblock` | Runs the closing check of the job that blocked the agent, and unblocks it if that passes |
| `upkeep status` | What is running, why it doesn't get on if it doesn't, whether the agent is blocked and why, whether it is connected to the Upkeep server, whether the machine still needs a reboot, and how each job ended last |
| `upkeep lease` | Whether this machine has its group's lease, since when and for what, and which other member may have it |
| `upkeep lease take`, `upkeep lease release` | Take it and give it back, to [work on the machine by hand](#working-on-a-member-by-hand) |
| `upkeep lease forget <name>` | Forgets the lease of a member that is gone for good, which this machine said yes to: see [Changing a group](#changing-a-group). Without such a note it changes nothing, and says what it has noted |
| `upkeep check-config [file]` | Checks the config, as the agent does when it starts, also of a file that isn't in place yet |
| `upkeep key` | Prints this machine's line for the lists of the others, and makes its key if there is none. With `--new` it makes another: see [Keys and the list of machines](#keys-and-the-list-of-machines) |
| `upkeep add [line]` | Puts the line of the Upkeep server or of a member of the group into this machine's list, or any number of them from standard input. With `--new` also one that takes the place of another |
| `upkeep certificates` | Until when they are good. With `--requests` it prints what the CA has to sign, and with `--install` it puts in place what the CA signed: see [Certificates](#certificates-and-revocation) |

- Ctrl+C, or a dropped connection, only stops the watching. But if that comes
  before the job has started, because the agent hangs or its disk does, the job
  doesn't start any more: the run ends as Aborted and has run nothing.
- The exit code is 0 if that went well: the job succeeded, also with a reboot
  pending or nothing to do, the abort aborted it, or the agent is unblocked. It is
  1 if it didn't or was refused, 2 if the agent couldn't be asked or stopped
  answering, and 130 after Ctrl+C. The agent has 30 seconds to begin its answer, so
  that a program that asks isn't held up by one that hangs.
- A terminal that is too slow for a command's output misses lines of it, and is
  told so. The run never waits for whoever watches; the whole output is in the
  run's folder.

**The local socket** is `/run/upkeep/agent.sock` on every machine
([decision 27](decisions.md)). It is root's alone, and the agent asks the kernel
for the caller's user ID on every connection ([decision 19](decisions.md)). A
request says what to do, one of eight words, and for `run` the job's name and
whether it may ignore the reboot limit, and for `forget` a member's name. It has no field for anything else, and one
with an unknown field is refused. Who asked is what the kernel says too: the person
who logged in, also after `sudo`, such as "ann as root".

**The job log** is the systemd journal ([decision 20](decisions.md)):
`journalctl -t upkeep-agent _UID=0` shows every run, each of its steps and
commands, how it ended and why, who asked for it or aborted it, and every request
to change something that was refused. Any user on the machine may write to the
journal, also under the agent's name. `_UID` is who wrote a line, and the journal
has that from the kernel, so `_UID=0` leaves out what others wrote. An entry's message
is always one line: `; ` stands for a line break in what a script, a person or another machine
said, and `?` for a character that can't be shown. The fields have it as it came. Each line has
fields to search by, such as
`journalctl _UID=0 UPKEEP_JOB=patch UPKEEP_RESULT=failed`:

| Field | |
|---|---|
| `UPKEEP_RUN`, `UPKEEP_JOB`, `UPKEEP_STEP` | the run, such as `patch-15`, its job, and the step it is about |
| `UPKEEP_BY` | who asked for it |
| `UPKEEP_RESULT` | on a run's last line, how it ended; for an unblock `unblocked` or `blocked`, so that a search for patches that succeeded finds only patches |
| `UPKEEP_UNBLOCKS` | on an unblock's lines, the run that blocked the agent |

**What is counted, and not written line by line.** What was asked for and what was done has
its line each time, on the agent and on the server. What somebody outside can cause without
end has ten lines a minute, and then every 30 seconds one that says how many more there were:
a refused connection or request, an agent whose stream comes and goes, messages that can't be
stored. Each agent, token and person is counted for itself, so nobody hides another's. The
agent takes 60 job requests of the server at once, and then 20 a minute, and as many aborts. It
drops and counts the rest, and an honest server sends a request again after 10 seconds without an answer
([decision 40](decisions.md)).

What the commands write isn't in the journal, only in the run's folder. While the
journal itself is stopped, the agent goes on, and its lines of that time are lost.

**A reboot empties the journal** on distributions that keep it in memory, such as
AlmaLinux, unless the machine has a directory `/var/log/journal`. Then the job log of
what led to the reboot is gone. How every run ended is still in `/var/lib/upkeep/runs`.

## The connection

- The agent dials the Upkeep server over mTLS on port 8443 and opens one
  bidirectional gRPC stream. The Upkeep server never dials an agent.
- **The part that talks to the network isn't root**
  ([decision 32](decisions.md)). It is a process of its own, `upkeep-connect`, with
  a user of its own. The agent's root process has only local sockets, and systemd
  doesn't let it open another kind (`RestrictAddressFamilies=AF_UNIX`), nor load code, make a
  namespace or use a capability that it has no need of. `upkeep-connect` can't see
  `/etc/upkeep` or `/var/lib/upkeep`, and gets at most 256 MB of memory.
  `upkeep-connect` hands requests, output and lease messages over a local
  socket that takes nothing else. It reads no file of Upkeep's: the agent gives it the
  server's address and the connection's certificate and key when it starts. So whoever breaks into it through the network can do what
  a hijacked Upkeep server can, and no more. It has the key for the connection,
  and not the one that signs lease messages: the agent gives it a key only with
  a certificate for that key, for the connection alone, and never the lease key.
- **The socket for `upkeep-connect`** ([decision 40](decisions.md)) is
  `/run/upkeep/connect.sock`, `root:upkeep-connect` and mode 0660, in
  `/run/upkeep`, mode 0711. The agent takes a caller there only with the user ID
  of `upkeep-connect`, and without that user and group it makes no socket. It
  looks them up again for each caller, and after a change refuses it, and
  `upkeep status` asks for a restart. It gives `upkeep-connect` its settings as
  it read them when it started. After a new certificate, CA or CRL, `upkeep
  status` asks for a restart too. Who is refused is logged with the PID, the
  first 10 a minute; the rest are counted.
- **The agent seals each lease message it sends,** with its lease key, and opens
  each one that comes in, with the CA and the CRL, 20 a second at most after a
  burst of 100. One that doesn't open is dropped, and every 30 seconds the
  journal says how many were dropped and why the last one was. What the clock
  and the CRL say of its own lease certificate is looked at each time.
- **`upkeep status` says whether the agent is connected,** since when, and if
  not, why: "Server:   not connected since 2026-12-18 09:00:00: the Upkeep server
  at upkeep01:8443: dial tcp ...: connection refused".
- A request names a job. It has no field for a command or an argument, so the
  protocol can't express "run this".
- **Who connects** ([decision 39](decisions.md)). Both ends use TLS 1.3 alone.
  The Upkeep server takes a connection only with a certificate from the CA for
  the connection, for one name, not revoked, and with a CRL of the CA that
  signed it. On each stream it checks that again, the name must be in its list
  of agents, and the first message must be a `Hello` with that name, within 30
  seconds. `upkeep-connect` takes only a certificate from the CA for the Upkeep
  server, for `upkeep_server.name`, that isn't revoked, and with a CRL of the CA
  that signed it.
- **Limits.** At most 4 connections under one name, and 4 for each agent in the
  list in all, or 64 if that is more. At most half of those haven't shown a good
  certificate yet, and half of that half are from one address. One too many
  isn't refused: the oldest that hasn't shown one goes, so connections that say
  nothing keep no agent out. Headers of at most 16 KiB. A connection
  without a stream is closed after 5 minutes. The journal says where each
  refused connection came from and why, for the first 10 each minute, and counts
  the rest. The server passes on only the parts of a lease message that it
  knows.
- **While it is connected.** The server reads its CA and CRL again when they
  change, looking every 30 seconds, and ends the stream of an agent whose
  certificate is revoked or has expired. A CRL that is older than the one it has,
  or that leaves out what that one revokes, doesn't take its place: the server
  goes on with the newer one and logs an error. That holds also for a CA that was
  taken out of `tls.ca` and comes back. Only a restart takes the older one.
  `upkeep-connect` looks every 30 seconds whether the server's certificate has
  expired, and ends the stream then. A newer stream under the same name ends
  the older one, which may be what a cut network left behind.
- **Lease messages.** The server passes each one on to the agent named in `to`,
  if that agent is connected, and reads nothing else of it. It drops one for an
  agent that isn't connected or isn't in its list, one for its sender, one that
  is too long, and what an agent sends beyond 20 a second after a burst of 100,
  counted under its name, whichever of its streams it sends on. At most 64 wait
  for an agent that doesn't take them. Every 30 seconds the journal says how
  many of each agent's were dropped, and why the last one was. One for an agent
  that isn't connected is dropped without a word: that is how it is while a
  member reboots, and the lease asks again.
- **`upkeep-connect` tells the agent whether it is connected,** and if not, why,
  in words, such as "the Upkeep server at upkeep01:8443: dial tcp ...: connection
  refused".
- Keepalive pings, every `connection.keepalive`, hold the stream open. After a
  dropped stream, `upkeep-connect` waits at random between `reconnect_min` and a
  limit that is twice that at first and doubles each time, up to
  `reconnect_max`, so that agents that lost the server together, as when it
  restarts, don't all come back together. After a stream that lasted a minute,
  it starts again from the first limit. New settings from the agent connect
  again at once. When the agent's socket isn't there, or the agent ends the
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
//            AgentStatus{blocked: Blocked{run, step, why, since}, more_blocked,
//                        reboot{run, step, since}, lease{run, held, since, waits},
//                        rebooting_since, certificates: CertExpiry{use, until},
//                        again: StartsAgain{job, from, run}, no_lease}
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
means that the number was taken by a request whose answer the server didn't get:
it asks once more, with the next number. The agent gives `upkeep-connect` each
answer even while the stream is down, so that its next `Hello` has the number.
When the server doesn't get an answer, the next request for the same job within
10 minutes has the same number again, so that it gets the run the first one
started, if it did, rather than a second.
Any other number is refused and not written down, or a hijacked server could use
them all up. Each answer says the agent's last number, so a server that is behind,
as after a restore, catches up and asks once more with the next one. A new request with an older boot ID is refused too. `Ack` tells the
agent which output the Upkeep server has stored, so the agent can drop it from
its spool.

`requested_by` is what the Upkeep server says, and the agent can't check it. So its
job log says "asked for by the Upkeep server, for ann", also if the name is `root`. The other
way round, the page and the API don't take the agent's word for whom the server asked: the server notes
which run came of each of its requests, and for whom ([decision 59](decisions.md)). An agent that says it of
another run is shown as "the agent, which says: the Upkeep server, for ann".

**What the agent says of its config** ([decision 44](decisions.md)). `Hello` has
`config`: the group and its members, and for each job whether the server may
start it (`remote`), whether a step needs the lease, reboots or is the point of no return, its
`remote_limit`, and its steps, each with its name, whether it needs the lease and
whether it reboots ([decision 49](decisions.md)); and `boot_timeout` and the
machine's time zone. The server goes by nothing else. The file itself comes too, up to 64 KiB, and what the group's
members check on each other, only to be shown ([decision 50](decisions.md)): so no secret belongs in it. So does `reboot_limit.window`, to say when a pending reboot can come; an
agent that is too old to send it looks like one that may reboot at any time. The server keeps the last one, shows
it, and goes by it for when, never for what an agent does: the agent decides each
request. One that doesn't parse is dropped, and the journal says why; a time
zone that can't be loaded by name is left out. `file_sha256` is the hash of the file, also of one that is too long to send. An agent with more than 256 jobs
or members, or 1024 steps, says only that and the hash, so that its `Hello` stays within what the server
reads. The warnings and `upkeepctl config` say why the server has nothing of an
agent's config.

**Which config a run began with** ([decision 76](decisions.md)). Each `RunMsgs` has the hash of the
file that the agent went by then. The agent keeps it with the run's first message, and if it stops before it could write
that one, the hash isn't known. The server keeps each version of an agent's file by its hash as long as it has a run of that agent
that began with it, and for a year without one, at most 200 of an agent: of more, those without a run go first. It takes a text only if the hash is its own, and 20 new ones of an agent a day. Where it doesn't
know which one a run had, it says so, and never shows the agent's last one instead.

**What the agent says of its state** ([decision 47](decisions.md)).
`AgentStatus` has what only the agent knows: at most 16 runs that block it, with
the step that failed, why and since when, and how many more; the reboot that waits; its lease in its
group, held or asked for, with what it waits for; since when it is rebooting,
sent before it asks systemd for the reboot; and when its connection certificate,
its certificate for lease messages and the CA's expire; from when on it lets the server start
each job again; and why no run may have the lease now, if that is so ([decision 72](decisions.md)). The agent sends it after
each event of a run and every 30 seconds, only when it changed, to
`upkeep-connect` also while the stream is down, and again each time
`upkeep-connect` connects. `upkeep-connect` keeps the latest and sends it after
each `Welcome` whose `takes_status` is true, so that an older server, which
would end the stream, never gets one. The server checks it strictly, keeps it in
memory for the stream it came on, and shows it; it decides nothing by it. One
that doesn't check out is dropped with a warning, and the stream goes on, as for
a config that can't be used. What an agent that isn't connected said last stays,
marked as said then; a connected agent whose state the server doesn't know is
*state unknown*, and one whose runs it can't read from its database *runs unknown*,
where it would be *online*, each with why, and is marked so beside another
status. Both need attention, also while the agent is paused or a run goes on. An
agent and `upkeep-connect` must be the same version: an older `upkeep-connect`
ends the connection when a newer agent sends its state, so `upkeep-connect`'s
unit stops and restarts with the agent's, which starts it.

`unblocks` marks the events of a run of `upkeep unblock` with the run that it
unblocks, so that the server doesn't count its success for a schedule
([decision 23](decisions.md)).

The Upkeep server doesn't dial because then every machine, those that only
store data included, would listen on a port and need a server certificate, and the Upkeep
server would need a way into every VLAN.

## Who decides what

- **The Upkeep server:** schedules and windows, the order of agents, how many
  run at once, which agents are paused. Also the runs, the UI and the audit
  log.
- **The agent config:** the agent's name, its jobs and their scripts, its
  group, its reboot limit, and for each job whether and when the Upkeep server may
  start it.

The agent sends its config when it connects. The Upkeep server shows it but
can't change it. A request for a job the config doesn't have is refused and
logged on both sides.

**The config is checked before it is used.** `upkeep check-config`
reads it strictly. The deployment runs it on every new version before putting
it in place, so a config the agent can't use never reaches it, and again each
time it runs, so a machine that changed under an unchanged config is found.

- **Refused:** an unknown or duplicate key, a key with no value, a second YAML
  document, a YAML tag such as `!secret` or `!!binary`, a value that doesn't parse, a
  command written as a string, a step that does nothing or has another step's name, a
  reboot without the lease or with nothing that could ask for it, a step without the lease between two
  that have it, a job of a group that needs the lease and has no closing check, a
  job named `lease`, which `upkeep lease` has for itself, an `undo` that isn't a
  later step, has the lease when its step doesn't or comes after the point of no
  return, `{peer}` outside the peer checks, a `remote_limit` that limits nothing, and
  a group this agent isn't in.
- **Files:** a command's program, and every directory above it, must be root's
  and writable by root only. Symbolic links are followed as the kernel follows
  them, and checked the same way. A script's `#!` line is read as the kernel
  reads it, and its interpreter is checked too, and so is a file that the line gives
  to the interpreter, as in `#!/usr/bin/bash /usr/lib/job/lib.sh`. For
  `#!/usr/bin/env name`, so is the program env would find on the units' `PATH`, and
  every directory env looks in before it; env with options is refused.
  The certificate files must be root's, and both keys readable by root only.
  Where the agent writes as root (`/var/lib/upkeep` and its socket), every
  directory that exists must be root's and writable by root only. A file
  already there must be what the agent makes, a regular file or a socket, and
  never a symbolic link. Every directory on the commands' `PATH` must be
  root's and writable by root only, since scripts run programs by name. So
  must `/root`, the commands' `HOME`.
- **Programs that run another one** are refused as a command's program: a
  shell, an interpreter such as `python3`, or a launcher such as `env`,
  `nice` or `sudo`. The agent checks the program, and couldn't check what it
  is told to run. The script's own path goes there, and its `#!` line says
  what runs it. This catches mistakes. Root can still write any script. A
  second command written as one string is refused too. No list has all programs that run
  what they are given, so an argument of any program that is a file which others than root
  can write or replace gets a warning ([decision 24](decisions.md)).
- **Warnings:** a certificate that isn't there yet, can't be read, has expired or
  expires within 30 days, is for another name or use, or that the CA didn't sign,
  a CA or CRL that can't be used, a second CA in `tls.ca` whose CRL isn't in
  `tls.crl`, and the same key in both key files. Each says
  what it means until it is repaired: no connection, or no lease for the group. A
  machine that has none at all gets one warning. Also that there is no user or group
  `upkeep-metrics`, a directory above the
  installed config that others can write, and an argument that is a program,
  which may have been meant as a second command, or a file that others can write. Also a
  step with one try right after a reboot, and what looks like a forgotten `lease: true`:
  a step after the lease is over, a step in a group with something to put
  back, a reboot that only steps without the lease could ask for, and on a single a
  job without a closing check. `lease: false` on the step answers the question. And a
  group without a `peer_check`, or with one that has no `{peer}` and so checks no
  member; `peer_check: []` says that there is none on purpose. And a `retry` that is too
  short for its `stable`, and a `remote_limit.window` that doesn't overlap with the
  window for reboots. The agent still runs local jobs, and says what it can't do.
- **Every problem names the field,** such as
  `jobs.patch.steps[post-check].run`, what is wrong
  and what is expected, with the line for problems in the YAML itself. A
  program used in several commands is reported once.
- **YAML 1.1.** A deployment tool that reads YAML 1.1 takes `22:00` as a
  number and `on` as true. When `check-config` writes a command back, it quotes
  each part that could be read so.

So someone with access to Upkeep alone can start the jobs an agent has, see
status and output, and change schedules. They can't run anything else, change a
script, take an agent out of its group or give the lease to two members of it at once. But
timing alone can do harm too: they can start a job at a bad moment, reboot all the
single agents on one night when their limits allow it, abort runs before their point
of no return, or let nothing run at all. What each agent allows is its `remote_limit`
and `reboot_limit`, and those are on the agent. A job without a `remote_limit` can be
started at any time, ten times an hour. So can the steps before the lease of one with a
`min_interval`, by a server that holds back the lease's messages.
A job that hasn't succeeded for days shows as an alert.

**Set up with files, scheduled and run from the UI or the API**
([decision 18](decisions.md)):

| What | Where it is done | Who can't |
|---|---|---|
| Installing the server and the agents, their certificates, the list of agents | files on the machines | Nobody adds an agent from the UI or the API |
| What a job does: its commands, checks, group and reboot limit | the agent's config | The API and the UI can show it, never change it |
| When jobs run: schedules | the UI, `upkeepctl` or the API, whichever suits | Viewers |
| Day to day: status, run now, abort, pause, quarantine, output | the UI first; also the API and `upkeepctl` | |
| Unblock, take the lease for work by hand and end it, ignore the reboot limit | root on the machine | The Upkeep server never can |

**Upkeep doesn't know what writes those files.** Configuration management does,
or an editor. The UI, the API and every message name the file and the problem,
never a tool.

**Upkeep comes as four packages,** `.rpm` and `.deb`, each named after its program
([decision 48](decisions.md)): `upkeep-agent`, whose command is `upkeep`; `upkeep-server`, which requires `upkeepctl`; `upkeepctl`; and `upkeep-ca`.
The first two have their services, and make their users. `upkeep-agent` also has `upkeep-connect` and `upkeep-metrics`, which
nobody types: they are in `/usr/libexec/upkeep-agent/` ([decision 80](decisions.md)).

- Installing starts and enables nothing, also in an image whose first boot sets every
  service as systemd's presets say. The config and the certificates come first.
- An upgrade restarts what runs, the agent together with `upkeep-connect`. The
  command of a job that is running carries on, also when that job is what
  upgrades the agent. The metrics' sockets stay open: what changed in their units
  counts from the next boot, or once root restarts them. Only one whose address
  changed is restarted, as systemd has closed it already.
- A config that the new version can't use doesn't fail the package, which says
  what is wrong. The agent doesn't run then, so in a group nobody goes down.
- `upkeep-agent` can't be removed while the command of a job runs: nothing would
  write down how it ended. Nor in the middle of a run, as between two tries of a check, or while the
  machine has its group's lease: no other member gets that before this agent says that it is over. It is
  refused too when systemd doesn't say whether a command runs. The agent is stopped first, so that no job
  begins meanwhile, and started again if the removal is refused then. An agent that is stopped already can be removed: whoever
  stopped it knows.
- Removing one leaves `/etc/upkeep`, `/var/lib/upkeep`, `/var/lib/upkeep-server`
  and the users, also when it is purged.
- A unit in `/etc/systemd/system` is used in place of a package's, and the
  package says so. `upkeep status` watches the one that systemd uses for the
  agent, and the places that come before it.

**Schedules** live on the Upkeep server, as one document with a revision
number ([decision 44](decisions.md)). Every change, from anywhere, makes a new
revision and is logged with who, why and what changed.

- A change names the revision it started from, and is refused if the document
  has changed since. So the UI, `upkeepctl` and other programs never silently
  overwrite each other. The UI tries again by itself when the other change
  was to another schedule.
- The API is the only way in, and the UI and `upkeepctl` are its clients. The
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
  would defer it, and a deferred agent isn't asked again in that run. A lost turn has ended too, so if the
  schedule continues if an agent fails, two may run. An agent's group is here the one
  that the schedule names, or for an agent that it names by itself the one that it is in. An agent that says it is in
  a group whose members don't have it, waits for none of them, and none of them for it. Nor does an agent wait for one that only names
  it: what others say of an agent counts only if it is quarantined, or the server has nothing of its config.
- `wait`: from one agent's end to the next one's start, at most 24 hours. With
  `at_once` above 1 each of the places waits by itself, and two members of one
  group always have the wait between them.
- `stop_on_failure`: filled in when it is left out ([decision 23](decisions.md)).

Beside `schedules` the document may have `freezes` ([decision 75](decisions.md)): whole days on which no schedule
starts anything by itself, at most 100 of at most 366 days, such as
`{"from": "2026-12-23", "to": "2027-01-03", "reason": "Christmas"}`, both days included. A change without `freezes` is
refused while there is one. One that is over isn't shown any more, and
the next change drops it, also from the database, so that an older server can start again then. In a change it is left out with a warning that says which day it is by the server's clock.
A change that removes a freeze says which of its days another one keeps, and one that freezes today which runs it ends, with the agents that they skip then.

A change is refused with each problem at its schedule, such as "schedule 2
(ldap): targets has group ldap, and the members of group ldap don't agree on who
is in it". What an agent will likely refuse at its turn is a warning, and saved
all the same: an agent without the job, one whose job only root may start, a
time outside its `remote_limit` by its own clock, a `min_interval` longer than
the time between two starts, an agent that hasn't said what it has, one that says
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

An agent whose `remote_limit` doesn't let the job start at its turn refuses it, and the
schedule run says why. It isn't tried again in that run.

A start that was missed, because the server was down or the schedule blocked,
isn't made up. Nor is one that somebody had it not make, by a pause or a skip,
which isn't a missed one. After a restart the server looks back a week for the last one. It
writes a run down before it asks any agent. While it can't, it starts nothing, says
so in its log, and tries again every ten seconds as long as the start isn't too late.
An exact time counts for a minute after it, and a window's start
until it closes, also when the server starts again in that time. One run of a
schedule goes on at a time: a start while it does is missed too. The last
missed start is kept with why, and `upkeepctl schedules` shows it. On the night
the clocks go forward, a time that the night doesn't have is the end of the gap,
such as 03:00 for 02:30, and a window that lies in it is missed. A run keeps the settings it started
with, and its agents are the targets as they were then.

**If the server's clock is set** while it runs, it notices within half a minute.
Set back, a start that the schedule has made isn't made again, and the next one
is worked out anew. A run whose window isn't open any more starts nobody until
it opens again, and ends if that is more than a day away. The window is looked
at right before each request, so one that had to wait doesn't go out after it.

Each agent's turn ends with its run's result, or as **skipped**, when it isn't
connected, somebody paused or quarantined it, or the run stopped or its window closed before its turn; **refused**,
when the agent said no; or **lost**. A lost agent was away for longer than its
`boot_timeout` while its run went on, or its answer to the request didn't come.
The server can't tell a reboot that doesn't come back from a cut network, so it
waits as long as the agent would, and lost counts as a failure. A run that
ended is **succeeded** if every agent passed, **failed** if one failed,
**stopped** if a person stopped it, and **incomplete** if some were skipped or
refused, or a group couldn't be expanded. The wait follows a run: after an agent
that refused or wasn't asked, the next starts at once.

**When the Upkeep server restarts** during a run, it follows the agents whose
runs it had started to their end, and they count. One that it was asking then
may have started the job, and is lost. It starts no other agent in that run.

**Run now** starts a run at once, outside the days and the window, also while
the schedule is paused or blocked, as a person asks for it. The agent's job log
says "asked for by the Upkeep server, for schedule lb-nightly", or "schedule
lb-nightly, run now by ann", for "schedule lb-nightly #12".

**What a person can change about the next starts** ([decision 74](decisions.md)), each with a reason, and
each by the server's clock:

- **A pause may have an end,** a schedule's and an agent's. A schedule's is for the starts before that, whenever the server
  looks at them, so none of them is made up. One at the end is made. A block stays when a pause ends. An agent's is for
  its turns before that, also in a run that began earlier: one that comes later is made. Whether a pause is over goes by the
  clock at each look, so a clock that was ahead for a moment doesn't end one.
- **The next start can be skipped,** one at a time. The request names the start, and is refused if that isn't the
  next one any more. It can be undone until then. A change of the days or times after which it isn't a start any more
  drops the skip, and says so. When the server's zone changes, the skip stays with the start at that time by its clock.
- **A run at a time of one's own,** one for each schedule, as *Run now* at that time: "schedule lb-nightly, asked for by
  ann". A pause over its time that was made after it was asked for stops it, and so does a failure of the schedule's job after that, a freeze of that day, or a run that still goes on. It
  counts for a minute, like an exact time, and is tried again in that minute if it can't be written down. When it isn't made, that is a missed start, with `by` for who had
  asked, and Activity has an alert. A change of the schedule's job drops it, and says so, as the person asked for another job; so does removing the schedule.

**In a freeze** no schedule makes a start of its own, which isn't a missed one, and `next` is the first one after it. `frozen` is there until it is over,
and then Activity has an entry. A run that a schedule
started by itself ends when the freeze begins, as when its window closes: agents that run finish, and those that wait are skipped. So of
a window over midnight the part before the freeze is used. What a person asks for runs all the same, and the page and `upkeepctl` say
that there is a freeze.

A schedule can **wait between two agents**, such as 10 minutes from when one has ended
until the next starts. That is for what a check can't see, such as memory that fills
up, and gives a person the time to pause the schedule. It is the server's, so no
safety rests on it: what the next member goes by is the closing check.

**When an agent fails** ([decision 23](decisions.md)), the schedule stops,
unless it is set to continue. Stopping is the default for a job with a step that
needs the lease; for others, such as a backup, continuing is. Agents that
already run finish, the rest of that run is skipped, and the schedule is
**blocked**: it keeps its settings but starts no run. It goes on by itself once
the job has succeeded on every agent that failed, when a person resumes it
anyway, or when a change gives it another job, takes those agents out, or has it
continue if an agent fails. Nothing to do and reboot pending aren't
enough, and neither is `upkeep unblock`: they don't say that the update is good
for the next agent. A run that ended Failed or Blocked counts as a failure, and
so does a lost agent, such as one that isn't back from its reboot within its
`boot_timeout`. Deferred, Refused and Aborted don't.
So paused means that a person stopped it, and blocked that a failure did. A
schedule can be both.

A person can also stop one run of a schedule: agents that run finish, and no
other starts. After that, a person can have the server wait no more for the agents that
still run, as when one never says that its run has ended: each is lost, which
counts as a failure, and its run goes on on the machine. That is another request, so
that nobody does it by stopping the same run twice. Removing a schedule
stops its run as a person's stop does, and `upkeepctl schedules` shows the run
until it ends.

An agent of an older version doesn't mark its runs of `upkeep unblock`, so none
of its successes clears a block, and the server's journal says so. Nor does the success
of a run that began before the one that failed: an agent can hand in an end late.

**Schedules and groups are kept apart.** A schedule decides when. A group
decides who may be down together. If ldap01 and ldap02 end up in schedules
that run at once, nothing breaks: the lease still lets only one of them go.
A mistake on the Upkeep server can start a job at a bad time. It can't give two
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
  agent refuses to start if its name isn't in `members` exactly once, and
  refuses to connect with a certificate for any other name.
- Every lease message has a hash of the sender's `group` block. If someone
  changes the block on one member, it and the others say no to each other, so
  no member goes down until they agree again. The alert
  `UpkeepMembersDisagree` says so, from the agents' metrics.

**What belongs in one group:** machines that mustn't be down together, whatever
runs on them. If Kubernetes nodes keep their disks in Ceph, and a node of each
can't be down at once, all of them are one group. Two groups whose scripts check
each other don't do that: both can look at the same moment, see that all is well,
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
   step can't start within a minute after them, they run again.
6. After the closing check the agent writes down that its lease is over, and tells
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
  timer. Only the machine that has it can, after its closing check.
- **A no ends the asking at once,** when the other member has the lease, or asks for
  it too and comes first in `members`. The order means nothing else.
- **Silence is waited for, up to a minute,** because a member may just be restarting
  its agent. Then the run is Deferred, and says who didn't answer. If this machine
  noted that one of them has the lease, it says that too, since when and for what:
  that one may be down in the middle of its run, and not gone for good. Then it
  says to bring that one back and look at it. Only if it will never come back:
  forget its lease on every member that is left, then take it out of the group. If
  this machine has no connection to the Upkeep server itself, it says that
  instead. A job that needs the lease isn't even started then.
- **Asking and checking don't count as being held up** ([decision 28](decisions.md)):
  what the steps before found is at most that much older. An abort is taken at any
  moment of it, and stops the check that runs.
- **If the agent restarts meanwhile,** it waits for the check that was running, asks
  again, and runs all the checks again.

**What each machine writes down** is in `/var/lib/upkeep/lease.json`: the lease
that it has or wants, who said yes to it, the IDs of its last ones that are over, and for each other
member the last lease that it said yes to, until it hears that this is over. It is
written before anything is sent, to a temporary file, with fsync and a rename. If
it can't be written, nothing has happened, and nothing is sent. So a member with a
full disk holds up its group, and `upkeep status` on it says so.

It is also written before the first command with the lease runs. A lease is only over
once the run's own file says so, and after an unblock once `agent.json` says that the
agent isn't blocked any more. So wherever the agent stops in between, what is left says
that the machine may be down. When the agent starts, the two have to agree: if the
machine has a lease, and no run and no block explains it, or the run never ended well,
the agent is Blocked. If the agent is blocked and `lease.json` is gone, the machine says
no to everybody and asks for the lease again. A single does all this too, with nobody to
ask, so that it says no if somebody puts it in a group while it is down.

**A machine that has lost its files.** If ldap01 is rebuilt or restored from a
backup while it has the lease, it doesn't know that any more, and may be half
changed. ldap02 does know, and asks about that lease within five minutes after ldap01
is back. Then ldap01 asks for the lease again and is Blocked. Somebody looks at
ldap01, and `upkeep unblock` runs the closing check there. Until then nobody else gets
the lease, because ldap02 says yes to nobody, and neither does ldap01.

It also happens if the lease was over already and ldap02 hadn't heard that yet. ldap01
can't tell the two apart. So a hijacked Upkeep server that kept old questions can have
a machine that was rebuilt blocked, once for each of its old leases. That stops jobs,
and never takes two machines down.

#### After a boot

A machine's files may be from a backup of a moment when it had the lease, and others may
have had the lease since. So after a boot it isn't sure of a lease any more, whatever it
was for. It says no to everybody, as before, and asks every member for the lease again:

- **Everybody says yes.** It has the lease, and the run goes on. That takes a moment.
- **Another member has it.** The agent is Blocked and says who. Somebody looks at both.
- **Nobody has it, and somebody doesn't answer within a minute.** The run goes on all the
  same if the machine was back within `boot_timeout`, so an Upkeep server that is down
  doesn't keep a patched node out of service. It goes on asking meanwhile, and starts no
  other command once it hears that another member has the lease. A member whose group
  block is another doesn't say that, so it counts as one that doesn't answer. If the
  machine was away for longer, or its clock is behind what it was before the boot, the
  run waits for the answers for up to `boot_timeout` more, and is Blocked without them.
- **A member knows of a third one's lease that may still be on.** That one may be down
  now. The run waits for up to `boot_timeout` more, and is Blocked if that lease isn't
  over by then.

It asks with a new ID, so a yes from before the boot doesn't count, and names the old one
too. A member that has noted the old lease puts the new one in its place. The old one
isn't over before the new one is: until then, such a note may be all that is left if
the machine loses its files, and a machine that was taken out of the group has nobody
else to wait for ([decision 43](decisions.md)).

After a boot that the agent didn't ask for, the agent is Blocked anyway if a run had the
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
   said yes to, and an agent that has one all the same doesn't use the lease until it
   hears that that lease is over, or root forgets it ([decision 43](decisions.md)).
5. Nobody restores a machine, within `boot_timeout`, from a backup of the moment when
   the agent rebooted it. Nothing tells that boot from the one that the agent asked for.
   An older backup of such a moment counts as that too if the machine's clock is behind when
   it boots, so that the reboot seems to have been a short one: the clock is all that
   says how old the files are. It only matters while another member has the lease and
   nobody who knows that answers.

**A member that comes in** may have the lease of the group that it was in.
`lease.json` says who said yes to a lease. An agent that starts with a member in
its group that isn't among them is not sure of its lease, as after a boot: it says no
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
its closing check has passed, and each machine when it boots and shuts down. After each
of those acts the trial reads that file: no two members were down at once, and no
machine rebooted unless it was down. It keeps to what the lease relies on, above.

The lease can't know everything. It is only as good as:

- **The marks.** A step that takes the machine down without `lease: true` asks
  nobody.
- **The checks.** Upkeep only knows that a machine is healthy from the checks you
  wrote.
- **The people.** Whoever works on a member by hand takes the lease first.

### Working on a member by hand

`sudo upkeep lease take` gets the lease as a job does, with the peer and shared
checks, and says why if it can't ([decision 33](decisions.md)). It is a run like any
other, such as "lease #3": one at a time, in the job log with who asked, and
`upkeep abort` stops it. If the agent is blocked, the machine has the lease already, and
keeps it until `upkeep unblock`, unless it has booted since: then `upkeep lease` says
whether it still has it.

- **The machine has it** until `sudo upkeep lease release`. Every job that needs the
  lease is refused on it meanwhile, and Deferred on the other members: "ldap01 has it
  since 14:02, to work on it by hand, asked for by ann as root".
- **After a reboot** it asks for the lease again, as [every machine does](#after-a-boot).
  Don't go on before `sudo upkeep lease` says that it has it: the machine may have been
  restored, and another one may have the lease by now. Until it has heard from all,
  it says that it isn't sure, and who hasn't answered.
- **The release** runs the shared checks first. If one fails, the machine keeps the
  lease, and the command ends with exit code 1. No job ran, so there is no closing check.
- **If the machine goes down while it takes or ends the lease,** it keeps it, and root
  releases it later. Nothing is blocked. If the checks of the other members were cut off,
  `upkeep lease` says so: release it and take it again before you go on.
- **If the machine is rebuilt or restored meanwhile,** it hears of that lease from the
  others, and only `upkeep lease release` ends it then too. No run's end does, also not
  that of a later `upkeep lease take` with the same number.
- **If a job blocked the agent as well,** run `upkeep unblock` first. The release is refused
  until then, because only the closing check says whether the machine is well.
- **If the machine is taken out of its group meanwhile,** root still has the lease, and
  no job that needs it runs there until `upkeep lease release`. Its own config names no
  members then, so the release tells nobody: those that said yes to it wait until root
  forgets that lease on them, or it is put back in the group, and answers them.
- **If somebody forgets it,** an alert says that a member has had the lease for long.
- **`sudo upkeep lease`** shows what this machine knows: whether it has the lease, since
  when and for what, and which leases of others it has noted. Who has it is in the UI,
  from what each agent says about itself.

### Changing a group

- **Change it while no member has the lease,** and on all members in one go. The group's
  page and `sudo upkeep lease` on each member say whether one has it. Until their blocks
  are the same they say no to each other, and no member goes down.
- **If a member has the lease all the same** when another comes in, its agent asks that
  one too ([decision 58](decisions.md)). If the new member has no lease, the run goes on,
  and nobody notices. If it has the lease of the group that it was in, as when two groups
  become one, neither is sure of its own any more. A run waits up to a minute for the others' word
  before its next command or reboot, and goes on if nobody says no. One that has started nothing with it
  is Deferred. One in the middle of its steps is Blocked before its next command, because
  two members of one group are down: look at both, and run `sudo upkeep unblock` on each.
- **A new member:** its agent first, then its name in `members`. From then on it has to
  answer, or nobody gets the lease.
- **A member that is gone for good:** if it had the lease, first run
  `sudo upkeep lease forget <name>` on every member that is left. Then take it out
  of `members` there. Nobody gets the lease until then. In a group of two, take
  the whole group block out of the one that is left. It is a single then, without peer
  and shared checks. Put the block back when the other is there again. `lease.json`
  stays as it is.
- **A config that takes out a member whose lease this machine said yes to** is refused
  by `check-config` ([decision 43](decisions.md)): that member may be down in the
  middle of its run, and the agent can't tell. The refusal names it, since when it has
  had the lease, for what, and the command to run. An agent that gets such a config
  all the same, as by hand, starts with it. Until it hears that the lease is over, or
  root forgets it, it runs no job that needs the lease, also as a single, and says no
  to every member that asks. `upkeep status`, `upkeep lease` and the journal say why.
  It asks that machine every five minutes, as it asks a member, and that one says when
  its lease is over if it still has this machine among its members. If that one isn't
  in the Upkeep server's list of agents any more, the server drops those questions, and
  logs a warning that names this machine, until root forgets the lease. Put back in the
  group, it counts like any other member.
- **Forgetting the lease of a member that is still in the group** ends this machine's
  note only. That member is asked all the same, so nobody gets the lease while it
  doesn't answer.
- **A member that still runs** is only taken out, or put in another group, while it has
  no lease: the others don't ask it any more.
- **A member that is renamed** is taken out under its old name, which never answers
  again, and comes in under the new one. Rename it while it has no lease.
- **A single that joins while a run has the machine down** says no to the others until
  that run has ended, and asks them for the lease that it has. The run goes on
  meanwhile. If another member has the lease, both are down already, and both are
  Blocked before their next command. If the single is rebuilt or restored at that
  moment, nobody knows of its lease.
- **A single's job may have no closing check, a member's has one.** A run that began
  without, on a machine that is in a group by now, is Deferred before its first
  command with the lease. If it has the lease already, it goes on to its last step
  with the lease, or puts back what it did if it is aborted or ends early, and is
  Blocked there, as nothing checked the machine. `upkeep unblock` then runs the
  closing check that the job has now, and is refused if it has none
  ([decision 55](decisions.md)).
- The peer and shared checks, and the members they look at, are those of the config
  that the agent has when they run, also in a run that began before. If the agent
  restarts with other shared checks during the closing check, that starts again, and the
  times that it had passed don't count.

### What stops what

Agents never connect to each other. Lease messages travel over the streams
that are already open, and the Upkeep server only routes them. Peer checks do
reach the peers' services directly, such as LDAP or HAProxy, on those
services' own ports.

| Scenario | What stops it |
|---|---|
| The Upkeep server asks ldap01 and ldap02 to reboot at once | Each needs the other's yes, and neither says yes while it wants the lease itself |
| The same request arrives twice | The agent knows its sequence number, also after a restart, answers the same as the first time, and starts nothing |
| ldap02 has the lease and never comes back | It doesn't answer, so nobody gets the lease until root on the others forgets that lease and takes ldap02 out of `members` |
| ldap02 is restored from last night's backup while it has the lease | ldap01 has noted that lease. It says yes to nobody, and ldap02 is blocked until somebody has looked |
| In the same change, ldap03 joins and asks for the lease | ldap01 says no to it as well, for the same reason |
| ldap03 comes into the group with the lease of the group that it was in, while ldap01 has the lease | Neither has the other's yes, so neither is sure of its lease. Each asks, hears that the other has one, and doesn't go on |
| ldap02 is restored from a backup of when it had the lease, while ldap01 has it | ldap02 asks for it again after the boot, hears that ldap01 has it, and is blocked |
| The agent program crashes in the middle of a run | `lease.json` still says that it has the lease, and the command carries on in its unit |
| The agent program stands still | It tells systemd every 2.5 minutes that it goes on, as long as it gets its own locks. After 10 minutes without that, systemd ends it and starts it again. The command carries on in its unit |
| The Upkeep server goes down in the middle of a run | The run goes on to its end, and its lease is over. Nobody gets the next one until the server is back |
| A hijacked Upkeep server forges a yes | Signatures checked against the Upkeep CA, which the server doesn't hold |
| It keeps an old yes and sends it again | A yes names the one lease that it is for, by a random ID that is never used again |

## What keeps it safe

1. **Jobs by name only.** The Upkeep server can pick a job the agent's config
   has, and nothing else. Scripts, checks and the agent itself come from
   the deployment. A hijacked Upkeep server can at worst start those jobs, when and as often
   as each job's `remote_limit` lets it. Without one that is at any time, also at a bad
   moment, ten times an hour.
2. **The agent's config decides.** Its jobs, its group and its peers come
   from the deployment, so the Upkeep server can't split a group into singles. Whoever
   has the deployment, or anything else that writes these files as root, has every machine.
   Upkeep doesn't protect against that. It only keeps the part that is always on
   from having the same power.
3. **Checks run on the agent,** against its peers' services directly, never
   through the Upkeep server.
4. **The agent only connects out,** from a process that isn't root. The only port on its
   machine is the one for Prometheus, if somebody enables it, where the metrics can be
   read and nothing asked. No password is shared between machines.
5. **Each agent has its own certificate, from the Upkeep CA.** The Upkeep server
   doesn't hold the CA, so it can't create an identity or claim to be ldap02.
6. **Every member protects itself.** A machine goes down only with a yes from each
   other member, signed with a key that only root on that member can read, and checked
   against the Upkeep CA and `members`. The Upkeep server passes messages on and can't
   make one up, and no member can say yes for another.
7. **Requests can't be replayed.** Each comes on the agent's own stream, and carries the
   agent's boot ID and a sequence number. Each lease has a random ID, which every message about it
   names.
8. **A local reboot limit** on each agent, so nobody can reboot it over and
   over.
9. **An audit log on both sides.** The Upkeep server records who asked for
   what, and why. The agent records every job it ran in the systemd journal, with
   the run, the job and the result as fields ([decision 20](decisions.md)), and who
   asked: for root on the machine what the kernel says, and for the rest what the
   Upkeep server says.

**What stolen keys can do.** Whoever was root on one member may have both its keys.
With them they can connect as that member while it is down, and say yes for it. Then
only the peer checks keep one more from going down. They can also keep the group from
getting the lease, and have the other members blocked, by asking about leases that
never were. They can't say yes for a third. So revoke both certificates.

**What the output gives away.** Upkeep can't know whether a script prints a password.
The output of every job, for a year, and every agent's config, also the older ones that runs began with, are on the Upkeep server,
for whoever gets into it. So a script reads its secrets from a file that only root can
read, and never prints them.

## When something fails

- **The Upkeep server is down.** Nothing new starts. A running job finishes,
  a rebooted agent carries on by itself, and output is spooled until the
  server is back. Alerts still fire, because Prometheus asks each machine itself.
  A run that has the lease ends as usual, and then the lease is over. Nobody gets
  the next one until the server is back.
- **An agent loses its connection.** The UI shows it as lost at once. A
  reboot that the agent asked for shows as down until `boot_timeout` has passed
  since it said so, if that got out before the network went, and as lost
  after that. The job carries on, and its output arrives when it reconnects.
- **The agent itself restarts mid-job.** The command keeps running in its
  own unit. The agent finds it again when it starts, and carries on.
- **A machine doesn't come back.** It answers nobody, so no other member goes
  down too. An alert says after 20 minutes that Prometheus gets no answer there, and if it had the lease, the
  others alert after 4 hours that they wait for that to end. If it is gone for good,
  forget its lease on the others, then take it out of the group: see
  [Changing a group](#changing-a-group).
- **A machine is rebuilt.** The deployment gives it new keys and certificates under the
  same name and revokes the old ones. Its peers need no change. If it had the lease
  when it was lost, it is blocked within minutes after it is back, until somebody has
  looked: see [Groups and leases](#groups-and-leases). Its runs count from 1 again, and
  the older ones are kept as `patch #1.1`: see [Two runs of one name](#jobs-and-steps).

## One Upkeep server

There is one Upkeep server. Who may be down together doesn't depend on it: jobs,
groups and keys come from the deployment, leases live on the members, and alerts come from
the agents. When it is down, jobs wait and nothing breaks. It runs its own
`patch` job like any single agent, in its own schedule.

If Upkeep ever needs HA, it will be three nodes with a quorum store (etcd or
Raft), never two. Two nodes can't tell a dead peer from a cut network.

Its config is `/etc/upkeep/server.yaml`, read as strictly as the agent's.
`upkeep-server check-config` checks it. So far it has:

```yaml
version: 1
name: upkeep01.infra.example.com    # the server's name, as in its certificate
listen: ":8443"                     # where agents connect: an IP address, or
                                    # none for all, and a port
tls:                                # these files unless it says otherwise
  cert: /etc/upkeep/tls/server.pem
  key: /etc/upkeep/tls/server.key   # readable by its owner only
  ca: /etc/upkeep/tls/ca.pem
  crl: /etc/upkeep/tls/crl.pem
agents:                             # who may connect, by agent_name
  - ldap01.infra.example.com
  - ldap02.infra.example.com
people:                             # the port for people; without it, none
  listen: ":9443"                   # this unless it says otherwise (decision 78)
  tls:                              # a certificate that browsers can check, and
                                    # its key; without it, the server's own,
                                    # which only upkeepctl, given the CA, checks
    cert: /etc/upkeep/people.pem    # root's, 0644; read again when it changes
    key: /etc/upkeep/people.key     # the server's user's, readable by it only
  tokens:                           # API tokens, by the SHA-256 of each
    - name: ann-laptop              # who has it, as the log says it
      role: operator                # viewer, operator or admin
      sha256: "<what upkeepctl token prints>"
      expires: "2027-06-30"         # it works until the day before, in UTC
  sign_in:                          # the page's sign-in; without it, nobody can
    issuer: https://auth.example.com          # the OIDC provider, as it names
                                              # itself, to the last slash
    client_id: upkeep
    client_secret_file: /etc/upkeep/sign-in.secret  # this unless it says
                                              # otherwise; the server's user's,
                                              # only it may read it
    url: https://upkeep.example.com:9443      # the page, as browsers reach it;
                                              # its port may be a proxy's
    groups_claim: groups                      # this unless it says otherwise
    roles:                                    # the groups that give each role
      viewer: [staff]
      operator: [ops]
      admin: [sysadmins]
```

The list of agents, the tokens and the sign-in are read when the server starts; the
people port's certificate again when its files change. The server checks the OIDC
provider's certificate with the system's CAs. The server keeps
its data in `/var/lib/upkeep-server/upkeep.db`, a SQLite database that its own user
owns ([decision 42](decisions.md)).

**Backing it up** ([decision 53](decisions.md)). Without the database the
schedules are gone, who is paused or quarantined, and all runs and their output.
Everything else is files that the deployment writes, and the server's key, which has [a copy of its own](#keys-and-the-list-of-machines). The agents, the leases and what is
safe don't depend on it.

- `upkeep-server backup FILE` writes a copy, also while the server runs. It is of one
  moment and checked, and replaces an older `FILE` only once it is whole. Only its owner
  can read it, and nobody else should: it has a year of output. The server's machine
  needs as much free space in `/var/lib/upkeep-server` as the database has, and as much
  again where `FILE` is.
- `upkeep-server restore FILE` puts a copy in place, while the server is stopped, and keeps
  what was there beside it as `upkeep.db.old-DATE-TIME`, such as `upkeep.db.old-20261222-153000`.
  No restore replaces or deletes what an earlier one kept: after the wrong copy and then the right one, the
  first one kept is what the server had. Each is as large as the database was, so `restore` says how
  large, and how to delete it. The server and a restore each lock the data directory,
  so neither works beside the other. A restore that is cut off anywhere leaves a database that
  the server starts with. A copy that is broken, cut short, from another format, or has
  schedules or quarantines that this version doesn't understand, is refused, and nothing changes.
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
  any more, and a run that was asked for at a time isn't made. A start that somebody had it skip, in the copy or
  after it was made, is still skipped, also if somebody undid that after the copy, or of two the one that was asked for last. If the schedule has other times in the copy, its start nearest to that one is, within 12 hours.
  The restore names each. Of two pauses of an agent the longer one counts. A freeze that only one of the copy and the replaced database has is named, as every change of the schedules after the copy is lost, and so is that the replaced one's can't be read. The restore
  says all that, the page's Activity has it, and so has the server's journal at its first start. If the
  database that was there is gone or can't be read, nobody can know who was quarantined and which days were frozen after the copy
  was made, and the restore says that too: a revoked certificate stays revoked, as the CRL is a file.
  If only some of it can't be read, the rest still counts, and an agent of which it says something that
  this version doesn't understand is quarantined, with that as the reason.
  A name that somebody got after the copy was made stays theirs ([decision 59](decisions.md)).
- What else happened since the copy isn't there: runs that agents had handed in, and changes of the
  schedules. The server's journal still has all of it, if it is kept on disk.
- **The server makes a new database only where none has been.** If `upkeep.db` is empty, or is gone and its
  log, what a restore kept or half a backup is still there, it was lost: the server doesn't start, and says
  so, as a new one would let in everybody who was quarantined. When it does make one, its journal says so. A data directory
  that is empty altogether can't be told from a first start.
- **A run that went on when the copy was made** has no end there, though its agent has handed
  it in since. At each connection the server says how many messages it has of each run
  without an end, and of each that a schedule waits for, as an `Ack`. An agent that has
  more sends the run again from its first message. One that doesn't run it and has no end
  of it says so, and the run is *lost*. An agent that stopped after a run and before it
  wrote its end for the server writes it when it starts, from the run's own record.
- **On another machine:** install the server, with the same `name`, a certificate for it
  and the same list of agents; disable and stop the old one; back up there and restore
  here, which makes the data directory if the server has never run; point the name at
  the new machine; and resume the schedules.

**The people port** serves HTTPS with the server's own certificate, or the one that
`people.tls` names, TLS 1.3 alone, and never asks for a client certificate. Each request has `Authorization: Bearer`
and an API token, or the session of somebody signed in to the page, which can change
things after a second factor ([decision 51](decisions.md)). A viewer can look, an operator can also run and
abort, pause agents and change schedules, and an admin can also quarantine an agent. Every action needs a reason, and the server's
log says which person or token asked, for what and why. A reason is one line of text, of at most 1024 bytes: one with a line break
or a character that can't be shown is refused with a 400 that says where. The page is at `/`, its sign-in at
`/sign-in`, `/sign-in/done` and `/sign-out`.

**Its limits** ([decision 46](decisions.md)). It has 256 connections at once. At most half of them haven't shown a good
token or session yet, and half of those are from one address. One too many doesn't wait: the
oldest that has shown nothing is closed, so strangers never keep a person out. Of one token or person,
32 connections keep their place, and the others give theirs to whoever comes. Whoever has
shown nothing gets 10 seconds for a request's body and a minute for the answer. One token or
person has 64 requests open at most. It asks for at most 300 changes at once, and then 120 a minute; and on one agent for 20
runs and aborts at once, and then 10 a minute. What is over that isn't done, and the answer is a 429 that says so. The
schedules' own runs don't count. An API token shorter than 32 characters is never taken.

**Root's socket on the server** is `/run/upkeep-server-root/server.sock` ([decision 79](decisions.md)), for root on the server's
machine alone: the server asks the kernel for the caller's user ID on every connection, and closes one of anybody else's, also
its own user's. It answers with the same API, without a token and also without `people` in `server.yaml`, but has no page and no
sign-in. Root has the role admin, needs a reason as everybody does, and has the same limits on changes. `upkeepctl` says who logged in, in the header `Upkeep-Login`, as the unit
hides other users' processes from the server. Without that header the answer is a 400. The record has "ann as root on the server", or "root on the server" without a
login. If the server can't make the socket, it says so in its log and runs without it.

The API is JSON:

| Request | What it does | Role |
|---|---|---|
| `GET /api/v1/me` | who asks, with which role, by what (`via`: `token`, `sign-in`, `upkeepctl` or `root`), until when (`until`, which root has none of), whether they can change anything now (`changes`), and whether they could after a second factor (`second_factor`) | viewer |
| `GET /api/v1/agents` | the agents: connected or not, and since when (`connected_since`), a status (quarantined, lost and since when, or `never_connected`, down and since when, blocked, config differs, running, certificate expires, reboot pending, paused, state unknown, runs unknown or online), who `paused` or `quarantined` it, when and why, group, version and the names of its `jobs` as each last said, the `certificate` it connects with that expires first, what runs now, when the schedules next start its jobs, by themselves or because somebody asked for a run at a time, or that they are paused or blocked, for one in a group when it was `last_out`, which is when it last ended the group's lease, and the last run: of each job's last run that passed, failed, was blocked or was deferred, the newest that didn't pass, or else the newest run; `last_change`, the newest run that may have changed the machine, as its agent said, of the jobs that need the lease (`lease_jobs`), and `nothing_to_do`, the newest since that passed and doesn't count as a change, but in neither a run that was only to unblock the agent; and what it says of itself: the runs that block it, each with the `step` that failed, the reboot that waits, with the `window` in which it may come, its lease, a certificate that expires within 30 days; for one that isn't connected as it said last, at `said_at`; `state_unknown`, with why, when the server doesn't know what a connected agent says of itself; `runs_unknown`, with why, when the server can't read its runs; `differs_in`, the group whose members' configs disagree, with `outside` if only this agent differs, as it says that it is in that group and none of its members names it. With `?job=NAME` only the agents whose config has that job, which the answer names as `job`: `last` is that job's newest run, `last_success` its newest that succeeded or had nothing to do, neither a run that was only to unblock the agent, `last_reboot` what became of the reboot that `last` left to do (`waits`, or `done` once the machine has rebooted; missing while the server doesn't know), `next` has only that job, and `last_change` and `nothing_to_do` aren't there; `without` are the agents that don't have it, and `unknown` those whose config the server doesn't know | viewer |
| `GET /api/v1/runs` | the runs of all the agents together, 300 at once, the latest first by when they began, without their steps, at most 150 of one agent in 24 hours; with `?number=55` those that are a job's 55th, also `patch-55.1` | viewer |
| `GET /api/v1/activity` | what happened, 200 things at once, the latest first: runs by when they ended, or began if they go on, connections, alerts and what people did, also what an agent refused or didn't answer, at most 50 runs and 50 connections of one agent in 24 hours. A run that passed in a schedule's run is under that one once that has ended, and left out, but with `?agent=` or `?result=`. `/runs` has each. `dropped` says of which kind and agent the server had more than it keeps, with the time since when it has all, for at most 20. Of one `?kind=` (`person`, `run`, `connection` or `alert`) or one `?agent=` | viewer |
| `GET /api/v1/server` | the server itself: its version, since when it runs, its time zone, how many agents are connected, and when its certificates expire | viewer |
| `GET /api/v1/groups` | the groups, with their members as most of them say; when they don't all agree on the members or on what they check on each other, what each member's config says; and `outside`, the agents that say they are in the group and that no other one that says so names. What a quarantined agent last said counts for no group | viewer |
| `GET /api/v1/agents/{agent}/runs` | an agent's runs, 200 at once, the latest first, each with who asked for it, how it ended, its steps with their times, when it got its group's lease and when it ended it (`lease_taken`, `lease_over`), and its scripts' `summary`; with `?job=NAME` those of that job, and with `?each=N` the last N of each job | viewer |
| `POST /api/v1/agents/{agent}/jobs/{job}/run` | ask the agent to run a job, `{"reason": "..."}`; answers with the run, and in `frozen` the freeze that there is, or why the agent refused | operator |
| `POST /api/v1/agents/{agent}/runs/{run}/abort` | ask the agent to abort a run, `{"reason": "..."}` | operator |
| `GET /api/v1/agents/{agent}/runs/{run}/messages` | a run's events and output, one JSON object a line, from `?from=N`, or only the last N with `?last=N`; with `?follow=1` also those that come, until it ends | viewer |
| `GET /api/v1/agents/{agent}/runs/{run}` | a run, as the list has it, the runs of its job right before and after it, `older` and `newer`, and in `schedule_run` the `schedule` and the number `n` of the schedule's run that it was a turn of | viewer |
| `GET /api/v1/agents/{agent}/runs/{run}/facts` | a run's facts: of each key what was reported before the first step that needs the lease and after, and by which step | viewer |
| `GET /api/v1/agents/{agent}/runs/{run}/config` | the config file that the run began with, and its `sha256`; the agent's last one in `now`, and in `passed` that of the last run of the job before it that passed, if this one ended and didn't pass: each with its `file` if that is another one, or `why` it isn't known | viewer |
| `GET /api/v1/agents/{agent}/facts` | the latest facts of each of the agent's jobs, each with the job, the run and the step that reported it, when, and `old` if a later run of the job passed without it | viewer |
| `GET /api/v1/agents/{agent}/jobs/{job}/facts/{key}` | what the job's runs reported as that fact, 200 runs at once, the latest first: before the first step that needs the lease and after, and `changed` where it isn't what the run before it reported | viewer |
| `GET /api/v1/facts` | the latest facts of every agent, by job: their values in `agents`, and in `from` the run, when, and `old` | viewer |
| `GET /api/v1/find` | the latest 8 runs with `?q=` in their output, at most 3 of one agent, each with the first line that has it. `q` is 3 to 200 bytes, and a to z are found whatever their case. `cut` when two seconds, or half a second in one run, weren't enough, and `back_to` how far back it came; a 429 while two others look | viewer |
| `POST /api/v1/agents/{agent}/pause`, `resume` | have the schedules skip the agent, `{"reason": "..."}`, also until a time by the server's clock, `"until": "2026-12-30 08:00"`, or include it again | operator |
| `POST /api/v1/agents/{agent}/quarantine`, `quarantine/end` | drop the agent's stream and refuse it, or end that | admin |
| `GET /api/v1/agents/{agent}/config` | what the agent last said of its config, with the file as it is on the machine | viewer |
| `GET /api/v1/schedules` | the schedules document with its `freezes`, the one that there is now (`frozen`), the server's time zone, what goes on with each schedule and since when (`going_since`), its `next` start by itself, after a pause that has an end and past one that is `skipped`, the freeze that there is now or that it goes past (`frozen`), the run that was asked for at a time (`once`, and why that won't be made, `once_off`), how its last run ended and which agents didn't pass in it (`not_passed`), and warnings | viewer |
| `PUT /api/v1/schedules` | a new document, `{"revision": N, "schedules": [...], "freezes": [...], "reason": "..."}`; a 409 if it is no longer at revision N, a 400 with each problem; answers with what changed, and warnings | operator |
| `POST /api/v1/schedules/check` | what a new document would do, without making it, `{"schedules": [...], "freezes": [...], "name": "..."}`: `what` would change, or the `problems`, and without a `name` all `warnings`; of the schedule called `name` its `warnings`, its `next` starts, why it would no longer be blocked (`unblocks`), and how long its run `usually` takes and `at_most` has taken, in milliseconds, by its agents' last 10 runs of the job | viewer |
| `GET /api/v1/schedules/changes` | who changed the schedules, when, why and what, 200 changes at once, the latest first | viewer |
| `GET /api/v1/schedules/coming` | the starts of the next seven days, the soonest first: the job, how many agents, how long it `usually` takes, `off` when the schedule is paused or blocked then, the day is frozen, or that start is skipped, `by` whoever asked for a run at that time, `until` when its window closes or, with `freeze`, a freeze ends its run, `late` when by past runs the last agents would start after that, with how long it takes at `most`, and in `overlaps` the earlier starts, and the runs that go on now, that share an agent with it, or a group whose lease both need, and usually still go on then. If that run is the schedule's own, the start is missed as long as it does. Of more than five overlaps, agents or groups there it gives the first four and how many more there are. A 429 while others ask, a 503 after 10 seconds | viewer |
| `GET /api/v1/schedules/{name}/now` | what a run would do if it started now: of each agent in the schedule's order its `turn`, which is `runs`, `may` where the server doesn't know enough, `skipped`, `refused` or `no lease`, with `why` and a `text` for people. With `no lease` its run starts all the same, and ends at the first step that needs the lease, unless it gets that within a minute. `off` says that the schedule is paused or blocked, and `frozen` which freeze there is | viewer |
| `GET /api/v1/schedules/{name}/first` | which time `?from=2026-12-30 08:00` is, by the server's clock, and the schedule's `first` start from then on, whether it is paused or not, the freeze that `first` goes past (`past`), and the one which that time is in (`frozen`) | viewer |
| `GET /api/v1/time` | which time `?at=2026-12-30 08:00` is, by the server's clock, as Unix milliseconds in `at`; a 400 if it has passed, or no day has it | viewer |
| `GET /api/v1/schedules/{name}/runs` | a schedule's runs, 100 at once, the latest first, with each agent's turn | viewer |
| `GET /api/v1/schedules/{name}/runs/{n}` | one of them, and with it the agents' runs that it started, with their steps | viewer |
| `POST /api/v1/schedules/{name}/run` | start a run now, `{"reason": "..."}`, a 201 with its number; or once at a time, `"at": "2026-12-30 23:00"`, a 202 with its `start`; and in `frozen` the freeze in which that is | operator |
| `POST /api/v1/schedules/{name}/run/undo` | undo that somebody asked for the run at that `start`, `{"reason": "...", "start": 1798160400000}` | operator |
| `POST /api/v1/schedules/{name}/skip`, `skip/undo` | skip the next start, which `start` names as `/schedules` has it, or make it after all; a 409 if it isn't the next any more | operator |
| `POST /api/v1/schedules/{name}/runs/{n}/stop` | stop a run: agents that run finish, and no other starts | operator |
| `POST /api/v1/schedules/{name}/runs/{n}/stop-waiting` | of a run that is stopped: wait no more for the agents that run, each lost | operator |
| `POST /api/v1/schedules/{name}/pause`, `resume` | pause the schedule, also `"until"` a time, or end its pause | operator |
| `POST /api/v1/schedules/{name}/resume-anyway` | end its block without the job's success | operator |

**Lists that go on** ([decision 66](decisions.md)). When there is more than one answer has, it says `more`, and the same request with that as `?before=` gives
what comes after it: `/runs`, `/activity`, `/agents/{agent}/runs`, `/agents/{agent}/jobs/{job}/facts/{key}`, `/schedules/changes` and `/schedules/{name}/runs`. `?before=` also takes a time in Unix
milliseconds, for what was before it, or for a schedule's runs a run's number. `?result=failed,blocked` gives what ended so, in the first three;
`unknown` is each result that the server doesn't know. An answer can have few things, or none, and still say `more`.
`left_out` says of which agents there is more in between than an answer has, and how much: `/agents/{agent}/runs` and `/activity?agent=` have all of one agent's. In `/activity` a run
moves when it ends, so whoever wants each run once reads `/runs`.

`upkeepctl` learns the page's address from the redirect of `GET /sign-in`, and signs somebody in with
`POST /api/v1/sign-in` and `{"code": "..."}`, without a token: it answers with a `token` for `Authorization: Bearer`, the
`name`, the `role` and `until` when. The page gets the code with `POST /api/v1/sign-in/code`, for whoever is signed in to
it, and `POST /api/v1/sign-out` ends what `upkeepctl` got
([decision 54](decisions.md)). `upkeepctl` follows no redirect, as its token would go along: it stops, and says where to.

A change by somebody signed in to the page is a 403 with `"second_factor": true` until the provider has said, at a sign-in
to that session, that they used a second factor, and a 403 if it doesn't come from the page itself.

A run that the server doesn't have is a 404, and one that is followed is waited
for 30 seconds first, as a run that was just asked for may not have sent
anything yet. One token, or one person signed in, follows at most 16 runs at once. A follow ends after six
hours, and `upkeepctl` asks again from where it was, waiting longer each time
that nothing came, up to 30 seconds.

`upkeepctl` is its client: `agents`, `runs AGENT`, with `--job` and `--result` as the API has them, `run AGENT JOB --reason TEXT`,
which follows the run and exits 0 if it succeeded, had nothing to do or waits for a
reboot, `watch AGENT RUN`, `abort AGENT RUN --reason TEXT`, `config AGENT` or `config AGENT RUN`, `facts [AGENT]`, with `--job`,
`agent pause AGENT [--until TIME]`, `agent resume AGENT` and `agent quarantine AGENT [--end]`, each with `--reason TEXT`, and
`token NAME`, which writes a new token to a file that only its owner can read and
prints what `server.yaml` needs. For schedules: `schedules`, with each one's next
start and whether it is paused, blocked or running; `schedules get`, which writes
the document to change; `schedules check FILE`, which says what sending it back would change;
`schedules put FILE --reason TEXT`, which does that and says what changed; `schedules changes`; `schedules coming`; and `schedule runs NAME`,
`schedule now NAME`, `schedule run NAME [--at TIME | --undo]`, `schedule skip NAME [--undo]`, `schedule stop NAME RUN`, `schedule stop-waiting NAME RUN`, `schedule pause NAME [--until TIME]` and
`schedule resume NAME [--anyway]`, each with `--reason TEXT` but `runs` and `now`. `runs`, `schedules changes` and `schedule runs` take
`--before`: a run's number for a schedule's runs, else a day such as 2026-12-17, by the clock that the list's times are in, or what the last part of
the list said. If there is more, or nothing of what was asked for, they say so on stderr. It
finds the server in `UPKEEP_SERVER`, the CA in `UPKEEP_CA`
and the token in `UPKEEP_TOKEN_FILE`, never on its command line, or else in
`~/.config/upkeep/`: `server`, `ca.pem` and `token`. That `token` is for that `server`, and is sent to no other that `UPKEEP_SERVER`
names; and an `UPKEEP_SERVER` or `UPKEEP_TOKEN_FILE` that is set and empty is refused. Root who names no server asks the one on its machine, over root's
socket, once the kernel says that the server's own user answers there; but not with `UPKEEP_TOKEN_FILE`, which says that somebody else asks. Root who names one is told so at a terminal, if there is one on this machine too.
Without `HOME` the account's own directory counts. An answer of more than 64 MB, or with more than 100,000 entries in a list, isn't read: whoever has the server's process mustn't be able to take the memory of root's machine. A run that is followed may be longer. If there is a `crl.pem` beside that CA's certificate, it sends
nothing to a server whose certificate the CRL revokes, or when the CRL can't be used. Whatever the server answers is shown as text, as `upkeep` does with what
scripts write: without colours, control characters and those that turn the direction of the text, and each on its line. `sign-in` asks for a code from the page and keeps
what it gets in `session` there, which is used before `token`; `sign-out` ends it.

**Its files are checked as the agent checks its own.** `server.yaml`, the
certificate, the CA and the CRL must be root's and writable by root only, in
directories that are root's and writable by root only. The key must belong to
the user the server runs as, which isn't root, and be readable by it alone
(0600). `check-config` reads them as the server would. Another config than
`server.yaml`, such as a new one checked before it is put in place, is
checked by itself, not the directories above it, and a file that isn't root's
is a warning there. A file that isn't there
yet is a warning, as the server doesn't start without it, and so are an empty
list of agents and a certificate that expires within 30 days. It says until
when the server's certificate is good, and exits 2 if `server.yaml` isn't there
or can't be read.

**The server's unit has no capability,** so a port below 1024 needs one of the machine's owner
([decision 78](decisions.md)). `check-config` asks systemd whether the unit may open the ports in the
config. If not, the config can't be used, also one that isn't in place yet. It is a warning where there is no
`server.yaml` yet, or if systemd doesn't say. A server that had the right from 0.1.0's unit, and has such a port in
`server.yaml`, gets it from the package as a file beside the unit.

## Keys and the list of machines

Built, and not in use yet: the connection and the lease messages go by [certificates](#certificates-and-revocation) until the next increment
([decision 81](decisions.md)).

- **Each machine makes one key:** `sudo upkeep key` makes `/etc/upkeep/agent.key`, root's, and `sudo upkeep-server key` makes `/etc/upkeep/server.key`, the server's user's, both with mode 0600. Neither the
  package nor a service makes one. The key is ML-DSA-87.
- **An agent's key never leaves its machine.** Of the server's, keep a copy where your passwords are: if the server is rebuilt without it, every agent needs a new line. To put it back:
  `sudo install -o upkeep-server -g upkeep-server -m 0600 server.key /etc/upkeep/server.key`.
- **The file begins with whose key it is,** such as `agent app01.infra.example.com`. The name comes from the config, `agent_name` or the server's `name`, and
  never from the host. If the config has another name, the machine was copied or renamed: the key isn't used, and the command says so.
- **The command prints one line,** and nothing else on standard output: `agent`, the name, and the SHA-256 of the public key in base64. It isn't secret. What to do with it is on standard error.
- **`--new` makes another key,** for a machine that was renamed, or whose key somebody else may have. On an agent's machine it is refused while the agent runs, while a run goes on,
  while the machine has its group's lease or asks for it, and until it has heard that the last lease of another member is over: until the others have its new
  line, they would believe nothing that it says about a lease. It is also refused if the agent's own files, which say so, can't be read.
- **`/etc/upkeep/machines` says who belongs, and by which key.** The server's has each agent. An agent's has the server and the other members of its group. More lines change nothing, so all machines may have the same.

  ```
  server upkeep01.infra.example.com sha256//cPB4j3+jJibWX47j93iMoMqdI7PDLEVbZscegbwmAl0=
  agent  app01.infra.example.com    sha256//ycXLu20u81LGFsaAnmUwkXeOBHLOEEEn+vBqfVvlRdU=
  agent  app02.infra.example.com    none
  ```

  - With `none` the machine belongs there, and no key of it counts: it isn't set up yet, or was put out. A server can't have `none`.
  - A name and a key count only as a pair.
  - A line that can't be read counts for nobody. An agent with more than one line has none that counts, also if one of them can't be read or has the name in capitals: somebody may have wanted to put it out with that one. Nor does an
    agent's line with the server's key count. All other lines do. A server may have two, as when its key is to change.
  - A key that two agents have is a warning, as after a machine was copied.
  - Only root may write the file, and it is no longer than 1 MB, which is about 12,000 machines.
- **`sudo upkeep add` and `sudo upkeep-server add` put lines into it,** as arguments or from standard input, all of them or none. They change no other line, and no remark.
  The same line again changes nothing. Refused without `--new`: another key for a name that is there, `none` for one that has a key and a key for one that has `none`, unless it is this machine's own and no server runs beside its agent, whatever takes the place of a line that can't be read, and a second server. Refused always: this
  machine's own name with another key than it has, its own key under another name, the server's key for an agent, a name that has two lines, and a new line that can't be read. Whoever edits the file by hand may do all of that.
- **A line that a program fetches from another machine goes to standard input,** as in `ssh app01 sudo upkeep key | sudo upkeep-server add`. As an argument without quotes, whatever that machine prints would count, also `--new`.
- **On an agent's machine, `add` makes the key too,** if there is none and the config has the name. `key` and `add` say the same about what comes next, with the commands to copy: the one for the server, the one
  for each member of the group, and the one that starts the agent. They ask nobody, write no config and start nothing.
- **One command at a time** works on these files, and another waits for it, by a lock on `/run/upkeep-machines.lock`, which only root can open.
- **`check-config` warns** about all that is wrong with the key and the list: a line that doesn't count, this machine's own with another key, `none`, a key that is there twice, no key, a member of the
  group or the server without a line, and on the server's machine a file that its user can't read. None of that makes the exit code 1: a tool that checks before it deploys would otherwise hold back
  the whole list for one line.
- **The server has a second key in its file,** P-384, for programs that aren't Upkeep's and can't check ML-DSA yet, such as a proxy on AlmaLinux 9. It is never in a line, and no agent takes it.
  `sudo upkeep-server key --pem` prints a certificate for each of the two keys, which such a program trusts the server by.
- **The certificates around the keys** are made from them when they are needed, with the same bytes each time, so there is nothing to renew and no file to keep but the key.

## Certificates and revocation

- **No join token.** Upkeep's CA is `upkeep-ca`, run where the deployment keeps
  its secrets, never on the Upkeep server ([decision 38](decisions.md)). `upkeep-ca
  init DIR --key FILE` makes it once: a P-256 key in `FILE`, readable by its owner
  alone and never in `DIR`, and `DIR/ca.pem`, good for ten years, and an empty
  `DIR/crl.pem`. Whoever can change `DIR`, such as by a push to its git
  repository, may plant links in it, so `upkeep-ca` follows none there.
- **Three steps, for each machine.** On the machine, `upkeep certificates
  --requests` makes two keys, which never leave it, and prints as JSON a request
  for `agent_name` with each: one for the connection, and one that signs lease
  messages and that only the agent's root process reads. `--dry-run` only says
  what it would ask for. Where the CA's key is, `upkeep-ca sign DIR MACHINE --key
  FILE` reads that and prints what it signed, with the CA's certificate and its
  CRL. Back on the machine, `upkeep certificates --install` reads that, and
  puts each part in the file that the config names, once it has checked all of
  them: each certificate against the machine's name, its own key for that use and
  the CA; the CA against the one the machine has, if it has one; and the CRL
  against the machine's, which it must revoke all of and may not be older than.
  If one is wrong, it installs none: another CA, or a CRL that revokes less,
  means that the CA's folder is another or old, and would take back what was
  revoked. A CA or CRL on the machine that is there and can't be used isn't
  replaced either: only a machine that has neither is new. If just the CA is gone,
  the CRL is still compared, and must be of the CA that came. The agent uses them once
  it is restarted. When nothing is due, the first prints `[]` and the others bring
  only a newer CRL, so all three can run on every deployment.
- **What `upkeep-ca` signs.** The machine may be in somebody else's hands, so the
  CA signs only a request for the machine's own name, as its subject and its only
  DNS name, for one use that it may have, once, with a P-256 key and with no other
  extension; else nothing. It never signs a key that a revoked certificate has, nor one
  that it signed for another machine or another use: whoever has a key speaks for each
  name that it was signed for. A machine that was copied from another, or renamed, has
  such keys. Its agent sees that its certificates are for another name, asks for nothing
  with those keys, and says which files to delete, so that it makes new ones.
  Each certificate is kept in `DIR/issued/MACHINE/` before it is printed, so that
  it can be revoked. What a person mixes up, such as an agent's requests signed
  with `--server` or another machine's file, is said as such. On stderr it says what it
  signed, with the numbers, and how many certificates the CRL revokes. When there was
  nothing to sign it says nothing there, so that a timer sends no mail. A CA that has ended
  signs nothing, and in its last year `sign` says each time when it ends.
- **The Upkeep server's certificate** comes from the same CA, for the server's
  use alone and for its name alone. `upkeep-server certificates --requests`
  makes its key if there is none, owned by the user `upkeep-server` and
  readable by it alone, and says what the CA has to sign: `upkeep-ca sign` with
  `--server`, which signs nothing else then. `upkeep-server certificates
  --install` checks and installs it, with the CA and the CRL, as an agent does. Without `--requests` or `--install` it shows
  the CA, what it has revoked, and until when the certificate is good.
- **Files.** `tls.cert` and `tls.key` for the connection, `tls.lease_cert` and
  `tls.lease_key` for lease messages, `tls.ca` and `tls.crl`, all in
  `/etc/upkeep/tls`. Two fields with one file are refused, as `--install` would
  write one over the other, and the same key in both makes the lease's
  certificate one that can't be used. `upkeep certificates` shows the CA,
  what it has revoked, and until when each certificate is good. It exits 1 if
  something is wrong, such as a second CA without its CRL.
- **Lifetime.** A year, and never past the CA's own end. A machine asks for a new
  one when 60 days are left, `check-config` warns at 30, and an alert fires then
  too. For the CA's own certificate the alert fires at 180 days.
- **Usage.** Each certificate is good for one thing only: an agent's connection
  (`clientAuth`), an agent's lease messages ("document signing", RFC 9336), or the
  Upkeep server (`serverAuth`). Each has one DNS name, its machine's, and none is a
  CA.
- **What the CA keeps,** in `DIR`: its certificate, the CRL, and every certificate
  that it has signed, by machine. None of it is secret. Keep it with the
  deployment's other files, such as in git, and commit all of it after every sign and
  revoke: without it nobody can revoke a certificate that was signed before. The
  key is secret, and never goes in `DIR`. One `upkeep-ca` at a time works in `DIR`: it
  locks the directory, waits 30 seconds for another, and then refuses. So `DIR` must be on
  a disk that can lock, as every local one can.
- **When `DIR` is wrong,** as after a conflict in git or a commit that left something out,
  `sign` refuses and says what to run ([decision 38](decisions.md)):
  - `crl.pem` doesn't revoke all that is in `revoked/`: no machine is given it, until
    `upkeep-ca crl DIR --key FILE` has signed it again with all of them.
  - `crl.pem` has a conflict: `upkeep-ca crl` takes the file as git left it, and signs one
    with all that each side revokes. Taking one side by hand may lose a revocation whose
    file in `revoked/` was left out of a commit.
  - `crl.pem` is missing or damaged, and the CA has signed something: `sign`, `revoke` and
    `crl` all refuse, as it may have a revocation that is nowhere else. Git has it, and the
    Upkeep server, in `tls.crl`. If it is gone for good, somebody writes `lost` in it, and
    `upkeep-ca crl` signs one with what is in `revoked/`.
  - A name in `issued/` or `revoked/` that isn't a machine's is refused, and shown quoted.
  - It revokes a certificate whose file isn't in `revoked/`, or a certificate's file is
    damaged: then nobody knows whose key that was, and it signs nothing. The file is in
    git's history. If it is gone for good, somebody writes the word `lost` in its place,
    under its name, which has the machine and the number. A machine that asks for nothing
    still gets the CRL.
- **A certificate that is missing, expired or wrong** is a warning, and the agent
  runs root's jobs all the same. It can't connect, and the others don't take its
  lease messages. A member without a CRL takes no lease messages at all. A lease
  message is taken only as an agent writes it, byte for byte, so that no reader
  sees another sender in it.
- **The list of agents.** The deployment writes the agents' names into
  `server.yaml` from its list of machines. An agent with a valid certificate whose
  name isn't in the list is refused, and that alerts.
- **Revoking a compromised agent.**
  1. An admin quarantines it in the UI, or with `upkeepctl agent quarantine`.
     The Upkeep server drops its stream and refuses it, also after a restart, until an
     admin ends that. Its certificates stay valid until step 2, so don't end it before.
     It works on a full disk too. The answer then says that a restart of the server would
     forget it; the server writes it down as soon as it can, and its log says when.
  2. `upkeep-ca revoke DIR MACHINE --key FILE` moves every certificate signed for
     it to `DIR/revoked/`, adds them to the CRL and signs that again. It goes by the
     numbers in the files' names, so a file that is damaged, or has another CA's certificate,
     doesn't hold it up: it says which, and nothing is signed until that is repaired. It has
     read all that it needs before it moves one, and says so when nothing new was revoked. The CRL keeps
     all that the one before it revoked, also if a file in `revoked/` was lost, and
     its number counts seconds, so that it grows also after a CRL was lost. The
     three steps give the new CRL to the Upkeep server, which reads it again by
     itself, and to every other agent, which reads it only when it starts, so it
     is restarted. If the server's own name is revoked, `upkeepctl` needs the new CRL
     too, in `~/.config/upkeep/crl.pem`: without one it goes on trusting that machine,
     as does a browser.
  3. A machine with revoked certificates and none issued gets nothing from
     `upkeep-ca` until `sign` is given `--rebuilt`. The machine's agent asks for
     nothing while its certificates are revoked, but root on it could make new
     keys, so use `--rebuilt` only once it has been rebuilt.
  4. From then on, no member takes its lease messages. So nobody in its group goes
     down until it has new certificates, or is out of `members` and the others have
     forgotten its lease, if they had noted one.
  5. Once it has new certificates, the admin ends the quarantine, in the UI or with
     `upkeepctl agent quarantine AGENT --end`. Until then the server refuses it, and with it in
     `members` nobody in its group gets the lease.
- **Replacing the CA,** before its ten years are over, or because somebody else has its
  key ([decision 53](decisions.md)). Every machine can trust two:
  1. `upkeep-ca init` makes the new one, in another folder.
  2. Its `ca.pem` and `crl.pem` go below what is in `tls.ca` and `tls.crl` on every
     machine, the server's first. The server reads them by itself; the agents are restarted.
     Whoever else checks the server by this CA needs both CAs too: `~/.config/upkeep/ca.pem` of
     `upkeepctl`, with both CRLs in the `crl.pem` beside it if there is one, scripts, and a
     proxy in front of the page.
  3. Each machine, the server's too, gets certificates from the new one: delete its old
     ones, so that `--requests` asks for new ones, and do the three steps with the new
     folder and key. The order doesn't matter. `--install` keeps both CAs.
  4. Once every machine is in the new folder's `issued/`, only the new CA's stay in `tls.ca`
     and `tls.crl`, and the agents are restarted.

  The new CA doesn't know whom the old one revoked. A machine that was revoked and not
  rebuilt gets no certificate from it because nobody signs one. Until step 4, revoke a
  machine in each folder that has signed for it, and do the three steps with each of those.

  Somebody who has the old key can make certificates that are taken until step 4. So
  if that is why it is replaced, pause the schedules, and do it in one go. A
  certificate never outlives its CA, so with 60 days left every machine asks for a new
  one at every deployment: that is when to have begun. The alert at 180 days ends on a
  machine once it has the new CA too.

## Sign-in, monitoring and UI

- **Sign-in.** Each way in takes one kind of credential
  ([decision 19](decisions.md)):

  | Way in | Who | Credential |
  |---|---|---|
  | Agent port, 8443 | agents | a client certificate from the Upkeep CA, for a name in the list of agents |
  | People port, 9443 | people in a browser | OIDC as viewer, operator or admin; for changes, the provider's word in the ID token that there was a second factor |
  | People port, 9443 | `upkeepctl` and scripts | an API token with a role and an expiry; its SHA-256 is in `server.yaml` |
  | People port, 9443 | `upkeepctl`, for a person | a session of its own, for a code that the page showed that person; it has their name and role, and ends with the page's: when they sign out there, sign in again, or get another role |
  | Local socket on each machine | root | the caller's user ID |
  | Local socket on the server | root | the caller's user ID; an admin there, also without `people` ([decision 79](decisions.md)) |
  | The agent's socket for `upkeep-connect` | that service | the caller's user ID |
  | Metrics, 9138 and 9139, each off until it is enabled | Prometheus | none: they can only be read, and a firewall says by whom |

  The agent port serves only the agents' stream, and the people port never
  asks for a client certificate.
  - **The page's sign-in** ([decision 46](decisions.md)): OIDC's authorization
    code flow with PKCE, a state and a nonce, at the provider that
    `people.sign_in` in `server.yaml` names, with a file for the client's secret
    that only the server's user can read. The role is the highest that the
    person's groups give, by `people.sign_in.roles`, from the ID token or else the
    user info; somebody in none of them can't sign in. The server keeps nothing
    for a sign-in on its way: the browser's cookie has it, under an HMAC. A
    session lives in the server's memory for 12 hours at most, 20 for one
    person. Signing out ends it, and the runs it
    follows. When the provider confirms the same person with another role or none, at a
    sign-in or a second factor, their sessions with the older role end. A request whose
    body comes after its caller's session has ended changes nothing. A restarted server
    signs everybody out. The server asks the provider only over HTTPS, for eight sign-ins at a
    time, and each sign-in comes back once. Another site that sends the browser to
    `/sign-in` leaves the session that there is as it is. Browsers should see a
    certificate that they can check, from `people.tls` or a proxy in front;
    nobody adds the Upkeep CA to a browser, as it isn't limited to some names.
  - **The second factor** ([decision 51](decisions.md)). A session **can only look**
    until the ID token of a sign-in to it says that its person used a second factor:
    `mfa` in `amr`, or the `acr` that the setting names. With `people.sign_in.second_factor`,
    the first change sends them to the provider again, as the client that is named
    there or the same one, unless their sign-in already said it. The server doesn't ask
    when the second factor was used: how long one counts is the provider's to decide, by
    the length of its own session, and one that it remembers counts. It has to be the same person, the session gets a new
    cookie, and it ends when it would have. Then they say yes to what they asked for, which
    the browser's tab kept. A change by a session also has to come from the page
    itself, by its `Origin`. Without the setting, the page can only look.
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
    `upkeep status` say where it answers and whom systemd was told to let in, and also when what
    answers can't start, or when somebody has changed the unit since the port was opened. A
    change that came with the package doesn't show.
  - **It answers GET and HEAD of `/metrics` and nothing else,** over HTTP, without a sign-in:
    5 seconds to ask and 10 to be answered. Of 256 connections, one more ends the oldest. A
    firewall says who gets in. The metrics have no reasons, commands, output or people in them.
  - **It never says what is old.** When the file is over 90 seconds old, or can't be
    read, the answer is `upkeep_agent_up 0`, or `upkeep_server_up 0`, and nothing else. Otherwise it
    is 1.
  - **It can read its file and no other.** It can't see the machine's other files, share
    memory with its programs, or connect to anything, also when somebody has broken into it.
  - **Metrics:**
    - since when each job has blocked the agent, or 0 while it doesn't;
    - when each job last succeeded or had nothing to do, and when the agent
      first had it, kept in `jobs.json` in its state directory. A run that
      ends as reboot pending, and the run of an unblock, aren't successes;
    - since when a reboot is pending, and for which step of which job;
    - the step that runs now, since when, and its limit by its `timeout` and
      `retry`, or for a reboot by `boot_timeout` and the peer checks;
    - in a group, since when the machine has the lease, and the leases of
      others that it has said yes to and hasn't heard are over;
    - whether the agent is connected to the Upkeep server, since when, and how
      many times it was cut off since it started;
    - when its certificates expire;
    - its name, version, server, group, and its group block's hash.

    A job's label is `upkeep_job`, as Prometheus keeps `job` for its own.
  - **Alerts:** `monitoring/alerts.yml`, Prometheus rules that read these
    metrics, so they work while the Upkeep server is down, and some of them the
    server's, below. Prometheus's jobs have to have the names above:
    - the Upkeep server is down: none of its agents is connected to it;
    - an agent is lost: it isn't connected while others are, or it has stopped
      writing its metrics for more than 5 minutes;
    - an agent was cut off more than 10 times in an hour: a copy of the
      machine may have its name and certificate, as the server lets the newer
      stream of a name count;
    - a run is stuck in a step: 30 minutes past the step's limit;
    - an agent is blocked. This stays for 3 days when the machine says nothing any more;
    - a job hasn't succeeded for 14 days, or since the agent first had it;
    - a group's members disagree: their group blocks differ. It names each
      member and its hash;
    - a member has had the lease for 4 hours, such as after work by hand;
    - members have waited 4 hours to hear that a lease is over, while the
      member that had it doesn't say that it has it: one alert for each lease;
    - a certificate expires within 30 days; the people port's within 14, and the
      CA's, which nothing renews, within 180;
    - the Upkeep server has stopped writing its metrics for more than 5 minutes;
    - nothing of Upkeep's answers Prometheus on a machine for 20 minutes;
    - an agent in the server's list, or the server that the agents name, isn't among
      Prometheus's targets, or has given it no metrics for 14 days;
    - a schedule is blocked, once for each agent that its job failed on. This stays as
      that of a blocked agent does.

    The numbers are in the file, to change there.
  - **The Upkeep server's metrics,** for what only it knows: its version; the agents in
    its list; for each schedule, with its name and job, and each agent that the job has to succeed on, since when a
    failure there has blocked it, and 0 for an hour after that, or until it restarts; when it wrote the file; and until when its own certificate is good. Its unit
    makes the directory, and keeps it when the server stops.
    `upkeepctl schedules` says which run blocked a schedule, and why.
- **UI.** Names, colours and times instead of sentences, and each kind of
  page looks like what it shows. Four lists in the side rail: Agents, Groups,
  Schedules, Activity.
  - **Built so far** ([decisions 46, 49, 50 and 51](decisions.md)): the page is in the
    server's program and uses the same API as `upkeepctl`. All that is below is there. An agent's status is the first of those below that is true, without
    refused, which the server doesn't keep
    ([decision 47](decisions.md)); beside it, what the agent says: the runs that
    block it and why, the step that waits for a reboot, its part in the lease, a
    certificate that expires within 30 days.
  - **Search**, from every page with `/` or Ctrl+K: agents, groups, schedules, jobs,
    each with how many agents have it, runs, the text in their output, and "Run patch on ldap01". It looks in
    the output of the latest runs first, for two seconds, and says how far
    back it came. When no agent matches by name, group or
    status, facts count too: `kernel` lists every agent with its kernel, and
    the run that reported it, with its age. Before anything is typed it shows what needs attention, what runs, and what one can look for, with names and
    facts that this server has. What is typed is split at spaces, and each word
    is looked for by itself, in an agent's facts, name, group and status. A key
    with a value has to be a whole word of a fact, apart from capitals:
    `updates.pending=1` doesn't find 10, and `os=AlmaLinux` finds
    `os=AlmaLinux 9.5`. With `*` for any text, `>`, `>=`, `<` and `<=` between numbers, `!=`, and `!key` for the
    agents that don't report it, or not any more. `find-updates:updates.pending=0` asks only for what that job reported. `version 0.1.0` finds the agents of that version, and not of 10.1.0. The filter on Agents finds in the same way. The
    search and Activity also find a run by its result, and by the words that the
    page had before: "failed" finds what is blocked too, and "passed" what ended well. A run's number, as in `patch #55`, finds it however old it is.
  - **Agents**, the landing page: one table, sorted by name. A click on a
    column's title opens the values in that column, with how many agents have
    each, to tick and untick: "Blocked" and "Running patch" under Status, days
    under Next change. Nothing ticked shows everything. The same menu sorts,
    and nothing in it moves while it is open. What is ticked stands beside the
    search box and in the page's address, and so does the order, so a filtered list can be
    bookmarked. An address of 0.1.0, with `last=failed-patch`, opens with Failed
    and Blocked ticked.
    Each agent has **one** status, the first of these that is true:
    quarantined, down, lost, blocked, config differs, running, certificate
    expires, reboot pending, paused, state unknown, runs unknown, online. Beside it are the last run that may have changed the machine (decision 69), or
    *never*, *unknown* where the server doesn't know the agent's jobs, and *none* where none of them needs the lease;
    and the next job that needs the lease. Below the last change stands what has had nothing to do since. A run that failed, blocked the agent or was
    deferred comes before it, and under Needs attention, until that job ends well, so a
    later check doesn't hide it. One that blocked the agent stays as the last change once the agent is unblocked. Each leads to its run, as does a
    status that a run caused. Blocked says at which step, and Reboot pending when the machine may reboot. One of the connection or the certificate leads to
    the agent's connection, and the next time to its schedule.
    With one job chosen above the list, which the address has too, it has only the agents with that job (decision 70): its last run, whatever became of that; its last
    success, by the age of which one can filter; and its next. A last run that left a reboot to do says so, and once the machine has rebooted, *rebooted since*; while
    that reboot waits, *reboot pending* stands below the last success. One that never succeeded is the oldest. Above the list is on how many agents the job is, who
    doesn't have it, and who may, as the server doesn't know the config. What needs attention is the same as without a job, and if that is a run of another job, it
    stands below the status.
  - **An agent:** a table of its jobs, like a Jenkins server's: each job with
    its steps under its name, its last run, what it last reported, with the way
    to its facts, the runs before that, when each schedule runs it
    next, and Run. On top it says what blocked it, with the last lines that the check printed, what a reboot waits for, or what ends
    when a certificate does, and leads to that part of the guide. Then *Activity*, with what the page Activity has, for this agent only, but not the turns that a schedule skipped, as it says; its connection; and
    its config. Pause, which has the
    schedules skip it, and for an admin Quarantine.
  - **A job on an agent** has a page of its own: its steps in order, with the
    part that needs the group's lease underlined, and its runs. A run is a bar
    of those steps, as wide as each one's share of that run's time. Any number of steps fits. The runs go on with *Older*, and have the choices of Activity. The text
    box finds who asked for one, the schedule and a step.
  - **A run:** its steps on the left, with their time, and the output on the
    right, live, with search in it. It opens at the step that failed,
    or at the one that somebody chose, which is in the address. Abort is there until
    the job's point of no return has started. One
    line says what went wrong, whether anything was changed or put back, and
    what to do. Its facts, before and after, are beside the output. Abort and
    Run again. *Older* and *Newer* lead to the job's runs beside it on the
    same machine, and stay on the step that was chosen, on all output or on the
    facts. The facts of a run that isn't the latest with any say so, and those of the latest name what earlier runs reported and it didn't.
  - **A fact:** its value in each run of that job on the agent, those marked in which it is another than in the run before.
  - **A group:** on top, whether something is running now: which job, what
    each member is doing, who holds the lease and who waits for it, or when
    the next run is, and the schedules that run something on it, or that skip it as
    the server can't tell who is in it. Below it, the past runs over the group, each named by its job, with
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
    The page has the last 50 runs of each job of a member and the last 100 of a schedule. It says since when its past runs, and the lease's log, are
    complete, if the server has more.
    In the list of groups, those come first that run, or have a member that is red or of which the server doesn't know something.
  - **Schedules:** those that are blocked first, then those that run, the others by their next start, and last the paused ones. If a last run
    didn't pass everywhere, it says on which agents. Above them are the freezes that aren't over, and *Freeze…* asks for the days and says which runs that somebody asked for aren't made then. Below them are the starts of the next seven days, by `/schedules/coming`. The page asks for those
    again when a schedule has changed or has started, and a minute after it didn't get them.
  - **A schedule:** its agents against its last runs, as a grid, and who
    changed it, when and why. An agent's turn that has no run, such as one
    that was skipped, leads to its line in the schedule's run. *Older* adds runs to the grid, and more of its changes. With more than 40 agents, a
    choice there and on a run shows only those that didn't pass. *Run now* says
    on which agents, where only the steps before the lease, and why not on the others, by `/schedules/{name}/now`. Pause, resume, skip next, run now, edit and duplicate are here.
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
    that aren't saved asks first. A deleted schedule keeps its page, with its
    runs, its changes, and who deleted it. What stands beside the form comes from the
    server, by `/schedules/check`, so the page has none of the rules.
  - **Activity:** one feed of runs, connections, alerts and what people did. *Older* goes on to the first thing that the server has, and
    beside it stands how far back the list goes. The server applies the choice of a result and of the last day to show, and the page the filter
    by text, so that finds only what is loaded, and says so. A run that passed in a schedule's run is on that one's page once it has ended, and in its agent's own list. It has a year, and of each agent at most 5,000 of each kind. For who has scrolled down, what is new waits behind a button. An agent of which there is more in that time than the list has is named. All choices are in the address.
  - Every action asks for a reason, for the audit log. A button that can't do anything now is
    grey and says why.
  - A status that needs attention says which run caused it and which rule
    applied, such as "patch #11 asked for a reboot, but it may only reboot at
    02:00–05:00".
  - A schedule skips an agent that is paused, quarantined or not connected. One that is blocked is
    asked, and refuses a job that needs the lease. The schedule's run says which.

## What Upkeep won't do

The reasons are in [decision 25](decisions.md).

- Know packages, kernels, package managers or clusters, or read a tool's
  output. Scripts do.
- Update containers. Your own patch script can, in the same run. No script comes with
  Upkeep.
- Take a patch back. `undo` only runs a step of the job. A blocked agent waits for a person.
- Run a command it was sent. There is no remote shell.
- Take a parameter, a file or a secret when a job is started. A job is always
  run as the agent's config has it.
- Run a workflow across machines, where one machine's job starts another's or
  passes something on to it.
- Let a fact decide anything. Only exit codes do.
- Start a job because something happened. Schedules start jobs, and people do,
  in the UI, with `upkeepctl` or through the API.
- Have checks, jobs or groups defined on the server.
- Keep an inventory or report vulnerabilities.

## What it's built from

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
