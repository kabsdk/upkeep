# Contributing to Upkeep

Upkeep is built in small and medium increments, each reviewed for security, deployment with Ansible and simple
operation before it lands. [CLAUDE.md](CLAUDE.md) has the rules every change keeps, and
[docs/decisions.md](docs/decisions.md) the reasons.

## Building and testing

You need Linux (WSL2 works), Go 1.26, Docker, Python 3 and ansible-core 2.20 with ansible-lint.

```sh
make build          # bin/upkeep-agent, which is the command upkeep too, under that name; they report the commit
make test           # go vet and the unit tests
make check          # everything a pull request must pass: formatting, vet, staticcheck, tests, ansible-lint
make ansible-test   # the Ansible role on a container with systemd, run twice: the second run changes nothing
make systemd-test   # commands, jobs and the agent's service against a real systemd, in a container
make trial          # the container trial: a group of three killed, restored and cut off at random; no two down at once
make alerts-test    # the alerts in monitoring/ with promtool, in a container, against the metrics that the agent writes
make docs           # the documentation site on http://127.0.0.1:8088/
```

`make check` runs staticcheck if it is installed (`go install honnef.co/go/tools/cmd/staticcheck@2026.2.2`).

## Branches

- **`main`** is what has been released or shown. It gets `dev` at milestones, through a pull request the owner
  merges.
- **`dev`** is where reviewed increments land, one squashed commit each.
- **`inc/NN-name`** is one increment, branched from `dev`, such as `inc/01-agent-config`. A fix too small for an
  increment is a branch `fix/name`, reviewed the same way.

Nothing is pushed to `main` or `dev` directly.

## An increment

1. **Plan.** Open a draft pull request against `dev` from the template. Say what changes, what it means for security,
   for Ansible and for the operator, and list what is unclear as questions. The owner answers questions; nobody else
   decides them.
2. **Build.** Code with its tests, the Ansible change that deploys it, and the documents: `docs/architecture.md`,
   `docs/agent.yaml` when the config changes, `website/index.html` and a line under *Unreleased* in `CHANGELOG.md`.
3. **Check.** `make check` passes, `make ansible-test` when the role changed, and `make systemd-test` when anything that
   starts units did. `make alerts-test` when the metrics or the alerts changed. `make trial` when the lease, the agent's
   runs or the connection changed, and before `dev` goes to `main`. A failed trial prints `TRIAL_SEED`, and keeps the
   witness, each machine's journal and the play's logs in the folder that it names. The same seed draws the same numbers
   at each tick, but what they lead to also depends on the machines, so it repeats a run only as far as they are in the
   same state.
4. **Review.** Three reviews, one per lens, as [CHANGE_REVIEW.md](CHANGE_REVIEW.md) describes. The author answers each
   finding in the pull request, and fixes the must-fixes.
5. **Merge.** Once the must-fixes are in and `make check` passes, the increment is squashed onto `dev`, and
   [docs/roadmap.md](docs/roadmap.md) says it is done.

An increment is small enough to review in one sitting: one concern, usually under 1,500 changed lines with its tests.
If it grows past that, split it.

## Dependencies

A dependency linked into a program must be under MIT, BSD, ISC, Apache-2.0 or MPL-2.0. Prefer the standard library;
each new dependency is named, with its licence and why it is needed, in the pull request.
