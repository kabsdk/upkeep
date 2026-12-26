# A review of how Upkeep behaves, by somebody else

These are seven small tasks for a reviewer who had no part in writing Upkeep: a person, or an AI model. They ask one question: **does
Upkeep do what its documentation says, also on a bad day?** That is a day with a crash, a reboot, a full disk, a lost message, a clock
that is wrong or a mistake in a config.

Each task stands on its own. Give an AI model one task per session, together with a checkout of one commit, and say:

> Do task 1 of docs/outside-review.md in this repository. Read that task and the parts "For every task" and "The report", and leave
> the other tasks alone.

Upkeep's security is not part of any of them. It has [a review of its own](outside-security-review.md), for other people. The repository
is private: do not upload it, or parts of it, to a service that its owner has not agreed to.

---

## For every task

Upkeep runs maintenance jobs, such as installing updates and rebooting, on Linux machines at set times. An **agent** on each machine
has a config file with its jobs. A job is a list of steps, and a step is a list of commands. One **server** has the schedules, asks
the agents to start their jobs by name, and keeps the output. Machines that must not be down together form a **group**: before a
step that takes a machine down, its agent asks every other member for the **lease**, and only one member has it at a time.

- **Read the files that the task names first,** and others only when you need them for that task. The tests are beside the code, in
  `*_test.go`, and their helpers are yours to use.
- **Start from doubt.** Nearly all of the code and its tests were written by one AI model, Claude. So a test may repeat a mistake of the
  code, and a comment may say what was meant and not what happens.
- **Show a problem with a test.** Write an ordinary Go test that says what should happen. If it fails, that is the finding. Where you
  cannot write one, say "from reading" and what would settle it.
- **Work in a copy of your own.** Change nothing in the checkout that you were given. Do not push, and do not open issues or pull requests.
- **Say what you did not get to.** A part that you skipped and named does no harm.

You need Linux with Go 1.27. `go test ./internal/jobs ./internal/lease ./internal/server ./internal/agentconfig` takes about a minute.
Tasks 6 and 7 also need Docker.

## The tasks

### Task 1: schedules and time

**Should be true:** a job starts inside its window, once, on the days that it is planned for. It is not started twice, and does not stop
starting without a word.

**Try:** both days on which daylight saving changes, a window over midnight, a time that does not exist or exists twice that day, a clock
that jumps by an hour, a day or a year in either direction, a server that was off for the whole window or for a month, a schedule
that is changed while it runs, and a machine whose clock differs from the server's.

**Read:** `internal/server/schedule.go`, `internal/server/scheduler.go`, `internal/jobs/remote.go`, `internal/jobs/tidy.go`.

### Task 2: the config check

**Should be true:** a config with a mistake in it is refused, and the message says what is wrong and where. One that is accepted does
what somebody who reads it would expect.

**Try:** misspelt keys, wrong types, empty values, a key that is there twice, anchors and merge keys, several documents in one file, times
and durations that make no sense together, a group whose members do not agree, and steps in an order that cannot work. A mistake
that is accepted and then goes wrong at night is the most useful thing that you can find here.

**Read:** `docs/agent.yaml`, `internal/agentconfig/config.go`, `internal/agentconfig/parse.go`, `internal/agentconfig/check.go`. One
config cannot show that the members of a group do not agree: they compare theirs when one asks for the lease, in
`internal/lease/lease.go`.

### Task 3: a run that is interrupted

**Should be true:** the agent or the machine can stop at any moment, and afterwards the agent carries on with the run or says why it
cannot. No step runs twice unless the config says so, a finished run is not taken for one that still goes on, and nothing waits for ever.

**Try:** a stop between any two writes to disk, a full disk, a file that is half written or gone, a reboot in the middle of a step and one
that takes very long, an abort at each point of a run, and a config that changed while the agent was off.

**Read:** `internal/jobs/engine.go`, `internal/jobs/run.go`, `internal/jobs/reboot.go`, `internal/durable/`, and `internal/runner/`, which
starts a command and finds it again after a restart.

### Task 4: what the server knows of a run

**Should be true:** the server shows each run as it went. The agent sends its messages again after a break, and no message is counted
twice, lost, or taken for another run's. That also holds after a machine was installed anew, so that its runs count from 1 again,
and after the server got an older copy of its database back.

**Try:** each of those in the middle of a run, two of them together, and a schedule that waits for the run at that moment.

**Read:** `internal/agent/outbox.go`, `internal/server/runs.go`, `internal/server/aside.go`, `internal/server/sqlstore.go`, and in
`internal/server/scheduler.go` how a schedule learns that a run has ended.

### Task 5: one machine at a time

**Should be true:** two members of a group never have the lease at the same time. A member gives it back only after its job's last step with the lease,
the last step with the lease, has passed. If that check fails, the member keeps the lease until somebody has looked at the machine.

**Try:** messages that are lost, late, doubled or in another order; a member that reboots while it asks, while it has the lease and while it gives
it back; one that got older files back from a backup; a member that joins or leaves the group; a job that is aborted; and a config
that changes in the middle of a run. `docs/architecture.md` says under "What it relies on" what has to be so for this to hold: is
anything missing there?

**Read:** `internal/lease/lease.go`, `internal/lease/member.go`, `internal/jobs/group.go`, `internal/jobs/run.go`, `internal/jobs/engine.go`,
`internal/jobs/reboot.go`. How messages are signed and carried is not part of this task: take it that what arrives is what was sent,
also if it is late or comes twice.

### Task 6: the packages

**Should be true:** installing starts nothing. An upgrade does not break a job that runs, also when that job does the upgrade. Removing
keeps the config and the data.

**Try:** installing, upgrading from a build of an earlier commit (there is no release yet), removing and installing again, each while a job runs and while none does, and an
upgrade that stops half-way.

**Read:** `dist/packages/`, `dist/systemd/`, `test/packages/run.sh`. `make packages-test` runs the tests that there are, in containers.

### Task 7: the documentation

**Should be true:** somebody who has never seen Upkeep can install it, write a first job, put two machines in a group and upgrade it,
with only `website/index.html`.

**Try:** do just that, in containers. Note each place where you had to guess, where a command did not do what the text says, and where the text
and the program disagree. `make docs` shows the site on http://127.0.0.1:8088/.

**Read:** `website/index.html`, `README.md`.

## The report

Write it in Markdown, for the administrator who owns Upkeep, and start it with the commit (`git rev-parse HEAD`) and the task.

1. **The answer,** in a few sentences: is what should be true, true?
2. **The findings,** the most serious first:

   ```
   F1 · critical | high | medium | low · shown by a test | from reading
   What: the problem, in one sentence.
   Where: file:line
   When: what has to happen for it, and what follows for whoever runs Upkeep.
   Test: the test that should pass and does not, and what it printed.
   Fix: the smallest change that mends it, and whether anything else depends on it.
   ```

   - **Critical:** two members of a group can be down at once, or a machine does something that its config does not have.
   - **High:** an ordinary failure leaves a machine down, a job undone or a group stuck, and nobody is told.
   - **Medium:** the same, when several unlikely things come together.
   - **Low:** worth mending, and nobody is harmed today.

   Leave out style, naming and formatting.
3. **What you tried that held,** so that nobody has to do it again.
4. **What you did not get to.**
5. **One opinion:** what in this part would you take out or make simpler, and which part do you trust least?

## What is known, and was accepted

- There is one server and no second one. While it is down, nothing new starts.
- Upkeep knows that a machine is healthy only from the checks that its owner wrote. There is no rollback.
- The page is made for a desktop browser, not for a phone.
