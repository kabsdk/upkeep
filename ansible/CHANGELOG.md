# Changelog of the kabsdk.upkeep collection

## Unreleased

- The role test sets `metrics.textfile` in `upkeep_agent_settings`, in node_exporter's directory as Debian's packages
  leave it, root's in a directory of another user's, and checks the file that the agent writes there. Then it takes the
  setting out, and checks that the agent removed the file, and that a second run changes nothing. The role needs no new
  setting for metrics.
- The server's machine can be an agent too: the `agent` and `server` roles on one machine, tested by the group test and
  the container trial, whose second runs change nothing there either. Its agent has the server's name: both roles fail
  on another, so that revoking the name revokes all of its certificates.
- **The `agent` role needs `upkeep_connect_binary` now:** the program `upkeep-connect`, from `make build`. The role installs
  it with its own service and user, `upkeep-connect`, and restarts the agent and it when the program of either changes.
- The `server` role: installs `upkeep-server` on one machine, writes `/etc/upkeep/server.yaml` with the agents of the
  inventory group `upkeep_agents`, and runs the server as the user `upkeep-server`. The server checks every new config
  before it is put in place. With `upkeep_ca_key` the server makes its key, and the CA signs its certificate, for the
  server's use alone and for `upkeep_server_name` alone.
- The `server` role runs on the server alone, whose inventory name is `upkeep_server_name`, and fails on another host.
  `upkeep_server_settings` sets the rest of `server.yaml`, such as `listen`. A server whose name is in
  `upkeep_revoked_agents` is left out, and asked for nothing. Run the agents' play before the server's: see the README.
- Both roles restart a service that started before its program, config, service, certificate or key last changed, as
  after a run that was cut off before the restart. The agent role shows why the agent isn't connected to the Upkeep
  server, if it isn't.
- The `ca` role signs a third use, `server`, and has a new entry point, `trust`, which gives a machine the CA and the CRL.
  It checks that the machines of every play of a run have the same CA settings, not those of one play.
- The role restarts the agent when its certificates, CA or CRL changed, also in check mode, where it can't ask the agent.
  It looks only at a line of `upkeep status` that begins with `Changed:`: the others may hold what the Upkeep server said.
- The `ca` role: Upkeep's CA on the controller. Its key comes from Vault as `upkeep_ca_key`, and what it signs is kept in
  `upkeep_ca_dir`, with the inventory. The `agent` role runs it when `upkeep_ca_key` is set, and gives the agent its two
  certificates. The machine makes the keys, and the CA signs only a request for the machine's own name and one use.
- The CA's certificate is made only on a run with `-e upkeep_ca_create=true`. A run fails on a machine that trusts another
  CA's certificate, or has a CRL that revokes more than the one in `upkeep_ca_dir`: that directory is lost or old.
- `upkeep_revoked_agents` revokes every certificate of a machine, and writes the CRL to every agent. The play leaves that
  machine out, and goes on for the others. It gets no new certificates until it has been rebuilt and is off the list, and
  the CA signs nothing for a key that a revoked certificate has. A name for which the CA has signed nothing fails the run.
- `upkeep_ca_key`, `upkeep_ca_dir` and `upkeep_revoked_agents` must be the same for every machine: set them in
  `group_vars/all`. `upkeep_agent_settings` can't set `tls` while `upkeep_ca_key` is set.
- After it has signed something, the role checks that the agent can use it, and fails if it can't, such as when the
  machine's clock is wrong. In check mode it shows a certificate that a run would renew.
- The collection needs `community.crypto` 3.0.0 or newer, which `ansible-galaxy collection install` brings with it, and the
  Python library `cryptography` 3.3 or newer on the controller: see the README.
- The `agent` role: installs `upkeep-agent` and writes `/etc/upkeep/agent.yaml` from variables, checked by the agent
  before it is put in place. An agent program that can't run on the machine isn't installed. On Debian and Ubuntu the
  role installs `dbus` if the machine has no system bus, and tells `needrestart` to leave running commands alone.
- The role installs the service `upkeep-agent` and the command `upkeep`, enables and starts the service, also if somebody
  stopped or disabled it, and restarts it when its program, config or service changed, or when it hasn't answered in 30
  seconds. It fails if the agent doesn't answer after that, and shows why.
- A job can have a `remote_limit`: when the Upkeep server may start it. The agent refuses one that limits nothing, as from an
  empty variable.
- The closing check in a group has to go on passing for 1 minute, also with a config that hasn't changed. `stable: 0s` in its
  `retry` turns that off.
- The agent warns about a group without a `peer_check`. `peer_check: []` says that it has none on purpose.
- **The agent refuses a group's job that needs the lease and has no closing check.** It only warned before. Make the last step
  with the lease a check with a `retry`, such as `post-check` in the README. It also refuses a job named `lease`: rename that
  one, and if it has blocked a machine, run `upkeep unblock` there first.
- The role also shows each job as the agent reads it when only the program changed. It names a key of a job or its
  `remote_limit` that is `default(omit)`.
- A job with a reboot step reboots the machine now, also while a play runs on it: see the README. On AlmaLinux and its like
  the role installs `rpm-plugin-systemd-inhibit`, so that the agent doesn't do that while rpm installs something.
- `upkeep_agent_settings` no longer takes `local_socket`: the socket is `/run/upkeep/agent.sock` on every machine.
- The role stops if `/usr/bin/upkeep` is a link to another program, as it does for a file. It replaced the link.
