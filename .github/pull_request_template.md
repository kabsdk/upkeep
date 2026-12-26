<!-- One increment per pull request, against dev. See CONTRIBUTING.md. -->

## What changes

<!-- What this increment delivers, in a few lines. Link the roadmap row. -->

## Security

<!-- New input, files, privileges, identities or secrets, and how each is checked. "Nothing new" is a fine answer. -->

## Operation

<!-- What the operator sees, what an error says, what a machine needs installed (the files, documented), and what
happens after a crash, restart or reboot. -->

## Open questions

<!-- For the owner. Nobody else decides them. -->

## Checklist

- [ ] `make check` passes, and `make systemd-test` if the agent or its units changed
- [ ] Tests for the behaviour this changes
- [ ] If the web interface or the API changed: `make demo` was run, `demo.js` answers as the server does, and `make page-test` and `make ui-test` pass
- [ ] `docs/architecture.md`, `docs/agent.yaml`, the guide in `website/` and `CHANGELOG.md` updated where behaviour changed
- [ ] Two reviews (security, operation) and an answer to each finding, in the comments
