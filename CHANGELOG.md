# Changelog

What each release of Upkeep changed. Each increment adds its lines under *Unreleased*.

## Unreleased

**Upgrade all machines in one go:** there are no certificates any more. Each machine has one key, and the file `/etc/upkeep/machines` says whose keys count. An agent of 0.1.0 does not connect to the new server, nor a new one to that of 0.1.0. The guide has
[the steps](https://kabsdk.github.io/upkeep/#from-0-1-0), from the pause of the schedules to what can be deleted. The new programs and packages name each old setting that they find, and what to do.

**Back up the server's database before the upgrade:** 0.1.0 does not start with that of the new server. To go back, put the copy back.

**Before you upgrade,** if you have the agents' metrics:

1. Take `metrics:` out of each `agent.yaml` and restart the agent, which removes its file. The new agent does not start with a config that has it, and says so. If you upgrade
   first, delete the file by hand, or node_exporter gives Prometheus its old values for ever.
2. Upgrade the server and the agents, and turn the metrics on as the guide says under *Metrics and alerts*. Take `/run/upkeep-server` away from node_exporter on the
   server's machine.
3. Give Prometheus the new `monitoring/alerts.yml`. It reads only the jobs `upkeep-agent` and `upkeep-server`, and needs Prometheus 2.42.

Between the first step and the last, nothing alerts about a machine that is blocked.

**Before you upgrade the agents,** if a job in `agent.yaml` has `undo`: take those lines out, and restart the agent. The new agent does not start with a config that has one, and says so. Nothing is reverted any more, also not by an agent of
0.1.0 with such a config. Look at the steps with `lease: true` too: if one can exit with 12, such as a download that finds no mirror, put that part into a step of its own before the first one with the lease. From there on 12 blocks the agent now.

**Before you upgrade the server,** if it has `people:` in `server.yaml`: the web interface, the API and `upkeepctl` move from port 443 to 9443, unless `people.listen` says which port.

- **To go along:** see that nothing else listens on 9443, or the server does not start. After the upgrade open that port, close 443 if nothing else uses it, and change the web interface's address in
  `people.sign_in.url`, the redirect URI at your provider, and `~/.config/upkeep/server` wherever `upkeepctl` is used. With a proxy in front, change only the port that it leads to.
- **To keep 443:** write `listen: ":443"` below `people:` before you upgrade. The package then leaves the server its right to that port, and says so. In an image that is being built systemd does not run, and the package cannot tell:
  put the [file for port 443](https://kabsdk.github.io/upkeep/#port-443) in it yourself.

**If you have a unit, a drop-in or a script of your own with `/usr/bin/upkeep-connect`:** the upgrade moves that program to `/usr/libexec/upkeep-agent/upkeep-connect`, and with the old path the agent is not connected afterwards. Before you upgrade an agent, delete your copy
of the unit. If you need one of your own, change its path right after the upgrade: the package says which file it is. If you copied the program to `/usr/bin` yourself, delete it there after the upgrade.

**The command `upkeep` is called `upkeep-agent` now:** `sudo upkeep-agent status`. The upgrade takes `/usr/bin/upkeep` away. If you put a link there yourself, delete it.

- **Before the upgrade,** add rules of `sudo` for the new name, with the commands in them, such as `/usr/bin/upkeep-agent status`. After it, delete those for `/usr/bin/upkeep`. Look at a rule for all of `/usr/bin/upkeep-agent` too: in 0.1.0 that program could not start or abort a job, or end a lease. Now such a rule allows `run`, `abort`, `resume` and `lease`, and `register`, `add` and `key`, which decide whom the machine believes.
- **Right after the upgrade of each machine,** change the name in your scripts, also in those of your jobs, and in a job of `agent.yaml` that runs `/usr/bin/upkeep`: the agent cannot use such a config.

**The package `upkeep-server` needs `upkeepctl` now:** on the server's machine, install both together, such as `sudo dnf install ./upkeep-server-*.rpm ./upkeepctl-*.rpm`, and leave `upkeepctl` there. Whoever removes it, removes the server.

- **Root on the server's machine needs no token.** `sudo upkeepctl` there asks that server as an admin, on a local socket, also without `people` in `server.yaml` and with the sign-in provider down. The log and Activity have "ann as root on the server's machine". An address in
  `UPKEEP_SERVER` or `~/.config/upkeep/server` counts first.
- **`upkeepctl` sends the token in `~/.config/upkeep/token` only to the server in `~/.config/upkeep/server`.** A script that sets `UPKEEP_SERVER` to another one, or has no such file, has to set `UPKEEP_TOKEN_FILE` too, or it stops and says so. It also stops if one of the two is set and empty.
- **Without `HOME`, as in a systemd unit, `upkeepctl` uses the account's own directory.** Until now it found no address and no token there.
- **No certificates, no CA and no CRL.** Each machine makes one key, and prints one line for it, which is not secret. `sudo upkeep-agent register --server NAME HASH` lets an agent know its server, and prints the command that lets the agent in there: `sudo upkeep-server add agent NAME HASH`. With `--new`, a line takes the place of every other one of its name. The lines are in `/etc/upkeep/machines`: the server knows its agents, and an agent the server and its group. Whoever is not
  in the file is not let in or believed. Taking a line out puts a machine out within 30 seconds, without a restart of the server. An agent whose line is the only one in the file stays there, with `none` in place of the hash. No key expires.
  - **Gone:** the program and package `upkeep-ca`; `certificates` of `upkeep-agent` and `upkeep-server`; `tls` in `agent.yaml`, and `tls` and `agents` in `server.yaml`; `UPKEEP_CA` and `ca.pem` of `upkeepctl`.
  - **`upkeepctl` elsewhere than on the server's machine** knows the server by its hash, on the same line as the address in `~/.config/upkeep/server` or `UPKEEP_SERVER`. Without a hash, the system's CAs decide, as with `people.tls`. It stops, and sends nothing, where `UPKEEP_CA` or `ca.pem` is left and there is no hash.
  - **A proxy and `curl`** trust the one file that `upkeep-server key --pem` prints. It has two certificates, as not every system can check the first.
  - **`upkeep-connect` has no key any more:** root's process signs for its connection. So whoever got into it and is thrown out has nothing left.
  - **The web interface and the server's log name whoever is not let in,** with the address, and why. On the machine, `sudo upkeep-agent status` says it and prints the command for the server.
  - **Members that have different keys for one of them** give each other no lease, and the web interface names the one.
  - **For Prometheus:** `upkeep_certificate_expiry_timestamp_seconds` is gone. `upkeep_server_people_certificate_expiry_timestamp_seconds` is of `people.tls`, and `UpkeepCertificateExpires` only of that one. New are `upkeep_server_list_usable` and the alert `UpkeepServerListUnusable`: the server cannot use its list of machines, and goes on with the one that it had.
  - **`upkeep-server check-config` exits 1 also** when the server could not start again with its key or its list, or would let nobody in. A line that is not right is a warning.
  - **In the API:** `certificate` and `expires` of an agent are gone, and the filter and the status that a certificate expires. New are `refused`, `no_key`, `member_keys` and `keys_differ`, and of the server `list_problem`, `list_lines`, `refused` and `people_certificate_until`.
- **Built with Go 1.27.**
- **`upkeep-agent` and `upkeepctl` point to each other** when one is called with what the other takes, such as `upkeep-agent run app01 patch`.
- **`check-config` does not repeat what looks like no config,** of a file that it was given by mistake, such as a private key. Until now that ended up in the log of whatever ran it.
- **A key that was put out stays out.** A quarantine puts out every key that the agent has had, and its end lets in only the one that the list of machines has at that moment, which the web interface and `upkeepctl` show. If that is still the one from before, the end is refused, unless you say that nobody else can have it: a box to tick in the web interface, or
  `upkeepctl agent quarantine AGENT --end --same-key --reason TEXT`. A machine that has left the list can be quarantined too, and `upkeepctl agents` and the page *Upkeep server* name it.
  - **Such a key is refused under each name,** should the list have it for another machine by mistake. The answer to the quarantine names that one, and the end of a false alarm lets it in again too. `add` refuses one machine's key for another.
  - **If an old list is put back,** the log, the web interface, `upkeepctl agents`, `upkeep-server add` and `check-config` name the line that is wrong, and the key that belongs there, if the machine is still to have one.
  - **Each line that comes into the list of machines, changes or goes** is in Activity and in the server's log. An agent's *Connection* has its key, and since when.
  - **In the API:** agents have `key`, with `hash`, `since`, `out`, `before`, `newer`, `of`, `first` and `also`. New is `also_quarantined`, who is not in the list of machines and is quarantined. The end of a quarantine takes `key` and `same_key`, and answers with the key that it let in. Its start and its end have in `also` the other agents that it cuts off or lets in.
- **A job that blocked its agent goes on where it had stopped:** `sudo upkeep-agent resume`, once you have repaired the machine, runs the step that failed again and then every step after it. With `--from-step STEP` you say where to begin, and the run names what you
  left out. It takes the place of `upkeep unblock`, which only ran the last check: what was left of the job, you had to do by hand.
  - **In a group** it asks the other members for the lease again and runs the peer checks before it does anything. Only the last step with the lease can run without them.
  - **An agent that was blocked by 0.1.0** does not know at which step, so there `--from-step` is needed.
  - **The schedule goes on** at its next time once the resumed run has succeeded. After an `unblock` it stayed blocked. To hold it back, pause it.
- **Upkeep reverts nothing any more,** and `undo` is gone. It cannot know what a script did, or whether another one reverts it. Until the first step with the lease has begun, a failure, an exit code 11 or 12 or an abort ends the run, as before. From then on
  12 is a failure, 11 goes on, and an abort is refused. A failure blocks the agent there, up to the last step with the lease. That was so only from the first step without an `undo` on.
  - **`check-config`** refuses in a group a job whose last step with the lease is a reboot, and warns where that step does not look like a check. It refused both, and more, before.
  - **In the job log** `UPKEEP_RESUMES` names the run that a resumed one goes on with, and `UPKEEP_UNBLOCKS` is gone.
  - **The alerts** `UpkeepBlocked`, `UpkeepScheduleBlocked` and `UpkeepNoSuccess` have other texts.
- **A machine without `systemd-logind`** may not have rebooted at the step for it: once its journal has been stopped, `dbus-broker` never says that there is no such service. The agent asks systemd first whether there is one.
- **A fact belongs to the step that reported it,** and *Before* and *After* are gone. A run's facts stand under the names of its steps, so you see where each came from. A run has at most 128 facts, and the same key of two steps is two. In a run with more, the last value of a key takes the place of its oldest.
  - **In the API:** `/agents/A/runs/R/facts` gives each fact with its `step`, `key` and `value`. `before` and `after` are gone. The server changes the facts that it has when it first starts. That takes some seconds, or minutes with a very large database, and its log says so.
- **Prometheus scrapes each agent and the server,** and node_exporter is not needed any more. The agent's metrics are on port 9138, and the server's on
  9139. Both are off until you enable `upkeep-metrics.socket` and `upkeep-server-metrics.socket`, and then for the machine itself alone, until you give
  them another address. What answers is a program of its own that can read the metrics and do nothing else. `upkeep-agent status` and `check-config` say where they are.
  `metrics.textfile` is gone.
- **Values from before a program stopped are not shown as new any more.** There is `upkeep_agent_up` and `upkeep_server_up`, 0 when it has stopped, and nothing else then.
- **Alerts:** new are `UpkeepNotScraped`, for a machine on which nothing answers, or another program does, and `UpkeepAgentMetricsMissing`, for an agent that nobody has told Prometheus of.
  Those for something that is blocked stay for 3 days when the machine says nothing any more.
- **Metrics:** new are `upkeep_server_info` and `upkeep_server_agent_info`. The one that says since when a job is blocked is 0 while it is not, and that of a schedule for an hour after. An alert
  of your own that only asks whether they are there has to ask for `> 0`.
- **Tried with SELinux in enforcing mode,** on AlmaLinux 9 and 10: installing, connecting, a group whose members patch and reboot, the metrics, starting with the machine,
  and an upgrade, also by Upkeep's own job. SELinux denied nothing.
- **`updates.pending=1` no longer finds 10, 11 and 12 too.** In the filter on *Agents* and in the search, a key with a value is exact now. So `kernel=5.14` does not find
  `kernel=5.14.0-570` any more, nor `pending=1` `updates.pending=1`. Without its key, `5.14` finds it.
- **Schedules fits the window.** In one of 1,221 to about 1,500 px the column *Next* was cut off, and nobody could scroll to it. It was worse where the browser
  is not in the server's time zone.
- **The demo is the server's own web interface,** on machines that it makes up, so it shows what you get. It is in UTC, starts at 02:00 with three schedules running, and runs
  in real time, or 10 or 60 times as fast. Its buttons work. A yellow bar above each page has what belongs to the demo alone: its time and speed, whether you are a viewer, an
  operator or an admin, and twelve ways to break something, so that you see what Upkeep does. The addresses in it are the web interface's, such as `#/agents/…` for `#/agent/…`.
- **The web interface uses the guide's words for how a run ended:** *Succeeded* or *Nothing to do* for *Passed*, and *Blocked* for a run that blocked its agent, which said *Failed*.
  The search, the filter in Activity and your bookmarks of a filtered list still take the old words, and "failed" finds what is blocked too.
- **One word for one thing:** a schedule's run is *schedule apps #10* everywhere, also in `upkeepctl`, the server's log and an agent's, as a schedule may have its job's name. A member of a group is *Online*, which was *In service*. How far a run is counts those that
  refused, were skipped or are lost by themselves. An agent that does not say how it is has the status *state unknown*, also in the API and `upkeepctl agents`, where it was *online* with a note. It needs attention, as does one whose runs the server cannot read.
- **What an agent waits for stands beside its status:** the step at which it was blocked, and when it may reboot, which `upkeepctl agents` says too. Its page has the last lines that the check printed, says which jobs can do the
  reboot, and leads to that part of the guide. *Connection* says since when it is connected.
- **Schedules has those first that are blocked, then those that run,** then by the next start, and names the agents that did not pass in the last run. Days are words: *Wed, Sat*.
- **The search says what one can look for,** has a button to close it, finds *schedule apps #10*, and shows a hit in the output whole, which was cut off before the word. The chosen row stays chosen when others come
  and go above it.
- **Which version runs where:** the page *Upkeep server* counts the agents of each version, and `version 0.1.0` finds them in the search and on *Agents*.
- **A group's past runs have one scale,** where runs of three minutes and of six looked alike. A reboot that was not needed says so, and so does one that was not done; neither has a bar.
- **Activity does not move under who reads it:** what is new waits behind *Show 3 new*.
- **The API says more:** the `step` in `blocked`, the `window` in `reboot`, `connected_since`, `going_since` and `not_passed`, and `?last=N` gives the end of a run's output.
- **From one run to the next:** a run's page has *Older*, *All runs* and *Newer*, which keep the step that you chose. That step is in the address now, for a link and for Back, and the heading
  names the machine.
- **More of the web interface leads somewhere:** a last run to that run, as does a status that a run caused, the time of a next start to its schedule, *Running* and *Blocked* of a schedule to the run, and an agent that was skipped
  to its place in the schedule's run. There an agent's name leads to the agent now, and its run stands beside it. A group's page has the schedules that run something on it.
- **An agent's jobs show every schedule that runs them,** with its name, where only the first was.
- **Activity goes back as far as the server does,** a year for runs, with *Older* at its end. It says how far back it goes, and has a choice of results and of the last day to show. All of that
  is in the address. The search finds a run by its number, such as `backup01 patch #55`, however old it is, and says how far back it looked, and what it could not search.
- **Three more lists go on:** a job's runs, with the choices of Activity and a box that finds who asked, the schedule or a step; a schedule's runs; and the changes of the schedules. An agent has
  a tab *Activity,* with the runs of all its jobs, what people did, and its connection. With more than 40 agents, a schedule and its runs can show only those that did not pass.
- **A group's past runs and its lease's log** are not cut short any more by another job that runs often, and say since when they are complete.
- **The order of the agents' list is in the address,** and signing in leads back to the page that was open, with its choices. The list is by name again when you come to it by the menu.
- **`upkeepctl runs AGENT`** has `--job`, `--result` and `--before`, and `schedule runs` and `schedules changes` have `--before`. On stderr they say how to get more if there is more, and
  that there is nothing of what you asked for. With a server that is too old for these, they fail and say so.
- **The API's lists go on:** when there is more, `/runs`, `/activity`, `/agents/A/runs`, `/schedules/changes` and `/schedules/S/runs` say `more`, to send as `?before=`. `?result=` gives only what
  ended so, and `?number=55` the runs with that number. `/activity` and `/runs` have at most 50 and 150 of one agent's runs in 24 hours now, where they had at most that in all, and
  say in `left_out` how many more there are. `/agents/A/runs/R` gives one run, with the runs of its job before and after it.
- **The list of agents has each machine's last change,** where it had its last run, whatever that did. That is the last run that may have changed the machine: Upkeep cannot know what a
  script did. A run with nothing to do stands below it, and a run of any job that failed, was blocked or was deferred above it until that job passes. The API has `last_change`,
  `nothing_to_do` and `lease_jobs`. An address of 0.1.0 that filters by a job without the lease, such as `last=passed-find-updates`, finds nothing now, and `last=passed-patch` finds only
  the runs that may have changed something.
- **The list of agents can be of one job:** who has it and who does not, when it last ran, when it last succeeded, and when it runs next. *Oldest first* has those on top where it never
  succeeded. The search leads there too, with "Job patch, on 26 agents". `upkeepctl agents --job patch` and `/agents?job=patch` say the same.
- **A check that was tried a hundred times is a few lines on a run's page:** tries with the same output and the same end are folded, but for the first and the last. One that says something else
  is always shown. From where a run has more output than `runs.max_output` nothing is folded, and the agent says in each step that some is missing, and where the machine has the rest. *Copy* takes one step or all output, with every try and without control characters, and there is one beside `sudo upkeep-agent resume` too. *Find in output* has arrows, and a run and each of its steps say when they
  began and ended, to the second. The output's text is larger, and the agent's own lines have a line at their left, in place of italics.
- ***Run now* on a schedule says on which agents it would run,** by name, and why not on each of the others: paused, quarantined, not connected, busy, blocked, without the job, outside its
  `remote_limit` or too soon by it. It says too where only the steps before the lease would run, as the group gives none now, and if now is outside the schedule's days or window.
  `upkeepctl schedule now NAME` and `/schedules/{name}/now` say the same. Upgrade the agents too: one of 0.1.0 does not say when it takes a job again, nor why it gives no lease.
- ***Coming up* below the schedules has what starts in the next seven days,** with how long it usually takes. It says where another schedule is in the way, on the same agents or for the lease of the same group, also one that is running now, and where
  the last agents may not get their turn before the window closes. `upkeepctl schedules coming` and `/schedules/coming` say the same.
- **A pause can have an end,** of a schedule and of an agent. Without one, somebody still has to resume it, and the dialog suggests none. A start from before the end is not made up.
  Nor is a start in any pause said to be missed any more, as somebody meant it so.
- **One start of a schedule can be skipped,** which can be undone until its time.
- **A schedule can run once at a time that you choose,** as *Run now* would then. That is asked for with a reason and can be undone. It is not made if somebody pauses the schedule over that time or its job fails after that, and a change of its job drops it.
- All three are on a schedule's page, in *Coming up*, in `upkeepctl` as `schedule pause NAME --until TIME`, `schedule skip NAME` and `schedule run NAME --at TIME`, and in the API: `until` in `/pause`, `at` in `/run`,
  `/skip`, `/skip/undo`, `/run/undo`, `/schedules/{name}/first` and `/time`. In `/schedules` and `/agents`, `next` is after such an end now, and past a skipped start. In `/agents` it can also be the run that somebody asked for, which `/schedules` has as `once`.
- **Days can be frozen,** such as over Christmas, each time with a reason: no schedule starts anything then, and each goes on after it. *Freeze…* is on *Schedules*, and the document of the schedules has `freezes` beside
  `schedules`. What a person starts runs all the same, and the dialog says that there is a freeze. **Update `upkeepctl` with the server:** while there is a freeze, a change from the one of 0.1.0 is refused, as it would end it without a word.
  `UpkeepNoSuccess` counts on in a freeze:
  of 8 days and more it can fire for a weekly job, so silence it.
- **Which config a run had:** its page has a tab *Config* with the config that the run began with, what has changed in it since, and for a run that did not pass, what had changed since the last
  one that did. `upkeepctl config AGENT RUN` prints the file. **Update the agents too:** the server knows it only of runs that an agent with this version began, and says so of the others. The server keeps
  the older versions of the file with their runs, so replace a secret that was ever in it.
- **Activity has a schedule's run as one line,** where a night on 100 agents was 100 of them. A run that passed in it is not in the list of all agents once the schedule's run has ended: it is on that one's page. Those that did not pass, that go on, or that a
  person asked for stay. A choice of the result finds all, as does an agent's own tab. In the API, `/activity` leaves them out too, but for one `?agent=` or `?result=`, and `/runs` has each. `/agents/A/runs/R` says in
  `schedule_run` of which schedule's run a run was a turn.
- **Activity goes back a year for all of it,** with at most 5,000 connections, and as many of each other kind, of one agent. It had the last 10,000 of each kind of all agents, so one whose connection came and went pushed out the others'.
  The first start of the new server reorders the old runs, which can take some seconds.
- **`upkeepctl facts` lists the facts that jobs reported,** of all agents or one, and with `--job` those of one job.
- **A fact can be looked for in one job:** `find-updates:updates.pending=0`, as two jobs may report the same one.
- **A schedule can be duplicated:** the editor for a new one opens with all but the name.
- **Agents are found by more of their facts:** `updates.pending>0`, also `>=`, `<`, `<=` and `!=`, `kernel.running=5.14*`, and `!updates.pending` for those that do not report it. What is found says which run
  reported it and how long ago, and *not reported since* if a later run of that job passed without it. `/facts` has that in `from`.
- **One fact goes back run by run:** its key on a job's tab *Facts* leads to the value in each run, with a column for each step that reported it. `/agents/A/jobs/J/facts/KEY` gives them. The facts of an old run say that a later one
  reported newer facts.
- **No press is lost any more after a group or an agent was chosen for a schedule.** The list of them lies over the form now, and closes after a choice. It pushed the form down before, so the next press
  could miss, and leave the days or the time as they were.
- **A blocked member's tile says for how long it has had the lease.**
- **The guide is new, and has several pages** instead of one (decision 87): what Upkeep is, getting started, jobs and groups, using it, running it, people and security, when something fails, a reference, and the upgrade from 0.1.0. It explains Upkeep before it sets
  anything up, in shorter sentences and plainer words. *Getting started* goes from empty machines to two web servers that are patched every night, one at a time. *All on one page* has everything in one, to search and to print. Every link to a part of the older guide leads to
  where its text is now.
- **New in the guide:** pictures of the parts and of a night of a group. Every page of the web interface, with a link into the demo. An alert that you see fire. The API by example. Why a job was refused or deferred. The way back from
  a failure, and from a break-in into a machine or the server, with every command. What to do when a machine or a person leaves. A list of all words.
- **`upkeep-agent check-config` says `known by 2 keys` behind the server** if the list has two lines for it, as with a spare key, or if somebody put one there. `upkeepctl agents` says so when the server's list has no agent, instead of nothing.
  "Which server?" has the hash in its example, and the last line of `upkeep-server restore` also has the server start after a boot.
- **A machine that has left the server's list counts in no group any more.** Until the server restarted, a schedule went by what it had last said, as after another name for a machine, and warned of the old one.
- **`upkeepctl` gives up after 10 seconds** when a firewall drops what it sends, where it said nothing for two minutes. `upkeepctl token` refuses an end that has passed, and says what to do
  when the token's file is there already. `upkeep-server check-config` warns of a token that has expired.
- **The server has no right to open a port below 1024 any more,** and people reach it on 9443 (decision 78). `check-config` says when `server.yaml` has a port that the service may not open.
- **The packages of a release are on GitHub,** and the guide says where.
- **A commit gives the same packages wherever it is built,** also in a git worktree. There the programs differed in what Go notes of the commit. `version` says it, as before.
- **A connection could wait for a place that was free:** with every place on the server taken, one that was given back at the very moment in which the next connection began to wait went unnoticed until
  another was.
- **No contractions any more:** the programs, the web interface, the alerts and the guide write `is not` and `cannot` in full. If a script of yours looks for words in what Upkeep prints, logs or answers, look at it again.
  No name changes: not of a result, a field, a metric or an alert.
- **One name for each part around the server:** the **Upkeep server** is the program, the **server's machine** is the computer that it runs on, and the **web interface** is what you see of it in a browser. A **page** is one view in that. Until now these were "the page", "the UI" and
  "the server" by turns. The list of terms in the guide has them all. What the programs print, log and answer, and what the alerts say, has these words too. So look at your scripts here as well: "the server" is "the Upkeep server" where a text names it first, "signed in to the page" is "signed in to the web interface", and "root on the server" is "root on the server's machine". No field, metric, setting or alert has another name.
  - **`upkeep-server check-config`** has the row `sign-in` in place of `page`.
- **In the guide:** a schedule starts at an exact time or in a window. And why a check after the last step with the lease comes too late: the agent is not blocked when it fails, and the lease does not hold the other members back.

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
- **The people port has limits,** so that somebody who only reaches it cannot keep people out: 256 connections, of which the oldest that has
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
