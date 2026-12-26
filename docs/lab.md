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
| `jobs/dnf-needed` | k3s01-03, ceph01-03 | exits 11 if no updates wait and no reboot is needed, so that a node is not drained for nothing |
| `jobs/k8s-node drain`, `jobs/k8s-node uncordon` | k3s01-03 | cordon and drain within 15 minutes (exit 12 if a PodDisruptionBudget blocks); uncordon once the node is Ready on this boot |
| `jobs/ceph-node prepare`, `jobs/ceph-node resume` | ceph01-03 | `ok-to-stop` for its monitor, OSD and metadata server (exit 12 if not), `noout` for this node, and the active manager moved elsewhere; `noout` cleared once every daemon runs and the OSD is up. Not cephadm's maintenance mode, which leaves the daemons off if nobody ends it, and refuses a node with a service that has no second |
| `checks/cluster-ok` | k3s01-03, ceph01-03, as `shared_check` and in the last step with the lease | the node's own cluster is whole: every node, workload and database of k3s, or every monitor, OSD and PG of Ceph. A warning in Ceph passes, a flag such as `noout` does not. `--later` exits 12 instead of 1, for the check before a job |
| `checks/node-peer` | k3s01-03, as `peer_check` | the other node answers: its API server or its kubelet. For a Ceph node, `checks/tcp` asks for its monitor's port |
| `checks/zfs-pool-ok` | storage01 | pool clean, no resilver, module built for the installed kernel |
| `checks/tcp`, `checks/unit-active`, and per-service checks | everywhere | |

Containers are not in it ([decision 1](decisions.md)). A machine that should
update its Compose stacks does it in a patch script of its own, which calls
`dnf-patch` and then updates them. It exits 11 only if neither changed
anything and no reboot is needed, because 11 skips the rest of the job, the
reboot included.

## First deployment: the lab

- **What it replaces.** The Jenkins autopatch job, its SSH rules and the
  su_autopatch account. The Compose update job is not part of Upkeep: it goes
  once the lab's own patch script for app01 and matrix01 updates their stacks.
  After that, Jenkins can go.
- **Where the Upkeep server runs.** patch01.infra.example.com, its own VM in
  the services network: not in k3s, which would drain it, and not in VLAN
  113. Agents reach it directly on port 8443.
- **The order of the move** ([decision 34](decisions.md)):
  1. The lb group, for some months of patches, and with the trials in the decision.
     If Upkeep is not clearly better there than a playbook, it stops here.
  2. The ldap group.
  3. The single machines: jen01, ha02, app01, game01, plex01, matrix01 and backup01.
  4. The k3s nodes and the Ceph nodes, patched weekly. They are two groups: Ceph serves on with
     one node down, so k3s, which keeps its volumes there, need not wait for it. In one group a
     lost k3s node would keep Ceph from its patches for nothing.
  5. storage01.

  pve04 stays out.
- **What it gains.** Ceph and storage01 get patched without a way in for the
  scheduler. The lab's configuration management still reaches them over SSH, when a person runs it. jen01's
  shared passwords and SSH reach disappear. Every run has its steps and full
  output, per machine, as in Jenkins, kept for a year.
