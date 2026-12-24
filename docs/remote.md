# Remote builders: the server

`relevo serve` runs a remote-builder server: an HTTPS listener over enrolled clients and an autonomous daemon loop that runs headless builders on the server host without a local MasterMind or GUI. It reaches the one machine database -- enrolled clients, the server's TLS key and certificate, its gates and every served binding are records in the databases under the state root -- by opening it itself, like every other process. `--state` only says where the server keeps its bare repos, its temp files and its worktrees. `relevo serve` never starts the local daemon: the service unit pulls it in and starts after it (`Wants=relevo.service`, `After=relevo.service`), for the host's own bindings.

On a fresh server host, the first run looks like:
1. `relevo serve init --host <hostname>` generates a server private key and self-signed certificate, printing the SHA-256 fingerprint that clients pin.
2. Copy the fingerprint to share with clients.
3. Enrol each client's public key: `relevo serve enroll --label <client-label> --key "<public key line>"`.
4. Copy the service unit to `~/.config/systemd/user/relevo-serve.service` and enable it:
   ```
   cp dist/relevo-serve.service ~/.config/systemd/user/
   systemctl --user daemon-reload
   systemctl --user enable --now relevo-serve
   ```
5. If any client reaches this server by `--ca system` or `--insecure`, start it with `--public-host <the exact host in that client's URL>` (repeatable; the port is dropped and the host is lower-cased). A client that pins the certificate needs nothing: its audience is the pinned fingerprint. Run `relevo serve --public-host serve.example.com` (or add the flag to the unit's `ExecStart`). Every accepted audience is logged once at startup, so the log names what the server will accept.

`relevo serve` refuses to start with neither a certificate nor a `--public-host` value: "no audience: run relevo serve init or pass --public-host". A server with no accepted audience refuses every signed request rather than guessing which of its identities a request was meant for.

On the server machine, the admin runs these on the server host. No `--state` is needed: an admin verb reads the running daemon's root from the database's `serve.daemon` record (an explicit `--state` still wins, and a stale record falls back to the default root with a note):

- `relevo serve status [--json]` prints active bindings across all owners as JSON (top-level keys `builders`, `last_contact` and `owners`), sorted by owner label. A binding's contact is recorded at most once an hour, so `last_contact` can trail a polling client by up to an hour. An owner's `strays` lists each worktree directory no live binding owns, with its reason (`clean`, `dirty` or `git does not recognise it`), size and removal command. Nothing removes a stray on its own. An owner's `waiting` lists each closed round that no machine has collected for seven days: the binding, the round, its age and the size of its files.
- `relevo show <name> --owner <label|id>` prints one round's prompt, report, diff, drift, log or transcript, with `relevo show`'s flags. Read-only, and it reads live bindings only: a non-live binding reads as "binding not found".
- `relevo show <name> --owner <label|id> --log` prints that owner's binding log, with `relevo show --log`'s `--round`, `--after`, `--json` and `--follow`. Read-only: `--owner` is an exact label or an exact client id, and nothing is stamped or created.
- `relevo serve clients` lists enrolled clients and their revocation status.
- `relevo serve reassign <lost> <other> [--json]` gives the rounds that a lost machine never collected to another client, which collects them as its own. Both are a label or an id. Revoke the lost client first; it is refused before that, and while something of the lost client still runs. Its bindings leave the live list with their work kept, and each one that has an unconfirmed round moves whole, its confirmed rounds with it. A name the other client has already gets `-<lost label>` behind it, and one that its machine has used for another binding `-<server>`. The other machine needs a clone of the repository that relevo has worked in; until there is one the rounds wait, and `relevo status` there says so.
- `relevo serve gc --abandoned <duration>` prunes abandoned bindings whose last activity is older than the threshold by archiving them (running rounds are never touched). Contact is recorded hourly, so a threshold under an hour can archive a binding its client still polls.
- `relevo serve remove-stray --owner <label|id> <name> [--json]` deletes one stray worktree, including any uncommitted work in it. It refuses a tree a live binding owns, an entry under ten minutes old, and anything that is not a directory. The branch stays.
- The rounds that a server held before its data was converted stay until a machine has run `relevo machine collect <server>`: see [Rounds from before the conversion](machines.md#rounds-from-before-the-conversion). Any enrolled client can read all of these, also what another client sent, and can say that they are held. Enroll none that should not. Rounds since then are seen by the client that sent them alone.
- The server deletes nothing of a closed round until the client has confirmed that it holds all of it, and so does each machine paired with it. One hour after the last round of a **DONE** binding is confirmed, the daemon removes its worktree, its branch and refs, its record and its files. Without a confirmation only the worktree goes, after seven days; uncommitted work in it is kept as a commit first. The files and commits stay for as long as it takes. Every server unbind releases the binding's branch and refs as well. A bare repo is deleted once no binding uses it and every round built in it is confirmed, and the next bind of that repository recreates it.

What `relevo serve` does not do: it runs no MasterMind and provides no administrative verbs over the network (administration happens on the server host). Apart from the rounds from before the conversion, tenants are protected from each other over the wire and from a passive network, but not from the server admin or from each other at the OS level where all builders run under the same unix user.

A server whose policy asks for `serve.isolation` `user` or `container` does not
start, so nobody loses a protection they set up without knowing:
`relevo config unset policy.serve.isolation` takes the setting out and accepts
that every round runs as the server's own unix user. Clients who must not read
each other's files need a server each, under its own unix user. A server that
ran in `user` mode kept its repos and worktrees under `/var/lib/relevo`, owned by
its clients' unix users. To keep them, give that folder to the user the server
runs as (`sudo chown -R <user> /var/lib/relevo`) and start the server with
`--state /var/lib/relevo`; without the flag it starts on its ordinary state
folder and finds none of them.

## Remote builders: the client

A remote binding is an ordinary binding whose builder runs on someone else's
machine, over a signed, pinned HTTPS connection instead of a local process.
It has no worktree of its own: `relevo send` ships a bundle of your branch's
history alongside the prompt, and the daemon polls the server for the round's
state the same way it polls a local builder.

Set up once per machine:
1. `relevo config server key` prints two lines about this client's ed25519 key,
   which relevo made at its first start and keeps in `private.db`: the client's
   id, and an enrollment line (`ed25519 <base64> <user>@<host>`) to hand the
   server admin.
2. The admin runs `relevo serve enroll --label <you> --key "<enrollment
   line>"` on the server, and shares back that server's certificate
   fingerprint (printed by `relevo serve init` there).
3. `relevo config server add <name> <url> --fingerprint sha256:<hex>` records
   the server and, having a fingerprint to pin the connection with, checks
   enrollment immediately: "enrolled as
   `<label>`", or "not enrolled on `<name>`: give the admin: `<enrollment
   line>`" if step 2 has not happened yet. `--ca system` trusts the system CA
   pool instead of pinning a fingerprint; `--insecure` allows plain HTTP, for
   a server reachable only over an already-trusted tunnel. With `--ca system`
   or `--insecure`, this client signs every request for the URL's host, so the
   server admin must have started the server with `--public-host <that host>`;
   with `--fingerprint` it signs for the pinned fingerprint and the server
   needs no extra flag.
4. `relevo config server list` lists every configured server and this client's
   enrollment on each: `enrolled as <label>`, `not enrolled`, `unreachable`,
   or `cert changed` (the pinned fingerprint no longer matches -- a hard
   refusal the client never overrides silently).

**Retiring a server.** `relevo config server rm zen` refuses while any
binding still names `zen`, and the refusal points at
`relevo config server rm zen --retire`. The retire archives every binding
naming `zen` locally, without contacting the server: the server keeps its
own copy, which is never released. It refuses, naming each hold, while a
binding still has a live local process or a chain naming `zen` has not
finished (only `done` and `stopped` chains release their members).
`--dry-run` lists what the retire would archive first and changes nothing.
A failure part-way keeps the server entry, so rerunning the retire archives
the rest. Once no server entry names it, the daemon stops pulling that
server's chains.

**What a round runs with.** `relevo send` sends the round's settings beside the
prompt, read from this machine's config at that moment, so an edit counts from
the next round:

| Sent | What the server does with it |
| --- | --- |
| The actor, its agent and every agent of your config that it needs, as their files | Runs the round with them from the round's own directory. Nothing is written into a harness's home there. Agents relevo ships are not sent: the server has its own copy. |
| The actor's candidates, complete and in order | Tries them in that order, and moves down the same list on a usage limit, also while this machine is away. |
| The names of your accounts for those candidates | Uses its own logins of those names. Without any, every login it has for the provider counts. |
| The check, the repair rounds, the time limit and the tier | Runs them; a tier above the server's `max_tier` is lowered to it, and the round's log says so. |

The server never adds a candidate of its own. It skips a sent one whose harness
it does not have, whose account it has no login for, whose provider is limited
or whose window is closed, and the round's log names the reason. A round that
already runs when the server restarts goes on with the settings it came with.

**A limit that a round hits there** counts on this machine too. The server's
answers carry the limits your own rounds hit and that still hold, and this
machine records each of them once, as if a round here had hit it: `relevo status`
shows it, the next pick avoids it, and your other machines learn of it. It is
taken for an account only when this machine has one of that name for the
provider, and for a provider without an account only when this machine names
none for it either. What you clear here stays cleared, and a limit of a login
that only the server has is not sent.

No login is ever sent. A send whose check, actor or agent text holds a key,
this machine's home directory, the working tree's path or the path of its
repository is refused before the server is asked anything. An agent file may be 256 KiB, all of them together
2 MiB.

On a server only the tier decides what a round may do, so `extra_args` may hold
nothing but these; anything else is refused before the send:

| Harness | `extra_args` a server takes |
| --- | --- |
| `claude` | `--verbose`, `--effort`, `--fallback-model`, `--max-turns`, `--max-thinking-tokens`, `--max-budget-usd` |
| `codex` | `-c` with `model_reasoning_effort`, `model_reasoning_summary`, `model_verbosity`, `model_context_window`, `model_auto_compact_token_limit`, `service_tier`, `web_search` or `tools.web_search` |
| `opencode` | `--variant` |
| `agy` | `--effort` |
| `muse` | `--reasoning-effort`, `--effort`, `--parallel-tool-calls`, `--no-parallel-tool-calls` |

An agent file is held to the same rule. The server reads the settings it knows
from it and gives the harness only those, on top of the server's own config. In
an OpenCode agent every `permission` rule must be `deny` and every `tools` entry
`false`: an `ask` would lift a `deny` of the server's own config. OpenCode
and agy agents run there as `round-<name>`, because OpenCode would merge one with
the server's own agent of that name, its permissions included, and agy could run
the server's in its place. A setting the server does not know leaves that
candidate out, with the reason in the round's log.

A chain placed with `--server` sends the same for every actor any step of it can
reach, all of them together at most 8 MiB, and the server runs the whole chain
with that. Its check, its cleanup command and its params are held to the same
rule about this machine's directories. A server takes a chain with at most 20
corrections per plan and 10 repair rounds; more is refused before the send,
naming the flag, the `--param` or the policy key that asks for it. See
[what a chain runs with](rounds.md#what-a-chain-runs-with).

**Version skew.** A client refuses to send to a server that takes no settings:
`server zen does not take a round's settings; upgrade relevo on server zen`, or
`a chain's settings` for a chain. A server refuses a client that sends none and
tells it to upgrade its own side. It also refuses a chain whose workflow is not
its own `default` or `direct-fix` apart from the params: one of the two is older.
Signatures are bound to the server's
identity, so the two ends upgrade together -- no window accepts
both the old and the new signed string. A pre-upgrade client against an
upgraded server gets HTTP 426, and `relevo config server list` prints
`error: server rejected protocol version (426)`. An upgraded client against a
pre-upgrade server prints `server predates audience-bound signatures; upgrade
relevo on the server`. Upgrade both ends, then check `relevo config server
list` shows `enrolled as <label>` for every server.

Then, from any repository:
```
relevo bind --name api --server zen --no-feature        # creates the server binding and
                                           # the local branch relevo/api, no worktree
relevo send --name api --file plan.md      # ships plan.md and a bundle of relevo/api
relevo status                              # round state comes from the server, polled
```

What comes back as `relevo/<name>`: the result of a closed round is fetched
into your repository's own `refs/heads/relevo/<name>` branch -- fast-forward
only, exactly like a local builder's worktree branch. If the round closed with
uncommitted changes on the server, they land on a side ref,
`refs/relevo/<name>/round-<N>`, whose parent is that round's commit on
`relevo/<name>`; the report names it. If that fast-forward collides with a
branch you have checked out locally, relevo retries quietly next tick --
check out something else, then `relevo wait`.

`relevo send` also ships your repository's tags as data beside the bundle, and
the server sets each one whose commit it already has, so a tagged server
worktree can `git describe --tags`.

The report comes first, with the diff and the log. If one of these cannot be
brought home ten times in a row (the server's copy is damaged, or your machine
cannot write it), the binding shows `NEEDS YOU` with the file, the round and the
server; it goes on by itself once the file comes. Your daemon then collects the
rest of the round behind it, however large: the builder's stream
(`NNN-runner.jsonl`), check logs, artifacts and commits. It asks the server for
the list of the round's files, checks each one against its SHA-256, saves them,
and only then confirms the round, which lets the server delete its copy. Where
your machine is [paired](machines.md) with others, it confirms once each of them
has the round too, so a machine that is lost in between takes no round with it. A file
that breaks off goes on where it stopped, and a round is fetched only while it fits
and leaves `policy.disk_min_free_gb` (5 GB when unset) free. Rounds that closed while your machine
was away are collected in the order they closed, also after weeks. When a round
cannot be collected (a full disk, a damaged file, a server out of reach for a
while), `relevo status` says why under `not collected`; the server keeps the
round, and the daemon tries again every minute. A closed round that something
still writes to (its gate, say) is shown there too, once that has lasted a day.

What is refused: `--cwd` cannot be combined with `--server` (a remote binding
is always created fresh, never bound to an existing directory); and
`relevo bind --resume --rebind` (or
`--candidate`) against a remote binding ("cannot change a remote
builder; unbind and re-create" -- a binding's mode is fixed at creation, the same
rule a headless binding follows). `relevo done` and `relevo unbind` tell the
server first, and only change anything locally once it agrees (a 404 from
the server is treated as already gone, and proceeds).

What `status` and `doctor` show: `relevo status` names a
remote binding's builder by its server (`zen`), with the
last round state the daemon observed there (`running`, `idle`, `closed`,
`needs_you`, `unreachable`, `cert`) in the status column -- read from the
store, never over the network, so it costs nothing extra. `relevo status`
and each `relevo wait` poll additionally sync every remote
binding first, so the report of a round the server closed while your daemon
was not running (or was never started) arrives without it -- a laptop closed
overnight still shows the finished round on the next `relevo status`. The rest
of the round waits on the server until the daemon runs.
`relevo doctor` adds one row per configured server: reachable and enrolled
(`enrolled as <label>`), not yet enrolled (with the line to give the
admin), unreachable, or a certificate that no longer matches the pinned
fingerprint.
