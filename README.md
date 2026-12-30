# Upkeep

Upkeep runs maintenance on Linux machines, such as package updates and reboots, and takes down only one machine of a
group at a time. The next one starts only after the one before has passed your checks.

**[Try the demo](https://kabsdk.github.io/upkeep/demo/)** ·
[Getting started](https://kabsdk.github.io/upkeep/#getting-started) ·
[The guide](https://kabsdk.github.io/upkeep/) ·
[Packages](https://github.com/kabsdk/upkeep/releases/latest)

> **Upkeep is early.** Nobody outside the project has reviewed its security yet, the packages are not signed, and
> settings may change until version 1.

## What it does

`app01` and `app02` serve the same website, and both need updates. Upkeep takes them one after the other:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/pictures/one-after-the-other-dark.svg">
  <img src="docs/pictures/one-after-the-other-light.svg" alt="app01 has the lease while it is patched, rebooted and checked, and app02 serves the website. Only then does app02 get the lease, and is patched, rebooted and checked, while app01 serves the website.">
</picture>

Each machine first runs a check and downloads the updates, which does not take it down. In the yellow part it has the
*lease*. That is the permission to go down, and only one machine of a group can have it at a time.

If the `post-check` on `app01` fails, `app02` is not touched, and the website stays up. `app01` is then *blocked*: it keeps
the lease until you have repaired it and resumed the job:

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/pictures/a-check-fails-dark.svg">
  <img src="docs/pictures/a-check-fails-light.svg" alt="app01 is patched and rebooted, and its check fails. It keeps the lease and is blocked until you repair it and resume the job. app02 serves the website all the time.">
</picture>

## How it works

You write the scripts, and list them as the steps of a job in a config file on each machine. The file also names the
machines that must not be down together, as a group. These are the group and the job of the guide's example, without the
timeouts:

```yaml
group:
  name: app
  members:
    - app01.infra.example.com
    - app02.infra.example.com
  peer_check:                # before one goes down: does the other one work?
    - [/usr/libexec/upkeep/checks/web-answers, "http://{peer}/"]
jobs:
  patch:
    steps:
      - name: pre-check
        lease: false         # changes nothing, so it can run at any time
        run: [/usr/libexec/upkeep/checks/web-answers, "http://localhost/"]
      - name: download
        lease: false         # installs nothing yet, so a failure here does not block the machine
        run: [/usr/libexec/upkeep/jobs/dnf-download]
      - name: patch
        lease: true          # installs the updates, so it needs the lease
        run: [/usr/libexec/upkeep/jobs/dnf-patch]
      - name: reboot
        lease: true
        reboot: if_requested
      - name: post-check
        lease: true          # after this has passed, the next machine may go
        run: [/usr/libexec/upkeep/checks/web-answers, "http://localhost/"]
        retry: {every: 30s, for: 10m}
```

[Getting started](https://kabsdk.github.io/upkeep/#example-job) has the whole file, and later adds the group to it.

- **An agent on each machine runs the steps.** It looks only at the exit code of each script, so a job can do any kind
  of maintenance.
- **One Upkeep server says when.** It has the schedules, the output of every run, a web interface and an API.
- **The machines of a group decide who may go down.** Before a machine gets the lease, its agent needs a yes from every other
  member. A yes does not say that the other one works, so your `peer_check` asks that.
- **The server can only name a job.** What the job does is in the config on the machine, which only root there can
  change. So somebody who breaks into the server cannot run anything else on your machines. They can start these jobs at
  a bad moment, unless the config limits that: see [What keeps it safe](https://kabsdk.github.io/upkeep/#safe).

## Is it for you?

| You have | What fits |
| --- | --- |
| Pairs or small groups that must not be down together, such as web servers, load balancers, databases or LDAP servers | Upkeep |
| A machine on its own | `dnf-automatic` or a systemd timer does almost as well |
| Kubernetes nodes | [kured](https://kured.dev) |
| Machines that you patch by hand | An Ansible playbook with `serial: 1` |

## What you need

- **Linux with systemd 240 or later.** Upkeep is tested on AlmaLinux 9 and 10, Ubuntu 24.04 and Debian 13. The packages
  are for x86-64, and for another processor you can [make them yourself](https://kabsdk.github.io/upkeep/#packages).
- **One machine for the Upkeep server,** which can be small, and should not be a member of a group. The server
  listens, on 8443 for the agents and on 9443 for people. The agents connect to it, so they need no open port for that.
- **A sign-in provider with OpenID Connect,** such as Authelia or Keycloak, if you want the web interface. The command
  line works without one.

[What you need](https://kabsdk.github.io/upkeep/#need) has the details, such as names and ports.

## Install it

Download the `.rpm` or `.deb` packages from [the latest release](https://github.com/kabsdk/upkeep/releases/latest), and
`SHA256SUMS`, with which you can [check them](https://kabsdk.github.io/upkeep/#packages).
Put `upkeep-server` and `upkeepctl` on the Upkeep server's machine, and `upkeep-agent` on each machine that needs
maintenance. That starts nothing yet: the server and each agent first need a config and a key, and then you start them.

[Getting started](https://kabsdk.github.io/upkeep/#getting-started) has every command, from empty machines to two web
servers that are patched every night, one at a time.

## More

- **Using it:** [the guide](https://kabsdk.github.io/upkeep/), [an agent's config with every key](docs/agent.yaml),
  [the changelog](CHANGELOG.md)
- **Working on it:** [building and testing](CONTRIBUTING.md), [the design](docs/architecture.md),
  [the decisions](docs/decisions.md), [what comes next](docs/roadmap.md)
- **Reporting a vulnerability:** [SECURITY.md](SECURITY.md)
- **Licence:** [Apache-2.0](LICENSE)
