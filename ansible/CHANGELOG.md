# Changelog of the kabsdk.upkeep collection

## Unreleased

- The `agent` role: installs `upkeep-agent` and writes `/etc/upkeep/agent.yaml` from variables, checked by the agent
  before it is put in place. An agent program that can't run on the machine isn't installed. On Debian and Ubuntu the
  role installs `dbus` if the machine has no system bus, and tells `needrestart` to leave running commands alone.
