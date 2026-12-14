# Changelog

What each release of Upkeep changed. Each increment adds its lines under *Unreleased*.

## Unreleased

- `upkeep-agent check-config` reads `/etc/upkeep/agent.yaml` strictly and checks it: unknown keys, keys with no
  value, commands written as strings, jobs that make no sense, and programs, interpreters, directories and
  certificates that aren't root's and writable by root only are refused, each with its field and what is expected.
  New keys: `check_timeout` and a job's `drain_timeout`. `check-config -` reads the config from stdin. The agent's
  job log is the systemd journal (decision 20).
- The Ansible collection `kabsdk.upkeep` with its role `agent`: installs `upkeep-agent` and writes its config from
  variables, checked by the agent before it is put in place and again on every run, in check mode too, where the
  installed agent also checks the config the run would write. A command
  argument or a job name that Ansible's YAML 1.1, or a template, turned into a number or a boolean is refused.
  Tested on AlmaLinux 9 and Ubuntu 24.04, as a user with sudo, with `make ansible-test`.
- The repository, the review process (three lenses: security, deployment with Ansible, simple operation) and the
  documentation site, served locally with `make docs`. Decisions 18 (Ansible deploys, the API configures, the UI
  operates) and 19 (each way in takes one kind of credential); decision 15 is decided.
