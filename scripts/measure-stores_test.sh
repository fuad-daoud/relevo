#!/bin/sh
# scripts/measure-stores_test.sh -- tests for the measuring script, with stub
# binaries in a made-up sandbox: no relevo is built or run.
set -eu

# shellcheck disable=SC1007 # CDPATH= scopes an empty CDPATH to this one command
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
script="$here/measure-stores.sh"

work=$(mktemp -d)
holder=
trap '[ -z "$holder" ] || kill "$holder" 2>/dev/null || :; rm -rf "$work" 2>/dev/null || :' EXIT
fail=0

sb="$work/sb"
mkdir -p "$sb/state/relevo/.stores"
: >"$sb/sandbox"
echo data >"$sb/state/relevo/.stores/shared.db"

# measure runs the script as a sandbox shell would, and captures output and
# status.
measure() {
	out=$(RELEVO_SANDBOX=t SB="$sb" XDG_STATE_HOME="$sb/state" STUB_LOG="$work/log" sh "$script" "$@" 2>&1) && got=0 || got=$?
}

# wants asserts the exit status and a string in the output.
wants() {
	desc=$1
	code=$2
	text=$3
	shift 3
	measure "$@"
	if [ "$got" -ne "$code" ] || ! printf '%s' "$out" | grep -qF -- "$text"; then
		echo "FAIL: $desc: exit $got, want $code and \"$text\" in: $out"
		fail=1
	fi
}

wants 'no binary' 2 'usage:'
wants 'an unknown option' 2 'unknown option --nope' --nope
wants 'an option with no value' 2 '--runs takes a whole number' --runs
wants 'a count that is no number' 2 "not 'x'" --idle x
wants 'no runs' 2 'at least 1' --runs 0 a=/bin/sh
wants 'a mastermind with no name' 2 '--mastermind takes a name' --mastermind

out=$(env -u RELEVO_SANDBOX SB="$sb" XDG_STATE_HOME="$sb/state" sh "$script" a=/bin/sh 2>&1) && got=0 || got=$?
if [ "$got" -ne 2 ] || ! printf '%s' "$out" | grep -qF 'not a sandbox'; then
	echo "FAIL: outside a sandbox: exit $got: $out"
	fail=1
fi
out=$(RELEVO_SANDBOX=t SB="$sb" XDG_STATE_HOME="$work/elsewhere" sh "$script" a=/bin/sh 2>&1) && got=0 || got=$?
if [ "$got" -ne 2 ] || ! printf '%s' "$out" | grep -qF 'not a sandbox'; then
	echo "FAIL: a sandbox whose state is elsewhere: exit $got: $out"
	fail=1
fi

# What follows runs the stubs, which needs what the script itself needs.
if [ ! -r /proc/self/stat ] || ! command -v flock >/dev/null 2>&1; then
	[ "$fail" -eq 0 ] && echo "measure-stores: ok (no /proc or flock; the runs are not tested)"
	exit "$fail"
fi

wants 'an argument with no name' 2 'is not NAME=BINARY' /bin/sh
wants 'a name with a slash' 2 'is not a name' a/b=/bin/sh
wants 'a long name' 2 'longer than 12' abcdefghijklm=/bin/sh
wants 'a name twice' 2 'given twice' a=/bin/sh a=/bin/sh
wants 'a relative binary' 2 'not an absolute path' a=relevo
wants 'a missing binary' 2 'is not a binary' "a=$work/none"

# The stub daemon holds the lock the way the real one does, and the stub verbs
# log the state they ran on.
cat >"$work/good" <<'STUB'
#!/bin/sh
root="$XDG_STATE_HOME/relevo"
case $1 in
daemon)
	echo "$$" >>"$STUB_LOG.pid"
	exec flock -F "$root/.daemon.lock" sleep 60
	;;
status) echo "$* $(cat "$root/.stores/shared.db")" >>"$STUB_LOG" ;;
machine)
	echo "${root#"$SB"/m*/} $*" >>"$STUB_LOG"
	case $2 in
	invite) printf 'Run this:\n\n  relevo machine join %s print code\n' "$4" ;;
	list) echo "second  id  -  paired  synced 0s ago" ;;
	esac
	;;
esac
STUB
printf '#!/bin/sh\necho no such luck\nexit 1\n' >"$work/dead"
cat >"$work/mute" <<'STUB'
#!/bin/sh
[ "$1" != daemon ] || exec flock -F "$XDG_STATE_HOME/relevo/.daemon.lock" sleep 60
echo verb broke
exit 3
STUB
chmod +x "$work/good" "$work/dead" "$work/mute"

# daemon_lives says whether any stub daemon of this test still runs.
daemon_lives() {
	while read -r p; do
		if kill -0 "$p" 2>/dev/null; then return 0; fi
	done <"$work/log.pid"
	return 1
}

wants 'one binary' 0 '(4 runs)' --runs 4 --idle 1 "good=$work/good"
for want in 'good ' 'relevo status --line ' 'relevo status  ' 'daemon, idle' 'cpu '; do
	if ! printf '%s' "$out" | grep -qF -- "$want"; then
		echo "FAIL: the table has no \"$want\": $out"
		fail=1
	fi
done
# Four timed runs and the one that is not, for each verb, all on the copied data.
if [ "$(grep -cFx 'status --line data' "$work/log")" -ne 5 ] || [ "$(grep -cFx 'status data' "$work/log")" -ne 5 ]; then
	echo "FAIL: the verbs ran: $(sort "$work/log" | uniq -c)"
	fail=1
fi

wants 'two binaries' 0 'other ' --runs 1 --idle 0 "good=$work/good" "other=$work/good"
if [ "$(wc -l <"$work/log.pid")" -ne 3 ] || daemon_lives; then
	echo "FAIL: a daemon outlived its run, or did not start"
	fail=1
fi

wants 'a paired one' 0 'the second, paired' --runs 1 --idle 1 --paired "good=$work/good"
for want in 'daemon, idle ' 'daemon, paired ' 'daemon, its peer away ' 'KB written'; do
	if ! printf '%s' "$out" | grep -qF -- "$want"; then
		echo "FAIL: the paired table has no \"$want\": $out"
		fail=1
	fi
done
if [ "$(printf '%s\n' "$out" | grep -c ' cpu ')" -ne 4 ] || ! grep -qE '^good/relevo machine join 127\.0\.0\.1:[0-9]+ print code --yes$' "$work/log"; then
	echo "FAIL: the pairing: $out $(cat "$work/log")"
	fail=1
fi
if daemon_lives; then
	echo "FAIL: a paired daemon outlived its run"
	fail=1
fi

: >"$work/log"
wants 'a mastermind' 0 'relevo status --line ' --runs 1 --idle 0 --mastermind 'the first' "good=$work/good"
if [ "$(grep -cFx 'status --line --mastermind the first data' "$work/log")" -ne 2 ] || [ "$(grep -cFx 'status --mastermind the first data' "$work/log")" -ne 2 ]; then
	echo "FAIL: the verbs ran without the mastermind: $(sort "$work/log" | uniq -c)"
	fail=1
fi

wants 'no idle watch' 0 'relevo status' --runs 1 --idle 0 "good=$work/good"
if printf '%s' "$out" | grep -qF 'idle'; then
	echo "FAIL: --idle 0 still watched the daemon: $out"
	fail=1
fi

wants 'a daemon that dies' 1 'no such luck' --runs 1 --idle 0 "dead=$work/dead"
wants 'a verb that fails' 1 'verb broke' --runs 1 --idle 0 "mute=$work/mute"

# A stop during the watch ends the script and its daemon at once, not when the
# watch is over.
: >"$work/table"
RELEVO_SANDBOX=t SB="$sb" XDG_STATE_HOME="$sb/state" STUB_LOG="$work/log" \
	sh "$script" --runs 1 --idle 40 "good=$work/good" >"$work/table" 2>&1 &
holder=$!
i=0
while ! grep -q 'relevo status  ' "$work/table" && [ "$i" -lt 100 ]; do
	sleep 0.1
	i=$((i + 1))
done
from=$(date +%s)
kill "$holder"
wait "$holder" 2>/dev/null && got=0 || got=$?
holder=
if [ "$got" -ne 1 ] || [ $(($(date +%s) - from)) -gt 20 ] || daemon_lives; then
	echo "FAIL: a stop during the watch: exit $got after $(($(date +%s) - from)) s: $(cat "$work/table")"
	fail=1
fi

if [ "$(ls -A "$sb")" != "$(printf 'sandbox\nstate')" ]; then
	echo "FAIL: something was left in the sandbox: $(ls -A "$sb")"
	fail=1
fi

flock -F "$sb/state/relevo/.daemon.lock" sleep 60 &
holder=$!
while flock -n "$sb/state/relevo/.daemon.lock" true; do sleep 0.1; done
wants 'a running sandbox daemon' 2 "daemon is running" --runs 1 --idle 0 "good=$work/good"

[ "$fail" -eq 0 ] && echo "measure-stores: ok"
exit "$fail"
