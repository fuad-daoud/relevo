# The database

relevo keeps two SQLite databases in `$XDG_STATE_HOME/relevo/.stores`
(defaulting to `~/.local/state/relevo/.stores`), each mode 0600, and they are the
record:

- `shared.db` holds what other machines may see: the configuration sections,
  every binding with its round log and rounds, chains, gates, the providers' rate
  limits, and the name of every file a closed round produced;
- `private.db` holds what must not leave this machine: the secrets, a session's
  consent, MasterMind records, the hook log, the candidates that failed to start
  here, the processes relevo started, what a running round looks like right now, and
  which machines this one is [paired with](machines.md).

No key refers from one file to the other, and no transaction spans both: a write
that must be whole is in one file. An act that writes both, such as saving a
binding or setting a secret, is two transactions, in an order where a stop between
them loses nothing that matters. A secret is stored first, then its line in the
configuration history, which names the secret and never shows it. relevo never
reads or records the MasterMind's own harness transcript. Nothing else is a source
of truth, and no verb needs the databases closed.

`shared.db` also has this machine's list of changes: one numbered entry for a
setting, limit, repository, machine, binding, round or chain that began, ended or
was edited, with its whole new value. It commits with the change or not at all, each
entry's hash covers the one before it, and this machine's key signs it. Progress, a
status call and a delivery make none, nor do a client's rows on a server. The key
is the secret `client.key`, which relevo makes on the first start. Nothing of the
list is sent anywhere yet.

The files themselves are in `.stores/files`, mode 0700, each once under the
SHA-256 of its contents and packed with zstd where that makes it smaller. A file
is never changed there, and it is on the disk before the row that names it, so a
crash leaves at most a file no row names. A file whose contents no longer fit its
name is reported and never shown. `zstd -dc` opens a packed one by hand.

Every process opens both databases itself: the daemon, every verb, the lifecycle
hooks, `mcp`, `wait` and `relevo serve`. They are in WAL mode, so a read
never waits for a writer. Writers of a file take turns on the empty file beside
it, `shared.db.lock` or `private.db.lock`, and a write whose turn does not come
within its limit fails with `busy` and changes nothing. The kernel drops a
process's place in that queue when the process ends, so a killed writer never
blocks the others. Each file carries the number of its format, and a relevo that
does not know that format does not open it.

A `relevo.db` in the state root is the data of relevo 0.27 or older. Where it
lies and there are no stores, every command, the daemon and `relevo serve` say
that the data must be converted first and stop, without making, changing or
opening anything.
`relevo convert` builds the stores from that data in a folder named
`.stores.building-<random>` beside it, reads both again and compares every row,
every field and every file. It prints what it converted, what it left out
because nothing reads it, and what it had to change. Any difference is an error
that names the row, and the folder is kept as `.stores.failed-<time>`, to look at
and then delete by hand. It never changes the old files, and it does not take the new
stores into use. It also copies the files of rounds that are still on the disk: a server
with a state directory of its own is named with `--state`.

A process that may not write the state root, as inside a harness's sandbox,
stops with `owner_sandbox_denied`.

The state root holds only what cannot be a row:

- `.stores/`, with `shared.db` and `private.db`, each with its `-wal`, `-shm` and
  `.lock`, and `files/`, with its `files.lock`;
- `installation.json`, this installation's id and label (the machine stamped on
  the shared rows it writes), authoritative;
- `.daemon.lock` and the per-root `.lock`, the two flocks the daemon and every
  command take;
- `.worktrees/`, the git worktrees relevo creates;
- one directory per binding, holding the files of a round that is still open and,
  until the round after it closes, the working copies of the one before. While a
  binding is removed its directory is called `.removed-<id>`; one that is left goes
  with the next removal;
- on a server, `serve/repos/` (the bare repos), `serve/tmp/` (in-flight request
  bodies) and `serve/bindings/<owner>/` (one directory per owner).

Nothing else is used. A file dropped into `~/.config/relevo` is imported on the
next command and removed. `relevo doctor`
prints the `database` row: the folder, the size of both files, their format,
and the live and archived binding counts. Its `saved files` row reads every file
of `.stores/files` and counts the damaged ones and those that no round names. A
round's files are saved in the moment it closes, and what is still written then,
such as the log of a running gate, as soon as its writer has ended.
`relevo db query` reads `shared.db` ad hoc and reaches neither `private.db` nor the text of a
round's files, which `relevo show` prints; and `relevo db rename-repo` and
`relevo db relabel` repair a renamed remote and finished labels. A renamed remote
needs the repair only where relevo has seen two clones of the repository on this
machine, and one that was deleted since still counts. With a single clone, its history
follows the new URL on the next bind.
`relevo help --json db` lists the family.

`relevo history` and `relevo show` read the database for anything that is not a
live binding's open round, so a round from months ago renders the same way a
live one does (see [relevo history](commands.md#relevo-history) and
[relevo show](commands.md#relevo-show)).

## Running the daemon

`relevo daemon` is the reconciler: it watches builders, queues reports back to
the MasterMind, and flags stalled rounds. A command reads and writes without
it, but what the command stores is carried out by the daemon, so a command that
finds nobody on the daemon's lock starts one itself, and goes on without waiting
for it:

- `systemctl --user start --no-block relevo` when the user unit is installed;
- `launchctl kickstart` on macOS when the LaunchAgent is installed;
- otherwise a `relevo daemon` in a session of its own, appending its output to
  `$XDG_STATE_HOME/relevo/daemon.log`.

So the CLI works on its own -- you never have to start the daemon first -- and
reports are delivered even when you run a single verb by hand instead of
`relevo wait`. `relevo wait` and the MCP server look again while they wait, and
bring back a daemon that died. The statusline, the harness hooks and the
read-only verbs (`daemon --check`, `bugreport`, `db query`) never start one.

A daemon that a command started exits after ten minutes with nothing to do. An
open round, a running chain and a report its MasterMind has not taken yet count
as work, a report for a day at most. It also stays while this machine is
[paired with another](machines.md#where-a-machine-listens) or has a valid invite.

You can just run `relevo daemon` in any spare terminal. To have it start with
your session:

```
make service     # systemd user unit on Linux, LaunchAgent on macOS
make uninstall   # stop it and remove both the binary and the unit
```

On Linux that installs `dist/relevo.service` to
`~/.config/systemd/user/relevo.service` and enables it. On macOS it renders
`dist/com.github.fuad-daoud.relevo.plist.in` into `~/Library/LaunchAgents/` and
loads it, logging to `~/Library/Logs/relevo.log`.

When the binary is replaced, the daemon finishes its open transactions and
re-execs the new one in place, with its lock held throughout, so no second
daemon can start in between.

Only one daemon runs at a time. `relevo daemon` takes an exclusive lock on
`$XDG_STATE_HOME/relevo/.daemon.lock` and refuses to start if another one holds
it, so starting a second by hand next to the service is an error rather than
two reconcilers racing. `relevo daemon --check` exits 0 if a daemon is running
and 1 if not, printing nothing. `relevo daemon stop` sends SIGTERM to the
daemon's recorded pid and waits for it to exit, or says so when none is
running; a service-managed daemon is refused with the service command instead.
