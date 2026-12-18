# kabsdk.upkeep

Ansible sets Upkeep up: the agents, their configs, their certificates, and the server with its list of agents. Nobody
adds an agent by hand or from the UI (decision 18 in `docs/decisions.md`).

## Roles

| Role | Does |
| --- | --- |
| `kabsdk.upkeep.agent` | Installs `upkeep-agent`, writes `/etc/upkeep/agent.yaml` from variables, and runs the agent as a service. The agent checks every new config before it replaces the old one. With `upkeep_ca_key`, it gives the agent its certificates. It also installs `upkeep-connect`, which keeps the connection to the Upkeep server as a user of its own. |
| `kabsdk.upkeep.server` | Installs `upkeep-server` on one machine, writes `/etc/upkeep/server.yaml` with the agents of the inventory, and runs the server as a service. With `upkeep_ca_key`, it gives the server its certificate. |
| `kabsdk.upkeep.ca` | Upkeep's CA, on the controller: its certificate, the CRL, and signing what a machine asks for. The agent and server roles run it. |

The roles' variables are in each role's `meta/argument_specs.yml`, and `ansible-doc -t role kabsdk.upkeep.agent`
shows them.

## An agent

```yaml
# group_vars/all.yml
upkeep_server_name: patch01.infra.example.com
upkeep_agent_binary: "{{ playbook_dir }}/bin/upkeep-agent"     # until Upkeep has packages
upkeep_connect_binary: "{{ playbook_dir }}/bin/upkeep-connect"

# group_vars/ldap.yml: the group block, the same on every member
upkeep_agent_group:
  name: ldap
  members: [ldap01.infra.example.com, ldap02.infra.example.com]
  peer_check:
    - [/usr/libexec/upkeep/checks/tcp, "{peer}:636"]

# host_vars or group_vars: the jobs. A list of checks that two steps share is a variable of your own.
service_checks:
  - [/usr/libexec/upkeep/checks/unit-active, slapd.service]
  - [/usr/libexec/upkeep/checks/tcp, "127.0.0.1:636"]

upkeep_agent_jobs:
  find-updates:
    steps:
      - name: list-updates
        run: [/usr/libexec/upkeep/jobs/dnf-check]
        timeout: 5m
  patch:
    remote_limit: {window: "22:00-06:00", min_interval: 16h}   # when the Upkeep server may start it
    steps:
      - name: pre-check
        run: "{{ service_checks }}"
      - name: patch
        lease: true                # you decide which steps need the group's lease
        run: [/usr/libexec/upkeep/jobs/dnf-patch]
      - name: reboot
        lease: true
        reboot: if_requested
      - name: post-check
        lease: true
        run: "{{ service_checks }}"
        timeout: 2m
        retry: {every: 30s, for: 1h}
```

The steps, their names and their order are yours; `docs/agent.yaml` explains every key. Jobs that many machines share
and some add to go together as `"{{ common_jobs | combine(extra_jobs) }}"`. To change a part of a job on one host, such as
its limit, use `combine({'patch': {'remote_limit': {'min_interval': '8h'}}}, recursive=True)`. Without `recursive`, the job
loses its steps, and the agent refuses it.

**Look at the output of a run that changes the config or the program.** It shows each job's steps, which of them hold the
lease, and when the Upkeep server may start the job. With `--check` it does too, if only the config would change. The agent can't know that a script takes the
machine down, so only you can see that a `lease: true` is missing.

**When the Upkeep server may start a job** is its `remote_limit`. Without one that is at any time, also for whoever breaks
into the server. The window is in the machine's local time. It binds people in the UI too: whoever must start the job
outside it does that as root on the machine. `min_interval` counts from when the last run began. So for a job that runs
every night take no more than 24 hours less the window, such as `16h` with `22:00-06:00`.

**The closing check in a group** is the last step with the lease, such as `post-check` above, and needs a `retry`. The agent
refuses a group's job that needs the lease and has none. The check has to go on passing for 1 minute, so that the next member
doesn't go down when a service came up for a moment. `stable` in its `retry` is another time, and `stable: 0s` turns it off.
The agent warns about a group without a `peer_check`; `peer_check: []` says that there is none on purpose.

```yaml
- hosts: upkeep_agents
  become: true
  roles:
    - kabsdk.upkeep.agent
```

Each agent runs two services. `upkeep-agent` runs the jobs as root, and never listens on a network port. `upkeep-connect`
keeps the connection to the Upkeep server, as the user `upkeep-connect`, which the role makes. It passes messages between
the server and the agent's socket, and the agent checks every one of them. The agent gives it the connection's
certificate and key through that socket, and never the key that signs lease messages. The role restarts both when the
program of either changes. At the end it shows why the agent isn't connected to the Upkeep server, if it isn't, such as
before the server is installed or when port 8443 is closed: `sudo upkeep status` says the same.

The machine needs systemd 237 or newer and the D-Bus system bus, which every ordinary install has. On a minimal Debian
or Ubuntu without one, the role installs `dbus`. There it also writes `/etc/needrestart/conf.d/upkeep.conf`:
`needrestart` restarts services after every apt install, also those of `unattended-upgrades`, and would otherwise kill a
command that is running at the time. On AlmaLinux and its like it installs `rpm-plugin-systemd-inhibit`, so that the agent
doesn't reboot the machine while rpm installs something. The role is tested on AlmaLinux 9 and Ubuntu 24.04.

**Certificates.** Each agent has two: one for its connection to the Upkeep server, and one that signs its lease messages. Make
the CA's key once, and keep it in Vault:

```sh
openssl ecparam -genkey -name prime256v1 -noout | openssl pkcs8 -topk8 -nocrypt |
  ansible-vault encrypt_string --stdin-name upkeep_ca_key >> group_vars/all/vault.yml
```

- Set `upkeep_ca_key`, `upkeep_ca_dir` and `upkeep_revoked_agents` in `group_vars/all`: the CA's tasks run once for the
  whole play, and a run fails if a machine has other values.
- The first run makes the CA's certificate when you ask for it: `ansible-playbook site.yml -e upkeep_ca_create=true`. It goes
  in `upkeep_ca_dir`, which is `upkeep-ca` beside the inventory unless you set it. Without `upkeep_ca_create`, a run with no
  CA's certificate there fails.
- Keep that directory in git, and commit it after every run that signed or revoked something. It holds the CA's
  certificate, the CRL and every certificate that the CA has signed, and none of it is secret. Without it nobody can revoke
  a certificate that was signed before. Pull it before you run the play from another checkout: a run fails on a machine
  that trusts another CA's certificate, or has a CRL that revokes more than the one in the directory. After a conflict in
  `crl.pem`, delete it: the next run signs it again from the certificates in `revoked/`.
- The machine makes its keys itself, and they never leave it. The CA signs a certificate only for the machine's own name and
  one use, and fails the play if the machine asks for more: then find out who changed something there.
- A run asks for a new certificate when 60 days are left. So run the play at least once a month. `upkeep-agent check-config`
  warns at 30 days, and `sudo upkeep-agent certificates` shows the CA, what it has revoked, and until when each certificate
  is good. After a run that signed something, the play checks that the agent can use it, and fails if it can't, such as on
  a machine whose clock is wrong.
- **A machine that somebody broke into:**
  1. Quarantine it in the UI, once there is one, and take its name out of its group's `members`.
  2. Put its name in `upkeep_revoked_agents`, and run the play on all machines. The play revokes all its certificates, leaves
     it out, and gives every other machine the new CRL. Commit `upkeep_ca_dir`.
  3. Rebuild the machine. Only then take its name off the list, and run the play again: it makes new keys, and gets new
     certificates. The old ones stay revoked, and the CA signs nothing for the old keys. Until the machine has been
     rebuilt, the list is what keeps it from getting new certificates, because root on it can make new keys.
- **A lost `upkeep_ca_dir`** can't be made again: the certificates it signed are gone, and so is the list of what it revoked.
  Start a new CA: make a new key as above, delete `/etc/upkeep/tls/ca.pem` and `crl.pem` on every machine, and run the play
  with `-e upkeep_ca_create=true`. Leave a machine that was revoked and not rebuilt out of that run, such as with
  `--limit '!web01.infra.example.com'`. Each machine then asks for new certificates. While the members of a group have
  certificates from different CAs, they take no lease messages from each other, so no member gets the lease.
- Another key for the CA means another CA, and every agent needs new certificates. The role refuses that until you move
  the old directory away.
- With `upkeep_ca_key` set, the role puts the keys and certificates in `/etc/upkeep/tls`, where the agent looks by default,
  and refuses `tls` in `upkeep_agent_settings`.

**The controller.** The CA's tasks run on the controller, as the user who runs Ansible, with `delegate_to: localhost`. They
need the collection `community.crypto` 3.0.0 or newer: `ansible-galaxy collection install` brings it with this one, but not
with a checkout of it, so install it then with `ansible-galaxy collection install community.crypto`. They also need the
Python library `cryptography` 3.3 or newer in the Python that runs them: Ansible's own, unless `localhost` is in the
inventory with another `ansible_python_interpreter`. And they need the default strategy, `linear`: with `free` the CA's
tasks run for each machine at the same time.

**Changing a group.** The members say no to each other until they all have the same group block. So:

- Run the play on all members, not with `--limit` on some, and while no member has the lease: `sudo upkeep lease` on each
  one says so. If the group is one in the inventory, the block can take its members from there, and is the same on each of
  them also with `--limit`: `members: "{{ groups['ldap'] | sort }}"`.
- A new member needs its agent first, and then its name in `members`. From then on it has to answer, or nobody gets the
  lease.
- A member that is gone for good has to be taken out, or nobody gets the lease. If it was one of two, the other becomes a
  single: `upkeep_agent_group: {}`. It then runs without the peer and shared checks.
- Only take out a member that still runs while it has no lease. The others don't ask it any more.

**Other plays.** A play or a person who takes a member down, such as for an upgrade by hand, takes the lease first:
`sudo upkeep lease take`. It fails if another member has it or isn't healthy. `sudo upkeep lease release` gives it back.

**Reboots.** A job with a reboot step reboots the machine, also while a play runs on it. The play then fails, or the machine
is unreachable for it: run it again after the boot. Unless the config says otherwise, the agent may reboot at any time, 2
hours after the last boot. This keeps it to the night, in the machine's local time. Don't run plays then.

```yaml
upkeep_agent_settings:
  reboot_limit: {window: "02:00-05:00"}
```

**Metrics.** The agent writes its metrics for node_exporter's textfile collector, and `monitoring/alerts.yml` in the
repository has the alerts that read them: take it from the same release as the collection. Set where, in the directory
that node_exporter's `--collector.textfile.directory` names, as here for Debian's and Ubuntu's packages:

```yaml
upkeep_agent_settings:
  metrics: {textfile: /var/lib/prometheus/node-exporter/upkeep.prom}
```

That directory, and each one above it, must be writable by its owner only, who may be another user, such as
node_exporter's or Prometheus's; a link on the way must be in a directory of root's alone. Otherwise the agent writes
nothing, and `check-config` warns, so the run shows it. Whoever owns a directory on the way can change what the file says,
so keep them to root and node_exporter. Take the setting out, or name another file, and the agent removes the file that it
wrote before.

On a distribution that keeps the journal in memory, such as AlmaLinux, each reboot empties it, and with it the agent's log of
who started which job. The role leaves that as it is, because it is a setting of the whole machine. To keep the journal:

```yaml
- name: Create the directory that makes journald keep the journal on disk
  ansible.builtin.file: {path: /var/log/journal, state: directory, mode: "2755", owner: root, group: systemd-journal}
  register: journal_directory
- name: Move the journal there
  ansible.builtin.command: journalctl --flush
  when: journal_directory is changed
```

**When the agent restarts.** The role restarts it when its program, config, service, certificates, CA or CRL changed,
or the program or user of `upkeep-connect`, also after a run that was cut off before it restarted them, when `upkeep status` says that it runs with older ones, as after a run that was cut off, and when it hasn't answered in
30 seconds. `--check` says so too. A job that is running carries on meanwhile. The role fails if the agent doesn't answer afterwards, and
shows what the journal says about it.

**An update.** The role runs a new agent program once before it installs it, from Ansible's temporary directory on the
machine, to see whether it can use the config that the run would write. If not, the old program, its config and the
running agent stay as they are. If that directory is on a file system that is mounted `noexec`, set another one with
`ansible_remote_tmp`. It doesn't check the agent's own files: an older agent may refuse what a newer one wrote, and then
doesn't start. Install the newer one again.

The inventory name is the agent's name, and must be its full DNS name. Install the jobs' scripts before the role
runs: the agent refuses a command whose file isn't there, isn't root's, or can be written by anyone but root.

A new config doesn't touch a run that is going on: it keeps the steps, arguments and `max_output` it began with. Only
the group's peer and shared checks are always the new config's, so a mistake in one can block a machine that is well.
And it starts each script as it is on the machine at that moment. So when a script's arguments change, install it
under a new name, and remove the old one in a later play, when no run uses it any more.

A shorter `runs.keep` deletes the older runs as soon as the role restarts the agent, and `--check` doesn't say that.

Ansible reads variables as YAML 1.1, where `22:00` is a number and `on` is true, and a template such as
`"{{ port }}"` gives a number when the variable is one. Quote such arguments and names, and write
`"{{ port | string }}"`. The role refuses the name of a job or a step, an `undo`, or a part of a command, that isn't
text, and names it. It also refuses `default(omit)` for a key of a job, its `remote_limit` or a step, which only works in a
task's own options. The agent refuses a shell, an interpreter such as `python3` or a launcher such as `env` as a
command's program: give the script's own path.

Every run, in check mode too, checks the installed config again and shows the agent's warnings. In check mode, the installed
agent also checks the config the run would write, unless the agent itself would change.

## The server

There is one Upkeep server. It decides when jobs run, and passes lease messages between the members of a group. Nothing
about the groups' safety depends on it: when it is down, jobs wait.

```yaml
# inventory: the server, and every agent in the group upkeep_agents
upkeep_servers:
  hosts:
    patch01.infra.example.com:
upkeep_agents:
  hosts:
    ldap01.infra.example.com:
    ldap02.infra.example.com:

# group_vars/all.yml, beside upkeep_server_name and the CA's variables
upkeep_server_binary: "{{ playbook_dir }}/bin/upkeep-server"
```

The agents' play comes first. When every host of a play fails, as when the server is down or being rebuilt,
`ansible-playbook` stops there, and the agents would get no new CRL. An agent that can't reach the server yet runs root's
jobs all the same, and connects once the server is there.

```yaml
# site.yml
- hosts: upkeep_agents
  become: true
  roles:
    - kabsdk.upkeep.agent

- hosts: upkeep_servers
  become: true
  roles:
    - kabsdk.upkeep.server
```

- The role runs on the server alone, whose name in the inventory is `upkeep_server_name`, and fails on any other host:
  every agent takes whatever has the server's certificate as the server.
- It writes `/etc/upkeep/server.yaml` with `upkeep_server_name` and the agents in the inventory group `upkeep_agents`,
  each by its `upkeep_agent_name`. Set `upkeep_server_agents_group` for another group. The server refuses an agent that
  isn't in that list, also one with a good certificate. So run the play on the server after an agent is added or taken
  out. `upkeep_server_settings` sets the rest of the config, such as `listen`.
- It runs as the service `upkeep-server`, as the user `upkeep-server`, which the role makes, and listens on port 8443
  unless `listen` says otherwise. Open that port to the agents, and only to them.
- With `upkeep_ca_key`, the server makes its key itself, owned by its own user and readable by it alone, and the CA signs
  its certificate, for its name and for the server's use alone. The key never leaves the machine. The CA's variables are
  the agents': set them in `group_vars/all`. `sudo upkeep-server certificates` shows the CA, what it has revoked, and until
  when the server's certificate is good, and `sudo upkeep-server check-config` checks the config and its files.
- Without `upkeep_ca_key`, put the server's certificate, the CA and the CRL in `/etc/upkeep/tls` first, root's, and the key,
  owned by `upkeep-server` and readable by it alone (0600). Until they are there the server doesn't start, and each run
  fails and says why.
- The role restarts the server when its program, config, service, certificate or key changed, also after a run that was
  cut off before it restarted the server. The server reads the CA and the CRL again by itself, so the play that revokes an
  agent ends that agent's connection without a restart.
- Like the agent's, a new server program is run once before it is installed, to see whether it can use the new config,
  and the server checks every new config before it replaces the old one.
- **The server's machine can be an agent too,** with jobs of its own, such as its patch: put it in `upkeep_agents` as well,
  as a single. Both roles give it the same CA and CRL, and its agent connects to the server on the same machine. Its agent
  has the server's name, and both roles refuse another, so that revoking the name revokes both.
- **A machine restored from a backup**, server or agent, has the backup's programs, config, certificates and CRL until the
  play runs on it again. Run the play on it once it is back.
- **A server that somebody broke into** is revoked like an agent: put `upkeep_server_name` in `upkeep_revoked_agents`, and
  run the play. The play leaves the server out and asks it for nothing, and the agents get the new CRL and take that
  machine as the server no more. Then rebuild it, or set up the server on another machine, and take the name off the list.
