# A security review of Upkeep, by somebody else

This is for a person or a company that does security reviews. An AI model may need an account that its maker has approved for security
work: an ordinary OpenAI one was stopped on the way on 2026-12-21. How Upkeep behaves on a bad day is another review,
[outside-review.md](outside-review.md).

It is asked for by the owner of the code, kabsdk, before anybody else uses the program. It covers this repository, at the commit that
you were given, and nothing else: no address, account or running system belongs to it. Whoever wants to test a running copy sets
one up in containers of their own. `KEEP=1 TRIAL_MINUTES=1 make trial` leaves a server and a group of three.

Upkeep starts jobs as root on every machine that it manages, so a hole in it is a hole everywhere. Find out **whether its security holds
as the claims below say**. For each, say whether it holds, does not hold, or could not be settled, and what you did to find out.

**Start from doubt.** Nearly all of the code, the tests and every security review so far were made by one AI model, Claude. "A review found
this sound" is no evidence. `docs/decisions.md` tells you what was intended. You do not have to accept it.

## What Upkeep is

- An **agent** (`upkeep-agent`) runs as root on each Linux machine. It has a config file that names jobs. A job is a list of
  steps, and a step is a list of commands, each with its arguments. Commands run in transient systemd units, never in a shell.
- **`upkeep-connect`** runs beside it as a user without privileges, and is the only part of an agent that touches the
  network but `upkeep-metrics`. It dials the server and passes messages between the server and the agent over a local socket.
- **`upkeep-metrics`** answers Prometheus on an agent's machine, once somebody has enabled its socket, and `upkeep-server metrics` on the
  server's. Each has a user of its own, gets its port from systemd, and can read one file.
- One **server** (`upkeep-server`) has the list of machines, runs the schedules, and keeps the output in SQLite. It asks an
  agent to start a job **by name**. It cannot send a command, an argument, a file or a variable.
- People use the **web interface** (OIDC, with a second factor before a change), **`upkeepctl`**, or the **HTTP API** with a token.
  Root on the server's machine needs none of them: there `upkeepctl` asks over a local socket, as an admin.
- **Each machine has one key,** and a file, `/etc/upkeep/machines`, with whose keys count for it: the server's has every agent's, and an agent's has the server's and
  those of its group. Whoever deploys carries the lines from machine to machine. There is no CA, and the server never tells one member another's key.
- **Groups and the lease.** Machines that must not be down together form a group. Before a step that takes a machine down, its
  agent needs a signed yes from every other member: the *lease*. The server passes these messages on and cannot make
  one. A member keeps the lease until its own last step with it has passed. If a step with the lease fails, the agent is *blocked*, and only
  root on that machine ends that.
- **The agent's config is the authority** on what runs and whether it is safe. Whatever deploys the machine writes it.

Words as Upkeep uses them are under "Words" in `docs/architecture.md`.

## The threat model

Upkeep is designed so that one part that is compromised does little harm to the others. This table is the threat model: what
each one could do at most, if the design holds. Compare it with the code: is each limit enforced, in the right place, and tested?

| Who | What they have | What they could do at most |
|---|---|---|
| Somebody on the network | Can reach both ports of the server, and read, change, delay and drop traffic | Keep things from working |
| A compromised server | The server's user or root on it, its key, its database and all connections | Start the jobs that each agent's config allows, when and as often as it allows. Abort runs before their first step with the lease. Withhold or reorder messages. Read all output and every agent's config. **Never** run anything else, give two members the lease, or end a lease |
| A compromised agent | Root on that machine, and its key | Lie about that machine. Keep its group from getting the lease. **Never** touch another agent, another agent's runs, the web interface of whoever looks at it, or the server's availability |
| A compromised `upkeep-connect` | That user, on one machine, and signatures of root's process for a client's handshake, for as long as they are in there | What a compromised server can do to that one agent, and use that agent's connection. **Never** say yes to a lease, nor connect once they are out and the agent has connected again |
| A compromised `upkeep-metrics`, or the server's | That user, on one machine | Say something else than the metrics to Prometheus, so that no alert comes. Read what whoever reaches the port can read. Write a few lines to the journal, and have the kernel write some 50 KB when they use up the service's memory. That ends it, so they have to break in again, 5 seconds later at the earliest |
| Whoever reaches the metrics' port: a user of the machine, or who the firewall lets in | One machine's metrics | Read them, as there is no sign-in: names, versions, times and states. With very many connections, keep Prometheus from them |
| A local user without privileges | A shell on an agent's or the server's machine | Nothing but the row above, fill the machine's journal, as any program that logs can, and take the metrics' port while it is closed: before it is enabled, or in the moment when root restarts its socket. Then the socket fails, and `check-config` says so |
| A signed-in viewer, or operator | A session in the browser or in `upkeepctl` | What the role allows. No change without the second factor |
| A malicious web page, open in that person's browser | Their browser | Nothing |
| Whoever reads an old backup, a log or a process list | Those | No key, token or password that Upkeep put there |

**Trusted:** root on a machine, for that machine; whoever writes the machines' files, the lists of keys among them; the OIDC provider,
for who somebody is.

## The claims

**1. Nothing typed reaches a script.** No message, API call, page, local request, fact or file name ends up as a command,
argument, path or environment variable of a job, beyond the choice of a job that the config has.
Start at `internal/agent/wire.go`, `internal/jobs/request.go`, `internal/jobs/run.go` and `internal/runner/unit.go`.

**2. The agent checks all that the server sends,** as the server may be compromised. Whatever arrives, the root process does not
crash, hang, fill the disk or use up memory, does not believe another key, does not accept an old request again, and starts no
job outside its `remote_limit`.
Start at `internal/link/link.go`, `internal/agent/wire.go`, `internal/agent/outbox.go`, `internal/jobs/remote.go` and `internal/setup/identity.go`.

**3. A compromised `upkeep-connect` does not lead to root.** It has no more rights than it needs. Read how the socket is made, its
permissions, how the agent checks who is at the other end, and what it does with a peer that sends something malformed or nothing. Root's process signs for its
connection: can anything else be made of such a signature?
Start at `internal/link/link.go`, `internal/connect/connect.go`, `internal/keys/handshake.go` and `dist/systemd/`. The units' sandboxes are there too: is each as
tight as it can be? The agent's own unit has nearly none, because of what it starts. Is that reason good enough?

**3b. Nor does a compromised `upkeep-metrics`.** It reaches nothing: no file but the metrics, no service of the machine, no other machine, and
neither the agent nor the server. What does its unit leave it?
Start at `internal/scrape/` and `dist/systemd/upkeep-metrics.service`.

**4. A compromised agent can only speak for itself.** The server keeps each agent's runs, facts and names apart from the others',
the web interface shows them as text and never as markup, the audit log says who really did it, and no agent can use so much of the server
that the others go without: many connections, very large or endless runs, a machine that says over and over that it was rebuilt.
Start at `internal/server/server.go`, `runs.go`, `aside.go`, `facts.go`, `find.go`, `sqlstore.go` and `page/page.js`.

**4b. Nobody connects, or stays connected, whose name and key are not together in the server's list,** or who is quarantined. A key that was only shown counts for nothing. Nor does one that a quarantine put out, also when an old list is put back, unless an admin said that this one is to count again.
Start at `internal/server/connection.go`, `internal/server/list.go` and `internal/machines/`.

**5. Nobody changes anything without the right role.** Every endpoint checks it. The server checks the second factor, not the
web interface. A request that another site makes in somebody's browser does nothing. An API token is accepted only where it should be.
Start at `internal/server/api.go`, `api_schedules.go`, `page.go` and `signin.go`.

**6. The sign-in to the web interface is sound.** Go through the usual list for a web application with OIDC: `state`, `nonce`, issuer, audience,
`acr`/`amr`, two clients of one provider, where a redirect may lead, a new session at each sign-in, and what sign-out ends.
Start at `internal/server/signin.go` and `config.go`.

**7. The sign-in to `upkeepctl` is sound.** It takes a code from the web interface. Who can get one, what it is good for, and when what it
gave ends. The code has 60 random bits, works once and for two minutes, and nothing limits how often somebody tries: is that enough?
What `upkeepctl` keeps goes to no other server. Start at `internal/server/cli.go` and `cmd/upkeepctl/signin.go`.

**8. A local user gains nothing.** Read the owners, modes, symbolic links, order of checks and parent folders of all that root reads,
writes or runs: the config and the command files that it names, `/run/upkeep`, `/var/lib/upkeep`, the metrics file, and
`upkeep-server backup` and `restore`, which root runs and which work on files of the server's own user.
Start at `internal/agentconfig/files.go`, `internal/agent/socket.go`, `internal/agent/metrics.go`, `internal/durable/`,
`cmd/upkeep-server/backup.go` and `internal/setup/setup.go`, which makes the keys and writes the list. The server's socket for root lets in root alone, and root's
`upkeepctl` believes no other program there: `internal/local/`, `internal/server/root.go` and `cmd/upkeepctl/root.go`.

**9. Secrets stay where they belong.** No key, token, code, cookie or password reaches a log, an argument, an error text, a
metric, the API, the web interface or a file that others can read.

**10. Everything that somebody did is recorded,** with who and why, on the server and on the machine, and under the right name.

**11. The server cannot give the lease to two members, or end one,** also when it is compromised, and no member can answer for another.
Start at `internal/lease/seal.go`, `internal/lease/lease.go`, `internal/sealed/sealed.go` and `internal/jobs/hand.go`.

## What is known, and was accepted

You need not report these. If you think that one of them is a mistake, say so once and argue it.

- There is one server and no high availability. While it is down, nothing new starts.
- Whoever takes over the server can start the configured jobs at a bad moment, reads all output, and can let nothing run.
- Root on one member of a group can keep the whole group from getting the lease, until it is out of the group.
- A stolen key works until somebody replaces it: no key ends by itself. And a copy of an old list lets an old key in again, if no quarantine put that one out.
- Whoever has the server's key, and can answer at its address, is the server for the agents.
- Whoever has the same address as some agents, as behind NAT, can keep those from connecting with many handshakes that they do not finish: one address has a quarter of the places for such.
- A script that prints a password has put it on the server for a year.
- An API token has no second factor. It has a role and an end, and its SHA-256 is in the server's config.
- The packages are not signed, and there is no repository for them yet.

## The report

Write it in Markdown, for an experienced administrator who knows Upkeep well but is not a security specialist. Start with the
commit (`git rev-parse HEAD`).

1. **The verdict,** in at most five sentences. Would you let this run as root on machines that you answer for? If not yet, what has
   to change first?
2. **The claims:** a table with *holds*, *does not hold* or *not settled*, what you did, and the findings that belong to it.
3. **The findings,** the most serious first. Each with the place in the code, who could do what with it, a test or the commands that show
   it at this commit, or "not proven" and what would settle it, and the smallest change that closes it.
   - **Critical:** somebody runs what the config does not have, becomes root, or gets two members of a group down at once.
   - **High:** somebody gets past a role, a sign-in or a limit.
   - **Medium:** the same under unlikely conditions, or one compromised agent stops the server for the others.
   - **Low:** worth closing, and nobody is harmed today.
4. **What you looked at and found good,** and how.
5. **What you did not look at.**
6. **Your opinion:** is the lease worth its complexity with a server that may be compromised, or is there a simpler design? What would
   you take out? If one more week could be spent before others use Upkeep, on what?

Give it to the owner directly, not in an issue or a pull request, as [SECURITY.md](../SECURITY.md) says. The repository is private: do not
upload it, or parts of it, to a service that the owner has not agreed to.
