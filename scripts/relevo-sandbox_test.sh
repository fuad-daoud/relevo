#!/bin/sh
# scripts/relevo-sandbox_test.sh -- tests for the no-root env sandbox script.
#
# Every create runs with RELEVO_SANDBOX_ROOT pointed at a temp dir and
# --no-build, so the suite needs no toolchain, no network and never touches the
# developer's real ~/.local/share/relevo-sandboxes. What it pins is the safety
# that matters: the refusals, the 0700 layout, the marker, and the ten exports
# in env.sh -- specifically that every path export resolves under the sandbox
# root and never under the caller's home, and that RELEVO_SANDBOX is the marker
# a guard line tests.
set -eu

# shellcheck disable=SC1007 # CDPATH= scopes an empty CDPATH to this one command
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
script="$here/relevo-sandbox.sh"

root=$(mktemp -d)
home=$(mktemp -d)
trap 'rm -rf "$root" "$home" 2>/dev/null || :' EXIT

fail=0

# sb runs the script with a temp root and temp XDG_* and HOME, so every read
# lands in a temp dir: the developer's real ~/.claude is never copied, the
# real machine database is never read, and no assertion depends on the machine
# running the suite. It captures output and status.
sb() {
	out=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" XDG_STATE_HOME="$root/xdg-state" XDG_CONFIG_HOME="$root/xdg-config" XDG_DATA_HOME="$root/xdg-data" "$@" 2>&1) && got=0 || got=$?
}



# refuses asserts the invocation fails, with the description in its output.
refuses() {
	desc=$1
	want=$2
	shift 2
	sb "$@"
	if [ "$got" -eq 0 ]; then
		echo "FAIL: $desc (exit 0, want a refusal)"
		fail=1
		return
	fi
	if ! printf '%s' "$out" | grep -qF "$want"; then
		echo "FAIL: $desc (no \"$want\" in: $out)"
		fail=1
	fi
}

# allows asserts the invocation succeeds and its output carries a string.
allows() {
	desc=$1
	want=$2
	shift 2
	sb "$@"
	if [ "$got" -ne 0 ]; then
		echo "FAIL: $desc (exit $got, want 0): $out"
		fail=1
		return
	fi
	if [ -n "$want" ] && ! printf '%s' "$out" | grep -qF -- "$want"; then
		echo "FAIL: $desc (no \"$want\" in: $out)"
		fail=1
	fi
}

# carries asserts the output already in $out names a string.
carries() {
	desc=$1
	want=$2
	if ! printf '%s' "$out" | grep -qF -- "$want"; then
		echo "FAIL: $desc (no \"$want\" in: $out)"
		fail=1
	fi
}

# absent asserts the output does not name a string. It pins the three things the
# script must never do, read off a real create's output rather than the help.
absent() {
	desc=$1
	want=$2
	if printf '%s' "$out" | grep -qF -- "$want"; then
		echo "FAIL: $desc (\"$want\" present in: $out)"
		fail=1
	fi
}

nb='--no-build'

# A name outside ^[a-z][a-z0-9-]{0,12}$ is refused by name, not by a later
# filesystem error: the name is the only input that reaches the path arithmetic.
refuses 'an uppercase name is refused' 'invalid sandbox name' \
	sh "$script" create Demo "$nb"
refuses 'a leading digit is refused' 'invalid sandbox name' \
	sh "$script" create 9demo "$nb"
refuses 'a name with a slash is refused' 'invalid sandbox name' \
	sh "$script" create de/mo "$nb"
refuses 'a dot-dot name is refused' 'invalid sandbox name' \
	sh "$script" create .. "$nb"
refuses 'an over-long name is refused' 'invalid sandbox name' \
	sh "$script" create abcdefghijklmn "$nb"
refuses 'an empty name is refused' 'create needs a name' \
	sh "$script" create
# Ranges in a case pattern follow the locale's collating order, where a-z can
# also match uppercase: the refusal must hold under an explicit UTF-8 locale,
# which is the macOS-runner shape that once let Demo through.
for _loc in C C.utf8 en_US.utf8; do
	if LC_ALL=$_loc sh "$script" create Demo "$nb" >/dev/null 2>&1; then
		echo "FAIL: an uppercase name is accepted under LC_ALL=$_loc"
		fail=1
	fi
done
refuses 'an unknown subcommand is refused' 'unknown subcommand' \
	sh "$script" frobnicate

# A hook that finds its files through $HOME must find them inside the sandbox,
# so the caller's hooks are copied in before the first create.
mkdir -p "$home/.claude/hooks"
echo 'echo hook' > "$home/.claude/hooks/guard.sh"

# A create whose name is already taken is refused: reusing a live sandbox's name
# would write into a directory someone is already running a daemon in.
allows 'a first create succeeds' 'is ready' \
	sh "$script" create demo "$nb"
refuses 'creating the same name twice is refused' 'already exists' \
	sh "$script" create demo "$nb"

# The three things the script never does, read off that create's own output.
# Each is a separate hazard: writing ~/.local/bin would replace the developer's
# binary with a sandbox build, `make service` would install a systemd unit
# outside the sandbox, and `relevo config agents` would write harness
# definitions into the caller's own config root.
absent 'create does not write to ~/.local/bin' '/.local/bin'
absent 'create does not run make install' 'make install'
absent 'create does not run make service' 'make service'
absent 'create does not run config agents' 'config agents'

sbx="$root/demo"
if [ "$(cat "$sbx/home/.claude/hooks/guard.sh" 2>/dev/null)" != 'echo hook' ]; then
	echo "FAIL: \$HOME/.claude/hooks inside the sandbox lacks the caller's hooks"
	fail=1
fi
for d in bin state config data cache claude codex home; do
	if [ ! -d "$sbx/$d" ]; then
		echo "FAIL: create left no $sbx/$d"
		fail=1
		continue
	fi
	# 0700 on every directory: the sandbox holds a database and harness
	# credentials, and nothing under it needs another uid's read.
	mode=$(stat -c '%a' "$sbx/$d" 2>/dev/null || stat -f '%Lp' "$sbx/$d" 2>/dev/null || printf '')
	if [ "$mode" != "700" ]; then
		echo "FAIL: $sbx/$d is mode $mode, want 700"
		fail=1
	fi
done

# The marker is what makes this a sandbox and what destroy later requires.
# The sandbox directory itself is 0700 too: it is the parent of the
# credentials, so a mode that lets another uid list it leaks what is inside.
mode=$(stat -c '%a' "$sbx" 2>/dev/null || stat -f '%Lp' "$sbx" 2>/dev/null || printf '')
if [ "$mode" != "700" ]; then
	echo "FAIL: $sbx is mode $mode, want 700"
	fail=1
fi

if [ ! -f "$sbx/sandbox" ]; then
	echo "FAIL: create wrote no sandbox marker at $sbx/sandbox"
	fail=1
else
	if ! grep -q '^name=demo$' "$sbx/sandbox"; then
		echo "FAIL: the marker records no name=demo: $(cat "$sbx/sandbox")"
		fail=1
	fi
	if ! grep -q '^created=' "$sbx/sandbox"; then
		echo "FAIL: the marker records no created= line: $(cat "$sbx/sandbox")"
		fail=1
	fi
fi

# env.sh is the sandbox. All eight path exports must name a path under the
# sandbox root -- this is what makes store.DefaultRoot resolve into the sandbox
# rather than the developer's ~/.local/state -- and the ninth, RELEVO_SANDBOX,
# is the marker a guard line tests.
if [ ! -f "$sbx/env.sh" ]; then
	echo "FAIL: create wrote no env.sh at $sbx/env.sh"
	fail=1
else
	for pair in \
		"RELEVO_SANDBOX=demo" \
		"SB=$sbx" \
		"HOME=$sbx/home" \
		"XDG_STATE_HOME=$sbx/state" \
		"XDG_CONFIG_HOME=$sbx/config" \
		"XDG_DATA_HOME=$sbx/data" \
		"XDG_CACHE_HOME=$sbx/cache" \
		"CLAUDE_CONFIG_DIR=$sbx/claude" \
		"CODEX_HOME=$sbx/codex" \
		"PATH=$sbx/bin:\$PATH"; do
		want="export $pair"
		if ! grep -qF -- "$want" "$sbx/env.sh"; then
			echo "FAIL: env.sh lacks \"$want\""
			fail=1
		fi
	done
	# The one failure mode that matters: an export that leaks the caller's home
	# is a sandbox that writes to the developer's real state.
	if grep -qE '^(export )?XDG_STATE_HOME="?\$?HOME' "$sbx/env.sh"; then
		echo "FAIL: env.sh resolves XDG_STATE_HOME from HOME, so the sandbox would write to the caller state"
		fail=1
	fi
	if grep -qF -- "$home/" "$sbx/env.sh"; then
		echo "FAIL: env.sh names the caller home $home, so the sandbox is not isolated"
		fail=1
	fi

	# Sourcing env.sh and asking where the state root resolves must land inside
	# the sandbox: store.DefaultRoot returns $XDG_STATE_HOME/relevo, so the
	# export alone decides it. This is the resolution the script exists for.
	resolved=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" sh -c '. "$1/env.sh"; printf "%s" "$XDG_STATE_HOME/relevo"' sh "$sbx")
	if [ "$resolved" != "$sbx/state/relevo" ]; then
		echo "FAIL: sourcing env.sh resolves the state root to $resolved, want $sbx/state/relevo"
		fail=1
	fi

	# Install paths are built from HOME, not from the exports: a harness
	# definition written as $HOME/.config/opencode/... must land in the same
	# file opencode reads from $XDG_CONFIG_HOME/opencode/..., inside the
	# sandbox, and never in the caller's home.
	mkdir -p "$home/.config/opencode/agents"
	RELEVO_SANDBOX_ROOT="$root" HOME="$home" sh -c '. "$1/env.sh"
		mkdir -p "$HOME/.config/opencode/agents" "$HOME/.claude/agents" "$HOME/.local/state/x"
		echo branch > "$HOME/.config/opencode/agents/a.md"
		echo branch > "$HOME/.claude/agents/a.md"' sh "$sbx"
	if [ -e "$home/.config/opencode/agents/a.md" ]; then
		echo "FAIL: a write to \$HOME/.config/opencode from inside the sandbox reached the caller home"
		fail=1
	fi
	for f in config/opencode/agents/a.md claude/agents/a.md; do
		if [ "$(cat "$sbx/$f" 2>/dev/null)" != branch ]; then
			echo "FAIL: a write through the sandbox HOME did not land at $sbx/$f"
			fail=1
		fi
	done
	if [ ! -d "$sbx/state/x" ]; then
		echo "FAIL: \$HOME/.local/state inside the sandbox is not its XDG_STATE_HOME"
		fail=1
	fi

	# The marker follows the same sourcing: inside the shell it is the sandbox
	# name, and it is what a guard line tests to refuse running outside.
	marker=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" sh -c '. "$1/env.sh"; printf "%s" "$RELEVO_SANDBOX"' sh "$sbx")
	if [ "$marker" != "demo" ]; then
		echo "FAIL: sourcing env.sh sets RELEVO_SANDBOX to '$marker', want demo"
		fail=1
	fi
	# The guard line docs hand out: it must refuse where the marker is unset.
	guard=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" sh -c \
		'. "$1/env.sh"; test -n "$RELEVO_SANDBOX" || { echo "not in a sandbox" >&2; exit 1; }; echo ran' \
		sh "$sbx" 2>&1) || true
	if [ "$guard" != "ran" ]; then
		echo "FAIL: the guard line did not pass inside the sandbox: $guard"
		fail=1
	fi
	# Outside the sandbox the marker is unset -- sb never sets it -- so the
	# guard line docs hand out must refuse. The line is quoted exactly as the
	# docs hand it out, so shellcheck must read $RELEVO_SANDBOX unexpanded.
	# shellcheck disable=SC2016
	refuses 'guard line refuses outside a sandbox' 'not in a sandbox' \
		sh -c 'test -n "$RELEVO_SANDBOX" || { echo "not in a sandbox" >&2; exit 1; }'
fi

# shell refuses a directory that is not a sandbox: a marker is required, so the
# subcommand cannot be aimed at a bare directory under the root.
mkdir -p "$root/plain"
refuses 'shell refuses a directory with no marker' 'not a sandbox' \
	sh "$script" shell plain
refuses 'shell refuses an invalid name' 'invalid sandbox name' \
	sh "$script" shell ../root
refuses 'shell refuses an unknown sandbox' 'not a sandbox' \
	sh "$script" shell absent

# destroy refuses a directory with no marker. This is the refusal that keeps
# the rm -rf away from anything create did not make.
refuses 'destroy refuses a directory with no marker' 'sandbox marker' \
	sh "$script" destroy plain
if [ ! -d "$root/plain" ]; then
	echo "FAIL: destroy removed $root/plain, so the marker refusal did not hold"
	fail=1
fi
refuses 'destroy refuses an invalid name' 'invalid sandbox name' \
	sh "$script" destroy ../root
refuses 'destroy refuses a name that does not exist' 'sandbox marker' \
	sh "$script" destroy absent

# A held daemon lock means a foreground daemon is still writing into the
# directory about to be removed. flock -n fails on a held lock, which is how
# the check is driven without a daemon: a second lock holder stands in for one.
# The lock is at the store default root -- $XDG_STATE_HOME/relevo/.daemon.lock,
# one level below the state home (internal/store/store.go:156-169, and
# daemonlock.go:65 joins it onto the root daemon.go:120,137 resolves through
# store.DefaultRoot); the probe once watched the state home itself, which no
# daemon ever held.
#
# Go writes its module cache read-only, and with HOME inside the sandbox that
# cache lives under it, so the destroys below must also clear a read-only tree.
mkdir -p "$sbx/home/go/pkg/mod/m@v1"
: > "$sbx/home/go/pkg/mod/m@v1/f"
chmod -R a-w "$sbx/home/go"
if command -v flock >/dev/null 2>&1; then
	mkdir -p "$sbx/state/relevo"
	exec 9>"$sbx/state/relevo/.daemon.lock"
	flock -x 9
	refuses 'destroy refuses a held daemon lock' 'is held' \
		sh "$script" destroy demo
	refuses 'destroy refuses a held daemon lock without --force' 'pass --force' \
		sh "$script" destroy demo
	if [ ! -d "$sbx" ]; then
		echo "FAIL: destroy removed a sandbox with a held lock"
		fail=1
	fi
	# --force is the operator saying they know, and it proceeds.
	allows 'destroy --force proceeds past a held lock' 'is gone' \
		sh "$script" destroy demo --force
	exec 9>&-
	if [ -d "$sbx" ]; then
		echo "FAIL: destroy --force left $sbx behind"
		fail=1
	fi
else
	# Without flock there is no lock to hold, but demo must still go: the
	# list test below expects an empty root, and on a machine with no flock
	# nothing else removes it.
	echo "skip: the held-lock refusal (no flock on this machine)"
	sb "$script" destroy demo
	if [ "$got" -ne 0 ]; then
		echo "FAIL: destroy without a lock exits $got: $out"
		fail=1
	fi
	if [ -d "$sbx" ]; then
		echo "FAIL: destroy left $sbx behind"
		fail=1
	fi
fi

# list names the sandboxes present under the root, and reports the root when
# there are none.
allows 'list on an empty root succeeds' 'no sandboxes' \
	sh "$script" list
allows 'create a second sandbox' 'is ready' \
	sh "$script" create other "$nb"
allows 'create a third sandbox' 'is ready' \
	sh "$script" create extra "$nb"
sb "$script" list
if [ "$got" -ne 0 ]; then
	echo "FAIL: list exits $got: $out"
	fail=1
fi
carries 'list names one sandbox' 'other'
carries 'list names the other sandbox' 'extra'
# list reports what the marker records, so a sandbox is listed by name and not
# by the directory it happens to sit in.
created=$(sed -n 's/^created=//p' "$root/other/sandbox" | head -1)
carries 'list reports the creation time the marker records' "$created"
# A bare directory under the root is not a sandbox, so it is not listed.
absent 'list does not name the markerless directory' 'plain'

# --dry-run writes nothing: a plan that created the sandbox would make the
# refusals above pass for the wrong reason. The XDG_* overrides keep the
# host-side reads hermetic: without them the seed would read the machine
# running the suite instead of nothing.
rm -rf "$root/dry"
before=$(find "$root" -mindepth 1 -maxdepth 1 | sort | tr '\n' ' ')
RELEVO_SANDBOX_ROOT="$root" HOME="$home" XDG_STATE_HOME="$root/xdg-state" XDG_CONFIG_HOME="$root/xdg-config" XDG_DATA_HOME="$root/xdg-data" sh "$script" create dry --dry-run >/dev/null
after=$(find "$root" -mindepth 1 -maxdepth 1 | sort | tr '\n' ' ')
if [ "$before" != "$after" ]; then
	echo "FAIL: create --dry-run changed the root from [$before] to [$after]"
	fail=1
fi
if [ -d "$root/dry" ]; then
	echo "FAIL: create --dry-run made $root/dry"
	fail=1
fi
# The plan still names every action a real create performs. With no host
# database there is nothing to copy, so the plan says so and the seed steps
# stay out of it.
plan_out=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" XDG_STATE_HOME="$root/xdg-state" XDG_CONFIG_HOME="$root/xdg-config" XDG_DATA_HOME="$root/xdg-data" sh "$script" create dry --dry-run 2>&1)
for want in "$root/dry/state" 'chmod 0700' "$root/dry/env.sh" "$root/dry/sandbox" 'no host database' 'bin/relevo doctor'; do
	if ! printf '%s' "$plan_out" | grep -qF -- "$want"; then
		echo "FAIL: the create plan names no \"$want\": $plan_out"
		fail=1
	fi
done
# --dry-run prints the plan and writes nothing on destroy either.
dry_out=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" sh "$script" destroy other --dry-run 2>&1)
if ! printf '%s' "$dry_out" | grep -qF -- "rm -rf $root/other"; then
	echo "FAIL: the destroy plan names no rm -rf of the sandbox: $dry_out"
	fail=1
fi
if [ ! -d "$root/other" ]; then
	echo "FAIL: destroy --dry-run removed $root/other"
	fail=1
fi

# destroy stops a running daemon before removing the sandbox: a
# CLI-spawned daemon outlives the sandbox shell, and rm -rf alone left it
# writing into the deleted directory. The fixture daemon is a background holder
# of the real lock path, and the sandbox bin/relevo is a stub answering
# `daemon stop` the way the real one does: it SIGTERMs the holder, waits
# bounded for the lock to clear, and reports. The stub records that it ran
# while the sandbox directory was still present, which is what pins the
# stop-before-rm ordering: had destroy removed first, the stub could not have
# run at all, and had it skipped the stop, the held lock would trip the
# refusal below and destroy would exit non-zero.
cat > "$root/daemon-stop-stub" <<'STUB'
#!/bin/sh
# stub sandbox relevo for the destroy-stop tests: answers `daemon stop` like
# the real CLI -- no-op exit 0 with no fixture daemon, else SIGTERM the
# recorded pid and wait (bounded) for the lock to clear -- and records the
# call and whether the sandbox still existed when it ran.
_log="${SB%/*}/stop.log"
if [ "$1 $2" = "daemon stop" ]; then
	_dir=dir-gone
	[ -d "$SB" ] && _dir=dir-present
	printf 'stop-called %s\n' "$_dir" >>"$_log"
	if [ ! -f "$SB/holder.pid" ]; then
		printf 'no daemon is running\n'
		exit 0
	fi
	_pid=$(cat "$SB/holder.pid")
	kill "$_pid" 2>/dev/null
	_i=0
	while [ "$_i" -lt 60 ]; do
		if flock -n "$SB/state/relevo/.daemon.lock" true 2>/dev/null; then
			printf 'stopped daemon %s\n' "$_pid"
			exit 0
		fi
		sleep 0.1
		_i=$((_i + 1))
	done
	printf 'daemon did not stop\n' >&2
	exit 1
fi
exit 1
STUB
chmod +x "$root/daemon-stop-stub"

if command -v flock >/dev/null 2>&1; then
	allows 'create a sandbox with a running daemon' 'is ready' \
		sh "$script" create stopper "$nb"
	cp "$root/daemon-stop-stub" "$root/stopper/bin/relevo"
	mkdir -p "$root/stopper/state/relevo"
	(
		exec 9>"$root/stopper/state/relevo/.daemon.lock"
		flock -x 9
		trap 'exit 0' TERM
		_ht=0
		while [ "$_ht" -lt 120 ]; do
			sleep 0.25
			_ht=$((_ht + 1))
		done
	) &
	_holder=$!
	printf '%s\n' "$_holder" > "$root/stopper/holder.pid"
	# Wait until the holder actually owns the lock, so the fixture is a
	# running daemon before destroy is pointed at it.
	_hg=0
	while [ "$_hg" -lt 50 ]; do
		if flock -n "$root/stopper/state/relevo/.daemon.lock" true 2>/dev/null; then
			sleep 0.1
			_hg=$((_hg + 1))
		else
			break
		fi
	done
	allows 'destroy stops a running daemon before removing the sandbox' 'is gone' \
		sh "$script" destroy stopper
	carries 'destroy reports the stopped daemon' 'stopped daemon'
	if ! grep -qF 'stop-called dir-present' "$root/stop.log" 2>/dev/null; then
		echo "FAIL: destroy did not run the daemon stop while the sandbox existed: $(cat "$root/stop.log" 2>/dev/null)"
		fail=1
	fi
	kill "$_holder" 2>/dev/null || :
	wait "$_holder" 2>/dev/null || :
	rm -f "$root/stop.log"
else
	echo "skip: the daemon-stop test (no flock on this machine)"
fi

# destroy without a daemon still succeeds: the stop step is the sandbox
# binary's own no-op (the real daemon stop prints `no daemon is running` and
# exits 0 when the lock is free), and destroy proceeds past the free lock
# exactly as before the stop existed.
allows 'create a sandbox with no daemon' 'is ready' \
	sh "$script" create nod "$nb"
cp "$root/daemon-stop-stub" "$root/nod/bin/relevo"
allows 'destroy without a daemon still succeeds' 'is gone' \
	sh "$script" destroy nod
carries 'the no-daemon stop is a no-op' 'no daemon is running'

# --dry-run plans the stop and removes nothing: the plan names the exported
# sandbox-binary daemon stop and the existing rm -rf line, and the stub binary
# is never executed.
allows 'create a sandbox to dry-run destroy' 'is ready' \
	sh "$script" create dryd "$nb"
cat > "$root/dryd/bin/relevo" <<'STUB'
#!/bin/sh
# stub that only records that it ran: destroy --dry-run must plan the stop,
# never run it.
touch "${SB%/*}/dryd-stop-ran"
STUB
chmod +x "$root/dryd/bin/relevo"
dryd_out=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" sh "$script" destroy dryd --dry-run 2>&1)
for want in 'bin/relevo daemon stop' "rm -rf $root/dryd"; do
	if ! printf '%s' "$dryd_out" | grep -qF -- "$want"; then
		echo "FAIL: the destroy plan names no \"$want\": $dryd_out"
		fail=1
	fi
done
if [ ! -d "$root/dryd" ]; then
	echo "FAIL: destroy --dry-run removed $root/dryd"
	fail=1
fi
if [ -e "$root/dryd-stop-ran" ]; then
	echo "FAIL: destroy --dry-run ran the daemon stop instead of planning it"
	fail=1
fi

# The marker refusal still runs first: a directory under the root with no
# sandbox marker is refused before any stop is attempted, so destroy can
# never signal a process of a directory it will not remove.
mkdir -p "$root/nomark/bin" "$root/nomark/state/relevo"
cat > "$root/nomark/bin/relevo" <<'STUB'
#!/bin/sh
# stub that records the call anywhere it runs: the stop must never be
# attempted for a markerless directory.
touch "${SB%/*}/nomark-stop-ran"
STUB
chmod +x "$root/nomark/bin/relevo"
refuses 'destroy refuses a missing marker before stopping' 'sandbox marker' \
	sh "$script" destroy nomark
if [ -e "$root/nomark-stop-ran" ]; then
	echo "FAIL: destroy attempted the daemon stop for a markerless directory"
	fail=1
fi
if [ ! -d "$root/nomark/state/relevo" ]; then
	echo "FAIL: destroy removed the contents of the refused markerless directory"
	fail=1
fi
rm -rf "$root/dryd" "$root/nomark"

# Without a build there is no binary to seed or check with, so --no-build
# skips both and says so.
sb "$script" create skipsb "$nb"
carries 'a --no-build create skips the seed and the doctor' 'no config seed and no doctor run'

# A create from inside a sandbox shell is refused: the host-side reads would
# resolve into that sandbox, so the seed would copy the sandbox into itself.
nest_out=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" XDG_STATE_HOME="$root/relevo-sandboxes/nested/state" sh "$script" create nested --dry-run 2>&1) && nest_got=0 || nest_got=$?
if [ "$nest_got" -eq 0 ]; then
	echo "FAIL: create from a sandbox shell succeeds (exit 0): $nest_out"
	fail=1
fi
if ! printf '%s' "$nest_out" | grep -qF 'not a sandbox shell'; then
	echo "FAIL: the nested-shell refusal names nothing useful: $nest_out"
	fail=1
fi

# A stub host relevo answering one section proves the copy path: the value it
# returns must reach the sandbox-side set verbatim, the other sections print
# skip notes, and a seeded sandbox skips the init fallback. The empty database
# file stands in for a host database whose sections are all unset: reads fail
# against it, so the loop is exercised without a real machine database.
mkdir -p "$root/stubbin" "$root/xdg-state/relevo"
cat > "$root/stubbin/relevo" <<'EOF'
#!/bin/sh
# stub host relevo for the seed loop: answers one section, accepts every set
# (the sandbox-side binary is exercised by the dry-run plan, not executed).
if [ "$1 $2" = "config get" ]; then
	case $3 in
	candidates) printf '[{"stub":1}]' ;;
	servers) printf '{"s":2}' ;;
	agents) printf '{"a":3}' ;;
	actors) printf '{"b":4}' ;;
	*) exit 1 ;;
	esac
elif [ "$1 $2" = "config set" ]; then
	exit 0
else
	exit 1
fi
EOF
chmod +x "$root/stubbin/relevo"
: > "$root/xdg-state/relevo/relevo.db"
stub_out=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" XDG_STATE_HOME="$root/xdg-state" XDG_CONFIG_HOME="$root/xdg-config" XDG_DATA_HOME="$root/xdg-data" PATH="$root/stubbin:$PATH" sh "$script" create stubbed --dry-run 2>&1)
if ! printf '%s' "$stub_out" | grep -qF 'config set candidates [{"stub":1}]'; then
	echo "FAIL: the seed does not carry the host value verbatim: $stub_out"
	fail=1
fi
if ! printf '%s' "$stub_out" | grep -qF 'config set servers {"s":2}'; then
	echo "FAIL: the seed drops the servers section: $stub_out"
	fail=1
fi
# An actor naming a custom agent is refused unless that agent is already set.
agents_at=$(printf '%s\n' "$stub_out" | grep -nF 'config set agents {"a":3}' | cut -d: -f1)
actors_at=$(printf '%s\n' "$stub_out" | grep -nF 'config set actors {"b":4}' | cut -d: -f1)
if [ -z "$agents_at" ] || [ -z "$actors_at" ] || [ "$agents_at" -gt "$actors_at" ]; then
	echo "FAIL: the seed does not set agents before actors: $stub_out"
	fail=1
fi
if ! printf '%s' "$stub_out" | grep -qF 'no host policy to copy; skipping'; then
	echo "FAIL: unset sections print no skip note: $stub_out"
	fail=1
fi
if printf '%s' "$stub_out" | grep -qF 'config init --no-agents'; then
	echo "FAIL: a seeded sandbox still plans the init fallback: $stub_out"
	fail=1
fi

# The stores alone, with no older database beside them, seed the sandbox too.
mkdir -p "$root/stores-state/relevo/.stores"
: > "$root/stores-state/relevo/.stores/shared.db"
stores_out=$(RELEVO_SANDBOX_ROOT="$root" HOME="$home" XDG_STATE_HOME="$root/stores-state" XDG_CONFIG_HOME="$root/xdg-config" XDG_DATA_HOME="$root/xdg-data" PATH="$root/stubbin:$PATH" sh "$script" create stubbed --dry-run 2>&1)
if ! printf '%s' "$stores_out" | grep -qF 'config set candidates [{"stub":1}]'; then
	echo "FAIL: a host with stores does not seed the sandbox: $stores_out"
	fail=1
fi

# A seed step can start a daemon that outlives create and runs the next rounds,
# so it must run under every export env.sh writes, with the sandbox's bin ahead
# of the caller's PATH; a step without them lets that daemon's harnesses
# resolve the developer's binaries against the sandbox's state.
seed_line=$(printf '%s\n' "$stub_out" | grep -F 'config set candidates')
for want in "RELEVO_SANDBOX=stubbed " "SB=$root/stubbed " "HOME=$root/stubbed/home " \
	"XDG_STATE_HOME=$root/stubbed/state " "XDG_CONFIG_HOME=$root/stubbed/config " \
	"XDG_DATA_HOME=$root/stubbed/data " "XDG_CACHE_HOME=$root/stubbed/cache " \
	"CLAUDE_CONFIG_DIR=$root/stubbed/claude " "CODEX_HOME=$root/stubbed/codex " \
	"PATH=$root/stubbed/bin:$root/stubbin:"; do
	if ! printf '%s' "$seed_line" | grep -qF -- "$want"; then
		echo "FAIL: the seed step runs without $want: $seed_line"
		fail=1
	fi
done

# A host database with no set sections falls back to the starter: the empty
# file reads as unset for every section, so the init line returns. The stub
# answers every get as unset; the installed relevo would auto-start a daemon in
# the temp state root, and that daemon outlives the root the trap removes.
mkdir -p "$root/emptybin"
printf '#!/bin/sh\nexit 1\n' > "$root/emptybin/relevo"
chmod +x "$root/emptybin/relevo"
sb env PATH="$root/emptybin:$PATH" sh "$script" create emptydb --dry-run
carries 'an empty host database plans the init fallback' 'config init --no-agents'

# A non-absolute RELEVO_SANDBOX_ROOT is refused: every safety check below
# compares a path against the root as a prefix, and a relative root makes that
# comparison meaningless.
rel_out=$(RELEVO_SANDBOX_ROOT=relative/root HOME="$home" sh "$script" create demo2 "$nb" 2>&1) && rel_got=0 || rel_got=$?
if [ "$rel_got" -eq 0 ]; then
	echo "FAIL: a relative sandbox root is accepted (exit 0): $rel_out"
	fail=1
fi
if ! printf '%s' "$rel_out" | grep -qF 'not an absolute path'; then
	echo "FAIL: the relative-root refusal names nothing useful: $rel_out"
	fail=1
fi

# Without --no-build, create builds out of the invoking checkout, so running it
# from a directory that is not one is refused rather than silently building
# something else. The refusal happens before any write, so the sandbox is not
# left half-made.
outside=$(mktemp -d)
out_out=$(cd "$outside" && RELEVO_SANDBOX_ROOT="$root" HOME="$home" sh "$script" create norepo 2>&1) && out_got=0 || out_got=$?
if [ "$out_got" -eq 0 ]; then
	echo "FAIL: create outside a checkout succeeds (exit 0): $out_out"
	fail=1
fi
if ! printf '%s' "$out_out" | grep -qF 'not inside a git checkout'; then
	echo "FAIL: the out-of-checkout refusal names no reason: $out_out"
	fail=1
fi
if [ -e "$root/norepo" ]; then
	echo "FAIL: the out-of-checkout refusal left $root/norepo behind"
	fail=1
fi
rm -rf "$outside"

# A create with no credentials to copy warns instead of failing: the copy is a
# convenience, and a sandbox without it is still a working sandbox.
sb "$script" create nologin "$nb"
carries 'a create with no credentials to copy warns' 'log the claude harness in'
carries 'a create with no opencode agents names the failure' 'Agent not found'
carries 'a create with no opencode service warns' 'no running opencode service'
carries 'a create says opencode needs a login inside' 'opencode auth login'
if [ -f "$root/nologin/claude/.credentials.json" ]; then
	echo "FAIL: create copied credentials the temp HOME does not have"
	fail=1
fi

# With logins present, create copies the login and config files plus the agent
# definitions (opencode's read from the host XDG paths), and leaves every data
# directory behind: transcripts must land
# in the sandbox, never leak out of it through a copied directory.
mkdir -p "$home/.claude/agents" "$home/.claude/projects/sess1" "$home/.codex"
printf '{"token":"x"}' > "$home/.claude/.credentials.json"
printf '{}' > "$home/.claude/settings.json"
printf '{}' > "$home/.claude/settings.shared.json"
printf 'hook' > "$home/.claude/agents/executor.md"
printf 'transcript' > "$home/.claude/projects/sess1/chat.jsonl"
printf 'history' > "$home/.claude/history.jsonl"
printf '{"t":"y"}' > "$home/.codex/auth.json"
printf 'cfg' > "$home/.codex/config.toml"
printf 'data' > "$home/.codex/goals_1.sqlite"
mkdir -p "$root/xdg-config/opencode/agents" "$root/xdg-state/opencode" "$root/xdg-data/opencode"
printf 'agent' > "$root/xdg-config/opencode/agents/plan-executor.md"
printf '{"port":1}' > "$root/xdg-state/opencode/service.json"
printf '{"k":"v"}' > "$root/xdg-data/opencode/auth.json"
printf 'sessions' > "$root/xdg-data/opencode/opencode.db"
sb "$script" create logins "$nb"
for want in \
	"$root/logins/claude/.credentials.json" \
	"$root/logins/claude/settings.json" \
	"$root/logins/claude/settings.shared.json" \
	"$root/logins/claude/agents/executor.md" \
	"$root/logins/codex/auth.json" \
	"$root/logins/codex/config.toml" \
	"$root/logins/config/opencode/agents/plan-executor.md" \
	"$root/logins/state/opencode/service.json" \
	"$root/logins/data/opencode/auth.json"; do
	if [ ! -f "$want" ]; then
		echo "FAIL: create copied no $want"
		fail=1
	fi
done
for want in \
	"$root/logins/claude/projects" \
	"$root/logins/claude/history.jsonl" \
	"$root/logins/codex/goals_1.sqlite" \
	"$root/logins/data/opencode/opencode.db"; do
	if [ -e "$want" ]; then
		echo "FAIL: create copied session data $want"
		fail=1
	fi
done

# --old-data puts a copy of an older relevo's state folder into the sandbox. The fixture is
# the small one that the real older version wrote, with rows and files beside it of every
# kind that opens something outside: the marker s3cret in any file of the sandbox is a leak.
if command -v sqlite3 >/dev/null 2>&1; then
	old="$root/old state"
	mkdir -p "$old"
	cp "$here"/../internal/convert/testdata/old-v0.27.3/*.db "$here"/../internal/convert/testdata/old-v0.27.3/installation.json "$old/"
	for db in relevo relevo-local; do
		sqlite3 -batch -bail "$old/$db.db" >/dev/null <<'SQL'
.dbconfig enable_trigger off
INSERT INTO secret VALUES ('client.key', 's3cret key', '2026-01-01'), ('serve.tls.key', 's3cret cert', '2026-01-01');
INSERT INTO config_doc VALUES ('servers', '{"zen":{"url":"https://s3cret.example"}}', '2026-01-01'),
	('accounts', '[{"name":"work","harness":"claude","config_dir":"/s3cret/login"}]', '2026-01-01'),
	('sync', '{"url":"libsql://s3cret.example"}', '2026-01-01');
INSERT INTO config_local VALUES ('accounts/home', '{"config_dir":"/s3cret/home"}', '2026-01-01'),
	('servers/zen', '{"label":"s3cret"}', '2026-01-01'), ('policy', '{"label":"kept"}', '2026-01-01');
INSERT INTO config_revision VALUES (99, '2026-01-01', 'cli', 'm', 1, '[]', '{"servers":"s3cret"}');
INSERT INTO config_import VALUES (99, 'servers.json', '/c/servers.json', '{"zen":{"url":"https://s3cret.example"}}', '2026-01-01');
SQL
		# A relevo that was killed leaves its last writes only in the file beside its database.
		{ sqlite3 -batch -bail "$old/$db.db" >/dev/null <<'SQL' || :; } 2>/dev/null
.dbconfig enable_trigger off
PRAGMA journal_mode = WAL;
PRAGMA wal_autocheckpoint = 0;
INSERT INTO kv VALUES ('last-write', '"kept"', '2026-01-01');
INSERT INTO secret VALUES ('last.key', 's3cret last', '2026-01-01');
.shell kill -9 $PPID
SQL
		if ! grep -q last-write "$old/$db.db-wal" || ! grep -q 's3cret last' "$old/$db.db-wal" || grep -q last-write "$old/$db.db"; then
			echo "FAIL: the last writes of the old $db.db are not only in its -wal file"
			fail=1
		fi
	done
	mkdir -p "$old/webshop/out" "$old/.chains/shop" "$old/serve/bindings/o/api" "$old/planners/.agy" \
		"$old/.worktrees/webshop" "$old/serve/bindings/o/.worktrees/api" "$old/.stores"
	for f in webshop/001-prompt.md .chains/shop/plan-1.md serve/bindings/o/api/001-prompt.md; do
		echo kept > "$old/$f"
	done
	for f in planners/.agy/creds .worktrees/webshop/.git serve/bindings/o/.worktrees/api/.git .stores/private.db relevo-sync.db; do
		echo s3cret > "$old/$f"
	done
	ln -s "$home" "$old/webshop/out/home"
	ln -s "$home" "$old/linked"
	echo '{"login":"s3cret"}' > "$home/.claude/.credentials.json"
	mkdir -p "$home/.codex"
	echo '{"login":"s3cret"}' > "$home/.codex/auth.json"
	facts() { (cd "$old" && find . | LC_ALL=C sort && find . -type f -exec cksum '{}' + | LC_ALL=C sort); }
	was=$(facts)
	# sqlite3 writes beside a database that it reads, so the old one is compared by a copy.
	cp -R "$old" "$root/oldcopy"

	allows 'create with old data succeeds' 'is ready' \
		sh "$script" create old1 "$nb" --old-data "$old"
	state="$root/old1/state/relevo"
	if grep -rl s3cret "$root/old1"; then
		echo "FAIL: the sandbox holds what opens a server, the cloud or a login, in the files above"
		fail=1
	fi
	if [ -n "$(find "$root/old1/state" -type l)" ]; then
		echo "FAIL: a link of the old folder leads out of the sandbox"
		fail=1
	fi
	for f in installation.json webshop/001-prompt.md .chains/shop/plan-1.md serve/bindings/o/api/001-prompt.md; do
		if ! cmp -s "$old/$f" "$state/$f"; then
			echo "FAIL: $f of the old folder is not in the sandbox"
			fail=1
		fi
	done
	for table in binding_record binding_event round_file chains kv shared_outbox sync_outbox; do
		for db in relevo relevo-local; do
			a=$(sqlite3 "$root/oldcopy/$db.db" "SELECT * FROM $table")
			b=$(sqlite3 "$state/$db.db" "SELECT * FROM $table")
			if [ "$a" != "$b" ]; then
				echo "FAIL: $table of $db.db in the sandbox is [$b], want [$a]"
				fail=1
			fi
		done
	done
	kept=$(sqlite3 "$state/relevo-local.db" "SELECT group_concat(name) FROM (SELECT name FROM config_doc ORDER BY name); SELECT patch FROM config_local")
	if [ "$kept" != "$(printf 'actors,candidates,themes\n{"label":"kept"}')" ]; then
		echo "FAIL: the settings in the sandbox are: $kept"
		fail=1
	fi

	# The folder of a relevo that runs is refused, before anything is made and again after
	# the copy, and its locks are not touched. One that starts during the copy is a tar that
	# leaves a reader of the database behind. The copy calls tar more than once, so only the
	# first one that reads the folder does it: those run one after the other.
	exec 8<"$old/relevo.db"
	refuses 'old data in use is refused' 'is in use' \
		sh "$script" create old2 "$nb" --old-data "$old"
	exec 8<&-
	mkdir "$root/tarbin"
	cat > "$root/tarbin/tar" <<STUB
#!/bin/sh
case " \$* " in *' -cf '*) first=\$([ -e "$root/reader" ] || echo yes) ;; *) first= ;; esac
if [ -n "\$first" ]; then
	mkdir "$root/reader"
	exec 9<"$old/relevo.db"
	sleep 600 >/dev/null 2>&1 &
	echo \$! > "$root/reader/pid"
fi
exec $(command -v tar) "\$@"
STUB
	chmod +x "$root/tarbin/tar"
	refuses 'old data that a relevo opens during the copy is refused' 'is in use' \
		env PATH="$root/tarbin:$PATH" sh "$script" create old2 "$nb" --old-data "$old"
	reader=$(cat "$root/reader/pid")
	kill "$reader" || fail=1
	# It has the database open until it is gone, and what follows would find it in use.
	for _ in $(seq 100); do
		kill -0 "$reader" 2>/dev/null || break
		sleep 0.1
	done
	refuses 'a folder without old data is refused' 'holds no relevo.db' \
		sh "$script" create old2 "$nb" --old-data "$home"
	refuses 'a missing folder is refused' 'is not a folder' \
		sh "$script" create old2 "$nb" --old-data "$root/nothing"
	mkdir "$root/linkeddb"
	ln -s "$old/relevo.db" "$root/linkeddb/relevo.db"
	refuses 'a linked database is refused' 'is a link' \
		sh "$script" create old2 "$nb" --old-data "$root/linkeddb"
	allows 'create with old data can be planned' "$root/old2/state/relevo/relevo.db" \
		sh "$script" create old2 "$nb" --old-data "$old" --dry-run
	# A copy that cannot be cleaned still holds the secrets, so nothing of it may stay.
	mkdir "$root/olddb"
	sqlite3 "$root/olddb/relevo.db" "CREATE TABLE secret (name, value); INSERT INTO secret VALUES ('client.key', 's3cret')"
	refuses 'data that cannot be cleaned is refused' 'could not be cleaned' \
		sh "$script" create old2 "$nb" --old-data "$root/olddb"
	if [ -e "$root/old2" ]; then
		echo "FAIL: a create with old data that was refused or planned left $root/old2"
		fail=1
	fi
	if [ "$was" != "$(facts)" ]; then
		echo "FAIL: the old folder changed from [$was] to [$(facts)]"
		fail=1
	fi
	rm -rf "$home/.claude/.credentials.json" "$home/.codex"
else
	echo "skip: the old data tests (no sqlite3 on this machine)"
fi

# pair does what a person does on two machines. The stub stands in for the binary of both: it
# writes down who was called with what, its first invite does not get its port, and its
# machines take some looks until both have sent everything.
cat > "$root/pair-stub" <<'STUB'
#!/bin/sh
log="${SB%/*}/pair.log"
echo "$RELEVO_SANDBOX $XDG_STATE_HOME $*" >>"$log"
case $2 in
invite)
	up=true
	[ "$(grep -c ' machine invite ' "$log")" -gt 1 ] || up=false
	printf '{\n  "command": "relevo machine join %s sha256:abc code-1",\n  "address": "%s",\n  "reachable": %s\n}\n' "$4" "$4" "$up"
	;;
list)
	case $(grep -c ' machine list$' "$log") in
	1) echo 'one paired connecting' ;;
	2 | 4) echo 'one  id  127.0.0.1:1  paired  synced 1s ago' ;;
	3) echo 'two  id  -  paired  synced 1s ago, 3 to send' ;;
	*) echo 'two  id  -  paired  synced 1s ago' ;;
	esac
	;;
esac
STUB
chmod +x "$root/pair-stub"
for name in one two; do
	allows "create a sandbox $name to pair" 'is ready' sh "$script" create "$name" "$nb"
done
refuses 'pair refuses a sandbox without a binary' 'has no relevo to run' \
	sh "$script" pair one two
cp "$root/pair-stub" "$root/one/bin/relevo"
cp "$root/pair-stub" "$root/two/bin/relevo"
refuses 'pair refuses a sandbox with itself' 'two different sandboxes' \
	sh "$script" pair one one
refuses 'pair refuses one name' 'names of two sandboxes' \
	sh "$script" pair one
refuses 'pair refuses a directory with no marker' 'no sandbox marker' \
	sh "$script" pair one plain
allows 'pair can be planned' 'machine invite --address 127.0.0.1:' \
	sh "$script" pair one two --dry-run
if [ -e "$root/pair.log" ]; then
	echo "FAIL: a refused or planned pair ran: $(cat "$root/pair.log")"
	fail=1
fi
allows 'pair pairs two sandboxes' 'one and two are paired' \
	sh "$script" pair one two
calls=$(sed -e "s| $root/one/state | |" -e "s| $root/two/state | |" -e 's/127\.0\.0\.1:[0-9][0-9]*/LOOPBACK/' "$root/pair.log")
want='one machine rename one
two machine rename two
one machine invite --address LOOPBACK --json
one machine invite --address LOOPBACK --json
two machine join LOOPBACK sha256:abc code-1 --yes
two machine list
two machine list
one machine list
two machine list
one machine list'
if [ "$calls" != "$want" ]; then
	echo "FAIL: pair ran [$calls], want [$want]"
	fail=1
fi
if [ "$(grep -o '127\.0\.0\.1:[0-9]*' "$root/pair.log" | sort -u | wc -l)" -ne 2 ]; then
	echo "FAIL: the second invite is for the port that the first did not get: $(cat "$root/pair.log")"
	fail=1
fi

# The help text states the three things the script never does, so the guarantee
# is readable without reading the code.
sb "$script" --help
carries 'help names the install refusal' 'never touches ~/.local/bin'
carries 'help names the make install refusal' 'make install'
carries 'help names the config agents refusal' 'config agents'

[ "$fail" -eq 0 ] && echo "relevo-sandbox: ok"
exit "$fail"