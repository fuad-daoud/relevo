# MasterMind runbook: verify, merge, deploy

Maintainer runbook for relevo's own development; it names the maintainer's
machines and is not a guide to using relevo. How a MasterMind verifies a
builder's branch, merges it, and deploys relevo.
`CLAUDE.md` states the rules; this page states the steps. Prefer the `make`
target over a hand-rolled command when both appear.

## Temp space

Export this before test builds or send bundles:

```sh
export TMPDIR=$HOME/.cache/relevo-chains/tmp GOTMPDIR=$HOME/.cache/go-tmp
```

`/tmp` is a usrquota tmpfs on the laptop and on the home boxes, and parallel
builds fill it.

The state tmp root is now the default and needs no drop-in: every round and
check process gets its own directory under `<state root>/tmp`, and the daemon
sweeps the leftovers there on its ticks. Where such a drop-in is no longer
needed, remove it by hand (a `relevo-serve.service.d/tmpdir.conf`, for
example), because an inherited `TMPDIR` keeps pointing processes at a
directory the sweep never sees.
The `relevo-serve-tmp` and `relevo-serve-gotmp` directories live outside the
root and are never swept; clear them on the same schedule you always used.
This is an ops step, not code.

## Verifying a branch

- Static checks run locally: `make check-static` (gofmt over tracked and
  untracked Go files, `go vet`, golangci-lint, the comment/size/name guards,
  and a `go mod tidy` check).
- The default local gate is `make check-affected`: `make check-static`, then
  `go test -cover` over only the packages the change reaches, then
  `scripts/check-coverage-delta.sh`. That script tests each package whose own
  files changed once more at the base commit, on the same machine, and fails
  a drop of more than one point. It costs one extra test run of those packages,
  and it is the only coverage check off CI: the baseline file is CI's. CI is
  the judge.
- Run the merge gate on home-01, not the laptop, with the servers repo's
  `home/gate.sh`:
  `cd ~/projects/servers && ssh home bash -s -- <sha> [base] < home/gate.sh`.
  It runs `make check-affected` from a fresh clone at `<sha>`, as a transient
  unit in `relevo.slice` capped by `GATE_MEM` (default `4G`), with lint
  required, and it refuses to start beside a `.stores/shared.db-shm`. It runs one gate
  at a time. Killing the local `ssh` does not stop it; run
  `ssh home systemctl --user stop relevo-gate`.
- A gate that falls back to every package (a change to the Makefile, `go.mod`
  or a root path) fits the default cap: the whole run peaks at about 4 GB and
  takes about 15 minutes on home-01. `dbtest.Main` fails a package whose tests
  leave a database open, which is what kept `internal/relevo` past 10 GB.
- The full local run is optional -- the static checks, then `make check-test`
  and `make e2e`. `internal/relevo` under `-race` peaks at about 4.3 GB on its
  own.
- `make converge` makes 200 random runs of machines that exchange their changes.
  CI makes them for every PR; `go test` makes three. A failure prints the
  `-run` and `-seed` that repeat it.
- Mutation-test one of your own per PR: break the condition the change turns
  on and confirm a named test fails.
- `TestHelpJSONDocumentsTheSurface` is not selected by `-run Contract`.
  Regenerate its golden with
  `go test ./cmd/relevo -run TestHelpJSONDocumentsTheSurface -update`.
- Builders do not commit unless told to, and a close with uncommitted work
  halts instead of advancing. Check `git status` in the served worktree before
  trusting "done".

## Merging

- Before merging main into a branch, check
  `git diff HEAD...origin/main -- internal/db/schema/`. Expect semantic
  conflicts where main changed a signature the branch also touched. Resolve a
  `go.sum` conflict with `LC_ALL=C sort`.
- Main moves constantly because several sessions merge. Loop
  `gh pr update-branch`, then `gh pr checks <n> --watch` until every job
  passes, then `gh pr merge --match-head-commit`.
- A test that fails on main with no code cause is a flake: add it to a suite
  in `.github/workflows/flake-hunt.yml`, which runs each suite nightly with
  `-race -count=20` on ubuntu and macOS (`gh workflow run flake-hunt -f
  count=50` on demand), and fix the test rather than rerunning it green.

## Installing and deploying

- Only a tagged release is ever installed on the laptop, zen, contabo or a
  home box. A merge to main is not a deploy; the next release carries it. A
  branch, a main head or any other untagged build runs only in a sandbox.
- Testing a branch or main: `scripts/relevo-sandbox.sh` points the `XDG_*`
  and harness homes at a directory, needs no root, and
  [env-sandbox.md](env-sandbox.md) has the recipe. Separate Unix users are the
  stronger flow for UID-separation tests; create, list and destroy those with
  `scripts/relevo-dev-user.sh`, and see [dev-sandbox.md](dev-sandbox.md).
- Laptop: `relevo update --to vX.Y.Z` installs the checksum-verified release
  binary atomically; `--release` is needed once to replace a local build.
  `relevo version` must print the bare tag afterwards.
- zen: run the same `relevo update` over ssh (its shell is fish). zen runs no
  `relevo-serve`.
- A home box: download and verify the tag's linux archive as for contabo, then
  deploy it with `~/projects/servers/home/setup.fish <machine> deploy <binary>`.
  Serve reads config only at start, so a config change alone never lands
  without a `systemctl --user restart relevo-serve`.
- contabo: download the tag's linux archive from the GitHub release, verify it
  against `checksums.txt`, and deploy that binary with
  `~/projects/servers/contabo/srv.fish deploy relevo-serve <binary>`.
- Every relevo upgrade on contabo drains the pool: the provider compares the
  seeded binary's sha, so a new binary reads as new nodes and the old node
  rows drain. Expected after every upgrade, not a fault.
- Deploy only when no chain round runs on that server.

## The switch

The switch takes the two machines, the laptop and zen, and every server from v0.27.3 to the
release that keeps its data in [two databases of its own](database.md) and exchanges changes
[between the machines](machines.md) directly. `scripts/rehearse-switch.sh` goes through this
section and the next one on copies of the state directories, with the same commands in the
same order:

```sh
sh scripts/rehearse-switch.sh --new <relevo> --old <relevo-v0.27.3> <zen> <laptop> <server>...
```

The first two are the binaries and the others the copies, which are only read. It refuses the
state directory of the computer it runs on, a directory that is in use, and data whose
repositories are there, so run it in a container without them.

Five things differ. The script copies the binaries where you run `relevo update`, and starts
`relevo serve` where you deploy to the server. It leaves it to the conversion to stop a server,
which you stop yourself in step 4. And no v0.27.3 daemon runs on its two machines when they
convert, while on yours one does: the conversion stops it. All of its computers are on one host,
so it cannot find a firewall that is in the way.

Between the two sections the script also loses the laptop and pairs a new one in its place, as in
[Taking a machine out](machines.md#taking-a-machine-out). That is no part of the switch.

Before it begins, on every computer: no round, chain or check runs, and v0.27.3 has nothing
left to send to the other machine or to take from it. The conversion looks at both and
otherwise changes nothing and says what is in the way.

**No machine is wiped, removed or renewed before step 6 is done.** Until then a round can be on
one computer alone.

1. **Convert both machines.** On each, with the release's version:

   ```sh
   relevo update --to <version>
   relevo convert
   ```

   The daemon also converts by itself after the update, and `relevo convert` then says
   `nothing to convert`. Read `.stores/conversion.txt` in the state directory for what was
   left out or changed, and start every agent session that was open again.
2. **Give them names and pair them.** On zen, then on the laptop:

   ```sh
   relevo machine rename zen
   ```

   ```sh
   relevo machine rename laptop
   ```

   On zen, which the laptop can reach:

   ```sh
   relevo machine invite
   ```

   Run the `relevo machine join` command that it prints on the laptop. zen's firewall has to
   [let the laptop in](machines.md#where-a-machine-listens). Both machines have one
   key, so zen takes a new one and the join asks to be run once more: do so. Wait until
   `relevo machine list` on both says `synced` with nothing to come or to send.
3. **Collect what the machines keep.** On the laptop, then on zen:

   ```sh
   relevo machine collect --all
   ```

   zen ran a server once and still has the rounds of it. The servers answer `upgrade relevo
   there` or do not know zen's new key yet: that is right at this point.
4. **Convert each server**, also one that runs no rounds any more: only the server itself offers
   its old rounds, although cloud sync gave the machines a copy of many.

   Convert before you deploy. The first start of the release converts the data too, but that
   takes minutes, and the deploy to contabo puts the older binary back when the server does not
   answer within one. With the verified binary of the release on the server, run there:

   ```sh
   systemctl --user stop relevo-serve relevo
   install -m 755 <binary> ~/.local/bin/relevo.new
   mv -f ~/.local/bin/relevo.new ~/.local/bin/relevo
   relevo convert
   systemctl --user start relevo
   ```

   When `relevo convert` answers with a `relevo convert --state` command, run that one before
   you go on: the server has a state directory of its own. Then deploy the same binary as in
   [Installing and deploying](#installing-and-deploying), which starts the server.
5. **Enroll zen's new key.** `relevo machine list` on zen prints a
   `relevo serve enroll --label zen --key` command for each server. Run it there, with the
   same `--state` as above if there was one. Then check on both machines that every server
   answers `enrolled`:

   ```sh
   relevo config server list
   ```

6. **Collect until nothing waits.** On the laptop, then on zen:

   ```sh
   relevo machine collect --all
   relevo machine list
   ```

   Wait until the list says `synced`, and begin this step again until no line says `run this
   again after that`. A round whose commits have no clone here stays on
   its server and is named every time.

   Then run `relevo doctor` on both. While it says that a server ran rounds that were not
   collected, a machine that is paired later does not get those: wipe neither that server nor
   the other machine.

## Going back

Going back takes every computer to v0.27.3 and to the data it had on the day of its conversion.
The old databases were only read, so it needs no copy. What was done since then is not in them:
it stays in `.stores.aside-<time>` in the state directory, and `relevo` v0.27.3 does not read it.

All computers go back, or none: v0.27.3 exchanges nothing with a newer machine. On each one,
when no round runs there:

1. Stop what has the stores open: `relevo daemon stop`, or `systemctl --user stop relevo` where
   the unit runs the daemon, and on a server `systemctl --user stop relevo-serve`.
2. Take the stores out of use:

   ```sh
   relevo convert --set-aside
   ```

3. Install the older release before any other relevo command, which would convert the data
   again. On a server deploy the v0.27.3 binary instead.

   ```sh
   relevo update --to v0.27.3
   ```

4. Start the server again with `systemctl --user restart relevo-serve`, and every agent session
   that was open.
5. Check on both machines that every server answers `enrolled`, with the key that both had
   before, and that the bindings are there:

   ```sh
   relevo config server list
   relevo status --all --all-masterminds
   ```

The switch can be made again later, from its first step. The report of that conversion lists
the rounds that only the stores set aside have.

## Two weeks after the switch

Until then nothing of the older relevo is deleted. After that, **ask the owner first**, for each
line of the table. Going back is not possible any more once the first line is done.

| Where | What is deleted |
| --- | --- |
| The state directory of every computer | `relevo.db`, `relevo-local.db`, `relevo-sync.db`, each with the files beside it whose names begin with its own, `relevo.sock` and `turso-go/` |
| The same directory | `.stores.aside-<time>` and `.stores.failed-<time>`, if there are any and nothing in them is wanted |
| The state directory of every server | `serve/costs/k-history.json`, which nothing reads |
| The accounts of the owner | The Turso database, the R2 bucket, and their tokens |
| The repository | The branch `r2-log` |

`installation.json` and `.stores` stay: they are the machine and its data.

## Running chains

- Build big slices as `relevo chain --server home`, on this repository's agents
  (CONTRIBUTING.md, "Developing relevo with relevo").
- Gate each chain round with `relevo chain --gate 'make check-affected'`, and
  a single binding with the same `--gate` flag. relevo exports
  `RELEVO_BASE` (the bind's base) to a round and to its gate, so
  `--gate 'make check-affected'` tests only the affected packages on a served
  worktree too; `BASE=<sha>` still overrides.
- After a halt, send one manual round to the chain's builder with
  `relevo send --name <member> --file <prompt>` (`<member>` is the builder
  binding, `<prompt>` is the plan file), then
  `relevo chain --resume --name <chain>` reviews that round instead of
  re-running the halted step.
- Fetch a served head with `git fetch home:<served worktree> HEAD:refs/heads/X`.
  Served worktrees live at
  `/srv/data/relevo-serve/serve/bindings/*/.worktrees/<name>` on home and
  contabo.
- After a slice, bind a reviewer and a security reader locally on a detached
  worktree of the head (`--cwd`, seed under 4096 bytes). They catch what the
  builders did not.
- End plans for builders that skip gofmt with: "`gofmt -l` changed files,
  `make check-affected`, commit, then report".
- A change that only edits comments still changes meaning: a trimmed comment
  can drop the reason behind a rule, a consequence, or what a nil or empty
  value means. Read the whole diff before merging one. Chain reviewers and the
  builder's own audit passed every such loss in the comment pass, and the
  compiler and tests cannot see it.
- A lane that brings a package under a check (lint, comments, file size)
  deletes that package's exclusion or allow-list entry in its first plan, not
  its last. While the entry stands, the chain gate cannot see what is left, so
  the lane can report done with the package still failing.
- A gate shares `relevo.slice` with home's builders. `CPUWeight=50` keeps
  the builders ahead of it, so a gate is slower while rounds run there.
