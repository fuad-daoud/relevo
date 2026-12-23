#!/bin/sh
# scripts/measure-stores.sh -- what a verb costs and what an idle daemon costs,
# for two or more relevo binaries over the same data.
#
# Usage: measure-stores.sh [--runs N] [--idle SECONDS] [--paired] [--mastermind NAME] NAME=BINARY...
#   --runs   timed runs of each verb (default 50)
#   --idle   how long the daemon is watched with nothing to do (default 3600;
#            0 skips it)
#   --paired watch it twice more: paired with a second machine, which is an empty
#            one on this computer and is watched as well, and after that one ended
#   --mastermind
#            whose bindings both verbs show. A sandbox resolves no session, and
#            without one status refuses to guess; relevo mastermind list names
#            them
#   NAME     what the binary is called in the output: lowercase letters and
#            digits, at most 12, because it is part of a socket path that an
#            older binary binds
#
# It runs inside a sandbox (scripts/relevo-sandbox.sh shell <name>) and refuses
# anywhere else: a binary under test writes to the database it opens. Each binary
# gets its own copy of the sandbox's state, so neither sees what the other wrote.
#
# A sandbox moves relevo's roots, not the absolute paths stored in a database. On
# a copy of real data the daemon still follows those to real worktrees and
# servers, so run it where they cannot be reached.
#
# Timings include starting the process, as a statusline or a person pays it.
# The daemon's CPU share is its own time plus that of the children it waited
# for, as a percentage of one core, and its writes are what it alone gave the disk.
# Linux only: it reads /proc.
#
# Exit: 0 with the table on stdout; 1 when a binary fails; 2 for usage and a
# refused precondition.
set -eu

prog=measure-stores
runs=50
idle=3600
mastermind=
paired=
pid=
other=
sleeper=
work=

refuse() { printf '%s: %s\n' "$prog" "$*" >&2; exit 2; }
die() { printf '%s: %s\n' "$prog" "$*" >&2; exit 1; }

number() {
	case $2 in
	'' | *[!0-9]*) refuse "$1 takes a whole number, not '$2'" ;;
	esac
}

# stop_daemons ends the daemons this script started, and no other.
stop_daemons() {
	for _pid in $pid $other; do
		kill "$_pid" 2>/dev/null || :
		wait "$_pid" 2>/dev/null || :
	done
	pid=
	other=
}

cleanup() {
	[ -z "$sleeper" ] || kill "$sleeper" 2>/dev/null || :
	stop_daemons
	[ -z "$work" ] || rm -rf "$work"
}

# relevo_in runs a binary over its own copy of the state.
relevo_in() {
	_state=$1
	shift
	XDG_STATE_HOME="$_state" "$@" </dev/null
}

# start_daemon starts the binary's daemon and returns once it holds its lock. A
# verb timed before that would pay for the daemon's start, or start its own. A
# binary that keeps its data otherwise converts the copy before it takes the
# lock, which takes minutes on a large one.
start_daemon() {
	_state=$1
	_bin=$2
	XDG_STATE_HOME="$_state" "$_bin" daemon </dev/null >"$_state/daemon.log" 2>&1 &
	pid=$!
	_i=0
	while flock -n "$_state/relevo/.daemon.lock" true 2>/dev/null; do
		kill -0 "$pid" 2>/dev/null || die "the daemon of $_bin exited: $(tail -n 3 "$_state/daemon.log")"
		[ "$_i" -lt 18000 ] || die "the daemon of $_bin did not take its lock within half an hour"
		sleep 0.1
		_i=$((_i + 1))
	done
}

# time_verb prints the median and the worst of the runs, in milliseconds.
time_verb() {
	_name=$1
	_state=$2
	shift 2
	_times="$_state/times"
	: >"$_times"
	# The first run settles the copy and fills the page cache, so it is not timed.
	relevo_in "$_state" "$@" ${mastermind:+--mastermind "$mastermind"} >"$_state/out" 2>&1 || die "$* failed: $(tail -n 3 "$_state/out")"
	_i=0
	while [ "$_i" -lt "$runs" ]; do
		_from=$(date +%s%N)
		relevo_in "$_state" "$@" ${mastermind:+--mastermind "$mastermind"} >"$_state/out" 2>&1 || die "$* failed: $(tail -n 3 "$_state/out")"
		_to=$(date +%s%N)
		echo $(((_to - _from) / 1000)) >>"$_times"
		_i=$((_i + 1))
	done
	shift
	sort -n "$_times" | awk -v name="$_name" -v verb="relevo $*" '
		{ t[NR] = $1 }
		END {
			m = NR % 2 ? t[(NR + 1) / 2] : (t[NR / 2] + t[NR / 2 + 1]) / 2
			printf "%-12s  %-20s  median %8.1f ms  worst %8.1f ms  (%d runs)\n", name, verb, m / 1000, t[NR] / 1000, NR
		}'
}

# used prints a daemon's CPU time in ticks, its reaped children's included, and the
# bytes it wrote. The process name is cut off first: it may hold spaces, which would
# shift the fields.
used() {
	_stat=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
	printf '%s ' "${_stat##*) }" | awk '{ printf "%d ", $12 + $13 + $14 + $15 }'
	awk '$1 == "write_bytes:" { print $2 }' "/proc/$1/io" 2>/dev/null
}

# watch_idle watches the daemon, and the other one while there is one.
watch_idle() {
	_name=$1
	_what=$2
	_log=$3
	_from=$(used "$pid") || die "the daemon of $_name is gone: $(tail -n 3 "$_log")"
	[ -z "$other" ] || _from2=$(used "$other") || die "the second daemon of $_name is gone"
	# In the background, because a shell runs a trap only once the command it
	# waits for is over: a stop would otherwise leave the daemon for an hour.
	sleep "$idle" &
	sleeper=$!
	wait "$sleeper"
	sleeper=
	_to=$(used "$pid") || die "the daemon of $_name ended while it was watched: $(tail -n 3 "$_log")"
	report_idle "$_name" "daemon, $_what" "$_from" "$_to"
	[ -n "$other" ] || return 0
	_to=$(used "$other") || die "the second daemon of $_name ended while it was watched"
	report_idle "$_name" "the second, $_what" "$_from2" "$_to"
}

report_idle() {
	echo "$3 $4" | awk -v name="$1" -v what="$2" -v hz="$(getconf CLK_TCK)" -v s="$idle" '{
		printf "%-12s  %-20s  cpu %.3f %%  (%.2f s in %d s)  %d KB written\n", name, what, 100 * ($3 - $1) / hz / s, ($3 - $1) / hz, s, ($4 - $2) / 1024
	}'
}

# watch_paired pairs the daemon with that of an empty state, watches both, and then the
# first alone, which goes on looking for the other one.
watch_paired() {
	_label=$1
	_one=$2
	_two="$_one/b"
	_relevo=$3
	_first=$pid
	mkdir -p "$_two/relevo"
	start_daemon "$_two" "$_relevo"
	other=$pid
	pid=$_first
	_at="127.0.0.1:$((20000 + $$ % 20000))"
	if ! relevo_in "$_two" "$_relevo" machine rename second >"$_two/out" 2>&1 ||
		! relevo_in "$_one" "$_relevo" machine rename first >"$_two/out" 2>&1 ||
		! relevo_in "$_two" "$_relevo" machine invite --address "$_at" >"$_two/out" 2>&1; then
		die "the second machine of $_label cannot invite: $(tail -n 3 "$_two/out")"
	fi
	# shellcheck disable=SC2046 # the words of the command are its arguments
	relevo_in "$_one" "$_relevo" $(sed -n 's/^ *relevo \(machine join .*\)/\1/p' "$_two/out") --yes >"$_one/out" 2>&1 ||
		die "the machines of $_label cannot pair: $(tail -n 3 "$_one/out")"
	_i=0
	until relevo_in "$_one" "$_relevo" machine list | grep -q 'synced .* ago$'; do
		[ "$_i" -lt 600 ] || die "the machines of $_label do not exchange: $(tail -n 3 "$_one/daemon.log")"
		sleep 0.5
		_i=$((_i + 1))
	done
	watch_idle "$_label" 'paired' "$_one/daemon.log"
	kill "$other" 2>/dev/null || :
	wait "$other" 2>/dev/null || :
	other=
	watch_idle "$_label" 'its peer away' "$_one/daemon.log"
}

while [ $# -gt 0 ]; do
	case $1 in
	--runs | --idle)
		[ $# -ge 2 ] || refuse "$1 takes a whole number"
		number "$1" "$2"
		if [ "$1" = --runs ]; then runs=$2; else idle=$2; fi
		shift 2
		;;
	--mastermind)
		[ $# -ge 2 ] && [ -n "$2" ] || refuse "--mastermind takes a name"
		mastermind=$2
		shift 2
		;;
	--paired)
		paired=1
		shift
		;;
	-*) refuse "unknown option $1" ;;
	*) break ;;
	esac
done
[ "$runs" -gt 0 ] || refuse "--runs must be at least 1"
[ $# -gt 0 ] || refuse "usage: measure-stores.sh [--runs N] [--idle SECONDS] [--paired] [--mastermind NAME] NAME=BINARY..."

[ -n "${RELEVO_SANDBOX:-}" ] && [ -n "${SB:-}" ] && [ -f "$SB/sandbox" ] && [ "${XDG_STATE_HOME:-}" = "$SB/state" ] ||
	refuse "this is not a sandbox; enter one with scripts/relevo-sandbox.sh shell <name>"
[ -r /proc/self/stat ] || refuse "this needs Linux's /proc"
command -v flock >/dev/null 2>&1 || refuse "this needs flock"

seen=' '
for arg in "$@"; do
	name=${arg%%=*}
	bin=${arg#*=}
	case $arg in
	*=*) ;;
	*) refuse "'$arg' is not NAME=BINARY" ;;
	esac
	case $name in
	'' | *[!abcdefghijklmnopqrstuvwxyz0123456789]*) refuse "'$name' is not a name of lowercase letters and digits" ;;
	esac
	[ "${#name}" -le 12 ] || refuse "'$name' is longer than 12 characters"
	case $seen in
	*" $name "*) refuse "'$name' is given twice" ;;
	esac
	seen="$seen$name "
	case $bin in
	/*) ;;
	*) refuse "'$bin' is not an absolute path" ;;
	esac
	[ -f "$bin" ] && [ -x "$bin" ] || refuse "'$bin' is not a binary"
done

[ -d "$SB/state/relevo" ] || refuse "$SB/state/relevo is missing; put the data there first"
# A copy taken under a writing daemon would not be one state.
if [ -e "$SB/state/relevo/.daemon.lock" ] && ! flock -n "$SB/state/relevo/.daemon.lock" true; then
	refuse "this sandbox's daemon is running; stop it with '$SB/bin/relevo daemon stop'"
fi

trap cleanup EXIT
trap 'exit 1' HUP INT TERM
work="$SB/m$$"
mkdir -m 0700 "$work"

for arg in "$@"; do
	name=${arg%%=*}
	bin=${arg#*=}
	state="$work/$name"
	mkdir "$state"
	cp -R "$SB/state/relevo" "$state/relevo"
	start_daemon "$state" "$bin"
	time_verb "$name" "$state" "$bin" status --line
	time_verb "$name" "$state" "$bin" status
	[ "$idle" -eq 0 ] || watch_idle "$name" idle "$state/daemon.log"
	[ -z "$paired" ] || [ "$idle" -eq 0 ] || watch_paired "$name" "$state" "$bin"
	stop_daemons
	rm -rf "$state"
done
