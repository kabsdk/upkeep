# Changelog of the kabsdk.upkeep collection

## Unreleased

- The `ca` role: Upkeep's CA on the controller. Its key comes from Vault as `upkeep_ca_key`, and what it signs is kept in
  `upkeep_ca_dir`, with the inventory. The `agent` role runs it when `upkeep_ca_key` is set, and gives the agent its two
  certificates. The machine makes the keys, and the CA signs only a request for the machine's own name and one use.
- `upkeep_revoked_agents` revokes every certificate of a machine, and writes the CRL to every agent. The machine gets no new
  ones until it has been rebuilt and is off the list.
- The collection needs `community.crypto` 3.0.0 or newer, which `ansible-galaxy collection install` brings with it.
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
