# Your machines

Two or more machines of one owner can be paired, so that each has the settings, bindings,
rounds and chains of the others. This page covers how to pair them, what they exchange, how to
rename one and take one out, and what is stored for it. A paired machine is not a server: where a round runs on another host, see
[Remote builders](remote.md).

**A paired machine can decide what runs here.** The settings that machines share hold
commands and the instructions of the agents. Pair only machines you own.

## Commands

| Command | What it does |
| --- | --- |
| `relevo machine list [--json]` | This machine and the ones it knows: name, id, address, state and how the exchange stands. |
| `relevo machine invite [--address A] [--listen L] [--json]` | Lets one machine pair with this one, and prints the command to run there. |
| `relevo machine join <address>:<port> <fingerprint> [<code>] [--yes] [--json]` | Pairs this machine with the one that printed the command. |
| `relevo machine collect <server or machine>\|--all [--json]` | Brings home the rounds that it held before its data was converted. |
| `relevo machine rename <name> [--json]` | Gives this machine another name. |
| `relevo machine remove <name or id> [--json]` | Stops trusting a machine, and prints what to run on each server. |
| `relevo machine renew [--yes] [--json]` | Makes this machine a new one, and sets aside what it had. |

A machine is named after its host until you rename it. A name has up to 64 letters, digits,
dots, dashes and underscores.

## Pairing two machines

On the machine the other one can reach, usually the one that is always on:

```
relevo machine invite
```

It prints one `relevo machine join` command. Run that on the other machine, and answer `y`.
`--yes` answers for you, and is needed where there is no terminal. The last word is the
code. Leave it out to be asked for it, or to pipe it in: then it is in no list of running
programs and in no shell history.

A code lets one machine in, for ten minutes, and is void after five wrong tries. A new
invite voids the one before. The joining machine checks the certificate against the
fingerprint before it sends anything, and neither machine saves the other before both have
proved that they hold the code.

When a join stops half way, run `relevo machine invite` and the join again. A machine whose
join did not finish is listed as `join again`, and nothing is taken from it until then.

## Where a machine listens

Nothing listens before the first invite. From then on the daemon listens while an invite is
valid or a machine that connects to this one is paired with it, and stops when neither is
so. A daemon that a command started stays up as long as this machine is paired with another
or has a valid invite.

relevo changes no firewall. Where one is on, let the other machine in to the address and the
port that `invite` printed. With `ufw`, for a home network:

```
sudo ufw allow from 192.168.1.0/24 to any port 7433 proto tcp
```

Without it the join waits for a while and ends with `remote_unreachable`.

| Flag of `invite` | Default | Meaning |
| --- | --- | --- |
| `--address <host>[:<port>]` | the first private address, port 7433 | What the other machine connects to. |
| `--listen <address>:<port>` | the address it prints, and no other | What this machine listens on. `:7433` is every address. Give both when the other machine comes through a forwarded port or a host name. |

While a machine that joined is paired, `invite` without flags keeps the address. When you
move to another one, `invite` names the machines that still look for the old one: each has
to join again.

Every request but the two of a join has to be signed by a paired machine, and for this
machine. The key of a machine that is a client of `relevo serve` here opens nothing.

## What is exchanged

The daemon of the machine that joined connects to the one that invited, and both directions use
that connection, so only one of the two needs an address that the other can reach. A change is
on the other machine within about a second. Two machines that are each paired with a third one
get each other's changes through it.

| Exchanged | Stays on its machine |
| --- | --- |
| Settings, agents, and when each was edited | Secrets, and what `--local` sets |
| Bindings and chains, when they begin, end or are edited | The progress of a running round |
| Each closed round with its log and its files, as they were saved | Directories, processes and sessions |
| Limits of a provider, and which repositories relevo is for | Requests to a server, and its clients' rounds |

Text that a person or an agent wrote goes as it is, and can name a path. A machine only reads
the bindings of another one: see [Commands](commands.md) for `relevo status --all` and
`relevo show <machine>/<name>`. `relevo serve` takes no part in this.

A machine that cannot be reached is looked for again after a second, then less and less often,
down to once a minute. That is no error. What was cut goes on at the last change that was saved,
and a large file part way. `relevo status` and `relevo machine list` show for each paired machine
when the two last had the same, and how many changes are still to come or to send. They also say
what keeps two machines apart:

| It says | What to do |
| --- | --- |
| `upgrade <name>`, or `upgrade this machine` | The two speak different sync versions and exchange nothing. Update the one it names. |
| The clock of the other machine is ahead or behind | Set the clock that is wrong. Beyond five minutes nothing is exchanged, and `relevo doctor` tells from one minute on. |
| The other machine does not know this one any more | It was removed there, and has to [become a new one](#becoming-a-new-machine). If that machine has no other peer, it does not listen any more and looks as if it were away. |
| The data of the other machine is an old copy | See [Data that is an old copy](#data-that-is-an-old-copy), on that machine. |
| The exchange failed | Read the log of both daemons. It is tried again by itself. |

A saved file that is damaged or missing is fetched from a paired machine that has it. relevo
notes such a file when `relevo doctor` or the other machine asks for it. It looks for 256 of them
at a time: where more are lost, run `relevo doctor` again for others.

## Rounds from before the conversion

A server that was converted from an older relevo still has the rounds it ran, and so has a
machine that was one. After the machines are paired and have synced, run this on each:

```
relevo machine collect --all
```

It asks the servers in the settings, the machines that this one connects to, and this machine
itself. `relevo machine collect <name>` asks one. A machine that only connects to this one is
not asked: run the command there. The machine that sent a round takes it, and only a link
between the two bindings says which one that is, never a name. A round whose sender is unknown
goes to the machine that invited the others, as a binding off the live list whose id is the
server's with `K` and that machine's id behind it. The command says how many it left to another
machine, and why. When a machine that kept such rounds is removed, another one that invited all the
rest takes those that the server still has, and makes its own binding for them.

Nothing of either copy is lost:

| The two copies | What is kept |
| --- | --- |
| A file only one of them has | That file. |
| A file with the same contents | One file. |
| One file is the start of the other, or a part of it | The longer one under the name, the shorter one as `<name>.partial`. |
| Any other difference | This machine's under the name, the server's as `<name>.server-<server>`. |
| The log | This machine's, then the entries only the server has. |
| What is known of the round | This machine's, and the server's where this one has nothing. |

A file that still lies in the directory of a live binding keeps its name, also when it is the
shorter one.

The server is told that it may delete a round only when each paired machine has it too. So the
first run usually says that rounds wait for another machine. Run it again after the next sync.
It can be stopped and run again at any time. It exits 1 when a server could not be asked or a
round could not be taken, and does the rest. `upgrade relevo there` means that the server or
machine is too old for the question. A round with commits needs a clone of its repository here
that relevo has worked in, and the commits of a round that another client sent are not given out:
the command names such a round and leaves it.

## When a join is refused

| It says | What to do |
| --- | --- |
| Both machines have the same name | `relevo machine rename <name>` on one of them. |
| Both machines have the same id | One state directory is a copy of the other. Run `relevo machine renew --yes` on the copy and `relevo machine rename <name>` there, then `relevo machine invite` and the join again. While the other one lives, [do not remove the old id](#becoming-a-new-machine). |
| The two machines speak different sync versions | Update the one it names. |
| One machine already trusts a different one with this name | `relevo machine rename <name>` on one of the two, or `relevo machine remove <name>` on the machine that trusts the other one. |
| One machine removed the other, or knows its id with another key or its key with another id | `relevo machine renew` on the refused machine: see [Becoming a new machine](#becoming-a-new-machine). |
| The join has to start again | Run the same join command once more. |
| No invite is valid there | `relevo machine invite` on the other machine. |

**A machine that was wiped** comes back with another id and key. If it keeps its name, the
other machines refuse it until you run `relevo machine remove <name>` there.

**A machine that holds a copy of the other one's key**, such as one set up from the same
backup, makes the inviting machine take a new key, sign its list of changes again and ask
for the join once more. `relevo machine list` on the inviting machine then prints the
`relevo serve enroll` command to run on each server in its settings, until
`relevo config server list` has seen that server answer. The key before stays stored as the
secret `client.key.old`. The inviting machine takes no new key once it was ever paired, or
while a server works on a round of it: end the round first, or run
`relevo config secret rm client.key` on the joining machine, if that one was never paired.

## Taking a machine out

`relevo machine remove <name>` refuses the machine from the next request on, also on a
connection that is open. What it wrote stays. The other machines paired with this one are
told, so they refuse it too. It keeps its access to your servers until you run the
`relevo serve revoke` command that is printed for each.

Run the command again if it stopped half way. The removal is for good: neither the id nor
the key of the machine is taken again, by a new invite or otherwise. To pair it once more,
let it [become a new machine](#becoming-a-new-machine). What it did after the removal
reaches no other machine.

Another machine may have more of its changes than the one you removed it on. It keeps them,
and the others do not get them. `relevo doctor` there says so, with the `relevo machine remove`
command that passes them on.

## Data that is an old copy

When a backup of the state directory is put back, or two machines run from copies of one
directory, another machine can have changes of this one that this one has not. Its data is
then an old copy. The next comparison with a paired machine finds that before anything is
exchanged, and `relevo status`, the status line and `relevo doctor` say so. They say the
same where a paired machine's key is gone or is another one than its list of changes was
signed with, as when an old `private.db` was put back.

The data stays whole and usable: rounds, bindings, chains and settings work as before, and
nothing is changed or removed on either machine. Only the exchange with other machines
stops, in both directions, because the two histories cannot be put together. It goes on
when a comparison finds that this machine has every change of its own again, such as after
the newer data or the key was put back. A machine that made changes without its key does not
go on: no other machine can check them. Where nothing can be put back, let the machine
[become a new one](#becoming-a-new-machine).

When two other machines gave out different versions of one machine's changes, those who have
them stop exchanging that machine's changes with each other, say so once, and exchange
everything else. `relevo doctor` names the machine as long as that is so.

## One key for life

The other machines know this one by its id and its key together, and check all it ever wrote
with that key. Until the first pairing the key can be replaced, with
`relevo config secret set client.key` or `rm client.key`, and everything this machine wrote
is signed again with the new one. After a pairing both commands are refused, also once the
other machine was removed.

## Becoming a new machine

A machine that the others refuse for good comes back as another one, with a new id and key:

```
relevo machine renew
```

It works on an old copy, on a machine whose key is gone and on one that was removed. Where
nothing is wrong, or where this machine does not know that it was removed, it changes
nothing without `--yes`. It refuses while a round, a chain or a check runs here, also one
of a client, and while another process has the data open: it names that one. It stops the
daemon by itself.

| What | Where it is afterwards |
| --- | --- |
| The machine-only settings and the secrets, and the clients of a server here | In the new machine. Its key, its certificate and its id are new. |
| The bindings, rounds, chains, shared settings and pairings | In `.stores.renewed-<time>` in the state directory, whose path is printed. Nothing removes it. |
| The worktrees and their branches | Where they were. |

The command prints what to run next:

1. On each server: `relevo serve enroll` for the new key.
2. **Only when no other computer still runs as the old machine:** `relevo machine remove <old id>`
   on one of the other machines, which until then refuse the new one if it has the same name.
   On each server `relevo serve revoke` for the old key, and `relevo serve reassign`, which
   gives the new machine the rounds that the server still has for the old one.
3. `relevo machine invite` on one of the other machines and the join here, as in
   [Pairing two machines](#pairing-two-machines).

When this data was a copy of a machine that is still in use, the old id and key are that
machine's. Leave out all of step 2: it would shut that one out for good and give away its
rounds. Run `relevo machine rename <name>` here instead, if both have the same name.

What no other machine had got from the old one is only in that folder. That holds also for
the rounds of a server here that its clients have not collected: the command counts them,
and no command gives them to the clients afterwards. Let the clients collect them first.

When the command is stopped half way, run it again. The machine is then either the old one
with all its data, or the new one, and the command says once more what it did. Until you run
it again, the files of the old one's open rounds and chains can be in `.stores/round-files`.

## What is stored

| What | Where |
| --- | --- |
| The invite with its code, until it is used or has run out | `private.db` |
| Each peer's address and fingerprint, and who connects to whom | `private.db` |
| When the last exchange with a peer was, what is left of it, and how far the peer said it has each list | `private.db` |
| Which lost files are looked for | `private.db` |
| This machine's key, its certificate and the certificate's key | `private.db`, as secrets |
| That this data is an old copy, and whose changes are not exchanged with whom | `private.db` |
| Each machine's id, name and public key, and when it was taken out | `shared.db` |

See [The database](database.md) for both files.
