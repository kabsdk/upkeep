# Upkeep

Upkeep runs the maintenance jobs you define on each Linux machine, one group member at a time, and doesn't let the
next one start until the last has passed its checks. It replaces cron jobs and Jenkins jobs that SSH into machines to
patch them.

- An agent on each machine dials one Upkeep server and keeps a connection open. No machine opens a port.
- The Upkeep server decides **when**: schedules, and people pressing Run.
- Each agent's config, written by whatever deploys the machine, decides **what** a job does and **whether** it is safe right now. The
  server can only ask for a job by name.
- Upkeep knows steps, exit codes, output, groups, leases and reboots, and no package manager, kernel or cluster.
  The work is done by scripts.

**For** pairs and small groups of plain Linux machines that mustn't be down together, such as load balancers, LDAP
servers and databases. For single machines, `dnf-automatic` or a systemd timer does almost as well. For Kubernetes nodes
there is [kured](https://kured.dev), and for whoever patches by hand an Ansible playbook with `serial: 1`.

**Status:** in development. What is built, and what comes next: [docs/roadmap.md](docs/roadmap.md).

| | |
| --- | --- |
| Documentation | `make docs`, then http://127.0.0.1:8088/ ([website/index.html](website/index.html)) |
| The UI, as a demo | [website/demo/index.html](website/demo/index.html) |
| Design and decisions | [docs/architecture.md](docs/architecture.md), [docs/decisions.md](docs/decisions.md) |
| The agent's config | [docs/agent.yaml](docs/agent.yaml) |
| Building and the review process | [CONTRIBUTING.md](CONTRIBUTING.md), [CHANGE_REVIEW.md](CHANGE_REVIEW.md) |
| Licence | Apache-2.0: [LICENSE](LICENSE) |
