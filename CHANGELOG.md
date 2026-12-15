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
- Schedules can be changed in the UI, as well as by `upkeepctl` and the API: days, an exact time or a time window, and
  what they run on. Every change is logged with who, why and what changed (decision 18).
- The UI no longer names Ansible or any other tool that writes the config.
- A run's facts are shown from before and after the change (decision 22). The agent list is sorted by name, and a
  click on a column's title filters it with tick boxes, the day of the next change too. A pending reboot says which run asked for it and what it waits for.
- Each job on an agent has a page of its own in the UI demo, and a group's page says on top what is running now.
- A schedule stops when an agent fails, unless it is set to go on, and a run of a schedule can be stopped (decision 23).
- Schedules are changed only through the API, which the UI and `upkeepctl` use. The server reads no file with them.
