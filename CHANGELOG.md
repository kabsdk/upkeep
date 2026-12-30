# Changelog

What each release of Upkeep changed. Each increment adds its lines under *Unreleased*.

## Unreleased

- **The README and the guide's first page are new.** The README begins with the demo and an example, and says what you need. The first page tells one good night and one bad one, and then explains the words. How a member says yes to the lease is under [How the lease works](https://kabsdk.github.io/upkeep/#lease-rules) now.
- **The guide has a page for each topic.** The page *The web interface and upkeepctl* is gone: its sections are under *Running and scheduling*, *Sign-in and access* and *Jobs*. The alerts, the restore, the move of the server and the audit log are with the backup. Every old address of a section leads to its new page.
- **The guide says how to [start a job yourself](https://kabsdk.github.io/upkeep/#start-a-job),** and what to do when [a job failed, but its agent is not blocked](https://kabsdk.github.io/upkeep/#failed-unblocked). Both were spread over other sections.
- **The guide is right where two of its places disagreed.** After a break-in, a machine that is [restored or rebuilt](https://kabsdk.github.io/upkeep/#restored) must not get its old key back from a backup or a secret store. While the Upkeep server is down, a reboot that takes longer than `boot_timeout` can block the agent. And a run that failed and changed nothing does not block its schedule, unless its job has no step with the lease and somebody has set the schedule to stop after a failure. When the server [moves or is replaced](https://kabsdk.github.io/upkeep/#move-server), look at what `restore` says about quarantined agents before you start it.

## 0.3.1, 2026-12-29

- **The agent takes the server's acknowledgement of a run's messages however soon it comes.** If it came at once, the agent threw it away, and sent those messages again after 30 seconds. Nothing was lost or shown twice.

## 0.3.0, 2026-12-29

- **Before the upgrade:** every step of a job has to say `lease: true` or `lease: false`. `check-config` refuses a step that says neither, and an agent with such a config does not start. Until now a forgotten key counted as `false`, so two members of a group could go down at once.
  0.2.0 accepts both, so change the configs first. Look at every step, as `check-config` of 0.2.0 does not notice one that you missed. `lease: false` keeps what a step without the key did. But [a step in which the machine may be down](https://kabsdk.github.io/upkeep/#steps) or half changed needs `lease: true`, and so does the check afterwards that decides whether it works again.
- **Before the upgrade:** `reboot_limit.boot_timeout` is a day at most now, and `check-config` refuses more, so that a machine that does not come back from its reboot is called lost within a day.
- **Before the upgrade:** look at your scripts that start jobs with `upkeepctl run`, `upkeepctl schedule run` or the API. A start is now refused while the agent or the schedule is paused, or there is a freeze, [unless the script says `--despite-pause` or `--despite-freeze`](https://kabsdk.github.io/upkeep/#despite), in the API `"despite": ["pause", "freeze"]`. A run of a blocked schedule is always refused. Upgrade `upkeepctl` with the server, because an older one cannot say this.
- **A machine's key can be made before the machine, and kept in a secret store.** `upkeepctl key agent NAME --out FILE` and `upkeepctl key server NAME --out FILE [--pem FILE]` make the key's file and print its line for the list of machines, without asking a server. `upkeep-agent check-key FILE HASH` and `upkeep-server check-key FILE HASH` say whether such a file would be this machine's key, before a tool puts it in place. So a tool sets a machine up again [with the key that the others know](https://kabsdk.github.io/upkeep/#keys-from-a-store). Whoever can read the store has every key in it. `register` and `key` work as before.
- **A run that failed without changing the machine does not block its schedule,** as when its `pre-check` fails. The agents after it are skipped in that run as before, and the schedule's next run tries again.
  A failure after a step with the lease has done something still blocks the schedule, and so do a blocked agent, a lost one, and any failure of a job that has no step with the lease, if its schedule is set to stop. The agent's turn in the schedule's run says that the schedule is not blocked.
  So `UpkeepScheduleBlocked` does not come for such a failure any more. `UpkeepNoSuccess` does if the job goes on failing, after 14 days as it comes. For a job that runs every night, [a smaller number](https://kabsdk.github.io/upkeep/#no-success) tells sooner.
  [What to do after such a failure](https://kabsdk.github.io/upkeep/#failed-unblocked) says the same.
- **Nobody starts something in a pause or a freeze without knowing.** The dialog of *Run now* and of a job on one agent says in bold who paused it and why, or what the freeze is for, and its button is *Run anyway*. Activity shows what was passed. If somebody pauses it while the dialog is open, nothing starts, and the dialog then says so.
- **One job can be paused on one machine,** while its other jobs and the job's other machines go on: *Pause patch…* on the job's page, or `upkeepctl agent pause AGENT --job JOB`. Pauses [add up](https://kabsdk.github.io/upkeep/#add-up): ending one ends no other. Only whoever resumes a paused machine also resumes the jobs that were paused on their own there. The button on a machine's page is *Pause all jobs* now.
  An older server does not start with such a pause in its database. Before you go back to one, end them all. One that ended by its own time is in there for another day.
- **Nobody starts a run of a blocked schedule.** Until now such a run could send the update that had failed on one machine to the next. The schedule's page has *Run patch…* beside each agent that failed, as the job's success there ends the block. *Resume anyway* is as before.
- **A freeze ends a run that a person started too,** for the agents that still wait when it begins, unless the start was made despite the freeze. A run that somebody asked for before the upgrade is still made.
- **A deferred run does not stay as an agent's last run** in the list of agents and in `last` of the API once another run has ended. It is still among the agent's runs, in the schedule's run and in Activity. A run that failed or blocked the agent stays until its job passes, as before.
- **A lease that root takes by hand is not shown as a job any more.** One `upkeep-agent lease take` left a row `lease` in the table of the machine's jobs for good. These runs are in Activity and in the lease's log on the group's page, now also those that did not get the lease or give it back, with who asked and why.
  While root has the lease, the agent's page says so, with [the command that gives it back](https://kabsdk.github.io/upkeep/#by-hand), and warns if the machine went down before the checks of the other members had passed.
- **The group's page does not say *Lease is free* while a member asks for the lease,** as after a boot of a machine whose lease root took by hand. It names the member, and the agent's page says what to do.
- ***Needs attention* counts only an agent that waits for a person:** one that is quarantined, lost or blocked, whose config differs, or whose state or runs the server does not know. A last run that failed is still shown as failed, in red, and does not
  count any more. Nor does a reboot that is pending, which is not in a warning's colour now, or a machine that is down for its job's reboot, which is in the colour of a run. The filter, the search and the list of one job go by the same.
- **The number beside *Groups* also counts a group** with a member whose state or runs the server does not know, or which is not in the list of machines.
- **A new alert, `UpkeepRebootPendingLong`,** for a machine that has needed a reboot for more than 8 days. Give Prometheus the new `alerts.yml`. If your job that reboots runs less often than every week,
  [set its number](https://kabsdk.github.io/upkeep/#no-success).

## 0.2.0, 2026-12-27

### The upgrade from 0.1.0

**Upgrade all machines in one go.** There are no certificates any more. So an agent of 0.1.0 does not connect to the new server, nor a new agent to that of 0.1.0. **Back up the server's database first,** because 0.1.0 does not start
with the newer one, and without the copy there is no way back. [Upgrading from 0.1.0](https://kabsdk.github.io/upkeep/#from-0-1-0) says what to change before, and has the steps in their order.

### Security

All of this is wrong in 0.1.0.

- **A stranger could fill the server's memory** through the people port, with many requests on one HTTP/2 connection. The port speaks only HTTP/1.1 now, and a request ends with its connection.
- **Somebody who had broken into a member of a group could block the others without end,** with leases for jobs that nobody has. All of these are one block now, and `sudo upkeep-agent status` has [the command that ends it](https://kabsdk.github.io/upkeep/#unknown-lease).
- **Somebody who had broken into a machine could hold up a schedule,** with a run that ended in a word that only the server uses. The server keeps such a word as `unknown`, and the schedule goes on.
- **A name could pass for root or for somebody else** in the log and in *Activity*, with a character that nobody sees or a letter of another script. It gave no rights. [Such a name has a mark now](https://kabsdk.github.io/upkeep/#audit-log), or the email address or the ID in its place. An agent could also name somebody who had not asked for its run. That has "the agent, which says: " before it.
- **`upkeep-server check-config` could repeat text that somebody had put into the files of `people.tls`,** and that could change what root sees in the terminal. It repeated nothing of a real private key.

### What stops working, or has another name

- **`upkeep`** is [`upkeep-agent`](https://kabsdk.github.io/upkeep/#machine), also in rules of `sudo`, in scripts and in jobs. A rule that you already have for all of `/usr/bin/upkeep-agent` allows more than in 0.1.0: also to start jobs, and to decide which keys the machine trusts.
- **`upkeep unblock`** is [`upkeep-agent resume`](https://kabsdk.github.io/upkeep/#recover). It runs the step that failed again, and then every step after it. If that succeeds, the schedule goes on at its next time, which it did not do after an `unblock`. To hold it back, pause it.
- **`undo`** in `agent.yaml` is gone, and Upkeep reverts nothing any more, because it cannot know what a script did. After the first step with the lease has begun, nobody can abort the run. From there to the last step with the lease, a failure blocks the agent.
- **Exit code 12** of a step with the lease is a failure, and after 11 the run goes on. Before the first such step, [both end the run](https://kabsdk.github.io/upkeep/#exit-codes), as they did.
- **Certificates,** their CA and their CRL are gone: the program and package `upkeep-ca`, the command `certificates` of `upkeep-agent` and `upkeep-server`, `tls` in `agent.yaml`, and `tls` and `agents` in `server.yaml`. Each machine has [a key](https://kabsdk.github.io/upkeep/#keys)
  instead, which does not expire, and the file `/etc/upkeep/machines` says whose keys count. `people.tls` stays.
- **`UPKEEP_CA`, `ca.pem` and `crl.pem`** of `upkeepctl` are gone. It knows the server by [the hash of its key](https://kabsdk.github.io/upkeep/#first-upkeepctl), which stands behind the address. A proxy or `curl` needs [what `upkeep-server key --pem` prints](https://kabsdk.github.io/upkeep/#pem) in place of `ca.pem`.
- **`UPKEEP_SERVER`** in a script needs `UPKEEP_TOKEN_FILE` beside it, unless it says the same as `~/.config/upkeep/server`. `upkeepctl` sends the token in `~/.config/upkeep/token` only to the server in that file. If one of the two variables is set and empty, it stops.
- **`upkeepctl` of 0.1.0** has to be upgraded with the server, also on your own computer. The server refuses its changes to the schedules while there is a freeze, because they would end the freeze.
- **`upkeepctl agent quarantine AGENT --end`** is refused while the agent has the same key as before, unless you add [`--same-key`](https://kabsdk.github.io/upkeep/#after-a-quarantine). A quarantine now puts out every key that the agent has had.
- **Port 443** is 9443 for the web interface, the API and `upkeepctl`, unless `people.listen` names a port. The server has no right to a port below 1024 any more, but [you can give it 443](https://kabsdk.github.io/upkeep/#port-443).
- **HTTP/2** to the web interface's port is gone. Change a proxy that is set to speak only that to the server.
- **`metrics.textfile`** in `agent.yaml` is gone, and node_exporter is not needed any more. Prometheus reads each agent on port 9138 and the server on 9139, after you have [turned the metrics on](https://kabsdk.github.io/upkeep/#metrics). It needs the new `alerts.yml`, version 2.42 or later, and
  the job names `upkeep-agent` and `upkeep-server`.
- **`/usr/bin/upkeep-connect`** is `/usr/libexec/upkeep-agent/upkeep-connect`. With the old path in a unit of your own, the agent does not connect.
- **The package `upkeep-server`** needs `upkeepctl` on the same machine, so whoever removes `upkeepctl` there removes the server.

### What your scripts, rules, bookmarks and alerts notice

| Where | 0.1.0 | Now |
|---|---|---|
| Metrics | `upkeep_certificate_expiry_timestamp_seconds` | `upkeep_server_people_certificate_expiry_timestamp_seconds`, only for `people.tls` |
| Metrics | `upkeep_blocked_since_timestamp_seconds`, only while a job is blocked | 0 while it is not, so ask for `> 0` |
| Metrics | `upkeep_schedule_blocked_since_timestamp_seconds`, only while a schedule is blocked | 0 for an hour after that, so ask for `> 0` |
| Metrics | The last values of a program that has stopped | Only `upkeep_agent_up` or `upkeep_server_up`, which is 0 |
| Metrics | | New: `upkeep_server_info`, `upkeep_server_agent_info`, `upkeep_server_list_usable` |
| Alerts | `UpkeepCertificateExpires`, for every certificate | Only for that of `people.tls` |
| Alerts | `UpkeepBlocked`, `UpkeepScheduleBlocked` | They stay for 3 days if the machine says nothing any more |
| Alerts | | New: `UpkeepNotScraped`, `UpkeepAgentMetricsMissing`, `UpkeepServerListUnusable` |
| Job log | `UPKEEP_UNBLOCKS` | `UPKEEP_RESUMES` |
| Job log | `UPKEEP_RESULT=unblocked` | Gone: a resumed run ends like any other |
| API, `/agents` | `certificate`, `expires`, the status `certificate expires` | Gone |
| API, `/agents` | The status `online`, with `state_unknown` | The status `state unknown` |
| API, `/agents`, `/schedules` | `next` | The first start that no pause, freeze or skip holds back. In `/agents` it can be a run that somebody asked for, which `/schedules` has as `once` |
| API, `/schedules` | `missed`, also of a start during a pause | Not for a start during a pause |
| API, `/agents/A/config` | `no_return` of a step | Gone |
| API, `/agents/A/runs/R/facts` | `before` and `after` of a key | One entry for each `step`, with `key` and `value` |
| API, `/agents/A/quarantine/end` | Lets in any key | Needs `"same_key": true` for the key from before |
| API, `/server` | `certificates` | `people_certificate_until` |
| API, `/activity` | Every run | Without what passed in a schedule's run that has ended, except with `?agent=` or `?result=`. `/runs` has each |
| API, `/activity`, `/runs` | At most 50 and 150 runs of one agent | As many in 24 hours, and `left_out` says how many more |
| API, `PUT /schedules` | `schedules` | Also `freezes`, or it is refused while there is a freeze |
| Search, filter | `updates.pending=1` finds 10 too, and `kernel=5.14` finds `5.14.0-570` | A key with a value is exact. `5.14` alone finds both |
| Search, filter | `pending=1` finds `updates.pending=1` | Only the whole key does |
| Bookmarks of *Agents* | `last=passed-patch` | Only runs that may have changed the machine |
| Bookmarks of *Agents* | `last=passed-find-updates`, of a job without the lease | Finds nothing |
| Web interface | *Passed* | *Succeeded* or *Nothing to do*. Bookmarks and the search still take the old word |
| Web interface | *Failed*, of a run that blocked its agent | *Blocked*, which "failed" still finds |
| Web interface | *In service*, of a member | *Online* |
| `upkeep-server check-config` | The row `page` | The row `sign-in` |
| `upkeep-server check-config` | Exit code 0 | 1 also if the server could not start again with its key or its list of machines, or would let nobody in |

**If a script of yours looks for words** in what Upkeep prints, logs or answers, or in an alert, look at it again. All texts have `is not` and `cannot` in full. "The server" is "the Upkeep server" where a text names it first, "signed in to the page" is "signed in to the web interface", and a
schedule's run is "schedule apps #10". Beside what is listed here, no field, result, metric, setting or alert has another name. What is only new in the API is in [the spec](docs/architecture.md).

### What is new

- **Root on the server's machine** needs no token: [`sudo upkeepctl`](https://kabsdk.github.io/upkeep/#root-on-the-server) works as an admin there, also when nobody can sign in.
- **Whoever is not let in** is named in the web interface and in the server's log, with the reason. On the machine, `sudo upkeep-agent status` prints the command that helps.
- **[Freezes](https://kabsdk.github.io/upkeep/#freezes):** days on which no schedule starts anything, such as over Christmas.
- **[A pause can have an end](https://kabsdk.github.io/upkeep/#pause-until),** one start of a schedule can be skipped, and a schedule can run once at a time that you choose, or be duplicated.
- **[*Coming up*](https://kabsdk.github.io/upkeep/#coming-up)** has what starts in the next seven days, and what may be in its way. *Run now* says on which agents a schedule would run, and why not on the others.
- **[The last change](https://kabsdk.github.io/upkeep/#last-change)** of each machine is in the list of agents, which can also be [of one job](https://kabsdk.github.io/upkeep/#page-agents).
- **The tab *Config* of a run** has the file that it began with, and what has changed since. The server keeps the older versions, so replace a secret that was ever in one.
- **[Facts](https://kabsdk.github.io/upkeep/#find-by-fact)** belong to the step that reported them. You can look for `updates.pending>0`, `kernel.running=5.14*` or `!updates.pending`, in one job too, and see one fact run by run.
- **Activity goes back a year,** and every list goes on. The search finds a run by its number, such as `backup01 patch #55`, and the agents of `version 0.1.0`.
- **`upkeepctl`** has `facts`, `config AGENT RUN`, `agents --job`, `runs` with `--job` and `--result`, `schedules coming`, `schedule now`, `schedule skip` and `schedule run --at`. A pause takes `--until`, and a long list `--before`.
- **SELinux** in enforcing mode has been tried on AlmaLinux 9 and 10, and denied nothing.
- **[The guide](https://kabsdk.github.io/upkeep/)** is new, with a search over all its pages, and the demo is the server's own web interface.

### What was repaired

- A machine without `systemd-logind` may not have rebooted at the step for it.
- `upkeep-agent check-config` repeated what was in a file that it was given by mistake, such as a private key. If that happened, it is in the log of whatever ran it.
- `upkeepctl` found no address and no token without `HOME`, as in a systemd unit. Behind a firewall that drops what it sends, it waited for two minutes, and now for 10 seconds.
- `upkeepctl token` took an end that had passed. `upkeep-server check-config` warns of a token that has expired.
- In the web interface, the column *Next* of *Schedules* was cut off in some windows. In the editor of a schedule, the click after the choice of a group or an agent could be lost, so the days or the time stayed as they were.

## 0.1.0, 2026-12-23

The first release. Upkeep runs the maintenance jobs that you define on each Linux machine, one group member at a time, and does not let
the next one start until the last has passed its checks.

- **An agent on each machine** runs jobs of steps and checks, each command in a systemd unit of its own. It reboots the machine when a step
  asks for it, and carries on afterwards. A job whose last checks fail blocks the machine until somebody has looked.
- **Groups:** the members give each other a lease, so that no two of them are down for a job at once, also while the Upkeep server is down.
- **One server** with schedules, a page, an API and the command `upkeepctl`. It can only ask for a job by its name: what a job does is in a
  file on the machine. People sign in with OIDC, and need a second factor to change something.
- **Certificates** from a CA of its own, `upkeep-ca`; metrics and alerts for Prometheus; backup and restore of the server.
- **Tested** on AlmaLinux 9 and 10, Ubuntu 24.04 and Debian 13. It needs systemd 240 or later.

**What to know first:**

- Nobody outside the project has reviewed its security.
- Settings may change until version 1. Each release says here what to do first.
- The packages are not signed, and are in no repository.
- The page is made for a desktop.
- SELinux in enforcing mode has not been tried.

## Builds before 0.1.0

For whoever ran a build of `dev`. Nobody else needs to read on.

**Before you upgrade.** The server first, then the agents. For the changes since the last build they also understand each other the other way round.

- **The agent refuses a few more configs, and does not start with one.** Check each machine first: `make build`, copy `bin/upkeep-agent` to it, and run
  `sudo ./upkeep-agent check-config`. New are: `numactl`, `fakeroot`, `pkexec`, `run0`, `bash-static` and interpreters with a version, such as
  `node-20`, as a command's program (name the script itself, or put the command in a script); a YAML tag, such as `!secret`; a key that gets an
  empty value through an alias; and a script whose `#!` line gives its interpreter a file that is not root's.
- **An API token cannot be called `root`:** the server does not start with one. Rename it first.
- **API tokens shorter than 32 characters are no longer taken.** `upkeepctl token` makes longer ones. If you made one up by hand, make a new
  one before you upgrade the server. Its log says when a short one comes.
- **If you copied the example of `server.yaml` from `docs/architecture.md`, look at its token.** Its `sha256` was that of the word `test`, so
  anybody who reached the people port could run jobs with it. If yours starts with `9f86d081`, take it out, restart the server, and make a new one with
  `upkeepctl token`.
- **A script that starts a job more than ten times an hour on a machine** through the server is refused from the eleventh on, now also for a job
  without the lease or with a `min_interval`. No setting changes that.
- **The sign-in provider is asked only over HTTPS.** If its discovery document names an address with `http://`, nobody can sign in, and the
  server's log says which address. Look at the log after the upgrade if your provider is behind a proxy.
- **Units of your own** in `/etc/systemd/system`: remove them, as the guide says. If you need them, take the packages' new lines over after the
  upgrade, not before: an older agent with `WatchdogSec=` is ended every 10 minutes.
- **Your scripts and alerts:** a reason is one line of text now, so send a commit's first line and not all of it. Every message in the journal is one
  line too, with `; ` between what were lines: look at an alert that counts on the break. The server's log counts what it refuses often, so a
  search for each refusal, or each time that an agent connected, has to look for those lines too. A script that restores the database has to
  resume the schedules, and to delete the databases that the restores keep.
  The guide's old `curl` commands showed the API token to every user of the machine: change a script that you made after them.
- **Take the new `monitoring/alerts.yml`.** The alert for the CA's end comes 180 days before, and not 30, as a new CA has to go to every machine.
- **Copy the CA's `crl.pem` to `~/.config/upkeep`,** beside `ca.pem`, so that `upkeepctl` can tell that the server's certificate was revoked.
- **The next `upkeep-ca sign` may refuse the CA's folder,** if it was wrong already, as after a conflict in git. It says what to run.
- **Going back to an older agent** works only while no job runs, the agent is not blocked and the machine does not have the lease. Stop the agent,
  delete `/var/lib/upkeep/agent.json`, install the older version and start it: it finds out the rest from its runs. Never delete `lease.json` for this.
  An older server cannot show the output of a run called `patch #1.1`.

**What changed:**

- **An agent that keeps very much output starts again.** Before it was ready it read all of it, and systemd ended it after 90 seconds, each time.
  Now it has 10 minutes. If you use a unit of your own, give it `TimeoutStartSec=10min`.
- **A machine that was rebuilt, and has a job every few minutes, gets its other jobs again.** After 20 runs in an hour that took an older one's name
  the server took nothing more of that agent for the rest of the hour. Now it refuses only another run of that kind.
- **Activity and the list of all runs are fast with many runs.** They read all of them each time, and now only the latest of each agent.
- **The package `upkeep-server` has the alerts,** in `/usr/share/doc/upkeep-server/alerts.yml`.
- **The packages ask for systemd 240 or later,** which their units need. They said 237.
- **The documentation site loads nothing from elsewhere,** and is at [kabsdk.github.io/upkeep](https://kabsdk.github.io/upkeep/) (decision 60). The
  demo shows only what the page has.
- **The agent no longer stands still for good when `upkeep-connect` connects at a bad moment.** On a machine in a group, two parts of the
  agent could wait for each other for ever: no job went on, `upkeep status` and `upkeep abort` did not answer, and the group waited if the
  machine had the lease. And whatever else may make an agent stand still: after 10 minutes systemd ends it and starts it again. A command that is
  running carries on.
- **Two groups that become one no longer have two leases** (decision 58). A member of each could keep the lease of its old group, and both
  could go down. Now a machine is sure of its lease only among the members that said yes to it. It asks one that comes in, and starts no
  command and no reboot before the answer, for up to a minute. It holds once every member has the new agent. Still change a group while no member has the lease. An agent that is upgraded while it has the lease asks for it once more.
- **A lease that root took by hand only ends with `upkeep lease release`.** On a machine that was restored and had forgotten it, a later
  `upkeep lease take` that was aborted or too late could end it, and the next member could go down while root still worked on this one. A
  job's forgotten lease could end in a similar way when `agent.json` was deleted. That machine is blocked now, until `upkeep unblock`.
- **The server can start at most ten runs an hour of any job** (decision 52): of the jobs with the lease together, and of each other job. Every
  run that it started counts, also one that was Deferred and one of a job with a `min_interval`. No setting raises it. Root on the machine is not
  bound by it, and no longer uses it up. `upkeep-agent check-config` says it for each job without a `min_interval`.
- **After `upkeep-server restore`, every schedule is paused until somebody resumes it.** The server used to start what was due as soon as it
  ran. Whoever was quarantined or paused in the database that is replaced still is, and the restore says who, and when it cannot know. One row
  that cannot be read no longer costs all of them.
- **Each restore keeps the database that it replaces under a name of its own,** such as `upkeep.db.old-20261222-153000`. Before, the next one
  replaced `upkeep.db.old`, so the wrong copy and then the right one lost what the server had. They are large, and only you delete them:
  `restore` says which there are, how large they are and how.
- **The server does not take an empty or lost database for a new server's.** It does not start, and says what is there and how to put a copy back. A
  restore that is cut off leaves a database that works. A copy that is cut short is refused, and so is a schedule, a pause or a quarantine
  in it that this version does not understand. The server and a restore never work on the database at the same time.
- **One machine with a wrong `group` no longer stops another group's schedules.** An agent that says it is in a group whose members do not name
  it is left out of it. It is shown as *config differs*, the group's own members are not, and the schedules' warnings, the page and
  `upkeepctl agents` say why. What a quarantined agent last said of its group counts for nobody. The API has `outside` for it. And two members
  of a group never have their turn at once in a schedule's run, also when one of them was quarantined as the run started.
- **A role that was taken away ends sooner.** When somebody signs in again, or confirms with a second factor, and the provider gives them
  another role or none, their other sessions end, also those of `upkeepctl`. Until now those went on for up to 12 hours. A link on another site no
  longer ends your session.
- **One agent cannot keep the others out, or fill the server's disk in hours.** Connections that say nothing took every place on port 8443; now
  the oldest that has shown no certificate goes. Still open that port to the agents alone. The server keeps 512 MiB of one agent's output a day,
  and after that only how its runs end, and it takes 10,000 new runs a day. An agent with `runs.max_output` as it comes does not get there. The
  run, Activity and the server's log say when one does. One with very many runs no longer hides the others' in Activity and in the list of all runs.
- **Nobody can push the record of who did what out of the log.** What was asked for and done is written each time. What an agent, a token,
  a person or a stranger can cause without end is written ten times a minute, and then counted: every 30 seconds a line says how many more
  there were, and of whom. The agent takes 60 job requests from the server at once and then 20 a minute, and as many aborts.
- **The people port has limits,** so that somebody who only reaches it cannot keep out whoever has a token or is signed in: 256 connections, of which the oldest that has
  shown no token and no session goes first, ten seconds for a request's body, and for one token or person 32 connections that keep their place,
  64 open requests, 300 changes at once and then 120 a minute, and 20 runs and aborts on one agent at once and then 10 a minute.
- **A job that is asked for is no longer lost when the agent has too many requests at that moment.** The server asks again after 10 seconds.
- **A quarantine works on a full disk.** The agent is cut off at once, and the answer says that a restart of the server would forget it until it
  is written down, which the server does as soon as it can. A pause that cannot be written down fails, and is no longer said to be there.
- **A name in the log and in Activity means one person** (decision 59). Somebody whose name at the provider is another person's too is shown with the
  beginning of their ID there, and one called `root`, or like a schedule, as "root (signed in)". And who asked for a run is what the server knows: a run that
  no request of it became is by "the agent, which says: …".
- **The page says what it does not know,** where it had a green mark: an agent whose runs the server cannot read (*runs unknown*, also in
  `upkeepctl agents`), a group's member that is not in the server's list of agents, a run whose result the page does not know, the step in
  which a run was lost, and a server that has not answered for 20 seconds.
- **`upkeep-ca` loses no revocation when the CA's folder is wrong,** as after a conflict in git, a commit that left a file out, or a
  `crl.pem` that is missing. It used to go on and say nothing. The new `upkeep-ca crl` signs the CRL again, also from both sides of a conflict:
  leave the file as git left it. Only one `upkeep-ca` works in the folder at a time.
- **`upkeep-ca sign` signs a key for one machine and one use only,** and nothing once the CA has ended. The agent of a machine that was copied or
  renamed says which files to delete, so that it makes new keys. `sign` says on stderr what it signed, and in the CA's last year when the CA ends.
- **An older CRL no longer takes a newer one's place.** The running server keeps the one it has and says so in its journal, and
  `certificates --install` compares the two also on a machine that has lost its `ca.pem`. Before, a machine that was revoked could get in again.
  `check-config` and `certificates` say when a second CA has no CRL, and `certificates` exits 1 then. An agent looks every 30 seconds whether the
  server's certificate has expired.
- **The services may do less.** The agent gives up what it has no need of, `upkeep-connect` cannot see `/etc/upkeep` or `/var/lib/upkeep`
  and gets at most 256 MB of memory, and the server at most half of the machine's. None leaves a core dump. The commands of jobs
  have none of these limits.
- **`check-config` warns about an argument that is a file which others than root can write or replace.** If the command's program runs that
  file, they decide what runs as root. If it only reads data from it, leave it: a warning stops nothing.
- **Text stays text.** `upkeepctl`, `upkeep` and `upkeep-server` show what scripts, agents and people said without colours, and without anything that
  moves the cursor or changes the terminal.
- **`upkeep-agent` cannot be removed in the middle of a run,** also one that has just begun or waits between two tries, or while the machine has its
  group's lease, which no other member would get then. The package says what to do. An image with
  Upkeep's packages in it starts nothing at its first boot, on Debian and Ubuntu too.
- **Smaller ones:** a change is not done any more if its person signed out while the request was still coming. The server's log says why somebody asked
  for a job, also when the agent did not answer. An error no longer repeats what is written in `client_secret_file`; if yours ever refused such a
  value, its log still has it. Browsers and proxies are told to keep no answer of the page or the API. A copy of a run's folder beside the runs
  no longer blocks an agent whose `agent.json` is gone. If a job's last run is gone from the machine's disk, the server waits until `min_interval` after it. The agent's clean-up deletes only
  folders that are a run's own. The server cannot have the same output sent again without end. `upkeep unblock` always has a next run number. A schedule
  stays blocked when the runs that would end the block cannot be read. A small faulty config no longer takes gigabytes of memory to refuse. `make`
  takes no other code from a `go.work` or a `vendor` folder.
- **The guide says more:** how to retire a machine, to change a group only while no member has the lease, how to end somebody's role at once, what to
  do when an agent stands still, and that your provider decides how long a second factor counts.
- **Facts belong to the job that reported them** (decision 57). Until now a job took the place of what another had reported on the same
  agent. The page shows with each job what it last reported, and the agent's tab *Latest facts* is gone. The API's `/agents/{agent}/facts` names the
  job of each, and `/facts` has them by agent and job. The server puts the facts that it has by job when it starts. Only the
  server needs the upgrade.
- **A group's past runs show what happened:** which job it was, and a line for each member with its steps, the lease and
  the schedule's wait between two. Click a step to see its output on that member, a member for its run, or the job for all
  of it. A run's page has every step's time, a log of all of it, and a button that shows the wait to scale.
- **Upgrade the agents of a group soon.** An independent review found ways in which two members could be down at once (decision 56).
  Each needs a failure at a bad moment, such as a restart of the agent while systemd does not answer or its disk cannot be read:
  - An agent that could not find out whether its reboot was still to come could give back the lease before it.
  - After a wait for a run's folder, a command could start without new peer checks, after an abort, or, on a machine that had just
    joined a group, without the lease.
  - An agent that restarted during its closing check with new shared checks in its config did not run those.
- **A clock that is far ahead for a while no longer makes the agent forget when a job ran last,** which let it run again before its
  `min_interval` was over.
- **`check-config` refuses a job name that YAML does not read as text,** such as `false` or `true`. Put it in quotes. With a merge
  (`<<`), such a job could be another than the one that the config seemed to have.
- **The rest of the outside review's findings** (decision 61):
  - After the server's clock was set, a schedule does not make a start twice, does not sleep through its window, and starts nobody outside it.
  - The `wait` of a schedule also goes for two members of one group when `at_once` is more than 1.
  - A schedule does not take another run's result for its own after a restore and a rebuild. An agent's next runs show the job that a run which
    goes on has, also when the schedule was changed since.
  - The agent says until the server has it that a run is lost, and how much output was cut also after a restart. With its own files lost, no
    job starts beside a command that still runs.
  - `check-config` refuses a `version` such as `1.9`, a timeout below a millisecond and a server address with spaces, and warns about a
    step that can ask for a reboot and does not say whether it needs the lease, also when another one does say it.
  - An older server does not start with a database that this one has written schedules to: take a copy before you upgrade.
- **`check-config`** says when a server has no `people`, and so no page, API or `upkeepctl`; and on a machine without a group, that
  a missing lease certificate or CRL matters only once it is in one.
- **Schedules:** a window that lies in the hour that the clocks jump over is missed, as documented, and no longer runs at another time;
  a time in it is taken at the end of the gap, 03:00 for 02:30. After an outage of days, a weekly schedule says which start it
  missed. A start is written down before any agent is asked, so a server that stops then neither forgets nor repeats it.
- **If a machine is put in a group during a run whose job had no closing check, the lease is no longer given back unchecked**
  (decision 55). The run is Deferred, or, if the machine is down for it already, Blocked until `upkeep unblock` has run the check that
  the job has now. In a group, `upkeep unblock` is refused as long as the job has none.
- **Sign in to `upkeepctl` as yourself** (decision 54): choose *Command line* on the page, and type the code that it shows into
  `upkeepctl sign-in`. It can do what you can on the page, the log has your name instead of a token's, and it ends when the
  page's sign-in does. `upkeepctl sign-out` ends it sooner. It names the page's address, also when that is not
  the server's. API tokens work as before, but a sign-in is used before the token in `~/.config/upkeep/token`: a script on the
  same account should set `UPKEEP_TOKEN_FILE`.
- `upkeepctl` no longer follows a redirect, and says where it would have gone. If the server's address answered with one, for example
  because of a proxy in front, the token went along to any port of that host and to the names below it, also without TLS. If
  yours does, set the server's own address.
- **Back up the Upkeep server** with `upkeep-server backup FILE`, also while it runs, and put a copy back with
  `upkeep-server restore FILE` (decision 53). Without a backup, the schedules, the runs and who is quarantined are lost with the
  machine. The documentation says how to do it each night, and how to move the server. **Upgrade the agents
  too:** after a restore, an older one does not send the run again that was going on when the copy was made. On a machine that was
  rebuilt, an older one also makes Activity name the old run for a request that started the new one, and if the server was put
  back as well, the old run can get the new one's success.
- **A schedule no longer waits for ever for a run whose end the agent cannot hand in,** as it stopped in the moment after the run, or
  its files of the run are damaged. The first gets its true end when the agent starts. The second is *lost*, and the blocked
  schedule says so.
- **The CA can be replaced** without a stop, as the documentation now describes. Before, `certificates --install` kept only the CA that
  had signed, so the first machine with a new certificate no longer trusted the others.
- The documentation has the API, and its Status says what works today.
- Built with Go 1.26.12 and `golang.org/x/net` v0.64.0, for 19 known vulnerabilities that the programs could be reached by,
  many of them ways to crash the Upkeep server or use up its memory or CPU. **Upgrade soon: the server first, then the
  agents and `upkeepctl`.** `make check` now fails
  when a known one is reached.
- **A machine that was rebuilt no longer mixes its runs with its old ones** (decision 52). It counts from `patch #1` again, and
  the server took the new run's messages for the old one's: the page showed the old output, and a schedule took the old
  result and went on while the machine still patched. Now the older run is `patch #1.1`, with all of its output, and the
  new one is `patch #1`. The same for a machine that was restored from a backup, also in the middle of a run. **For
  the whole of it, upgrade the agents too:** an older one tells the server when a run began only with its first message.
  The server's log and Activity say when it happens.
- A command that passed and printed nothing is said to have, in the run's output, with how long it took. The script contract
  now asks of a check that it prints one line of what it saw, also when it passes.
- The Upkeep server deletes runs that began more than a year ago, as the documentation has always said. It keeps each job's last run on
  an agent, however old. The first time is an hour after the upgraded server's start. If you want to keep the older ones, make a
  copy before that, with `upkeep-server backup FILE`.
- The page has its buttons (decision 51): run a job, abort a run, run it again; pause an agent, so that the schedules skip
  it, or quarantine it, so that the server refuses it (admins); pause, resume, run and stop a schedule, resume one that
  is blocked; and add, edit and delete schedules, with their next starts, how long they usually take and what may go
  wrong beside the form. Each asks for a reason. **To use them, set `people.sign_in.second_factor` in `server.yaml`:** the first
  change in a session then asks for a second factor at your provider. Without it the page can only look, as before. If your
  provider decides by client, register a second client there that asks everybody for two factors, and name it in
  `second_factor.client_id`. New in the API: `POST /api/v1/agents/{agent}/pause`, `resume`, `quarantine` and
  `quarantine/end`, and `POST /api/v1/schedules/check`, which says what a change would do without making it; agents have
  the statuses `quarantined` and `paused`, and who did it. New in `upkeepctl`: `agent pause`, `agent resume` and `agent
  quarantine`. The agent tells the server which step of a job is its point of no return. **On upgrade:** the server first.
  An agent that is not upgraded still gets an Abort button after that point, and refuses; one that is upgraded says in the
  run's output that it refused. An older server does not know of a quarantine: going back to one lets the agent in again.
- `upkeepctl schedule stop` a second time no longer stops waiting for the agents that still run, as two people could
  do that by accident. `upkeepctl schedule stop-waiting NAME RUN` does, and in the API `.../runs/{n}/stop-waiting`.
- `upkeepctl schedules check FILE` says what putting that file back would change, or what is wrong with it.
- An empty `second_factor:` in `server.yaml` is refused, with what can stand there.
- Facts on the page (decision 50): an agent's latest, and for each run what they were before the first step that needs the
  lease and after, with what changed on top; a run's `summary` beside its result; and the agents' filter and the search
  find by them. The agent sends them with the run's events. Also: the Config tab is the agent's config file as it is
  on the machine; a group's page has what its members check on each other and the lease's log, and says of
  each member that it is in service and when it was last out; a schedule's run has its log; the search finds text in
  the output of old runs; a run's output shows each command as a shell does, and the steps that take and release the lease; and
  Activity has one line for an agent that reconnects, and one for all that connect when the server starts. New in the
  API: `GET /api/v1/find`, `/facts`, `/agents/{agent}/facts` and `/agents/{agent}/runs/{run}/facts`; runs come with their
  `summary`, `lease_taken` and `lease_over`, agents with `last_out`, and an agent's config with its `file`, `peer_check` and `shared_check`. **The config
  file is now shown to everybody who may see the agent:** see that no `agent.yaml` holds a secret before you upgrade the
  agents. A group also counts as differing when its members check different things on each other. **On upgrade:** the server first. Runs from
  before an agent's upgrade show no facts, and are not in the lease's log.
- The page looks as the mockup does, and shows all of it that only looks (decision 49): a search from every page with
  `/`; under each job its steps, its past runs and its next one; a run's steps, also those it has not come to; a group's
  members as a board, with who has the lease, and its past runs; the schedules, each with its agents against its last
  runs and a run's time line; Activity, with runs, connections, alerts and what people did; and the Upkeep server
  itself. Still nothing that changes something. The font, Manrope, is in the program, under the SIL Open Font License
  1.1, which goes with it. The agent now tells the server the names of its jobs' steps, which need the lease and which
  reboot. New in the API: `GET /api/v1/runs`, `/activity`, `/server` and `/schedules/{name}/runs/{n}`; runs come with
  who asked, how they ended and their steps, agents with their `next` runs, their `jobs` and `never_connected`, and schedules with how their `last`
  run ended; `GET /api/v1/agents/{agent}/runs` takes `?job=` and `?each=`. `upkeepctl agents` says "never connected" of an
  agent that has not, and the times in an agent's messages name their zone. **On upgrade:** the server first. At its first start it makes two indexes in its database, which takes longer
  the more output it has. An agent that is not upgraded shows no steps under its jobs until it is.
- Packages, `.rpm` and `.deb` (decision 48): `upkeep-agent`, `upkeep-server`, `upkeepctl` and `upkeep-ca`, made with
  `make packages`. The first two have their systemd services and make their users. Installing starts nothing. An upgrade
  restarts what runs, and a job that is running carries on, also when it is the job that upgrades the agent. Removing
  keeps the config, the keys and what the agent knows. **From an install by hand:** install the packages, then remove
  `/etc/systemd/system/upkeep-agent.service`, `upkeep-connect.service` and `upkeep-server.service`, which would be used
  in their place, `systemctl daemon-reload` and restart `upkeep-agent` and `upkeep-server`. The package prints that too.
- Tested on AlmaLinux 10 too.
- `upkeep status` says when the agent's service changed wherever systemd reads it from, also from the package, and when
  one that systemd would use in its place has been written since.
- Schedules (decision 44). The Upkeep server keeps them as one JSON document with a revision, changed with `upkeepctl
  schedules get` and `put` or the API, from the revision it was read at, with a reason; each change is kept with who,
  when, why and what. A schedule runs a job on agents and groups (`group:NAME`, in the order of its members), on chosen
  days, at an exact time or in a window, at most `at_once` agents at once and never two members of one group, with a
  `wait` between two. A failure stops the run and blocks the schedule, by default for a job that needs the lease
  (decision 23), until the job has succeeded on each agent that failed, or a person resumes it anyway. Run now, stop a
  run, pause and resume, with `upkeepctl schedule` or the API, each with a reason; `stop-waiting` waits no more for the
  agents of a stopped run, which then count as failed. A change with a mistake is refused with each problem named; what an
  agent will likely refuse is a warning. A group runs only when each member says itself that it is in it, with the same
  members. A start that is still open when the server starts again is made; the last missed start is shown with why.
- The agent says what the server needs of its config when it connects: its group and members, and for each job whether
  the server may start it, whether it needs the lease or reboots, and its `remote_limit`; and its `boot_timeout` and
  time zone. Names and timing only. `upkeepctl config AGENT` shows it.
- The events of a run of `upkeep unblock` say so on the wire, so that its success does not clear a schedule's block.
- The Upkeep server writes its metrics for node_exporter to `/run/upkeep-server/upkeep-server.prom` (decision 45): which
  schedules are blocked, since when and on which agents, when it wrote the file, and when its certificate expires. New
  alerts: `UpkeepScheduleBlocked` at once, for each agent; `UpkeepServerStopped` when the file is 5 minutes old;
  `UpkeepServerMetricsMissing` when none of the server's metrics come; and `UpkeepCertificateExpires` for the server's
  certificate. **On upgrade:** install the new `dist/systemd/upkeep-server.service`, which makes the directory, then
  `systemctl daemon-reload` and restart the server; give node_exporter 1.9.0 or later on its machine that directory too,
  after the agent's.
- A schedule that starts in the very minute that an agent's `remote_limit` opens is a warning: an agent whose clock is a
  moment behind the server's refuses it.
- A page on the people port (decision 46): the agents, with search and a filter by each column's values; an agent with
  its jobs and runs; a run with its steps and its output, live while it runs, opening at the step that failed; the
  groups, with what runs now. It changes nothing yet. People sign in with OIDC (`people.sign_in` in `server.yaml`: the
  provider, the client, a file with its secret, the page's address, and the groups that give each role); a session can
  only look, whatever the role, and lasts 12 hours; signing out also ends the runs it follows. `people.tls` gives the
  people port a certificate that browsers can check, read again when it changes; its expiry is a metric
  (`use="people"`), and `UpkeepCertificateExpires` warns at 14 days left. `GET /api/v1/me` and `GET /api/v1/groups` are
  new, and `GET /api/v1/agents` says each agent's status (lost and since when, running or online), group, version, what
  runs now and its last run: a failed, blocked or deferred run stays the last until its job passes; an aborted run
  does not end that. `upkeepctl agents`
  prints the same status. `check-config` says how people sign in, and whether the server's user can read the client's
  secret. The help text of `upkeep_certificate_expiry_timestamp_seconds` now says "as the program has it now", in the
  agent and the server alike: upgrade both on the server's machine together.
- The agent tells the server its state (decision 47): the runs that block it and why, a reboot that waits, its part in
  its group's lease, that it is rebooting, and when its certificates expire. It sends it when it changes, through
  `upkeep-connect`, and only to a server that says it takes it. `GET /api/v1/agents`, the page and `upkeepctl agents`
  now say each agent's status as the spec has it: lost, down while it reboots (until its `boot_timeout`), blocked,
  config differs, running, certificate expires (within 30 days), reboot pending or online, with the details beside
  it; for an agent that is not connected, as it said last. A group's page says who has the lease, and whether that
  is not known. A state that the server cannot use is dropped with a warning, and the stream goes on; an agent whose own
  state the server does not know, as one older than the server, is marked *own state unknown*.
  `upkeep-connect.service` now stops and restarts with the agent (`PartOf=`), which starts it (`Wants=`). **On
  upgrade:** the server first. Then on each machine the agent and `upkeep-connect` together, with the new units,
  `systemctl daemon-reload`, and a restart of `upkeep-agent`, which restarts `upkeep-connect` too: an older
  `upkeep-connect` that goes on running ends a newer agent's connection.
- Fixed: a data race in the agent. Whether its group has other members was read without a lock, while a lease message
  that could not be written down was being undone. It read the same members it was given, so nothing went wrong; it is
  now known once, when the agent starts. The tests run clean under Go's race detector.

- Upkeep is installed from files, and does not know what writes them. The Ansible collection is gone; the systemd units
  and the needrestart setting are in `dist/`. The website's guide says which files go where, with which owner and mode.
- `upkeep-ca`, Upkeep's CA: `init` makes it, `sign` checks and signs what a machine asks for, for its own name and one
  use, never for a key that a revoked certificate has, and `revoke` revokes a machine by name and signs nothing more for
  it until it has been rebuilt. Its folder is not secret, and is kept with the deployment's files, such as in git; its
  key is, and is refused in the folder. It follows no link in the folder. Its CRL keeps all that the one before it
  revoked, and its number counts seconds, so that a lost file takes back nothing.
- `upkeep-agent certificates --install` and `upkeep-server certificates --install` take what `upkeep-ca sign` printed:
  the certificates, the CA and the CRL. Each certificate must be for the machine's name and its own key for that use,
  the CA the one the machine has, and the CRL must revoke all that the machine's does; if one is wrong, nothing is
  installed. A CA or CRL on the machine that cannot be used is not replaced. When nothing changed and the agent still
  runs with older files, it says so. Without a CA, as on a new machine, `certificates --requests` asks for every
  certificate instead of refusing.
- The agent's config and the server's refuse two TLS fields with one file. The server's `check-config` says which file
  its own user cannot read, for the mode of the file or of a directory on the way, and warns when that user is not there;
  the agent's warns when the user `upkeep-connect` is not there.
- The container trial installs the server and the agents from files, with `upkeep-ca`.

- The Upkeep server can ask an agent for a job by name, through `upkeep-connect`, and the agent answers with the run it
  started or why not. The agent's config decides, as for `upkeep run`, with its `remote_limit`. Each request has a
  number: the same one again gets the same answer, with the job it was for, also after a restart, so a job never starts
  twice. The server can abort a run too. The journal says who asked, and why.
- Each run's events and output go to the Upkeep server as they happen. While the server cannot be reached, the agent
  keeps them in `server.jsonl` in the run's folder, and sends them when it is back; the server acknowledges what is on
  its disk, and asks for the rest again if it has fewer. Of the output, the server gets at most `runs.max_output` a
  run, and keeps the runs in `/var/lib/upkeep-server/upkeep.db`, a SQLite database (decision 42), at most 1,048,576
  messages of a run. The server's unit makes that directory, and the server refuses one that others can use.
- The people port: `people` in `server.yaml` opens it, with API tokens listed by their SHA-256, each with a role
  (viewer, operator or admin) and an end. An operator can run a job on an agent and abort a run; a viewer can list the
  agents and their runs and follow a run's output as it comes. Every action needs a reason.
- `upkeepctl`: `agents`, `runs`, `run` (which follows the run, and exits by its result), `watch`, `abort`, and `token`,
  which writes a new token to a file only its owner can read and prints what `server.yaml` needs.
- A member taken out of the group while this machine has said yes to its lease, and has not heard that it is over, may be
  down in the middle of its run, so the machine no longer acts as if it were gone (decision 43). `check-config` refuses
  such a config, naming the member, since when and for what. An agent that has one all the same runs no job that needs
  the lease, also as a single, and says no to every member, until that machine says that its lease is over, or root runs
  the new `upkeep lease forget NAME`. It asks that machine every five minutes, as it asks a member, and takes its word
  that the lease is over though it is not a member any more. The IDs that a lease had before a boot now count as over
  only when its run is, not once the machine has the lease again. A machine that says no for that reason names the
  machine whose lease it waits for. The advice to a run deferred by a silent member with the lease, the alert
  `UpkeepLeaseNotedLong` and the reboot advice of `upkeep status` say what to do. Before, the others went on at once, as
  a single too: found on the lab's first pair. **Upgrading:** a machine that noted the lease of a member taken out under
  an older version, and never heard that it ended, refuses jobs that need the lease after the upgrade, until that
  machine says so or root forgets it. Before upgrading, run `sudo upkeep lease` on each member: one that names a machine
  no longer in its group needs `sudo upkeep lease forget NAME` if that machine is gone for good. Upgrade the members of
  a group together: until then, an older one shows a newer one that says no for that reason as a member that did not
  answer.
- `check-config` reads the agent's lease state as the agent does, and says which file is damaged and what to do. One
  that others may read is no longer refused; one that others may write still is.
- `make build` stamps the programs with the commit they were built from, and `-dirty` when the tree had changes, so that
  `upkeep-agent version` says which build a machine runs. A release sets `VERSION`.
- `docs/first-pair.md`: the trial of decision 34 on the lab's load balancers, for Upkeep and for a playbook with
  `serial: 1` (`test/rival/patch.yml`), as first written and again with an ssh keepalive, the holder's name in its lease
  and a second check a minute after the first good one, case by case: whether both members were down, whether a person
  had to step in, and what each told. `test/pair/probe` asks a pair's VIPs twice a second, and `test/pair/probe-summary` counts the
  failed requests.
- A machine that was restored or rebuilt, and hears from the others of the run that had its lease, numbers its next run
  of that job past that one: the run of `upkeep unblock` no longer has the lost run's name, in the journal and in the
  history. `upkeep status` shows such an unblock as the job's last run, with the run that it unblocked, and no longer
  attaches it to an older run. Found on the lab's first pair. A lease message for a run numbered outside 1 to 2^53 is
  dropped, and a job never numbers a run past that.
- When a member that this machine knows has the lease does not answer, the reason the run or `upkeep lease take` was
  refused says so, with when and for what it got the lease: it may be down in the middle of its run, which matters to
  whoever thinks of taking it out of the group. Then it says to bring that member back and look at it, and to take it
  out of the group only if it will never come back. Before, it said only that the member did not answer, and to take one
  that is gone for good out of the group. Found on the lab's first pair.
- The agent writes its metrics to `metrics.textfile`, for node_exporter's textfile collector: when it starts, after each
  event of a run, and every 30 seconds (decisions 12 and 41). Whether it is blocked and since when, when each job last
  succeeded and when the agent first had it, a pending reboot, the step that runs now with its limit, the lease that the
  machine has and those of others that it waits to hear are over, the connection to the Upkeep server, the
  certificates' expiry, and the group block's hash. It puts a new file, mode 0644, in place of the old one, never through
  a link, and writes nothing while a directory on the way may be written by others than its owner, or has a link in a
  directory that is not root's alone. Taking the setting out, or naming another file, removes the file that it wrote
  before. `check-config` warns about a directory that it will not write to.
- `monitoring/alerts.yml`: Prometheus rules for the alerts in the spec, from the agents' metrics alone: the server down, an
  agent not connected or cut off again and again, an agent that stopped, a step stuck, an agent blocked, a job without a
  success for 14 days, members whose group blocks differ, a lease held or waited for 4 hours, and a certificate that
  expires within 30 days. `make alerts-test` checks them with `promtool`.
- Two new files in the agent's state directory: `jobs.json`, when each job of the config was first known and last
  succeeded, and `metrics.json`, which metrics file the agent wrote. An older agent leaves both alone, and `agent.json`
  is as it was.
- The container trial, `make trial`: the Upkeep server and a group of three, installed by the play in containers with
  systemd. Its members are killed, shut down, restored from older copies of their disks, and cut off from the server and
  from each other, and their agents and the server are killed: each case once, and then at random. A witness outside the
  machines checks after each of those that no two members were down at once, and that no machine shut down by itself
  while it was not down.
- The server's machine can be an agent too, with the server's name: the collection's two roles on one machine. Both
  refuse its agent under another name, so that revoking the name revokes all of its certificates.
- The collection installs the Upkeep server (the role `kabsdk.upkeep.server`), and `upkeep-connect` on every agent. A
  test installs a server and two agents of one group in containers, and checks that they take the lease in turn.
- `upkeep-server certificates`: how it is with the server's certificate, until when it is good, and whether the CA has
  revoked it. With `--requests` it makes the server's key if there is none, owned by user `upkeep-server` and readable by
  it alone, and prints what the CA has to sign; `--dry-run` only says what it would ask for. Run by a user who cannot
  read the key, it says to run it as root, and exits 2.
- `upkeep-server check-config FILE` checks a config other than `/etc/upkeep/server.yaml` by itself, not the directories
  above it, and a file that is not root's is a warning there, as with the agent. The installed config is checked as
  strictly as before.
- The agent's socket for `upkeep-connect`, `/run/upkeep/connect.sock` (decision 40). It takes only user `upkeep-connect`,
  and the agent makes it only if that user and its group exist, and neither has ID 0. **`/run/upkeep` is now mode 0711,
  not 0700,** so that `upkeep-connect` can reach its socket. Root's socket in it stays 0600. The journal says who was
  refused, with the PID, for the first 10 a minute, and how many more.
- The agent seals the lease messages it sends and opens those it gets, 20 a second at most after a burst of 100. One that
  does not open is dropped, and every 30 seconds the journal says how many and why. `upkeep status` says whether the
  agent is connected to the Upkeep server, and if not, why. Until `upkeep-connect` is installed, it says so, and how to
  go on.
- `upkeep-connect` gets the connection's key only with a certificate for it, for the connection alone. Never the key for
  lease messages, even if the files are mixed up: then it gets no key, and `upkeep status` says why.
- A clock that was wrong when the agent started no longer keeps its lease messages back once it is right: the agent looks
  at its lease certificate's dates each time.
- A new certificate, CA or CRL, or a user or group `upkeep-connect` that is new or made anew, shows in `upkeep status`'s
  `Changed:` line. Restart the agent to use it. The CRL comes with the play, not through the Upkeep server, and the play
  restarts the agent.
- `upkeep-server`, as far as it is built: it takes the agents in its list on port 8443, over TLS 1.3 with their
  certificates for the connection, and passes lease messages from one to another (decision 39). It reads
  `/etc/upkeep/server.yaml`, and checks it and the files it names as the agent checks its own: root's, and writable by
  root only, with the key the server's user's and readable by it alone. `upkeep-server check-config` checks them too,
  warns about a file that is not there yet, an empty list of agents and a certificate that expires within 30 days, and
  says until when the certificate is good. The limits are for each agent, whichever of its streams it uses: 20 lease
  messages a second after a burst of 100, and 4 connections. Every 30 seconds the journal says what was dropped.
- `upkeep-connect`, which keeps the agent's stream to the Upkeep server and is not root (decision 32). It gets its settings
  from the agent on `/run/upkeep/connect.sock`, waiting for the agent when it is not there, and tells the agent whether it
  is connected and why not. It runs as its own service, as user `upkeep-connect`.
- **`check-config` refuses a `connection.keepalive` shorter than 10s, and a `reconnect_min` or `reconnect_max` shorter than
  1s.** None of the three may be longer than an hour. It took any length.
- Certificates (decision 38): each agent has two, each with its own key, made on the machine. One is for the connection to
  the Upkeep server, the other for signing lease messages. `upkeep-agent certificates` shows the CA, what it has revoked,
  and until when the certificates are good, and exits 1 if one of them cannot be used. With `--requests` it makes the keys
  that are missing and says what the CA has to sign, and with `--dry-run` too, it only says what it would ask for.
- `tls.lease_cert` and `tls.lease_key` in the config, `/etc/upkeep/tls/lease.pem` and `lease.key` unless it says otherwise.
- `check-config` warns about a certificate that has expired, expires within 30 days, is for another name or use, or that the
  CA did not sign, and about a CA or CRL that cannot be used. Each warning says what it means until it is repaired: no
  connection, or no lease for the group. A machine without any certificates gets one warning instead of six. It refuses
  one file for both keys, and the lease's certificate cannot be used when both files have the same key.
- A lease message is taken only as an agent writes it, and its sender's name is shown as quoted text.
- Groups in the agent: before its first step with the lease, a run asks every other member for it, and then runs the peer and
  shared checks. The peer checks run again before a reboot. After a boot it asks for the lease again. The shared checks run
  with the closing check, and then the lease is over. **No installed agent can do this yet:** without a connection to an
  Upkeep server, jobs with the lease are still refused in a group.
- `upkeep lease take` and `upkeep lease release`, for work on a member by hand (decision 33), and `upkeep lease`, which shows
  whether the machine has the lease and which other member may have it. `upkeep status` shows that as well.
- **`check-config` refuses a job of a group that needs the lease and has no closing check** (decision 37). It only warned. It
  also refuses a job named `lease`, as the runs of `upkeep lease` have that name. If such a job has blocked a machine, unblock
  it before the update.
- For a reboot that is still needed, `upkeep status` says how to do it without taking down a second member of the group.
- The agent has a new file, `/var/lib/upkeep/lease.json`, also on a single. If it cannot be read, the agent does not start.
- The job log says that the machine reboots once nothing keeps it from that any more. It said so before it had looked.
- `remote_limit` beside a job's steps is when the Upkeep server may start it: a `window`, and a `min_interval` since the job's
  last run began (decision 35). Root can start it at any time. `check-config` shows it, and says "at any time" for a job
  without one.
- `check-config` warns when the windows for the Upkeep server and for reboots do not overlap. `peer_check: []` says that a
  group has no peer check on purpose.
- A job without a point of no return that could not start its first command for 15 minutes is not started any more. It ended
  up running hours later, when the disk had room again.
- `stable` in a step's `retry` is how long the step has to go on passing (decision 36). **The closing check in a group has 1
  minute unless the config says otherwise,** so a run takes at least one more try there: a minute, or `every` if that is
  longer. `upkeep status` and the job log
  say how many times it has passed.
- `check-config` warns about a group without a `peer_check`, and about a peer check without `{peer}`.
- A group's lease is every other member's yes (decision 31). There
  is no keeper and no `upkeep lease clear` any more. A machine that is restored from a backup while it has the lease no
  longer lets another one go down, also if a new member joins at the same time. After a boot, a machine that had the lease
  asks for it again. A test tries every order of events, and checks that the group never gets stuck.
- Decided, and not built yet: the part of the agent that talks to the network is not root (decision 32). And groups come
  before the UI, and have to prove themselves on one pair (decision 34).
- `upkeep-agent check-config` names the members of the group instead of its keeper.
- The documents no longer promise what Upkeep cannot know: "proven healthy" is "has passed its checks", and a hijacked
  server can start a job at a bad moment. They say that whoever has the Ansible that writes the configs has every machine.
- Upkeep is under the Apache License 2.0, as the Ansible collection said already.
- The agent reboots the machine at a job's reboot step and carries on after the boot. It skipped every reboot before. It
  keeps to `reboot_limit`, and waits for another time while a package manager installs something; for rpm that takes the
  package `rpm-plugin-systemd-inhibit`. What keeps it from rebooting only skips the reboot, and the run says what that was.
- A reboot that a step asked for stays pending until the machine has booted again, and `upkeep status` shows it (decision
  29). A later run of a job with a reboot step does it, or ends as "reboot pending" too.
- `upkeep run <job> --ignore-reboot-limit`, for root and for that run only (decision 30).
- A machine that comes back later than `reboot_limit.boot_timeout` gives the run a warning. The spec said Blocked
  (decision 30). A machine that is still up by then, with the agent still running, blocks the agent.
- `runs.max_output` works: a run keeps the first and the last half of that, and the last 4KB of each command. The middle is
  cut, also while a command is still writing. A script that loops does not fill the disk any more. The file and the job log
  say how much is missing.
- `runs.keep` works: once an hour and when it starts, the agent deletes older runs, but never the one that is going on, one
  that blocks the agent, or a job's last one. Less than `1d` is refused.
- If `agent.json` was lost and a run cannot be read either, the agent may be blocked by two jobs. It remembers both now,
  and each needs an unblock of its own. It remembered only one, and unblocking that let every job run again.
- `upkeep unblock` is refused, and says what to repair, if the step that was the job's closing check when it blocked the
  agent is not that in the config any more. Without its `retry`, the agent was unblocked with nothing checked, or with
  another step, such as the patch, run as the check. `agent.json` keeps the step's name, also for when the run cannot be
  read.
- Exit 11 and 12 from the closing check are failed tries in every job. In one without a point of no return they ended the
  run as nothing to do or deferred.
- A command that passed but whose output was partly lost, or that left a process behind that had to be killed, gives a
  warning in the job log and with its step, also with exit code 10 or 11. The run's last line and `upkeep status` name
  the step. Nothing said so before. The agent needs systemd 237 for that instead of 236.
- The agent's socket is `/run/upkeep/agent.sock` on every machine. `local_socket` is gone from the config, which is
  refused if it still has it (decision 27).
- `upkeep` gives up if the agent does not begin to answer within 30 seconds, and says how to restart it. A job that
  somebody asked for and gave up on before it had started does not start any more. It did, whenever the agent went on or was
  restarted.
- The Ansible role no longer replaces a link at `/usr/bin/upkeep` that points to another program.
- Decided, and not built yet: neither an unblock nor a run with nothing to do makes a blocked schedule go on (decision
  23).
- The agent runs as a service, `upkeep-agent`, which the Ansible role installs, starts, and restarts when its program,
  config or service changed. A job that is running carries on meanwhile. A new program is checked with the new config
  before either is put in place. If the agent cannot use its config it says why in the journal, and starts by itself once
  that is repaired. It waits for a disk that is mounted at `/var/lib/upkeep`.
- `upkeep run`, `watch`, `abort`, `unblock` and `status`, for root on the machine, over a local socket (decision 26). An
  unblock is a run of its own, marked as such, and can be aborted.
- The job log in the systemd journal, with fields such as `UPKEEP_RUN` and `UPKEEP_RESULT`: every run, step and command,
  who asked, and what was refused (decision 20). `journalctl -t upkeep-agent _UID=0` shows it without what other users
  wrote under the agent's name.
- `check-config` refuses the installed config if anybody but root can write it, as the agent does. It was a warning.
- A run that stood still for some minutes during a step's tries no longer blocks the agent if one late try still fitted in
  (decision 28), and a full disk is only named as the cause if a write has failed.
- Jobs: the agent can run a whole job on a single machine, with exit codes, timeouts, tries, facts, undo steps, the
  closing check, abort and blocked as decision 21 says. After a restart it carries on where it was; an unexpected reboot
  ends the run. A run keeps the steps it started with when the config changes, and waits when the disk is full. Its result
  says which step, try and command it was, and who asked for a reboot that has not happened. A job that needs a group's
  lease is refused until the agent can take one.
- `check-config` warns about a step with `retry` whose `timeout` is so long that one try that hangs is its only one.
- A run has one name: `patch #15` is `patch-15` in the names of its folder and units, in `UPKEEP_RUN` and in the journal.
- Decision 26: `upkeep run` starts a job and shows its output, Ctrl+C only stops watching, and `upkeep abort` stops the
  job.
- The command runner: each command runs in its own transient systemd unit, with its output and how it ended in files in
  the run's folder, and carries on when the agent, systemd or the D-Bus bus restarts. No command is started twice, and
  one that was stopped has failed, whatever its exit code. Commands get `HOME=/root`, `USER` and `LOGNAME`. The agent checks the program's file again right before each
  start. It needs systemd 237 or newer and the D-Bus system bus, and is tested against
  systemd 252 and 255 with `make systemd-test`.
- The agent keeps its files in `/var/lib/upkeep` on every machine. `paths.state` and `runs.spool` are gone from its
  config, which is refused if it still has them (decision 27).
- A step up to the point of no return whose script could never be started does not block the agent: what was done is put
  back, and the run has failed (decision 21).
- A run that stood still for more than 15 minutes before its point of no return, because the agent was away or the disk
  was full, ends as Deferred instead of patching hours later. A step that missed its retry in that time does not block the
  agent either (decision 28).
- `check-config` refuses a `/root` that others can write to.
- The Ansible role `agent` installs the D-Bus system bus on a Debian or Ubuntu without one, tells `needrestart` to leave
  running commands alone, and refuses an agent program that cannot run on the machine.
- What Upkeep is for, and what it will never do, is decision 25.
- A job is a list of steps that its owner names, and marks with `lease: true` where the group's lease is needed
  (decision 21). A step has `undo`, `timeout` and `retry` of its own.
- `upkeep-agent check-config` reads `/etc/upkeep/agent.yaml` strictly and checks it: unknown keys, keys with no
  value, commands written as strings, jobs that make no sense, programs that run whatever they are given, such as
  `python3` and `env`, and programs, interpreters, directories and certificates that are not root's and writable by
  root only are refused, each with its field and what is expected. It prints each job's steps, and which of them hold
  the lease, and warns about what looks like a forgotten `lease: true` or `retry`. `check-config -` reads the config from stdin. The agent's
  job log is the systemd journal (decision 20).
- The Ansible collection `kabsdk.upkeep` with its role `agent`: installs `upkeep-agent` and writes its config from
  variables, checked by the agent before it is put in place and again on every run, in check mode too, where the
  installed agent also checks the config the run would write. A run that changes the config shows each job's steps and
  which of them hold the lease. A name
  or a command argument that Ansible's YAML 1.1, or a template, turned into a number or a boolean is refused.
  Tested on AlmaLinux 9 and Ubuntu 24.04, as a user with sudo, with `make ansible-test`.
- The repository, the review process (three lenses: security, deployment with Ansible, simple operation) and the
  documentation site, served locally with `make docs`. Decisions 18 (Ansible deploys, the API configures, the UI
  operates) and 19 (each way in takes one kind of credential); decision 15 is decided.
- The UI demo follows decisions 18 and 19. The schedule editor is gone; schedules show the revision they come from,
  and can be paused and resumed. Pausing an agent also takes it out of a schedule run it is waiting in.
- The UI demo is new: a searchable list of agents with one status each, search from every page, runs as bars of named
  steps, a board and time lines for a group, a grid for a schedule, and the output with its own search.
- Schedules can be changed in the UI, as well as by `upkeepctl` and the API: days, an exact time or a time window, and
  what they run on. Every change is logged with who, why and what changed (decision 18).
- The UI no longer names Ansible or any other tool that writes the config.
- A run's facts are shown from before and after the change (decision 22). The agent list is sorted by name, and a
  click on a column's title filters it with tick boxes, the day of the next change too. A pending reboot says which run asked for it and what it waits for.
- Each job on an agent has a page of its own in the UI demo, and a group's page says on top what is running now.
- A schedule stops when an agent fails, unless it is set to go on, and a run of a schedule can be stopped (decision 23).
- Schedules are changed only through the API, which the UI and `upkeepctl` use. The server reads no file with them.
