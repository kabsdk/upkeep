# Changelog

What each release of Upkeep changed. Each increment adds its lines under *Unreleased*.

## Unreleased

- The repository, the review process (three lenses: security, deployment with Ansible, simple operation) and the
  documentation site, served locally with `make docs`. Decisions 18 (Ansible deploys, the API configures, the UI
  operates) and 19 (each way in takes one kind of credential); decision 15 is decided.
- The UI demo follows decisions 18 and 19. The schedule editor is gone; schedules show the revision they come from,
  and can be paused and resumed. Pausing an agent also takes it out of a schedule run it is waiting in.
- The UI demo is new: a searchable list of agents with one status each, search from every page, runs as bars of named
  steps, a board and time lines for a group, a grid for a schedule, and the output with its own search.
- Proposed decision 21: a job's steps have the owner's own names, in Upkeep's fixed sections.
