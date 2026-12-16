# Changelog of the kabsdk.upkeep collection

## Unreleased

- The `agent` role: installs `upkeep-agent` and writes `/etc/upkeep/agent.yaml` from variables, checked by the agent
  before it is put in place. An agent program that can't run on the machine isn't installed. On Debian and Ubuntu the
  role installs `dbus` if the machine has no system bus, and tells `needrestart` to leave running commands alone.
- The role installs the service `upkeep-agent` and the command `upkeep`, enables and starts the service, also if somebody
  stopped or disabled it, and restarts it when its program, config or service changed. It fails if the agent doesn't
  answer after that, and shows why.
- The role stops if `/usr/bin/upkeep` is a link to another program, as it does for a file. It replaced the link.
