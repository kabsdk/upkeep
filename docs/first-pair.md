# The first pair

[Decision 34](decisions.md) says that groups have to prove themselves on one real pair
before anything else is built. A playbook goes through the same trial, and if Upkeep is not
clearly better there, only the agent is kept. This is what was done on 18 December 2026 in
the lab, and what came of it. **The owner decides** whether Upkeep goes on; the last
section is my reading of it.

Times are Copenhagen time (CET). The machines log UTC, an hour earlier, and the quotes
from them are as they were, except that the domain and the addresses are made up.

## In short

No case had both members down at once, with Upkeep or with the playbook. A probe that
asked both VIPs twice a second saw failed requests when the machine that held the VIPs was
switched off hard or rebooted, for at most 2 seconds, and once a single request that
nothing explains (16:12:41, below).

The playbook went through the cases twice. First as written for decision 34, in 39 lines.
Then, after the reviews of this record, as a careful person would write it after that
first try, in 55 lines: ssh ends a dead connection as the lab's autopatch does, the lease
names its holder, and a machine must still be well a minute after its first good check.
The table is for the second; the restores were not repeated with it.

| Case | Upkeep | The playbook, as rewritten |
| --- | --- | --- |
| 1a. The lease holder restored from a backup | Blocked within 2 minutes, with why; a person unblocks it after a look | Nothing noticed: the play succeeded for a machine that is last night's (first version) |
| 1b. The other member restored | The holder's checks saw it and waited; nobody needed | The lease went with the restore; the play stopped at `rmdir` (first version) |
| 2. The Upkeep server, or the controller, stops | The run went on after a minute, with a warning; nobody needed | The rebooted machine was never checked; the lease stayed, and the next night's run stops at `mkdir` until a person has looked and removed it |
| 3. `members` changed | Clear refusals and status; but a member taken out of the group rebooted at once while it had noted the other's lease (open question 6) | Not run: it reads the inventory once, and has no message for any of it |
| 4. A check passes once, then fails | The lease was kept for 30 minutes, then the run was Blocked; a person unblocks it | The second check failed a minute later, and the play stopped with the lease kept; a person removes it. The first version rebooted the other member 21 s later |
| 5. The lease holder switched off | The other was refused; the holder was Blocked when it was back; a person unblocks it | The play ended 45 s later with the lease kept; the machine came back unmarked; a person removes the lease. The first version hung silently, and would have for 2 hours |

## What was set up

In the lab's repository (`ansible-infrastructure`, commits 09f4240, fda3136, 62e1d31,
0a67ee1 and 947a50a on `main`, not pushed):

- **patch01**, the Upkeep server: its own VM on the services network, as the spec says.
  Port 8443 is open to the agents only, through a firewalld ipset and a UniFi policy for
  the agents in the public zone.
- **The CA**, its key in the inventory's vault. Each agent made its own keys on its
  machine; only certificates are in the repository.
- **The agents**: lbext01/02 as group `lbext`, lbint01/02 as group `lbint`, matrix01 and
  patch01 as singles. The jobs are the lab's autopatch steps in Upkeep's form:
  `find-updates`, `patch` (its update, reboot and the checks after them with the lease)
  and `reboot` (the same without the update). The machine's checks are autopatch's; the
  peer check is autopatch's HAProxy check, read from the other member's HAProxy metrics;
  the shared check is that every VIP is held once.
- **Metrics and alerts**: node_exporter reads the agents' metrics files, and Upkeep's
  alerts are in Mimir, so they reach Discord as the lab's others do. patch01's metrics
  were scraped only from 947a50a on: it needed a target, a firewall rule and a UniFi
  policy that the first setup left out.
- **lbint's nightly patch** moved from Jenkins to Upkeep: see [lbint](#lbint).

A VM, a CA, and about 180 lines of the lab's configuration and play for the pair as first
set up; some 300 now, with lbint's timers, the alerts and what the reviews asked for. The
playbook, [`test/rival/patch.yml`](../test/rival/patch.yml), uses the same scripts and
checks. Decision 34 guessed 35 lines; the first version had 39, and the second has 55,
without comments.

Three things had to be found first:

- **lbext's peer check could never pass** as first written (`tcp {peer}:443`): HAProxy on
  these machines listens on the VIPs only. It reads the other member's HAProxy metrics
  now, on a port opened to the pair. Found before any run, by the check itself.
- **pve04 makes no nightly backup** of lbext, and one from before today would not have the
  agent. A vzdump of each member, made at 15:51 after the first runs, while no member had
  the lease, stood in for last night's.
- **patch01 cannot reach lbext's VIPs.** The probe ran from the workstation, which can.

Stand-ins:

- **No patches were waiting** on lbext (`find-updates` found none), so the `reboot` job,
  which is `patch` without the update, stood in for it. The two members were rebooted more
  than twenty times between them.
- **A check that fails:** an nftables rule on the machine dropped its own requests to its
  HAProxy metrics, so its HAProxy check failed while HAProxy served on.
- **Switched off:** `qm stop` from pve04, or `systemctl poweroff --force --force` from
  inside. Both are a stop without a shutdown, and without VRRP's goodbye.
- **In case 3** root had the lease by hand (`upkeep-agent lease take`), not a job: the lease is
  the same either way, and a by-hand lease stays until it is released.
- **The probe,** [`test/pair/probe`](../test/pair/probe), asked each VIP for the lab's
  demo site, by HTTP and HTTPS, twice a second, and wrote down when it asked and what came
  back. A failed request is no answer within 2 s, or a status of 500 or more.
  [`test/pair/probe-summary`](../test/pair/probe-summary) counts them.

The playbook went through the cases right after Upkeep, on the same pair, with the
`reboot` job's steps: lbext01 first, then lbext02, its lease directory on lbext01. Its
second version went through cases 2, 4 and 5 again in the evening. The restores of 1a and
1b were not repeated: the first one stalled the lab's storage (see
[What the operator was told](#what-the-operator-was-told)), and the second version changes
nothing in them.

## The cases

### 1a. The lease holder restored from a backup

**Upkeep.** lbext02 ran its reboot job. Once its closing check had passed once, with the
lease, it was switched off and restored from the vzdump (15:58), which knows nothing of
that run. lbext02 heard of its lease from lbext01 1m44s after it was back, and was
Blocked: "since 2026-12-18 15:00:26, by reboot #2: the machine had the lease for it, or
may have had it, and does not know how that ended: it was rebuilt, restored from a backup,
or went down while it asked for the lease". Root's take of the lease on lbext01 was
refused: "lbext02.infra.example.com has it since 2026-12-18 14:57:50, for reboot #2,
asked for by root". A person ran `upkeep-agent unblock`, which ran the closing check and ended
the lease.

- Both down: no. A person: yes, as the machine may be half changed, to look and unblock.
- For those 1m44s lbext02 itself showed "Blocked: no", while lbext01 said that lbext02 may
  have the lease. The spec allows up to 5 minutes for that.
- Found: U3 and U4 below. The unblock took the lost run's number, and `upkeep-agent status`
  attached the block to an older run. Both are fixed.

**The playbook.** lbext02 was restored while the playbook rebooted it with the lease. The
`reboot` module saw it come back, the checks passed, and the lease was given back. The
play succeeded. With real patches it would have reported a patched machine that is last
night's, and nobody would know.

### 1b. The other member restored

**Upkeep.** lbext01, which held both VIPs, was switched off and restored (16:10) while
lbext02 was in its closing check with the lease. Root's take of the lease on lbext01, 11 s
after it was back, was refused: "lbext02.infra.example.com has it since 2026-12-18
15:10:17, for reboot #3, asked for by root". lbext02's shared check saw "192.0.2.201 is
held twice" while lbext01 booted, so its closing check began its count again. Once it had
passed three times in a row, the lease was over, and lbext01 could take it. Nobody had to
step in. lbext01 was off for 21 s.

**The playbook.** lbext01, which held the VIPs and the lease directory, was switched off
and restored while the playbook checked lbext02 after its reboot. The lease directory went
with the restore: from then on nothing held the lease. The playbook's `rmdir` failed, and
the play stopped with "No such file or directory". lbext01 was off for nearly 10 minutes,
not 21 s: the trial's own ssh that switched it off hung, which delayed the restore. The
playbook hung meanwhile on its connection to the dead lbext01, as in case 5.

Both: 2 s of failed requests, when the VIP holder was switched off hard. That is the
restore's doing, not either tool's.

### 2. The Upkeep server, or the controller, stops

**Upkeep.** The server was stopped as lbext02 rebooted with the lease, and started
2m24s later. lbext02 got no answer for a minute after its boot, and went on, as it had been
back within `boot_timeout`: "step reboot: warning: nobody knows whether the machine still
has the lease: this machine is not connected to the Upkeep server: the Upkeep server at
patch01.infra.example.com:8443: dial tcp 192.0.2.50:8443: i/o timeout". The run ended
"reboot #4 succeeded after 2m28s, with a warning at step reboot". Root's take on lbext01
was refused twice meanwhile: "this machine is not connected to the Upkeep server: …". With
the server back, the agents reconnected within 30 s, and lbext01 could take the lease.
Nobody had to step in.

**The playbook.** The controller was killed as the playbook rebooted lbext02 (17:35:15,
and 18:58:31 with the second version). lbext02 booted, and nothing checked it after. The
lease directory stayed on lbext01. The next run, as the next night's would be, stopped at
lbext01's "Take the lease, which fails if another run has it", with "mkdir: cannot create
directory '/var/lib/rival-lease': File exists". In the second version the lease says
"lbext02.infra.example.com has it for reboot, since 2026-12-18 17:58:27 UTC". A person
has to look at lbext02, which nothing checked after its boot, and then remove the lease by
hand.

### 3. `members` changed

**Upkeep.** Four changes, in this order, each by the play on both members:

- **A third member added** (lbext03, which does not exist), while root had the lease by hand
  on lbext02: lbext01 was refused while lbext02 had it, and lbext02's release worked.
- **The group block taken out of both,** while lbext02 had the lease again: lbext02 says
  "This machine is in no group any more, and root has the lease since 2026-12-18 15:19:48,
  to work on it by hand, asked for by root. Until it is over, no job runs that needs it".
  lbext01 says "This machine is in no group, so there is no lease.", and shows nothing of
  the lease that it had said yes to.
- **Then lbext01, a single now, ran its reboot job, and rebooted at once,** while its
  `lease.json` still noted lbext02's lease. Had lbext02 been down mid-patch, both would
  have been. This is U6: open question 6 of the pull request, decided since as
  decision 43.
- **lbext03 in `members` again, nobody with the lease:** root's take on lbext01 was
  refused after a minute: "lbext03.infra.example.com did not answer. Nobody gets the lease
  until every member answers: see whether each is up and its agent runs, and take one that
  is gone for good out of the group's members".

The spec says to change a group only while no member has the lease, so the last one is
outside what it promises. But it happened without a word, and the spec's way to end the
lease of a member that never comes back is the same act: take it out of `members`.

**The playbook.** Not run, as there is nothing to see: the play reads the inventory when it
starts, so a change during a run counts from the next run. Its lease directory is on the
group's first host. If the first member changes between runs, the lease moves to another
machine, and one left behind on the old one is not seen. A member taken out of the group
is not checked any more, as in Upkeep's last case, but without even a note.

### 4. A check passes once, then fails

**Upkeep.** lbext02's closing check passed once (16:27:35), and then the nftables rule
made it fail. It tried again every 30 s for 30 minutes (52 tries), and then the run ended
Blocked (16:57:23), with the lease kept: "since 2026-12-18 15:57:23, by reboot #5: step
post-check, try 52 in 29m52s: command 58, /usr/libexec/upkeep/checks/haproxy: exit code
1". Root's take on lbext01 was refused at 16:29 and again at 16:57:
"lbext02.infra.example.com has it since 2026-12-18 15:27:15, for reboot #5, asked for by
root". With the rule gone, `upkeep-agent unblock` passed the closing check three times over a
minute, and the lease was over.

**The playbook, first version.** lbext01's check after its reboot passed on its first try
(17:36:10). Then the same rule, on lbext01, made its own check fail ("HAProxy's metrics
do not answer"). The playbook gave the lease back, and rebooted lbext02 before the play
ended 21 s later. Its check that the other member is well asked lbext01's metrics from
lbext02, which the rule does not touch, and passed. So lbext02 went down while lbext01, by
its own check, was not well. HAProxy served on, so nobody saw a failed request.

**The playbook, second version.** The same (the first pass at 18:51:27), but "The machine
is still well" failed a minute later, and the play stopped (18:52:36) with the lease kept,
saying "lbext01.infra.example.com has it for reboot, since 2026-12-18 17:50:33 UTC".
lbext02 was never touched. Where Upkeep tries again for 30 minutes, the play stops at the
first failure of the second check. Either way a person removes the cause and ends the
lease.

Both catch only a fault that shows within that minute. A fault that comes two minutes after
the reboot passes Upkeep's closing check too, and its peer check, run from the other
member, would not see this one either.

### 5. The lease holder switched off

**Upkeep.** lbext02 was switched off (17:13:32) in its closing check with the lease, and
left off for 4.5 minutes. Root's take on lbext01 was refused, and lbext01's own reboot job
was deferred after a minute: "step reboot needs the lease, and lbext02.infra.example.com
did not answer. Nobody gets the lease until every member answers: see whether each is up
and its agent runs, and take one that is gone for good out of the group's members".
`upkeep-agent lease` on lbext01 said meanwhile: "another member may have it:
lbext02.infra.example.com, since 2026-12-18 16:13:11, for reboot #7, asked for by root.
This machine said yes to that, and has not heard that it is over". Switched on at 17:18:10,
lbext02 was Blocked 8 s later, before ssh answered: "since 2026-12-18 16:18:18, by reboot
#7: step post-check: the machine rebooted, and not because the agent rebooted it". A
person ran `upkeep-agent unblock`, which passed the closing check and ended the lease.

- Found: U8. The refusal did not say that lbext02 had the lease, which lbext01 knew, and
  its advice was to take a silent member out of the group, which is what U6 shows to be
  unsafe while that member is down mid-run. Both are changed; that was shown with unit
  tests, not again in the lab.

**The playbook, first version.** lbext02 was switched off (17:39:49) while the playbook
checked it after its reboot, with the lease. The playbook hung, with no output, on its ssh
connection to the dead machine: Ansible's ssh has no keepalive, and TCP's would have ended
it about 2 hours 11 minutes later. After 15.5 minutes I switched lbext02 on again, so that
the public pair was whole. The playbook still hung, and ended at 17:56:47 only because my
own play for the next step reached lbext02 through the same ssh connection, and got a
reset. lbext02 was then UNREACHABLE ("Shared connection to 192.0.2.11 closed"), and the
lease was left behind.

**The playbook, second version,** with autopatch's keepalives. lbext02 was switched off
(18:54:41) as before. The play ended 45 s later, lbext02 UNREACHABLE, with the lease kept:
"lbext02.infra.example.com has it for reboot, since 2026-12-18 17:54:21 UTC". Switched on
again, lbext02 came back, and nothing marked it. The lease stays until a person has looked
at lbext02 and removed it, and the next night's run stops at `mkdir` until then.

Both down: no, with either. lbext01 was never touched again.

## What the operator was told

The lab's own alerts fired for both tools alike, and went to Discord:
`KeepalivedBackupCountInvalid` while a member was off, and once
`KeepalivedMasterCountInvalid` for one 30-second sample as the VIPs moved. `ScrapeJobDown`
fired when a member was off for longer than 5 minutes: lbext01 in the playbook's case 1b,
off for 10 minutes by the trial's own hung ssh, and lbext02 in its case 5, first version.

Upkeep added `UpkeepBlocked` in cases 4 and 5. Its rules reached Mimir during case 4, so
cases 1 to 3 had none. It needs the scrape and the rule's evaluation: in case 5 it was
firing 42 s after the block began, while the machine was still blocked; in case 4 about
1m40s after, when the trial had unblocked it already. `upkeep-agent status` on each machine said
what blocked it and why, and the journal had every step.

The playbook told nothing beyond its own output: a success in 1a, and in the first version
in 4; a failure in 1b, 2, 5 and, in the second version, 4. A night's failed play tells
somebody only as far as whatever runs it does: the lab's Jenkins alerts on a failed build.

**One request that nothing explains:** at 16:12:41.487, between Upkeep's cases 1b and 2,
one HTTPS request to 192.0.2.201 got no answer within 2 s. Nothing was switched off or
rebooted then. Mimir's keepalived series show the VIPs back on lbext01 by about 16:11:30,
and the same VIP answered HTTP in the same half second and HTTPS half a second later. It
is in the numbers above all the same.

**A side effect on the lab:** the first restore (lbext02, 15:58) wrote 11.3 GB through
pve04's page cache, and its flush stalled every Ceph OSD for up to 7.6 s, which raised
`CephHealthWarning` from 16:14 to 17:27. It was fixed in the lab (f6e4cf4: pve04 writes
back sooner). For that reason the restores were not repeated, neither case 1a with the
build that fixes U3 and U4, whose unit tests run the same sequence, nor 1a and 1b with the
playbook's second version.

## Autopatch

The lab's Jenkins autopatch, which lbint has left for Upkeep, was not put through the cases.
Its design, in the lab's `docs/autopatch.md`, has some of what made the difference here:
each server enforces the order itself, so `patch` and `reboot` refuse while the group's
other server is down; a run that stops halfway leaves the server blocked until a person has
looked; a failed build alerts in Discord, and a server left blocked fails the next night's
build too; and its ssh ends a dead connection within about 20 seconds. So in cases 2 and 5
it would likely stop safely and tell somebody, and need a person where Upkeep in case 2
needed none. What it would do in a restore (1a), where the restored server has lost its
block, and in case 4, is unverified, as is all of this paragraph.

## What Upkeep got wrong

| # | What | Done |
| --- | --- | --- |
| U1 | The closing check ran the keepalived check twice: as lbext's own check and as the group's shared check | The lab's config, not Upkeep's; left |
| U2 | Every run that ends Nothing to do says it twice: "nothing to do: step patch: command 05, …/dnf-patch: exit code 11 (nothing to do)" | Left: a run whose earlier step asked for a reboot ends "reboot pending" instead, and then only the exit code's text says that there was nothing to do |
| U3 | After a restore, the run that unblocked the machine took the number of the run that was lost in the restore, so two runs were "reboot #2" | Fixed (2e3babd), and a run number from another member is bounded since (2b7eca0) |
| U4 | `upkeep-agent status` on that machine said "reboot #1 … unblocked since by reboot #2"; #1 never blocked anything | Fixed (2e3babd) |
| U5 | A reboot 9m47s after the last boot was refused by `min_uptime: 10m`, as configured | Right, not a fault |
| U6 | A member taken out of its group while it had noted another's lease went on as a single at once | Fixed: refused until that lease is over or root forgets it (decision 43) |
| U7 | `UpkeepNoSuccess` fires 14 days after a job's last success, also for jobs only run by hand | As its own comment says; the lab's copy holds only the patch of the machines with a timer, until the server has schedules |
| U8 | A refusal named the member that did not answer, but not that it had the lease, which the machine knew; and it advised taking that member out of the group | Fixed (aa0f826, 7c7a175) |

The reviews of this record found more, in the lab and in Upkeep, and the pull request
answers each. Every agent and the server run the build with all of it (a769c0d), put there
by the lab's play, whose second run changed nothing.

## lbint

lbint's nightly patch moved from Jenkins to Upkeep (lab 0a67ee1, and 947a50a after the
reviews). Until the server has schedules (increment 11), a systemd timer on each member
runs `upkeep-agent run patch` as root: lbint02 at 02:01 and lbint01 at 02:31, Copenhagen time,
the order of Jenkins' job. Its reboot window is 00:00-05:00 UTC, which holds both times in
winter and in summer. The patch, its reboot and the checks after it hold the lease, so the
other member waits; if one still has it when the other's timer fires, that one is deferred
to the next night. Jenkins' job stays, without its schedule, to patch by hand if Upkeep is
taken out again.

Before the first night: `find-updates` found nothing waiting on either; a patch on lbint02
by hand took the lease, found nothing to do, and gave it back after its closing check; and
lbint01 took and released the lease by hand.

## My reading

Neither tool had both members down in any case. That is what decision 34 cares about most,
and on it the playbook did as well, in this lab, with these faults.

The first playbook did worse on the rest: it rebooted the other member while the first one
failed its check (4), and hung silently for what would have been two hours (5). Both came
from small choices, and the second version, 16 lines longer, fixed them: in 4 it did what
Upkeep did, and in 5 it stopped within a minute with the lease kept.

What is left between Upkeep and the second playbook:

- **A restore (1a) is noticed only by Upkeep.** The playbook reports success for a machine
  that may be last night's. To notice, a playbook would have to keep a record of its run
  off the machine and compare it after each boot, which is what Upkeep's members do for
  each other.
- **A lost controller (2)** needed nobody with Upkeep. With the playbook, a person has to
  look at the machine that nothing checked after its boot, and remove the lease, before the
  next night's run can go on.
- **A dead holder (5)** needed a person with both. Upkeep marked the machine Blocked, with
  why, and one command ends it. The playbook's lease names the machine, and nothing on the
  machine says anything.
- **A check that passes once and then fails (4)**: the two did alike, and neither sees a
  fault that comes after its last check.
- **Changing members (3)** is safe with Upkeep since U6 was fixed (decision 43).
  The playbook reads its members once, and its lease moves with the group's first host.
- **What it costs:** a VM; a CA, which nothing renews yet; an agent, as root, on each
  machine; and some 180 lines of the lab's configuration for the pair, against 55 lines.
  The playbook's faults here were a line or two each, which whoever runs it can see and
  change. Upkeep's (U3, U4, U8) were in its own code.

What this trial did not try: real patches on lbext (none were waiting), more than two
members, autopatch, and nights. lbint's first nights are the start of that.

I think groups can be done safely and well, and that the restore and the lost holder are
where an agent on each member earns its cost. I propose that Upkeep goes on. The owner
decides.
