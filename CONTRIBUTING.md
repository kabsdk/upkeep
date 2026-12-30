# Contributing to Upkeep

Upkeep is built in small and medium increments, each reviewed for security and simple operation before it
lands. [AGENTS.md](AGENTS.md) has the rules every change keeps, and
[docs/decisions.md](docs/decisions.md) the reasons.

## Building and testing

You need Linux (WSL2 works), Go 1.27, Docker and Python 3. `go.mod` names the exact Go version, which `make` builds with and
`go` fetches by itself.

```sh
make build          # the programs, in bin/; they report the commit
make packages       # bin/packages: the .rpm and .deb packages, of the version in PACKAGE_VERSION or of the commit
make test           # go vet and the unit tests
make check          # formatting, vet, staticcheck, tests, known vulnerabilities
make systemd-test   # commands, jobs and the agent's service against a real systemd, in a container
make packages-test  # the packages, installed, upgraded and removed in a container with systemd
make trial          # the container trial: a group of three killed, restored and cut off at random; no two down at once
make alerts-test    # the alerts in monitoring/ with promtool, in a container, against the metrics that the agent writes
make page-test      # what the web interface's script shows when it does not know something, and the demo against the API, with Node in a container
make ui-test        # the web interface in a browser, on the demo: nothing is cut off, no page fails, and its main links lead where they should; one to two minutes, after a download of 1 GB
make demo           # the demo in website/demo/, from the server's web interface: after every change of internal/server/page/
make pictures       # the README's pictures in docs/pictures/, from the guide's first page: after every change of a picture there, or of its colours
make docs           # the documentation site on http://127.0.0.1:8088/
```

`make check` fetches staticcheck, whose version is in `tools.mod`, and govulncheck when it runs for the first time. Its last part, `make vulns`, needs the network each time. It fails when Go's list of known vulnerabilities has one that the code reaches: name a
fixed Go version or library in `go.mod`. Run it before a release too, as the list grows while the code stands still.

## Branches

- **`main`** is what has been released or shown. It gets `dev` at milestones, through a pull request the owner
  merges.
- **`dev`** is where reviewed increments land, one squashed commit each.
- **`inc/NN-name`** is one increment, branched from `dev`, such as `inc/01-agent-config`. A fix too small for an
  increment is a branch `fix/name`, reviewed the same way.

Nothing is pushed to `main` or `dev` directly.

## An increment

1. **Plan.** Open a draft pull request against `dev` from the template. Say what changes, what it means for security
   and for the operator, and list what is unclear as questions. The owner answers questions; nobody else
   decides them.
2. **Build.** Code with its tests, and the documents: `docs/architecture.md`,
   `docs/agent.yaml` when the config changes, the guide in `website/` and a line under *Unreleased* in `CHANGELOG.md`.
3. **Check.** `make check` passes, and `make systemd-test` when anything that
   starts units did. `make packages-test` when `dist/` or `tools/packages.sh` changed. `make alerts-test` when the metrics or the alerts changed. `make page-test` and `make ui-test` when the web interface, the demo or the API changed. `make trial` when the lease, the agent's
   runs or the connection changed, and before `dev` goes to `main`. A failed trial prints `TRIAL_SEED`, and keeps the
   witness and each machine's journal in the folder that it names. The same seed draws the same numbers
   at each tick, but what they lead to also depends on the machines, so it repeats a run only as far as they are in the
   same state. GitHub runs `make check`, `make page-test`, `make ui-test` and `make systemd-test` too, the last without AlmaLinux 10, once the pull request is no draft any more (decision 60).
4. **Review.** Two reviews, one per lens, as [CHANGE_REVIEW.md](CHANGE_REVIEW.md) describes. The author answers each
   finding in the pull request, and fixes the must-fixes.
5. **Merge.** Once the must-fixes are in and the tests of step 3 pass, mark the pull request as ready, which starts them on GitHub. When they have passed there too, the increment is squashed onto `dev`, and
   [docs/roadmap.md](docs/roadmap.md) says it is done. They count if they ran on its last commit, with all of `dev` in it. On GitHub,
   *skipped* is what a draft has, and no pass.

An increment is small enough to review in one sitting: one concern, usually under 1,500 changed lines with its tests.
If it grows past that, split it.

## The workflows

An action in `.github/workflows/` is named by its commit, with its version behind it. To take a newer one, read what changed, and put
the commit of the new version there: `gh api repos/actions/checkout/commits/v7.0.1 --jq .sha`. Nothing says by itself that there is one, so look at each release.

## A release

Versions are `0.1.0`: the last number goes up for fixes, the middle one when an operator has something to change or an
agent and a server of the two versions cannot work together. The owner makes a release:

1. On `dev`: see whether an action has a [newer version](#the-workflows). Then `make check`, `make systemd-test`, `make packages-test` and `make trial`. In `CHANGELOG.md`, *Unreleased* becomes `## 0.1.0, 2026-12-31`, with a new, empty *Unreleased*
   above it. What an operator must do comes first in it. If the unit of a metrics' socket changed, say so: another address counts at once, so Prometheus's targets change too, and the rest from the next boot.
2. `dev` goes to `main` through a pull request, merged with a merge commit, so that `main` has the commits of `dev`.
3. On `main`: `git tag -a v0.1.0 -m "Upkeep 0.1.0"` and `git push origin v0.1.0`.
4. `make packages PACKAGE_VERSION=0.1.0` in a fresh clone of the tag. It refuses one with changes. The packages are in
   `bin/packages`, and the same tag gives the same packages again: compare two clones. They are not signed.
   `sha256sum *.rpm *.deb > SHA256SUMS` goes with them.
   `gh release create v0.1.0 --draft --verify-tag` puts them on GitHub. Download the draft, install it, and then publish it.
5. The documentation publishes itself: when `main` gets a change of `website/`, `.github/workflows/pages.yml` puts that folder at
   <https://kabsdk.github.io/upkeep/> ([decision 60](docs/decisions.md)). Before the first time, choose *GitHub Actions* as the source
   under *Settings*, *Pages*. With the free plan the repository has to be public for that.

## Dependencies

A dependency linked into a program must be under MIT, BSD, ISC, Apache-2.0 or MPL-2.0. Prefer the standard library;
each new dependency is named, with its licence and why it is needed, in the pull request. The web interface's font is not linked
code: it is a file under the SIL Open Font License, which goes with it (decision 49).
