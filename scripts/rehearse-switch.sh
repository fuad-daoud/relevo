#!/bin/sh
# scripts/rehearse-switch.sh -- goes through "The switch" and "Going back" of docs/runbook.md
# with copies of the state folders that the older relevo has on each computer.
#
# Every computer is a home of its own in one new folder under $HOME, and they reach each other
# over 127.0.0.1. After each step rehearse-switch.py, which shares nothing with relevo, reads
# what every computer holds. The first step that lost or changed something ends the rehearsal.
# It does not see a change of these: most of a binding's document, the names of files, which
# mastermind a row names, the limits that hold now and the notes of the earlier ones, the
# latencies, what relevo notes for itself, and what a server's conversion does to files that are
# no round's, such as its repositories.
# docs/env-sandbox.md, "A whole switch", has the list.
#
# Three things are not as in the runbook: a copy of the binary is relevo update, a start of relevo
# serve is systemctl --user restart relevo-serve, and no older daemon runs on the two machines when
# they convert. It would note changes that nobody is here to take, and those stop a conversion. The
# older servers do run, and their conversion has to end them.
#
# The folders it is given are only read. On the way out, whatever the reason, it ends the
# processes that have their home in the new folder and removes that folder. A kill -9 is the
# exception: so run it where the processes end with it, as in a container.
#
# Usage:
#   rehearse-switch.sh --new <relevo> --old <relevo v0.27.3> <zen> <laptop> <server>...
#
# zen is the machine that is always on and laptop the one that is wiped. A server is named
# after its folder, or given as <name>=<folder>.
set -eu

usage='usage: rehearse-switch.sh --new <relevo> --old <relevo v0.27.3> <zen folder> <laptop folder> <server folder>...'
here=$(cd "$(dirname "$0")" && pwd -P)
work=
watcher=
parts=
step='before the first step'

die() {
	printf 'FAILED  %s: %s\n' "$step" "$*" >&2
	exit 1
}

# read_with is the reader. -I keeps what lies in the caller's folder out of it.
read_with() { python3 -I "$here/rehearse-switch.py" "$@"; }

leave() {
	_rc=$?
	set +e
	trap - EXIT
	trap '' HUP INT PIPE QUIT TERM
	# A part of a step that goes on would start more.
	for _p in $watcher $parts; do { kill "$_p" && wait "$_p"; } 2>/dev/null; done
	if [ -n "$work" ]; then
		read_with stop "$work" || _rc=1
		{ chmod -R u+w "$work" && rm -rf "${work:?}"; } || _rc=1
		[ ! -e "$work" ] || printf '%s is still there\n' "$work" >&2
	fi
	exit "$_rc"
}

tenths() { echo $(($(date +%s%N) / 100000000)); }

# begin names the step that everything until done_with belongs to.
begin() {
	step=$1
	_began=$(tenths)
}

# done_with ends a step. The reader looks five times a second which addresses are in use, so a
# connection that is shorter can escape it.
done_with() {
	kill -0 "$watcher" 2>/dev/null || die 'nobody watches the addresses'
	[ ! -s "$work/strange" ] || die "a relevo used another address: $(cat "$work/strange")"
	_took=$(($(tenths) - _began))
	printf 'ok %4d.%d s  %s: %s\n' $((_took / 10)) $((_took % 10)) "$step" "$*"
}

# as runs a command as one computer: nothing of the caller's environment reaches it, and the
# check for a new release goes to a port where nobody answers.
as() {
	_sb=$work/$1
	shift
	env -i "HOME=$_sb/home" "XDG_STATE_HOME=$_sb/state" "XDG_CONFIG_HOME=$_sb/config" \
		"XDG_DATA_HOME=$_sb/data" "XDG_CACHE_HOME=$_sb/cache" "CLAUDE_CONFIG_DIR=$_sb/claude" "CODEX_HOME=$_sb/codex" \
		"TMPDIR=$_sb/tmp" "PATH=$_sb/bin:/usr/bin:/bin" "RELEVO_RELEASE_API=http://127.0.0.1:$nobody/" "$@" </dev/null
}

# on is a command that has to work.
on() {
	_out=$work/$1.said
	as "$@" >"$_out" 2>&1 || die "$* exits $?: $(tail -n 5 "$_out")"
}

# each does the same for several computers at once: each <function> <computer>...
each() {
	_do=$1
	shift
	for _c in "$@"; do
		("$_do" "$_c") &
		parts="$parts $!"
	done
	_bad=0
	for _p in $parts; do wait "$_p" || _bad=1; done
	parts=
	[ "$_bad" -eq 0 ] || exit 1
}

# until_so asks again until a command says yes, for as long as copies of real data can take.
until_so() {
	_what=$1
	_end=$(($(date +%s) + 3600))
	shift
	until "$@"; do
		[ "$(date +%s)" -lt "$_end" ] || die "$_what does not come: $(tail -n 5 "$work"/*.said)"
		sleep 0.3
	done
}

state() { printf '%s/%s/state/relevo' "$work" "$1"; }

# holds writes what a computer holds to <computer>.<name>.
holds() { read_with facts "$(state "$1")" >"$work/$1.$2" || die "what $1 holds cannot be read"; }

# kept refuses when something of the first list is not in the second: kept <first> <second> <computer>
kept() {
	LC_ALL=C sort "$1" >"$2.first"
	LC_ALL=C sort "$2" | LC_ALL=C comm -23 "$2.first" - >"$2.lost"
	[ ! -s "$2.lost" ] || die "$3 lost $(wc -l <"$2.lost") of $(wc -l <"$1"), such as: $(head -n 3 "$2.lost")"
}

# nothing_lost compares what a computer holds with what it held after the step before.
nothing_lost() {
	holds "$1" now
	kept "$work/$1.held" "$work/$1.now" "$1"
	mv "$work/$1.now" "$work/$1.held"
}

# nothing_lost_by_pairing does the same for the two machines that now tell each other. Where
# they said different things, the one that counts holds on both.
nothing_lost_by_pairing() {
	for _c in zen laptop; do holds "$_c" now; done
	read_with paired "$work/zen.held" "$work/laptop.held" "$work/zen.now" "$work/laptop.now" >"$work/paired" 2>&1 || die "$(cat "$work/paired")"
	for _c in zen laptop; do mv "$work/$_c.now" "$work/$_c.held"; done
}

counts() {
	for _c in "$@"; do
		cut -d' ' -f1 "$work/$_c.held" | sort | uniq -c | awk -v who="$_c" '
			{ n[$2] = $1 }
			END { printf "%s %d bindings %d rounds %d events %d files; ", who, n["binding"], n["round"], n["event"], n["file"] }'
	done
}

listing() { find "$1" -printf '%P %y %s %m %T@ %C@ %l\n' | LC_ALL=C sort; }

# given is the folder that a computer's data came from.
given() { sed -n "s/^$1 //p" "$work/given"; }

# install puts a relevo on a computer, as relevo update does.
install() {
	mkdir -p "$work/$1/bin" "$work/$1/tmp"
	cp --remove-destination "$2" "$work/$1/bin/relevo"
	chmod 0700 "$work/$1/bin/relevo"
}

copy_of() {
	RELEVO_SANDBOX_ROOT=$work "$here/relevo-sandbox.sh" create "$1" --no-build --old-data "$(given "$1")" >"$work/$1.said" 2>&1 ||
		die "$(tail -n 2 "$work/$1.said")"
	install "$1" "$old"
}

# The copies have no keys and know no servers. v0.27.3 makes both for a computer of its own, and
# they are put into the copies: one key for the two machines, which cloud sync gave them, and one
# certificate for all servers.
make_keys() {
	mkdir -p "$work/keys/home"
	install keys "$old"
	on keys relevo serve init --host 127.0.0.1
	_print=$(as keys relevo serve fingerprint | grep -o 'sha256:[0-9a-f]*') || die 'v0.27.3 made no certificate'
	_key=$(as keys relevo config server key | grep '^ed25519 ') || die 'v0.27.3 made no key'
	on keys relevo serve enroll --label machines --key "$_key"
	_sets=
	for _s in $servers; do _sets="$_sets, \"$_s\": {\"url\": \"https://127.0.0.1:$(port_of "$_s")\", \"fingerprint\": \"$_print\"}"; done
	on keys relevo config set servers "{${_sets#, }}"
	end keys
}

# settle makes the copy one of a computer that always had its state here: it gets its keys, and
# what the data says of the folders of a server is true of the copy. A server deletes the
# repositories that no binding names. The triggers are off, or the older relevo would count each
# row as a change it still has to send.
settle() {
	case " $servers " in
	*" $1 "*) _give="INSERT OR REPLACE INTO secret SELECT * FROM k.secret WHERE name LIKE 'serve.tls.%';
		INSERT INTO kv SELECT * FROM k.kv WHERE key = 'serve.clients'
			ON CONFLICT(key) DO UPDATE SET value_json = json_insert(value_json, '\$[#]', json_extract(excluded.value_json, '\$[0]'));" ;;
	*) _give="INSERT OR REPLACE INTO secret SELECT * FROM k.secret WHERE name = 'client.key';
		INSERT OR REPLACE INTO config_doc SELECT * FROM k.config_doc WHERE name = 'servers';" ;;
	esac
	_folder="(SELECT json_extract(value_json, '\$.root') FROM kv WHERE key = 'serve.daemon')"
	sqlite3 -batch -bail "$(state "$1")/relevo-local.db" >"$work/$1.said" 2>&1 <<-SQL || die "$1 took no keys: $(cat "$work/$1.said")"
		.timeout 20000
		.dbconfig enable_trigger off
		ATTACH '$(state keys)/relevo-local.db' AS k;
		ATTACH '$(state "$1")/relevo.db' AS shared;
		BEGIN;
		$_give
		-- The history of the settings stays out of a copy, so this is the one there is.
		INSERT OR IGNORE INTO config_revision SELECT * FROM k.config_revision;
		UPDATE shared.binding_record SET record_json = replace(record_json, $_folder, '$(state "$1")/serve'), cwd = replace(cwd, $_folder, '$(state "$1")/serve')
			WHERE $_folder <> '';
		UPDATE kv SET value_json = json_set(value_json, '\$.root', '$(state "$1")/serve') WHERE key = 'serve.daemon';
		COMMIT;
		PRAGMA wal_checkpoint(TRUNCATE);
	SQL
	note_old "$1"
}

# note_old notes what a computer has while the older relevo does not run there.
note_old() {
	read_with was "$(state "$1")" >"$work/$1.held" || die "what $1 holds cannot be read"
	cp "$work/$1.held" "$work/$1.old"
	old_files "$1" >"$work/$1.files"
}

# stays is what the older relevo leaves alone while it runs. It writes some rows anew, and
# forgets a note of a limit after 30 days.
stays() { grep -v -e '^is ' -e '^availability_event ' "$1"; }

# note_again does it for a server once it is converted: it ran until just now and could write.
# What the conversion has read must be there still, or nobody can go back.
note_again() {
	LC_ALL=C sort "$work/$1.held" >"$work/$1.before"
	note_old "$1"
	holds "$1" now
	{
		stays "$work/$1.before"
		LC_ALL=C sort "$work/$1.now" | LC_ALL=C comm -12 "$work/$1.before" -
	} | LC_ALL=C sort -u >"$work/$1.known"
	kept "$work/$1.known" "$work/$1.held" "the older relevo of $1"
}

port_of() {
	_n=3
	for _p in $servers; do
		[ "$_p" != "$1" ] || break
		_n=$((_n + 1))
	done
	printf '%s' "$ports" | cut -d' ' -f$_n
}

# old_files are the files of the older relevo with their contents, without locks and logs and
# what the newer one keeps beside them. It writes a new name of the machine where the old one was.
old_files() {
	(
		cd "$(state "$1")"
		find . -type f ! -path './.stores*' ! -name '*.lock' ! -name '*.log' ! -name installation.json -exec sha256sum '{}' +
		sed 's/"label":"[^"]*"//' installation.json
	) | LC_ALL=C sort
}

convert() {
	install "$1" "$new"
	on "$1" relevo convert
	read_with stopped "$work/$1" || die "$1 is converted, and the older relevo goes on there"
	case " $servers " in *" $1 "*) note_again "$1" ;; esac
	nothing_lost "$1"
	read_with served "$(state "$1")" >"$work/$1.served" 2>"$work/$1.said" || die "$1: $(tail -n 3 "$work/$1.said")"
}

# pair lets a computer join zen, and waits until both have the same.
pair() {
	on zen relevo machine invite --address "127.0.0.1:$listen" --json
	grep -q '"reachable": *true' "$work/zen.said" || die "the daemon of zen does not listen: $(tail -n 5 "$(state zen)/daemon.log")"
	_join=$(sed -n 's/.*"command": *"relevo \(machine join [^"]*\)".*/\1/p' "$work/zen.said")
	# Where both have one key, zen takes a new one and the join has to be typed again.
	# shellcheck disable=SC2086 # the words of the command are its arguments
	as "$1" relevo $_join --yes >"$work/$1.said" 2>&1 ||
		{ grep -q 'run the same command once more' "$work/$1.said" && on "$1" relevo $_join --yes; } ||
		die "$1 cannot join: $(tail -n 3 "$work/$1.said")"
	same "$1"
}

synced() {
	as "$1" relevo machine list >"$work/$1.said" 2>&1 || return 1
	grep -q "^$2 .*synced .* ago\$" "$work/$1.said"
}

# same waits for the exchange, and compares every row that both machines should have. A daemon
# may write between the two reads, so only a difference that stays is one.
same() {
	until_so "the exchange of zen with $1" synced zen laptop
	until_so "the exchange of $1 with zen" synced "$1" zen
	_try=0
	until read_with same "$(state zen)" "$(state "$1")" >"$work/$1.apart" 2>&1; do
		_try=$((_try + 1))
		[ "$_try" -lt 8 ] || die "zen and $1 say they have the same and have not: $(cat "$work/$1.apart")"
		sleep 1
	done
}

# collect runs the command once on each machine. It exits 1 when a round could not be taken, and
# whether that may be is checked at the end.
collect() {
	: >"$work/reports"
	for _m in laptop zen; do
		as "$_m" relevo machine collect --all --json >"$work/$_m.said" 2>"$work/$_m.err" || [ $? -eq 1 ] ||
			die "$_m cannot collect: $(tail -n 3 "$work/$_m.err")"
		tr -d '\n' <"$work/$_m.said" >>"$work/reports"
		echo >>"$work/reports"
	done
	read_with asked "$work/reports" >"$work/asked" || die 'the reports of the collecting cannot be read'
	same laptop
}

all_collected() {
	collect
	! grep -q '^waiting' "$work/asked"
}

serve() { as "$1" relevo serve --listen "127.0.0.1:$(port_of "$1")" >"$work/$1.serve" 2>&1 & }

# answers tells whether every server knows the key of a machine.
answers() {
	as "$1" relevo config server list >"$work/$1.said" 2>&1 || :
	for _s in $servers; do
		grep "^$_s " "$work/$1.said" | grep -v 'not enrolled' | grep -q 'enrolled' || return 1
	done
}

# enroll gives every server the key that a machine printed last: machine list has a line for
# each server when the key is new, and config server key the key alone.
enroll() {
	for _s in $servers; do
		_key=$(sed -n "s/^  on $_s: relevo serve enroll --label $2 --key \"\(.*\)\"\$/\1/p;/^ed25519 /p" "$work/$1.said")
		[ -n "$_key" ] || die "$1 does not say what to run on $_s: $(cat "$work/$1.said")"
		on "$_s" relevo serve enroll --label "$2" --key "$_key"
	done
	until_so "an answer of every server to $1" answers "$1"
}

# end stops everything that runs on a computer.
end() { read_with stop "$work/$1" || die "a process of $1 does not end"; }

go_back() {
	on "$1" relevo daemon stop
	end "$1" # the server
	on "$1" relevo convert --set-aside
	install "$1" "$old"
	old_files "$1" >"$work/$1.now"
	kept "$work/$1.files" "$work/$1.now" "the older relevo of $1"
	# A server gives the commits of a round that it keeps a name of their own.
	_more=$(LC_ALL=C comm -13 "$work/$1.files" "$work/$1.now" | grep -v ' \./serve/repos/.*\.git/refs/relevo/') || :
	[ -z "$_more" ] || die "$1 has files beside the old ones: $(printf '%s\n' "$_more" | head -n 3)"
}

# stops_daemon tells whether a daemon that ran has ended. One with much data needs longer than a
# stop waits for it, and can end between two of them: the next one then finds none.
stops_daemon() {
	as "$1" relevo daemon stop >"$work/$1.said" 2>&1 || :
	if grep -q 'did not stop within' "$work/$1.said"; then : >"$work/$1.stopping"; fi
	grep -q '^stopped daemon' "$work/$1.said" ||
		{ [ -e "$work/$1.stopping" ] && grep -q '^no daemon is running' "$work/$1.said"; }
}

# old_again is v0.27.3 at work on its own data. A command of it starts the daemon.
old_again() {
	on "$1" relevo status --all --all-masterminds
	case $1 in zen | laptop) until_so "the older daemon of $1" stops_daemon "$1" ;; esac
	end "$1"
	holds "$1" held
	stays "$work/$1.old" >"$work/$1.known" # its files are those that it had, as go_back has seen
	kept "$work/$1.known" "$work/$1.held" "$1"
}

# convert_again is a conversion of data that was converted before. The older relevo wants to send
# what it noted since then, and here is nobody to send it to.
convert_again() {
	install "$1" "$new"
	as "$1" relevo convert --leave-unsent --json >"$work/$1.report" 2>"$work/$1.said" ||
		die "$1 does not convert again: $(tail -n 5 "$work/$1.said")"
	nothing_lost "$1"
	read_with aside "$(state "$1")" "$work/$1.report" >"$work/$1.aside" 2>&1 || die "$1: $(cat "$work/$1.aside")"
}

# give takes the folder of one computer, and refuses one that is in use on this computer.
give() {
	case $1 in *[!a-z0-9-]* | '' | [!a-z]* | caller | keys | next) die "a computer cannot be called '$1'; give it as <name>=<folder>" ;; esac
	case " $computers " in *" $1 "*) die "two computers are called $1; give one as <name>=<folder>" ;; esac
	_dir=$(cd "$2" 2>/dev/null && pwd -P) || die "$2 is not a folder"
	for _own in "${XDG_STATE_HOME:-$HOME/.local/state}/relevo" "$HOME/.local/state/relevo"; do
		_own=$(cd "$_own" 2>/dev/null && pwd -P) || continue
		case $_dir/ in "$_own"/*) die "$_dir is in the state folder of this computer's own relevo; give a copy" ;; esac
	done
	[ -f "$_dir/relevo.db" ] || die "$_dir holds no relevo.db, so it is not the state folder of an older relevo"
	# The daemons here would work in them.
	_clones=$(read_with clones "$_dir") || die "$_dir cannot be read"
	[ -z "$_clones" ] || die "the data of $1 names repositories that are on this computer, such as $(printf '%s\n' "$_clones" | head -n 1): rehearse where they are not, as in a container"
	computers="$computers $1"
	folders="$folders$1 $_dir
"
}

# Not every sh runs the EXIT trap for a signal that has none of its own.
trap leave EXIT
trap 'exit 130' INT
trap 'exit 131' QUIT
trap 'exit 141' PIPE
trap 'exit 143' HUP TERM
new='' old='' computers='' servers='' folders=''
[ -d /proc/self/fd ] || die 'this needs the /proc of Linux'
for _t in python3 sqlite3 sha256sum; do command -v "$_t" >/dev/null 2>&1 || die "this needs $_t"; done
while [ $# -gt 0 ]; do
	case $1 in
	--new | --old)
		{ [ $# -ge 2 ] && [ -x "$2" ]; } || die "$1 takes the path of a relevo"
		_at=$(cd "$(dirname "$2")" && pwd -P)/$(basename "$2")
		if [ "$1" = --new ]; then new=$_at; else old=$_at; fi
		shift 2
		;;
	-*) die "unknown option $1; $usage" ;;
	*) break ;;
	esac
done
{ [ -n "$new" ] && [ -n "$old" ] && [ $# -ge 3 ]; } || die "$usage"
work=$(mktemp -d "$HOME/.rehearsal.XXXXXX")
work=$(cd "$work" && pwd -P)
mkdir "$work/caller"
export TMPDIR="$work/caller"
give zen "$1"
give laptop "$2"
shift 2
for _a in "$@"; do
	_name=$(basename "$_a")
	case $_a in [a-z]*=*) _name=${_a%%=*} _a=${_a#*=} ;; esac
	give "$_name" "$_a"
	servers="$servers $_name"
done

# So everything that is started from here on is known by it, and reads no setting of the caller.
export HOME="$work/caller"
printf '%s' "$folders" >"$work/given"
for _c in $computers; do listing "$(given "$_c")" >"$work/$_c.given"; done
# shellcheck disable=SC2086 # the names are words, here and below
ports=$(read_with ports $(($(printf '%s\n' $servers | wc -l) + 2)))
nobody=${ports%% *}
listen=$(printf '%s' "$ports" | cut -d' ' -f2)
# shellcheck disable=SC2086 # the ports are words
python3 -I "$here/rehearse-switch.py" watch "$work" "$work/strange" $ports &
watcher=$!

begin 'copy the old data'
# shellcheck disable=SC2086
each copy_of $computers
make_keys
# shellcheck disable=SC2086
each settle $computers
for _c in $servers; do serve "$_c"; done
until_so 'an answer of every old server' answers keys
end keys
# shellcheck disable=SC2086
done_with "$(counts $computers)"

begin 'convert both machines'
each convert zen laptop
done_with "$(counts zen laptop)"

begin 'rename them and pair them'
on zen relevo machine rename zen
on laptop relevo machine rename laptop
pair laptop
# Both had one key, so zen has a new one and keeps the one before.
sed -i 's/^secret client.key /secret client.key.old /' "$work/zen.held"
nothing_lost_by_pairing
done_with "$(counts zen laptop)"

begin 'collect what the machines keep'
collect
nothing_lost zen
nothing_lost laptop
# The servers have the older relevo and do not know the question yet.
for _c in $servers; do
	[ "$(grep -c "^error $_c: " "$work/asked")" -eq 2 ] || die "$_c answers though it has no new relevo"
	sed -i "/^error $_c: /d" "$work/asked"
done
! grep '^error' "$work/asked" >&2 || die 'a machine could not be asked'
done_with "$(counts zen laptop)"

begin 'convert the servers and enroll the new key of zen'
# shellcheck disable=SC2086
each convert $servers
for _c in $servers; do serve "$_c"; done
on zen relevo machine list
enroll zen zen
until_so 'an answer of every server to laptop' answers laptop
# shellcheck disable=SC2086
done_with "$(counts $servers)"

begin 'collect until nothing waits'
until_so 'the end of the collecting' all_collected
! grep -q '^error' "$work/asked" || die "not every server could be asked: $(cat "$work/asked")"
nothing_lost zen
nothing_lost laptop
_held=
for _c in zen $servers; do _held="$_held $(state "$_c") $work/$_c.served"; done
# shellcheck disable=SC2086
_said=$(read_with collected "$(state zen)" "$(state laptop)" "$work/reports" $_held 2>&1) || die "$_said"
done_with "$(printf '%s' "$_said" | tr '\n' ';') $(counts zen laptop)"

begin 'lose the laptop and pair a new one'
end laptop
on zen relevo machine remove laptop --json
_revoke=$(sed -n 's/.*"relevo serve revoke \([^"]*\)".*/\1/p' "$work/zen.said" | head -n 1)
[ -n "$_revoke" ] || die 'zen does not say what to revoke'
for _c in $servers; do on "$_c" relevo serve revoke "$_revoke"; done
for _d in state config data cache claude codex home; do mkdir -p "$work/next/$_d"; done
install next "$new"
on next relevo machine rename laptop
pair next
on next relevo config server key
enroll next laptop
nothing_lost zen
holds next held
done_with "$(counts zen next)"

begin 'go back to v0.27.3 on every computer'
end next
# shellcheck disable=SC2086
each go_back $computers
for _c in $servers; do serve "$_c"; done
for _c in zen laptop; do until_so "an answer of every old server to $_c" answers "$_c"; done
# shellcheck disable=SC2086
each old_again $computers
# shellcheck disable=SC2086
done_with "$(counts $computers)"

begin 'convert every computer again'
# shellcheck disable=SC2086
each convert_again $computers
# shellcheck disable=SC2086
done_with "$(cat "$work"/*.aside | wc -l) rounds are only in what was set aside; $(counts $computers)"

begin 'look back'
for _c in $computers; do
	listing "$(given "$_c")" | cmp -s "$work/$_c.given" - || die "the folder given for $_c is not as it was"
done
done_with 'the given folders are as they were, and no relevo used an address but those of the others'
