# The database

relevo keeps a SQLite database at `$XDG_STATE_HOME/relevo/relevo.db`
(defaulting to `~/.local/state/relevo/relevo.db`), mode 0600, and it is the
record: the configuration sections and secrets, every binding with its round
log and rounds, gates, MasterMind records, and every file a closed round produced
(artifact rows, and transcript rows holding a builder round's rendered stream).
relevo never reads or records the MasterMind's own harness transcript. Nothing
else is a source of truth, and no verb needs it closed.

Every process opens the file itself: the daemon, every verb, the lifecycle
hooks, `mcp`, `wait` and `relevo serve`. The file is in WAL mode, so a read
never waits for a writer. Writers take turns on the empty file `relevo.db.lock`
beside it, and a write whose turn does not come within its limit fails with
`busy` and changes nothing. The kernel drops a process's place in that queue
when the process ends, so a killed writer never blocks the others. A relevo
older than the file's schema never writes it, also when a newer one migrated
the file while the older one had it open.
A process that may not write the state root, as inside a harness's sandbox,
stops with `owner_sandbox_denied`.

The state root holds only what cannot be a row:

- `relevo.db` and `relevo-local.db`, each with its `-wal`, `-shm` and `.lock`;
- `installation.json`, this installation's id and label (the origin stamped on
  the shared rows it writes), authoritative and never synced;
- `.daemon.lock` and the per-root `.lock`, the two flocks the daemon and every
  command take;
- `.worktrees/`, the git worktrees relevo creates;
- one directory per binding, holding the files of a round that is still open;
- on a server, `serve/repos/` (the bare repos), `serve/tmp/` (in-flight request
  bodies) and `serve/bindings/<owner>/` (one directory per owner).

Which tables and keys may leave this machine, and which paths must be read
together with their origin, is classified in
[`internal/db/migrations/SCOPES.md`](../internal/db/migrations/SCOPES.md).

Nothing else is used. A file dropped into `~/.config/relevo` is imported on the
next command and removed. `relevo doctor`
prints the database's `database` row: its path, its size, the schema version,
and the live and archived binding counts.
`relevo db query` reads the database ad hoc, and `relevo db rename-repo` and
`relevo db relabel` repair a renamed remote and finished labels;
`relevo help --json db` lists the family.

`relevo history` and `relevo show` read the database for anything that is not a
live binding's open round, so a round from months ago renders the same way a
live one does (see [relevo history](commands.md#relevo-history) and
[relevo show](commands.md#relevo-show)).

## Cloud sync

Cloud sync was removed. Every `relevo db sync` verb says so and changes nothing.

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
bring back a daemon that died. The statusline, the lifecycle hooks and the
read-only verbs (`daemon --check`, `bugreport`, `db query`) never start one.

A daemon that a command started exits after ten minutes with nothing to do. An
open round, a running chain and a report its MasterMind has not taken yet count
as work, a report for a day at most.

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
