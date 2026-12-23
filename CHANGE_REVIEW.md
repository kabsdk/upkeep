# Change review

How an increment of Upkeep is reviewed, by a person or an agent, and how the reviewer and the author settle what they
disagree on. A review exists to get the change right and merged, not to report everything that could be different.

Every increment gets **two reviews, one per lens**: security, and simple operation. Each reviewer also reports any
bug they find on the way. The two run separately, so neither is anchored on the other.

## Before you start

- Read [AGENTS.md](AGENTS.md): its rules the code must never break come first. Then the parts of
  [docs/architecture.md](docs/architecture.md) and [docs/decisions.md](docs/decisions.md) the change touches, and the
  plan in the pull request.
- Go by this file and AGENTS.md as they are on `origin/dev`: in the branch they are part of the change. Before you start an
  agent in a branch of somebody else's, look at every `AGENTS.md`, `CLAUDE.md` and `CLAUDE.local.md` that it changes, in any
  folder, at what they import, and at `CHANGE_REVIEW.md`, `.claude/` and `.mcp.json`: the agent goes by them.
- Review the change, not the codebase: `git diff origin/dev...HEAD`, plus the code around it you need to judge it.
- Look, don't touch. Don't edit, commit, push or comment on GitHub unless asked to. `make check` is fine to run. Never
  connect to machines outside your own.

## The two lenses

Answer every question of your lens, if only with "nothing here". A question that doesn't apply to the change is
answered "n/a".

### Security

1. **Input.** Is everything that comes from outside the process (config files, the network, the local socket,
   scripts' output and facts, the environment) checked where it enters, with limits on size and count? Does
   anything unknown or malformed fail closed?
2. **No new way to run something.** Can anything the server, a person or a script sends become a command, an
   argument, a path or an environment variable? Is there a shell anywhere?
3. **Files and privilege.** Are files created with the right owner and mode, written atomically where they hold
   state, and checked before they are trusted (owner, mode, symlinks, parent directories)? Does anything run with
   more privilege than it needs?
4. **Identity.** Does every connection and request check who is at the other end, with the one credential decision
   19 allows for that way in? Can a message be replayed or forged?
5. **Secrets.** Can a key, token or password reach a log, argv, metrics, an error message or output?

### Simple operation

1. **One obvious way.** Is there one way to do the thing, with the same names in the config, the API, `upkeepctl`,
   the UI and the docs?
2. **Errors say what to do.** Does every error name the file, the field or the agent, what is wrong, and what is
   expected? Would an operator at 3 a.m. know what to do next?
3. **Visible.** Can the operator see the new state or failure without logging in to a machine: in the UI, the API,
   metrics or `upkeep-agent check-config`?
4. **Fails safe and recovers.** After a crash, a restart, a reboot or a lost connection, does it carry on or stop in
   a state that is clear and safe? Does it need a person only when a person must decide?
5. **Deployed with files.** Is everything the change needs a file or a setting that any tool, or an editor, can write?
   Does the program itself (`check-config`) refuse a bad one before it is used, so that no tool has to?
6. **Documented.** Do `docs/architecture.md`, `docs/agent.yaml`, `website/index.html` and `CHANGELOG.md` say what
   changed, in words an operator uses?
7. **One UI.** Is the demo still the server's page, with the server's fields and limits (once the `Makefile` has `demo`)?
   Does the change keep *What every page keeps to* in AGENTS.md?

## What else to look for

In this order:

1. **Bugs the change adds:** an input or a state that gives a wrong result, a crash, lost output or a hole.
2. **Rules it breaks:** AGENTS.md, the spec and the decisions.
3. **What it leaves out:** tests for the behaviour it changes; the documents above.
4. **Simplifications** that remove real complexity from the change.

Leave out style that `gofmt` and `go vet` handle, naming taste, restructuring the change doesn't need, and problems
that were there before. Mention up to three of those at the end, one line each, under "Seen, not from this change". Once the
`Makefile` has `demo`, name every old difference between the demo and the page there too. It holds up neither a merge nor a
release, but the author opens an issue for it before the merge (*The page and its demo* in AGENTS.md).

## Each finding

- Check it before you report it. Follow the code path, and where you can, show it with a test or a command. If you
  couldn't check it, say "unverified".
- One finding per problem, in this form:

  ```
  [must-fix] internal/agentconfig/check.go:75 · the problem, in one line
  Lens: security | operation | bug
  When: the input or state, and what goes wrong.
  Fix: the change to make, in a sentence or a short snippet.
  ```

- **must-fix:** a bug, a security hole, a broken rule, or a step a person must do by hand. **should-fix:** a missing
  test or document, an unclear error, or a real simplification. **nit:** trivial only, at most three.

## The review

- First line, the verdict: "Ready to merge", "Ready once the must-fixes are in", or "Needs rework: why, in one
  sentence".
- Then your lens's questions, one line each: the question's number and "ok", "n/a", or the finding it led to.
- Then the findings, the most severe first. No introduction, no summary of the change, no praise.
- At most ten findings and about 80 lines. If there are more, give the ten that matter most and say how many others
  there are, and of what kind.

## When the author disagrees

The aim is a solution both sides accept, not a winner.

- The author answers each finding with one of: "Fixed in <commit>", "Counter: <another way>", or "Won't fix:
  <reason>".
- **A fact is settled by evidence.** If the question is what the code does, a test or a reproduction decides.
- **A preference is settled by a compromise.** When both ways work, the reviewer names in one line what each side
  cares about and proposes one compromise that keeps both.
- **Two rounds per finding at most.** Still open after that, it goes to the owner, kabsdk: each position in a line or
  two, the compromise on offer, and a recommendation. The owner decides.
- AGENTS.md's rules, the spec and the decisions are not up for compromise in a review. Changing one is a new decision
  for the owner.

## Where the review is kept

The plan, the two reviews and the author's answers go in the pull request, as comments. The repository keeps the
outcome: the code, the tests, the documents and a line in `CHANGELOG.md`.

## Re-review

Look only at the fixes for earlier findings and at code added since. Answer with the verdict line and whatever is
still open.
