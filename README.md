# Upkeep

Upkeep runs the maintenance jobs you define on each Linux machine, one group member at a time, and doesn't let the
next one start until the last has passed its checks. It replaces cron jobs and Jenkins jobs that SSH into machines to
patch them.

- An agent on each machine dials one Upkeep server and keeps a connection open. No agent opens a port for that: the server
  listens, on 8443 for the agents and on 9443 for people.
- The Upkeep server decides **when**: schedules, and people pressing Run.
- Each agent's config, written by whatever deploys the machine, decides **what** a job does and **whether** it is safe right now. The
  server can only ask for a job by name.
- Upkeep knows steps, exit codes, output, groups, leases and reboots, and no package manager, kernel or cluster.
  The work is done by scripts.

**For** pairs and small groups of plain Linux machines that mustn't be down together, such as load balancers, LDAP
servers and databases. For single machines, `dnf-automatic` or a systemd timer does almost as well. For Kubernetes nodes
there is [kured](https://kured.dev), and for whoever patches by hand an Ansible playbook with `serial: 1`.

**Status:** 0.1.0, the first release: [CHANGELOG.md](CHANGELOG.md). Nobody outside the project has reviewed its security yet, and settings
may change until version 1. What comes next: [docs/roadmap.md](docs/roadmap.md).

| | |
| --- | --- |
| Documentation | [kabsdk.github.io/upkeep](https://kabsdk.github.io/upkeep/). To try it: [Getting started](https://kabsdk.github.io/upkeep/#getting-started). That of a checkout: `make docs`, then http://127.0.0.1:8088/ |
| The UI, as a demo | [kabsdk.github.io/upkeep/demo](https://kabsdk.github.io/upkeep/demo/) |
| The packages | Of [the latest release](https://github.com/kabsdk/upkeep/releases/latest), `.rpm` and `.deb`. From a checkout: `make packages`, with Go 1.27, puts them in `bin/packages/` |
| Design and decisions | [docs/architecture.md](docs/architecture.md), [docs/decisions.md](docs/decisions.md) |
| Reporting a vulnerability | [SECURITY.md](SECURITY.md) |
| The agent's config | [docs/agent.yaml](docs/agent.yaml) |
| Building and the review process | [CONTRIBUTING.md](CONTRIBUTING.md), [CHANGE_REVIEW.md](CHANGE_REVIEW.md) |
| Licence | Apache-2.0: [LICENSE](LICENSE) |
