# Upkeep: roadmap

Upkeep is built in increments. Each one is small enough to review in one
sitting, works on its own, and is reviewed for security, deployment with
Ansible and simple operation before it lands on `dev`
([CONTRIBUTING.md](../CONTRIBUTING.md), [CHANGE_REVIEW.md](../CHANGE_REVIEW.md)).
The plan for each one is in its pull request. This page only says what each
increment delivers, and where it stands.

The first goal is **0.1: the lab's single machines patched by Upkeep instead
of Jenkins**. Groups and leases follow in 0.2, then the rest of the lab.

## 0.1: single machines

| # | Increment | Delivers | Status |
|---|---|---|---|
| 0 | Repository and process | This repository, the review process, the documentation site, decisions 18 and 19 | Done |
| 1 | Agent config | `agent.yaml` loaded and checked strictly; `upkeep-agent check-config`; the Ansible role `kabsdk.upkeep.agent` writes the config and has the agent check it before it is put in place | Done |
| 2 | Command runner | Each command in its own transient systemd unit (decision 17): output file, exit file, timeout, re-attaching after the agent restarts. Tested against a real systemd | Done |
| 3a | Jobs: the logic | Steps, exit codes, results, facts, undo, abort, retries and timeouts, one job at a time (decision 21), and blocked. A run carries on after the agent restarts, and an unexpected reboot ends it | Done |
| 3b | The agent as a service | `upkeep-agent` runs under systemd, set up by the Ansible role, and waits for a disk that is mounted at `/var/lib/upkeep` (decision 27). The role installs a new program only if that accepts the config. `upkeep run`, `watch`, `abort`, `unblock` and `status` as root through the local socket (decision 26), and the agent's job log | Done |
| 3c | Keeping runs | The limit on a run's output (`max_output`), and deleting old runs (`keep`), but never the run that is going on, the one that blocked the agent, or a job's last one | Done |
| 4a | Reboots | The agent reboots the machine at a job's reboot step and carries on after the boot; the reboot limit, and root's option to ignore it (decision 30); a pending reboot that no later run hides (decision 29) | Done |
| 4b | Metrics | The agent's metrics for node_exporter (decision 12) | |
| 5 | Certificates | The `kabsdk.upkeep.ca` role: the CA key in Vault, the agent's key made on the machine, certificates with the right usage, the CRL | |
| 6 | Server and connection | `upkeep-server`, `server.yaml` with the list of agents, the agent port, the gRPC stream and Hello; unknown names refused; quarantine. Where the server keeps its data is decided here | |
| 7 | Runs over the stream | Job requests by name, live output, the spool and its acknowledgements, a year of history; the people API with API tokens; `upkeepctl` | |
| 8 | UI, first part | OIDC sign-in, the list of agents, search, an agent's page, a run's page with live output; Run now and Abort | |
| 9 | Schedules | The schedules document with revisions, exact times and time windows, the editor in the UI and the same in `upkeepctl`, schedule runs and their page, stopping when an agent fails (decision 23) | |
| 10 | Packages and install | `.rpm` and `.deb` packages, the collection's site playbook, an install test on AlmaLinux and Ubuntu; the lab's scripts in `kabsdk.upkeep.scripts` | |
| 11 | Lab, first machines | jen01 and ha02, then app01, game01, plex01, matrix01 and backup01 | |

## 0.2: groups

Groups and leases: the keeper's lease file, signed lease messages, peer and
shared checks, the group hash, the group page. Then the lb, ldap and k3s
groups, Ceph and storage01.

## Later

Limits on a job that the agent enforces itself, such as once a day or only at
night (decision 25). Revocation in full (decision 16), activity feed and
alerts, the agent updating itself (open question 1), publishing the
documentation on GitHub Pages.
