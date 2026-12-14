# kabsdk.upkeep

Ansible sets Upkeep up: the agents, their configs and, later, the server and the certificates. Nobody adds an agent by
hand or from the UI (decision 18 in `docs/decisions.md`).

## Roles

| Role | Does |
| --- | --- |
| `kabsdk.upkeep.agent` | Installs `upkeep-agent` and writes `/etc/upkeep/agent.yaml` from variables. The agent checks every new config before it replaces the old one. |

The roles' variables are in each role's `meta/argument_specs.yml`, and `ansible-doc -t role kabsdk.upkeep.agent`
shows them.

## An agent

```yaml
# group_vars/all.yml
upkeep_server_name: patch01.infra.example.com
upkeep_agent_binary: "{{ playbook_dir }}/bin/upkeep-agent"   # until Upkeep has packages

# group_vars/ldap.yml: the group block, the same on every member
upkeep_agent_group:
  name: ldap
  members: [ldap01.infra.example.com, ldap02.infra.example.com]
  peer_check:
    - [/usr/libexec/upkeep/checks/tcp, "{peer}:636"]

# host_vars or group_vars: the jobs
upkeep_agent_jobs:
  check:
    run: [/usr/libexec/upkeep/jobs/dnf-check]
    timeout: 5m
  patch:
    disruptive: true
    pre_check:
      - [/usr/libexec/upkeep/checks/unit-active, slapd.service]
    run: [/usr/libexec/upkeep/jobs/dnf-patch]
    reboot: if_requested
    post_check:
      - [/usr/libexec/upkeep/checks/unit-active, slapd.service]
```

```yaml
- hosts: upkeep_agents
  become: true
  roles:
    - kabsdk.upkeep.agent
```

The inventory name is the agent's name, and must be its full DNS name. Install the jobs' scripts before the role
runs: the agent refuses a command whose file isn't there, isn't root's, or can be written by anyone but root.

Ansible reads variables as YAML 1.1, where `22:00` is a number and `on` is true, and a template such as
`"{{ port }}"` gives a number when the variable is one. Quote such command arguments and job names, and write
`"{{ port | string }}"`; the role refuses a job name or a part of a command that isn't text, and names it. Every run,
in check mode too, checks the installed config again and shows the agent's warnings. In check mode, the installed
agent also checks the config the run would write, unless the agent itself would change.
