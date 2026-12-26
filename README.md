# Upkeep

Upkeep runs maintenance on Linux machines with systemd. You write scripts for the work, for example one that installs
the updates. Upkeep starts them on each machine at the right time, reboots the machine if it has to, and checks that
everything works afterwards.

It is made for machines that do the same work, such as two web servers for one website. It sees to it that only one of
them is down at a time.

## A night with Upkeep

`app01` and `app02` serve the same website, and both need updates:

1. `app01` installs its updates and reboots. `app02` serves the website meanwhile.
2. `app01` checks that its web server answers again.
3. Only then does `app02` do the same.

If the check on `app01` fails, `app02` is not touched. The website stays up, and `app01` waits until somebody has looked
at it.

## How it works

- **An agent runs on each machine,** and does the work there. Its config on that machine has the jobs. A job is a list
  of steps, such as a check, your script and a reboot.
- **One Upkeep server says when.** It has the schedules, the output of every run, and a web interface in which people see
  what goes on and start jobs by hand.
- **The server can only name a job.** What the job does is in the agent's config, which only root on that machine can
  change. So somebody who breaks into the server cannot run anything else.
- **The agents connect to the server,** so they need no open port.
  The server listens, on 8443 for the agents and on 9443 for people.

The guide explains [the parts](https://kabsdk.github.io/upkeep/#concepts) first. [Getting started](https://kabsdk.github.io/upkeep/#getting-started)
then goes from empty machines to two web servers that are patched every night.

## Is it for you?

Upkeep is for pairs and small groups of machines that must not be down together, such as load balancers, LDAP servers and
databases. For a machine on its own, `dnf-automatic` or a systemd timer does almost as well. For Kubernetes nodes there
is [kured](https://kured.dev), and for whoever patches by hand an Ansible playbook with `serial: 1`.

**Status:** 0.1.0, the first release: [CHANGELOG.md](CHANGELOG.md). Nobody outside the project has reviewed its security
yet, and settings may change until version 1. What comes next: [docs/roadmap.md](docs/roadmap.md).

## Where to find what

| | |
| --- | --- |
| The guide | [kabsdk.github.io/upkeep](https://kabsdk.github.io/upkeep/). That of a checkout: `make docs`, then http://127.0.0.1:8088/ |
| The web interface, as a demo | [kabsdk.github.io/upkeep/demo](https://kabsdk.github.io/upkeep/demo/) |
| The packages | Of [the latest release](https://github.com/kabsdk/upkeep/releases/latest), `.rpm` and `.deb`. From a checkout: `make packages`, with Go 1.27, puts them in `bin/packages/` |
| Design and decisions | [docs/architecture.md](docs/architecture.md), [docs/decisions.md](docs/decisions.md) |
| Reporting a vulnerability | [SECURITY.md](SECURITY.md) |
| The agent's config | [docs/agent.yaml](docs/agent.yaml) |
| Building and the review process | [CONTRIBUTING.md](CONTRIBUTING.md), [CHANGE_REVIEW.md](CHANGE_REVIEW.md) |
| Licence | Apache-2.0: [LICENSE](LICENSE) |
