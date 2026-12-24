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
is the secret `client.key`, which relevo makes on the first start.
[Paired machines](machines.md#what-is-exchanged) send each other their lists, and
`shared.db` holds a copy of each.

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

A process that may not write the state root, as inside a harness's sandbox,
stops with `owner_sandbox_denied`.

Closing a round and what follows the close are separate steps. The close saves with the
binding what it owes: `owed_chain`, the move of its chain; `owed_verify`, the diff that the
reviewer is to read; and `owed_repair`, the round that may get a repair round. All three are
in the part of the binding's row in `shared.db` that no other machine is told. Each step
takes its own mark out in the save of what it did, so when relevo dies in between, the next
tick goes on there and does nothing twice.

The state root holds only what cannot be a row:

- `.stores/`, with `shared.db` and `private.db`, each with its `-wal`, `-shm` and
  `.lock`, and `files/`, with its `files.lock`;
- `.stores.in-use`, which every process that can write shares a lock on while it has the
  databases open, so `relevo machine renew` replaces them under nobody;
- `.stores.renewed-<time>/`, what this machine had before it
  [became a new one](machines.md#becoming-a-new-machine), which nothing removes;
- `installation.json`, this installation's id and label (the machine stamped on
  the shared rows it writes), authoritative;
- `.daemon.lock` and the per-root `.lock`, the two flocks the daemon and every
  command take;
- `.cut.lock`, which a command that starts a binding or a chain holds from cutting its
  worktree until that is saved. A worktree that nobody saved, found under this lock, is one
  whose command died: the next start with that name removes it, with its branch, as long as
  nothing was changed or committed in it;
- `.stores.lock`, which one [conversion](#an-older-relevos-data) at a time holds, and the
  `.stores.failed-<time>/` and `.stores.aside-<time>/` that one can leave;
- `.worktrees/`, the git worktrees relevo creates;
- `.chains/`, one directory per chain with the copies of its plans;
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
of `.stores/files` and counts the damaged ones, those that no round names, and those
that a round names and that are missing. A round's files are saved in the moment it
closes, and what is still written then, such as the log of a running gate, as soon as
its writer has ended.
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

## An older relevo's data

A `relevo.db` in the state root is the data of relevo 0.27 or older. Where it lies and
there are no stores, the daemon, `relevo serve` and every command that needs data
convert it before they do anything else, and say on stderr how far they are.
`relevo convert` does it by hand. What a harness starts by itself never does: a hook
prints nothing, the status line at most `relevo is converting its data`, and a tool
call of `relevo mcp` answers what to do.

A conversion goes through these steps. Another command that comes meanwhile waits, and
then goes on with the stores.

1. It looks whether it can convert now: the disk has room for both databases, the
   files of rounds and a tenth more, no round or chain of this machine runs, nothing
   waits to be exchanged with another machine, and both databases are of v0.27.3.
   Otherwise it says what to do, and nothing has changed.
2. It stops the older `relevo serve` and daemon that run on these files, through
   systemd where a unit runs them, and holds the lock files of the old databases to the
   end, so none that is started meanwhile can write. Then it looks again.
3. It builds the stores in `.stores.building-<random>`, reads both again, and compares
   every row, every field and every file. Then it opens the list of changes, marks the
   stores as whole and flushes them to the disk.
4. It renames the folder to `.stores`.

The old files are never changed. Until the rename there is no `.stores`, so a run that
was killed or lost its power changed nothing, and the next one removes what it left.
Stores that differ from the old data are not taken into use: the folder stays as
`.stores.failed-<time>` until you delete it, and only `relevo convert` tries again. The
report of a conversion, with what it left out because nothing reads it and what it had
to change, is in `.stores/conversion.txt`.

A daemon of v0.27.3 becomes this version by itself after `relevo update`, as after any
other release, and then converts: it asks the new binary first, which says yes only when
the conversion could begin at that moment. `relevo update` asks the same before it
replaces the binary, and otherwise says what is in the way and leaves the old one in
place. Where that is something only `relevo convert` gets past, put the release's binary
in place by hand (see [Install](../README.md#install)) and then run the command. A daemon
that was told no does not ask about the same binary again: it goes on with the old data
until the next command that you type, or a restart of its service, converts it.

The conversion stops an older `relevo serve` too, also when the daemon converts in the
background, and nothing starts the server again: until you do, its clients reach nobody.
Start it with this version once the data is converted, with `systemctl --user restart
relevo-serve` where [its unit](remote.md) runs it.

A server with a state directory of its own names it with `--state`, as `relevo serve`
does. `--leave-unsent` goes on without what was not exchanged with your other machines.

A server tells your machines of no setting and no repository. So the ones that a server made,
and that cloud sync brought here, are this machine's from then on, and it tells the others.

To go back, stop the daemon and the server, run `relevo convert --set-aside`, and install
the older release with `relevo update --to v0.27.3` before any other command. The stores
are then in `.stores.aside-<time>`, and the older relevo goes on from the day of the
conversion. The files of rounds that only the stores know move into that folder too, under
`round-files`: the older relevo uses the same round numbers again, and would take them for
its own. While a process relevo started for a round or a chain is alive, a runner, a
gate, a check or a consult, the command refuses. A later conversion
begins with the old databases again, and its report lists the rounds that only a folder
set aside has, by binding, number and start.
When an older relevo has written to the old databases while the stores are in use, the
daemon's log and `relevo doctor` say so.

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
