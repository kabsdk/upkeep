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
| 3b | The agent as a service | `upkeep-agent` runs under systemd, set up by the Ansible role, and waits for a disk that is mounted at `/var/lib/upkeep` (decision 27). The role installs a new program only if that accepts the config. `upkeep-agent run`, `watch`, `abort`, `unblock` and `status` as root through the local socket (decision 26), and the agent's job log | Done |
| 3c | Keeping runs | The limit on a run's output (`max_output`), and deleting old runs (`keep`), but never the run that is going on, the one that blocked the agent, or a job's last one | Done |
| 4a | Reboots | The agent reboots the machine at a job's reboot step and carries on after the boot; the reboot limit, and root's option to ignore it (decision 30); a pending reboot that no later run hides (decision 29) | Done |
| 4b | The lease, on paper and as a protocol | Decisions 31 to 34, the spec, and `internal/lease`: how members say yes to each other, with a test that tries every order of events | Done |
| 4c | Limits and health | What the agent itself allows the server: how often and when it may start a job (decision 35). A closing check that has to stay well for a while, and warnings for groups without checks (decision 36) | Done |
| 5 | Groups in the agent | The lease around a run, the peer and shared checks, asking for it again after a boot, what happens to a machine that has forgotten its lease, and `upkeep-agent lease take` and `release` (decision 33). Tested with several agents in one process and a hostile server between them. An installed agent cannot take the lease of a group yet: it has no connection before increment 7 | Done |
| 6 | Certificates | The `kabsdk.upkeep.ca` role: the CA key in Vault, an agent's two keys made on the machine, certificates that are each good for one thing, revoking by name and the CRL (decision 38). The code that signs and checks lease messages, which the connection uses | Done |
| 7a | The stream | An `upkeep-server` that knows its list of agents and passes lease messages on (decision 39), and `upkeep-connect`, which is not root (decision 32) and keeps the stream to it. Nothing else yet: jobs are started with `upkeep-agent run`. Tested in one process, with real TLS. Built, and nothing installs it before 7c, so `dev` does not go to `main` before 7c | Done |
| 7b | The agent on the wire | The agent's socket for `upkeep-connect` (decision 40), and its lease messages through it, signed and checked. Tested with several agents, a server and `upkeep-connect` in one process, and the socket against a real systemd. Built, and nothing installs `upkeep-connect` before 7c | Done |
| 7c | Installed | The Ansible role for the server and its certificate, `upkeep-connect` in the agent role, and a role test with a server and two agents of one group that pass the lease. Planned in its pull request: the trials are 7d, the server makes its own key with `upkeep-server certificates --requests`, and its list of agents is an inventory group. In the roles: a server certificate (`serverAuth`) from the CA role, for a key made on the server; `server.yaml` with `name` from `upkeep_server_name` and `agents` from each agent's `upkeep_agent_name`, put in place only if `upkeep-server check-config` takes it, with `-` in check mode; the server restarted when its list, certificate or key changes, and not for a new CA or CRL, which it reads again itself; the CRL copied to the server in the play that revokes; the server's own user, which owns its key, mode 0600; `upkeep-connect` with a variable for its program, its own user and group `upkeep-connect`, made before the agent starts or restarts, and a unit with `User=`, `Restart=always`, `StartLimitIntervalSec=0`, `RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6` and no `RuntimeDirectory=`, which would take `/run/upkeep` from the agent; `--check` saying that the agent would restart for a new user; the agent and `upkeep-connect` installed and restarted together, as each refuses what the other's version adds | Done |
| 7d | Tried | Trials in containers: a group whose machines are killed, restored from an older copy of their disk, and cut off from the server and from each other, with a check after each step that no two members were down at once. Planned in its pull request: `make trial`, out of `make ansible-test` and CI; the server and three members installed by the play, the server's machine an agent too; a job that stops a service and starts it again; a witness outside the machines, written by the job's scripts and at each boot and shutdown; each case of the spec once, then at random from a seed; the person who looks unblocks at once; what the lease relies on kept, such as one member restored at a time | Done |
| 8 | Metrics | The agent's metrics for node_exporter (decision 12), and the alerts. Planned in its pull request: the file written at start, after each event and every 30 seconds, and replaced, never written into, nor through a link; removed when the setting goes; the metrics that the spec's alerts need, with the connection, the certificates, a pending reboot and the group block's hash; the alerts as Prometheus rules in `monitoring/`, tested with `promtool` | Done |
| 9 | The first pair | The lab's load balancers, with the trial in decision 34, beside a playbook. **The owner decides here whether Upkeep goes on**. The Upkeep server on its own VM, the nightly patch of the inner pair moved from Jenkins to Upkeep, the five cases on the outer pair for Upkeep and for a playbook with `serial: 1` ([`test/rival/patch.yml`](../test/rival/patch.yml)), and what each did, in [first-pair.md](first-pair.md). Neither had both members down. The playbook as first written went on or hung where it should not have; rewritten after the reviews, it stopped safely, but a restore went unnoticed, and after a lost controller or a dead holder a person had to look and clear its lease by hand, where Upkeep needed nobody or one command after a look. What the pair found in Upkeep is fixed, but for open question 6 | Done |

## 0.2: the server starts jobs

| # | Increment | Delivers |
|---|---|---|
| 10 | Runs over the stream | Job requests by name, live output, the spool and its acknowledgements; the people API with API tokens; `upkeepctl`. The server keeps its data in SQLite (decision 42). In the lab |
| 10b | Installed from files | Upkeep does not know what writes its files (decision 18): the collection is gone, and the units are in `dist/`. `upkeep-ca` is the CA, and `certificates --install` on each machine checks what it signed, with the CA and the CRL, before it puts any in place (decision 38). The container trial installs from files. In the lab |
| 11 | Schedules | The schedules document with revisions, exact times and time windows, a wait between two agents, schedule runs, stopping when an agent fails (decision 23); made with `upkeepctl` and the API. How the server runs them, and what the agent says of its config for that, is decision 44. In the lab: the nightly patch of the inner pair, since 19 December 2026 |
| 11b | Schedule alerts | The Upkeep server's metrics, for node_exporter: blocked schedules, the file's time and the server's certificate, and their alerts; a warning for a start in the minute that an agent's `remote_limit` opens (decision 45). In the lab since 19 December 2026 |
| 12 | A page to look at | The list of agents and groups, a run with its output, live. It changes nothing yet. People sign in with OIDC, and a session can only look (decision 46). In the lab since 20 December 2026 |
| 12b | The agent's state on the server | The agent tells the server the runs that block it, a reboot that waits, its part in the lease, that it reboots, and when its certificates expire, so the page and `upkeepctl agents` show the spec's statuses: lost, down, blocked, config differs, running, certificate expires, reboot pending, online (decision 47). In the lab since 20 December 2026, where a member that reboots with the lease shows as down |
| 12c | The page as the mockup has it | The mockup's look and all of its pages that only look: search from every page, a job's steps and past runs, a group's board and past runs, Schedules with each one's runs as a grid and a time line, Activity, and the Upkeep server itself (decision 49). In the lab since 21 December 2026 |
| 12d | Facts, and the rest that only looks | Facts reach the server with the run, and the page has them on the agent, the job and the run, before and after, and in the filter; the agent's config file as it is; what a group's members check on each other, the lease's log and a schedule run's; search in the output of old runs; one line in Activity for a reconnect or the server's restart (decision 50). In the lab since 21 December 2026 |
| 12e | The buttons | The page asks for a run, aborts one, pauses and quarantines an agent, and pauses, runs, stops, edits, adds and deletes schedules, once its person has used a second factor. A change of the schedules can be tried before it is made (decision 51). In the lab since 21 December 2026 |
| 13 | Packages and install | `.rpm` and `.deb` packages with the programs, their units and users: `upkeep-agent`, `upkeep-server`, `upkeepctl` and `upkeep-ca`. Installing starts nothing, an upgrade restarts what runs, also when the agent's own job is what upgrades it, and removing keeps the config, the keys and what the agent knows (decision 48). Tested on AlmaLinux 9, Ubuntu 24.04 and Debian 13, and the container trial installs them. In the lab since 21 December 2026 |
| 14 | The lab | The ldap group and the single machines: since 21 December 2026, each with its own nightly schedule, and the server's own machine too. The k3s nodes and the Ceph nodes have their agents since 23 December 2026, as two groups. Then storage01 |
| 15 | Prometheus scrapes | The metrics of each agent and of the server on a port of its own, which is off until it is enabled, answered by a program that can read them and nothing else; node_exporter is not needed any more, and `metrics.textfile` is gone; alerts for a machine that is not scraped, and for an agent that nobody scrapes (decision 62) |
| 16 | One page | The UI demo runs the server's own page, on a made-up API and in UTC, so that the two cannot drift apart (decision 64) |
| 17 | The demo acts | The page's buttons do in the UI demo what they do in Upkeep, the visitor chooses to be a viewer, an operator or an admin, and the demo's own controls break its machines. Each answer to a GET, and to the check of a schedule, has a type: `test/page/api.json` is made from them, and a test compares the demo with it |
| 18 | Browser tests | Tests of the page in a browser, run on the demo, with `make ui-test`: what is cut off, pages that fail, where the main links lead, Back, and fields that no answer has |
| 19 | The guide's words | The page says Succeeded, Nothing to do and Blocked, as the guide does, and the words it had before still find them (decision 65) |
| 20 | The guide's order | The guide goes from what Upkeep is, by writing jobs, groups, using and running it, to a reference. What the text says of where something else is was put right, a server that somebody broke into and the exit codes have sections of their own, and every old address still leads to its subject |
| 21 | Getting started | A chapter of the guide that goes from three machines to a first run, one command after the other, each with what it prints. Followed word for word in clean containers on AlmaLinux 9 and 10, Debian 13 and Ubuntu 24.04 |
| 22 | From run to run | What the page names leads to it: a status and a last run to the run, a next time to its schedule, an agent in a schedule's run to the agent. A run's page has *Older*, *All runs* and *Newer*, and *Run now* says on how many agents at most, and why not on the others |
| 23 | The whole year | *Older* goes on to the first thing in Activity, with a choice of results and of the last day to show, and the search finds a run by its number however old it is. So do a job's runs, a schedule's runs and the changes, and an agent has its own Activity. The API gives its lists a part at a time (decision 66) |
| 24 | One word for one thing | The words of the page that had two meanings, or two words for one, such as a schedule's run beside a job's, and *in service* beside *online* (decision 67) |
| 25 | What to look at next | Schedules in the order in which somebody looks for them, a search that says what it can find and shows a hit whole, past runs on one scale, which version runs where, and what blocks an agent, a reboot or a schedule where one looks first (decision 68) |
| 26 | The last change | The list of agents has the last run that may have changed each machine, and not that a search for updates ran last night (decision 69) |
| 27 | One job | The list of agents for one job: who has it, when it last ran, last succeeded and runs next, on the page, in the API and in `upkeepctl agents --job` (decision 70) |
| 28 | A run's page | Tries that say the same are folded, *Copy* takes one step's output or all, the search in it has arrows, and a run and its steps say when they began and ended, to the second (decision 71) |
| 29 | Before it runs | What a run of a schedule would do now, agent by agent, what starts in the next seven days and what is in its way, and a schedule that is made from another (decision 72) |
| 30 | Facts | Agents are found by comparing a fact, with the run that reported it and its age, and a fact has its value in each run (decision 73) |
| 31 | Writing jobs | The guide's chapter of that name: a job that grows, tables of exit codes, tries and what an early end still runs, played by tests on the engine, and facts from a script to the search |
| 32 | Groups in the guide | Two pictures of a night, one that fails too, a config that works as it is, and the way from a failure back to normal with real output |
| 33 | Using and running in the guide | Every view of the page with a link into the demo, a schedule made step by step, two nights by the clock, answers of the API, and monitoring up to an alert that fires |
| 34 | The guide's wording | What several sections said is said once and linked to, except where missing it could do harm. No paragraph over 100 words, and an agent's statuses as a table |
| 35 | Pauses with an end | A pause of a schedule or an agent can end by itself, one start can be skipped, and a schedule can run once at a time that somebody chooses: on the page, with `upkeepctl` and by the API |
| 36 | Freezes | Whole days on which no schedule starts anything, each with a reason: in the schedules document, on the page, with `upkeepctl` and by the API |
| 37 | The config of each run | The file that a run began with, what had changed in it since the last run that passed, and what has since then, on the run's page. `upkeepctl` prints the file, and the API gives the texts to compare |
| 38 | The last check | All that the work since 0.1.0 was to do, gone through again by others than who did it. Activity has a schedule's run as one line and goes back a year, a fact is found by its job, and `upkeepctl` lists the facts |
| 39 | After the last check | The guide has one example from the first page to the last, the parts of Upkeep as a picture, and nothing above its introduction. People reach the server on 9443, and it has no right to open a port below 1024 (decision 78) |
| 40 | Root on the server | `sudo upkeepctl` on the server's machine asks that server as an admin, without an address, a token or `people` in `server.yaml`, and the record says who it was. The usual token goes to the usual server alone (decision 79) |
| 41 | One command on an agent's machine | One command has everything that root does with the agent, `check-config` too. `upkeep-connect` and `upkeep-metrics`, which nobody types, are not among the commands any more (decision 80) |
| 42 | The key and the list | Each machine makes one key, and `/etc/upkeep/machines` says whose keys count: `key` and `add` on both sides, and what `check-config` says about them (decision 81) |
| 43 | No certificates | The connection and the lease messages go by those keys, `upkeep-connect` has none, and whoever is put out is out on the spot. `upkeep-ca`, the CA and its CRL are gone (decision 82) |
| 44 | Old keys stay out | The server remembers which keys its agents have had. A quarantine puts them out, and its end shows the one that it lets in. Each change of the list of machines is in Activity (decision 83) |
| 45 | A shorter start | *Getting started* takes two machines and 19 commands. What went from it is in the chapters that it leads to, and the chapter on keys begins with a table of what to do when |
| 46 | One name for each program | The agent's command is `upkeep-agent`, and `upkeep` is gone. `upkeep-agent register --server NAME HASH` is how an agent gets to know its server (decision 80) |
| 47 | First how it works | The guide explains the parts, a job, a group, the lease and a schedule before it sets anything up. The first job prints a greeting, and patching a web server is an example with a chapter of its own |
| 48 | The guide in plain words | Every chapter says what is in it, and what one does comes before the exceptions. New are sections on why a job was refused or deferred, on somebody who leaves, and on what ends a block, and a list of all words |
| 49 | `--new` leaves one key | `register --new` and `add --new` leave only the line that they are given, also beside a spare key. After a break-in, the stolen key's line went only by hand |
| 50 | No contractions | The guide, the page, the programs and the documents write `do not` and `cannot` in full, and a test finds what does not |
| 51 | Facts by step | A fact stands under the step that reported it, on the page and in the API, and there is no before and after any more |
| 52 | Going on after a failure | `sudo upkeep-agent resume` goes on with a job that blocked the agent, from the step that failed or from the one that root names, and the schedule goes on after it. `unblock` and `undo` are gone, and Upkeep reverts nothing (decision 85) |
| 53 | One name for each part | The Upkeep server, its machine, the web interface and a page have one name each, in the guide, the web interface, the programs and the documents, and a test finds the others (decision 86). The guide says what an exact time does, and why a check after the lease comes too late |
| 54 | The guide in several pages | Nine pages, one for each kind of reader, and all of them on one page to search and print. It is a seventh shorter, *Getting started* goes on to two web servers that are patched every night, and every old address leads to where its text is now (decision 87) |
| 55 | Pinned actions, fewer runs | GitHub's actions are named by their commits. The tests run there for a pull request that is ready for review, and no longer for drafts (decision 60). The documents name only made-up machines |
| 56 | The demo's own bar | The demo runs in real time. What belongs to the demo alone, its speed, the role and twelve ways to break something, is in a bar above each page, and says what it did (decision 64) |
| 57 | A search in the guide | The guide has a search over all its pages, the contents of all of them beside each one, and a mark at the section that one reads. Fourteen pages, by the question that a reader comes with, after reviews by six readers and three who looked for answers (decision 87) |

## Found on 21 December 2026

From a look through the spec, the decisions, the code and a scan for known
vulnerabilities, in the order to do them.

1. **Go and one library were out of date.** Built: Go 1.26.12, `golang.org/x/net` v0.64.0, and
   `make vulns` as part of `make check`.
2. **A machine that was rebuilt mixed its runs with its old ones.** Built
   ([decision 52](decisions.md)): the older run is `patch #1.1`.
3. **No limit by default on what the server may start.** Built: ten an hour, for the jobs that
   need the lease together, and for each other job.
4. **A check that passes without a word looked like nothing happened.** Built: the run says that
   the command printed nothing and passed, and the script contract asks for one line of what
   a check saw. The lab's own checks do since the same day.
   Also built, as nothing did it: the server deletes runs after a year.
5. **Backing up the Upkeep server.** Built ([decision 53](decisions.md)): `upkeep-server backup` and
   `restore`, and how to move the server. The lab's server is backed up every night since
   the same day.
6. **The documentation site.** Built: its Status and the API.
7. **`upkeepctl` took an API token only.** Built ([decision 54](decisions.md)): signing in with a
   code from the page.
8. **A review by somebody else.** Nearly every review so far was made by Claude. Before others run
   Upkeep, somebody independent should look. There are two tasks for that. How Upkeep behaves on a
   bad day: [outside-review.md](outside-review.md), in seven parts, for a person or an AI model.
   Its security: [outside-security-review.md](outside-security-review.md), for a person, a
   company, or an account that is approved for such work.
9. **A release.** 0.1.0 has what both parts above list up to 14, but for the last machines of the lab.
   [CONTRIBUTING.md](../CONTRIBUTING.md) says how one is made.

## Later

A repository with signed packages.
