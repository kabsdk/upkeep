# Security

Upkeep starts jobs as root on every machine it manages, so a hole in it is a hole everywhere. Its design limits what
a compromised Upkeep server can do: it can start only the jobs each agent's config already has, by name, never send a
command, and never give two members of a group the lease at once. It can start those jobs at a bad moment, or not at
all. A job's `remote_limit` in the agent's config says when and how often. Without one that is at any time,
at most ten times an hour ([docs/architecture.md](docs/architecture.md), "What keeps it safe").

## Reporting

Report a vulnerability privately: in the repository on GitHub, under *Security*, with *Report a vulnerability*. If that isn't there,
as while the repository is private, tell the owner, kabsdk, directly. Never in an issue or a pull request.
Say what you found, how to reproduce it, and what it lets someone do.

## What counts

Anything that lets someone:

- run a command, or pass an argument, environment variable or path to a script, from the server, the API, the UI or
  the local socket;
- change anything from the page without the OIDC provider having said that there was a second factor, or with another role than
  the provider's groups give;
- get the lease for two members of a group at once, or end another machine's lease;
- get from `upkeep-connect` to root, make it hand the agent anything but what the server may say, or get root's process to sign anything for it
  but the handshake of a connection to the server;
- connect as an agent or as the server without the key that the other side's list of machines has for that name, or as a person without signing in;
- stay connected once they are put out: after the line is gone from the server's list or, for the last agent, has `none` in place of the hash, or in a quarantine;
- connect with a key that a quarantine put out, unless an admin has let that key in again;
- read a key, token or password from logs, output, metrics or the UI;
- make the agent trust a command file that isn't root-owned and writable only by root.

How long ago a second factor was used is the provider's to decide, by the length of its own session. Upkeep takes its word.
