# The lab

Upkeep's first deployment, on a small network of its owner's: the scripts that its jobs run, and the order in which its
machines moved to Upkeep. It is an example, and no part of Upkeep. The domain is made up. How the first pair was tried is in
[first-pair.md](first-pair.md).

## The lab's scripts

The lab's deployment installs these under `/usr/libexec/upkeep`, with the
machines' other files. They are kept and tested there, so the "adapters" are
scripts with tests, not code in the agent.

| Script | Used by | Does |
|---|---|---|
| `jobs/dnf-check` | every agent, job `find-updates` | `dnf check-update` and `needs-restarting -r`; writes facts |
| `jobs/dnf-patch` | every agent, job `patch` | `dnf upgrade`, restarts what it updated, exits 10 if a reboot is needed, also when there was nothing to install |
| `jobs/k8s-drain`, `jobs/k8s-uncordon` | k3s01-03 | cordon and drain within 15 minutes (exit 12 if a PodDisruptionBudget blocks), uncordon |
| `jobs/ceph-maintenance` | ceph01-03 | enter and exit maintenance mode |
| `checks/ceph-ok-to-stop`, `checks/ceph-health-ok` | ceph01-03 | `ok-to-stop` for its daemons; HEALTH_OK |
| `checks/node-ok` | k3s01-03, ceph01-03, as `peer_check` | the other node's ports answer: the API server and the kubelet, or the monitor and an OSD. So every node can check each of the six without access to the other cluster |
| `checks/zfs-pool-ok` | storage01 | pool clean, no resilver, module built for the installed kernel |
| `checks/tcp`, `checks/unit-active`, and per-service checks | everywhere | |

Containers aren't in it ([decision 1](decisions.md)). A machine that should
update its Compose stacks does it in a patch script of its own, which calls
`dnf-patch` and then updates them. It exits 11 only if neither changed
anything and no reboot is needed, because 11 skips the rest of the job, the
reboot included.

## First deployment: the lab

- **What it replaces.** The Jenkins autopatch job, its SSH rules and the
  su_autopatch account. The Compose update job isn't part of Upkeep: it goes
  once the lab's own patch script for app01 and matrix01 updates their stacks.
  After that, Jenkins can go.
- **Where the Upkeep server runs.** patch01.infra.example.com, its own VM in
  the services network: not in k3s, which would drain it, and not in VLAN
  113. Agents reach it directly on port 8443.
- **The order of the move** ([decision 34](decisions.md)):
  1. The lb group, for some months of patches, and with the trials in the decision.
     If Upkeep isn't clearly better there than a playbook, it stops here.
  2. The ldap group.
  3. The single machines: jen01, ha02, app01, game01, plex01, matrix01 and backup01.
  4. The k3s and Ceph nodes, as one group.
  5. storage01.

  pve04 stays out.
- **What it gains.** Ceph and storage01 get patched without a way in for the
  scheduler. The lab's configuration management still reaches them over SSH, when a person runs it. jen01's
  shared passwords and SSH reach disappear. Every run has its steps and full
  output, per machine, as in Jenkins, kept for a year.
