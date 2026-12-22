# Your machines

Two or more machines of one owner can be paired, so that each knows the others and takes
their word. This page covers how to pair them, how to rename one and take one out, and what
is stored for it. A paired machine is not a server: where a round runs on another host, see
[Remote builders](remote.md).

**A paired machine can decide what runs here.** The settings that machines share hold
commands and the instructions of the agents. Pair only machines you own.

Pairing is all there is for now: paired machines know and refuse each other as this page
says, and send each other no rounds and no settings yet.

## Commands

| Command | What it does |
| --- | --- |
| `relevo machine list [--json]` | This machine and the ones it knows: name, id, address and state. |
| `relevo machine invite [--address A] [--listen L] [--json]` | Lets one machine pair with this one, and prints the command to run there. |
| `relevo machine join <address>:<port> <fingerprint> [<code>] [--yes] [--json]` | Pairs this machine with the one that printed the command. |
| `relevo machine rename <name> [--json]` | Gives this machine another name. |
| `relevo machine remove <name or id> [--json]` | Stops trusting a machine, and prints what to run on each server. |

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

| Flag of `invite` | Default | Meaning |
| --- | --- | --- |
| `--address <host>[:<port>]` | the first private address, port 7433 | What the other machine connects to. |
| `--listen <address>:<port>` | the address it prints, and no other | What this machine listens on. `:7433` is every address. Give both when the other machine comes through a forwarded port or a host name. |

While a machine that joined is paired, `invite` without flags keeps the address. When you
move to another one, `invite` names the machines that still look for the old one: each has
to join again.

Every request but the two of a join has to be signed by a paired machine, and for this
machine. The key of a machine that is a client of `relevo serve` here opens nothing. A
paired machine is answered `not found` for now.

## When a join is refused

| It says | What to do |
| --- | --- |
| Both machines have the same name | `relevo machine rename <name>` on one of them. |
| Both machines have the same id | One state directory is a copy of the other. Start the copy with an empty state directory, then run `relevo machine invite` and the join again. |
| The two machines speak different sync versions | Update the one it names. |
| A different machine with this id, name or key is trusted already | `relevo machine remove <name>` on the machine that says so, then join again. |
| The join has to start again | Run the same join command once more. |
| No invite is valid there | `relevo machine invite` on the other machine. |

**A machine that was wiped** comes back with another id and key. If it keeps its name, the
other machines refuse it until you run `relevo machine remove <name>` there.

**A machine that holds a copy of the other one's key**, such as one set up from the same
backup, makes the inviting machine take a new key, sign its list of changes again and ask
for the join once more. `relevo machine list` on the inviting machine then prints the
`relevo serve enroll` command to run on each server in its settings, until
`relevo config server list` has seen that server answer. The old key stays stored as
the secret `client.key.old`. The inviting machine takes no new key once it was ever paired,
or while a server works on a round of it: end the round first, or run
`relevo config secret rm client.key` on the joining machine, which gives that one a new key.

## Taking a machine out

`relevo machine remove <name>` refuses the machine from the next request on, also on a
connection that is open. What it wrote stays. The other machines paired with this one are
told, so they refuse it too. It keeps its access to your servers until you run the
`relevo serve revoke` command that is printed for each.

Run the command again if it stopped half way. The machine can come back with a new invite.

## A new key after pairing

The other machines know this one by its key. After `relevo config secret set client.key` or
`rm client.key` on a paired machine they refuse it: run `relevo machine remove <name>` on
each of them and pair again.

## What is stored

| What | Where |
| --- | --- |
| The invite with its code, until it is used or has run out | `private.db` |
| Each peer's address and fingerprint, and who connects to whom | `private.db` |
| This machine's key, its certificate and the certificate's key | `private.db`, as secrets |
| Each machine's id, name and public key, and when it was taken out | `shared.db` |

See [The database](database.md) for both files.
