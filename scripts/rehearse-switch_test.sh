#!/bin/sh
# scripts/rehearse-switch_test.sh -- what rehearse-switch.sh refuses, what it leaves behind,
# and whether its reader sees a loss. No relevo runs here: the rehearsal itself needs the
# binary of the older one.
set -eu

# shellcheck disable=SC1007 # CDPATH= scopes an empty CDPATH to this one command
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
if [ ! -d /proc/self/fd ] || ! command -v python3 >/dev/null 2>&1 || ! command -v sqlite3 >/dev/null 2>&1 ||
	! command -v zstd >/dev/null 2>&1; then
	echo "rehearse-switch: skipped, it needs Linux, python3, sqlite3 and zstd"
	exit 0
fi

root=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "${root:?}"' EXIT
fail=0
wrong() {
	echo "FAIL: $*"
	fail=1
}

mkdir -p "$root/home" "$root/xdg/relevo/deep"
for name in zen laptop one; do cp -R "$here/../internal/convert/testdata/old-v0.27.3" "$root/$name"; done
cp "$root/zen/relevo.db" "$root/xdg/relevo/deep/"
printf '#!/bin/sh\necho "no such luck" >&2\nexit 3\n' >"$root/relevo"
chmod +x "$root/relevo"
rehearse() {
	out=$(HOME="$root/home" XDG_STATE_HOME="$root/xdg" sh "$here/rehearse-switch.sh" "$@" 2>&1) && got=0 || got=$?
}
refuses() {
	want=$1
	shift
	rehearse "$@"
	[ "$got" -ne 0 ] || wrong "it does not refuse: $*"
	case $out in *"$want"*) ;; *) wrong "no '$want' in: $out" ;; esac
	[ -z "$(ls -A "$root/home")" ] || wrong "it left $(ls -A "$root/home") behind: $*"
}

refuses usage: "$root/zen" "$root/laptop" "$root/one"
refuses 'takes the path of a relevo' --new "$root/none" --old "$root/relevo"
set -- --new "$root/relevo" --old "$root/relevo"
refuses usage: "$@" "$root/zen" "$root/laptop"
refuses 'holds no relevo.db' "$@" "$root/zen" "$root/laptop" "$root/home"
refuses "is in the state folder of this computer's own relevo" "$@" "$root/xdg/relevo/deep" "$root/laptop" "$root/one"
refuses 'two computers are called one' "$@" "$root/zen" "$root/laptop" "$root/one" "one=$root/one"
refuses 'cannot be called' "$@" "$root/zen" "$root/laptop" "a.b=$root/one"

# A repository that the data names must not be one that a daemon could work in.
cp -R "$root/one" "$root/named"
mkdir -p "$root/clone/.git"
sqlite3 -batch "$root/named/relevo.db" >/dev/null <<SQL
.dbconfig enable_trigger off
UPDATE binding_record SET cwd = '$root/clone' WHERE id = (SELECT id FROM binding_record LIMIT 1);
SQL
refuses "such as $root/clone" "$@" "$root/zen" "$root/laptop" "$root/named"

exec 9<"$root/one/relevo.db"
refuses 'in use: a process has a file in it open' "$@" "$root/zen" "$root/laptop" "$root/one"
exec 9<&-

was=$(find "$root/zen" "$root/laptop" "$root/one" -printf '%p %s %T@ %C@\n')
refuses 'relevo serve init --host 127.0.0.1 exits 3: no such luck' "$@" "$root/zen" "$root/laptop" "$root/one"
[ "$was" = "$(find "$root/zen" "$root/laptop" "$root/one" -printf '%p %s %T@ %C@\n')" ] || wrong 'it wrote to a folder that it was given'

# A signal finds it in the middle of a step, where a relevo runs, and it leaves when that one
# ends. Only the script gets it, because a program that SIGQUIT ends dumps its core. A shell that
# a signal ends itself, as one does that has no trap for it, is told apart from one that ended by
# its own exit.
# shellcheck disable=SC2016 # the program that it writes knows its home
printf '#!/bin/sh\n: >"$HOME/up"\nexec sleep 5\n' >"$root/slow"
chmod +x "$root/slow"
cat >"$root/signals.py" <<'EOT'
import glob, os, signal, subprocess, sys, time
home, command = sys.argv[1], sys.argv[2:]
stops = {signal.SIGHUP: 143, signal.SIGINT: 130, signal.SIGQUIT: 131, signal.SIGPIPE: 141, signal.SIGTERM: 143}
started = []
for stop in stops:
    own = os.path.join(home, stop.name)
    os.mkdir(own)
    started.append((stop, own, subprocess.Popen(
        command, env=dict(os.environ, HOME=own), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        preexec_fn=lambda: [signal.signal(s, signal.SIG_DFL) for s in stops])))
until, waiting = time.monotonic() + 60, started
while waiting and time.monotonic() < until:
    for stop, own, script in waiting:
        if glob.glob(own + '/.rehearsal.*/keys/home/up'):
            script.send_signal(stop)
            waiting = [one for one in waiting if one[0] != stop]
    time.sleep(0.05)
wrong = []
for stop, own, script in started:
    if script.wait(120) != stops[stop] or os.listdir(own):
        wrong.append('%s: it exits %d and leaves %s' % (stop.name, script.returncode, os.listdir(own)))
sys.exit('; '.join(wrong) or 0)
EOT
mkdir "$root/signals"
python3 -I "$root/signals.py" "$root/signals" sh "$here/rehearse-switch.sh" --new "$root/slow" --old "$root/slow" "$root/zen" "$root/laptop" "$root/one" 2>"$root/said" ||
	wrong "$(cat "$root/said")"

read_with() { python3 -I "$here/rehearse-switch.py" "$@"; }
read_with facts "$root/one" | cut -d' ' -f1 | sort | uniq -c | tr -s ' \n' ' ' >"$root/counts"
[ "$(cat "$root/counts")" = ' 1 availability_event 7 binding 7 called 4 chain_check 15 chain_event 4 chain_member 1 chains 2 config_revision 1 directory 41 event 77 file 473 is 1 machine 1 project 15 round 1 self 1 session 41 value ' ] ||
	wrong "the old data holds something else: $(cat "$root/counts")"

# Two small stores with the schema of relevo, alike but for the folder that the binding is in.
digest=$(printf 'the report' | sha256sum | cut -d' ' -f1)
for name in a b; do
	stores="$root/$name/.stores"
	shard=$(printf '%.2s' "$digest")
	mkdir -p "$stores/files/$shard"
	echo '{"id":"m"}' >"$root/$name/installation.json"
	printf 'the report' >"$stores/files/$shard/$digest"
	sqlite3 -batch "$stores/private.db" <"$here/../internal/db/schema/private.sql"
	sqlite3 -batch "$stores/shared.db" <"$here/../internal/db/schema/shared.sql"
	sqlite3 -batch -bail "$stores/shared.db" <<SQL
INSERT INTO list (id, machine, public_key) VALUES ('l', 'm', 'k');
INSERT INTO binding (id, machine, owner, name, cwd, state, round, doc, local_doc, created_at, updated_at)
	VALUES ('b1', 'm', '', 'api', '/$name', 'done', 1, '{"round":1}', '{}', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z');
INSERT INTO round (binding_id, number, machine, owner, binding_name, outcome, started_at)
	VALUES ('b1', 1, 'm', '', 'api', 'reported', '2026-01-01T00:00:00.000Z');
INSERT INTO round_file (binding_id, round, name, hash, bytes, mtime) VALUES ('b1', 1, '001-report.md', '$digest', 10, '2026-01-01T00:00:00.000Z');
SQL
done
read_with same "$root/a" "$root/b" >/dev/null || wrong 'two equal stores are not the same'
read_with facts "$root/a" | grep -q "^file m api 2026-01-01T00:00:00.000 1 $digest\$" || wrong 'the file of a round is not read'
sqlite3 "$root/b/.stores/shared.db" "UPDATE binding SET feature = 'other'"
! read_with same "$root/a" "$root/b" 2>"$root/said" || wrong 'a changed binding is not seen'
grep -q "feature None and 'other'" "$root/said" || wrong "it does not say what is different: $(cat "$root/said")"
sqlite3 "$root/b/.stores/shared.db" "UPDATE binding SET feature = NULL; DELETE FROM round_file"
! read_with same "$root/a" "$root/b" 2>/dev/null || wrong 'a missing file of a round is not seen'
for name in a b; do
	rm -rf "$root/$name-set" && cp -R "$root/a" "$root/$name-set"
	sqlite3 "$root/$name-set/.stores/shared.db" "INSERT INTO setting (key, value, stamp, machine, updated_at, position) VALUES ('policy', '1', 5, 'm', '2026-01-01T00:00:00.000Z', 0)"
done
sqlite3 "$root/b-set/.stores/shared.db" 'UPDATE setting SET stamp = 6'
read_with same "$root/a-set" "$root/b-set" >/dev/null || wrong 'one value with two stamps is no difference'
sqlite3 "$root/b-set/.stores/shared.db" "UPDATE setting SET value = '2'"
! read_with same "$root/a-set" "$root/b-set" 2>/dev/null || wrong 'a changed setting is not seen'

# Every value that a row lost is named, and so is a row.
mkdir -p "$root/c"
cp "$root/a/installation.json" "$root/c/"
cp -R "$root/a/.stores" "$root/c/"
sqlite3 -batch -bail "$root/c/.stores/shared.db" <<SQL
UPDATE binding SET feature = 'login', doc = '{"branch":"relevo/api"}';
UPDATE round SET closed_at = '2026-01-01T01:00:00.000Z', candidate = 'big', cost_usd = 0.5;
INSERT INTO round (binding_id, number, machine, binding_name, outcome, started_at, candidate) VALUES ('b1', 2, 'm', 'api', 'open', '2026-01-02T00:00:00.000Z', 'small');
INSERT INTO event (binding_id, seq, round, ts, kind, direction, entry, old_entry)
	VALUES ('b1', 1, 1, '2026-01-01T00:00:00.000Z', 'pick', 'to_planner', '{"note":"why"}', '{"entry":{"note":"why once"},"columns":{"late":1}}');
INSERT INTO event (binding_id, seq, round, ts, kind, direction, entry)
	VALUES ('b1', 2, 1, '2026-01-01T00:30:00.000Z', 'diff', 'to_planner', '{"note":"' || char(65533) || '"}');
INSERT INTO chain (id, machine, name, status, reason, branch, settings, round_settings, created_at, updated_at) VALUES
	('c1', 'm', 'line', 'done', 'all green', 'relevo/line', '{"Gate":"true"}', '{"g":1}', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z'),
	('c2', 'm', 'next', 'running', 'none', 'relevo/next', '{}', NULL, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z');
INSERT INTO chain_check (chain_id, run, result, created_at) VALUES ('c1', 1, 'pass', '2026-01-01T00:00:00.000Z');
INSERT INTO project (id, origin_url, label, first_seen, machine, consent) VALUES ('p1', 'https://example.com/a', 'a', '2026-01-01T00:00:00.000Z', 'm', 'yes');
INSERT INTO session (id, machine, harness_kind, session_id, first_seen, last_seen) VALUES ('s1', 'm', 'claude', 'x', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z');
INSERT INTO setting_revision VALUES (1, '2026-01-01T00:00:00.000Z', 'cli', 'first', 1, '[]', '{}');
INSERT INTO setting_local VALUES ('policy', '{"max_tier":"edit"}', '2026-01-01T00:00:00.000Z');
SQL
sqlite3 -batch -bail "$root/c/.stores/private.db" "INSERT INTO local_limit_event (id, machine, at_ms, kind, provider, source) VALUES ('e1', 'm', 1, 'spawn_failed', 'other', 'planner')"
read_with facts "$root/c" >"$root/whole"
# loses <the facts that are gone, as one pattern each line> <SQL>
loses() {
	rm -rf "$root/d" && mkdir "$root/d" && cp -R "$root/c/." "$root/d/"
	sqlite3 -batch -bail "$root/d/.stores/${3:-shared}.db" "$2"
	read_with facts "$root/d" | LC_ALL=C sort >"$root/less"
	LC_ALL=C sort "$root/whole" | LC_ALL=C comm -23 - "$root/less" >"$root/gone"
	if [ -n "$1" ]; then grep -q "$1" "$root/gone" || wrong "a loss is not seen: $2"; else [ ! -s "$root/gone" ] || wrong "$2 is no loss: $(cat "$root/gone")"; fi
}
at='m api 2026-01-01T00:00:00.000'
loses "^is round $at 1 candidate = \"big\"$" 'UPDATE round SET candidate = NULL WHERE number = 1'
loses "^is round $at 1 cost_usd = 0.5$" "UPDATE round SET cost_usd = 0"
loses "^is round $at 1 outcome = \"reported\"$" "UPDATE round SET outcome = 'halted'"
loses '' "UPDATE round SET outcome = 'reported', closed_at = '2026-01-02T01:00:00.000Z' WHERE number = 2"
loses "^is event $at 1 .* pick to_planner = " "UPDATE event SET entry = '{}'"
loses "^is event $at 1 .* pick to_planner = " 'UPDATE event SET old_entry = NULL'
loses '' "UPDATE event SET confirmed = 1, entry = '{\"note\":\"why\",\"path\":\"/x\"}' WHERE seq = 1"
loses '' "UPDATE event SET entry = replace(entry, char(65533), CAST(x'ffff' AS TEXT))"
loses '^is availability_event e1 kind = "spawn_failed"$' "UPDATE local_limit_event SET kind = ''" private
loses "^called $at$" "UPDATE binding SET name = 'other'"
loses "^is binding $at feature = \"login\"$" 'UPDATE binding SET feature = NULL'
loses "^is binding $at branch = \"relevo/api\"$" "UPDATE binding SET doc = '{}'"
loses '^is chains c1 reason = "all green"$' "UPDATE chain SET reason = 'lost'"
loses '^is chains c2 machine = "m"$' "UPDATE chain SET machine = 'z'"
loses '^is chains c1 round_settings = ' 'UPDATE chain SET round_settings = NULL'
loses '^is chains c2 branch = "relevo/next"$' "UPDATE chain SET branch = ''"
loses '' "UPDATE chain SET status = 'halted', reason = 'nobody went on' WHERE id = 'c2'"
loses '^is chain_check c1 1 result = "pass"$' "UPDATE chain_check SET result = ''"
loses '^project p1$' 'DELETE FROM project'
loses '^is project p1 consent = "yes"$' 'UPDATE project SET consent = NULL'
loses '' "UPDATE project SET machine = 'z'"
sqlite3 -batch "$root/c/.stores/shared.db" "UPDATE project SET origin_url = NULL"
read_with facts "$root/c" >"$root/whole"
loses '^is project p1 machine = "m"$' "UPDATE project SET machine = 'z'"
loses '^session m claude x$' 'DELETE FROM session'
loses '^config_revision 1$' 'DELETE FROM setting_revision'
loses '^here policy/max_tier = "edit"$' 'DELETE FROM setting_local'

# Two machines before and after they were paired. The laptop, whose id is m, has the newer edit
# of candidates/api and made the round, so it knows better what that ran with. zen has an older
# copy of what the laptop made, with values that the laptop has not, and one of a round that the
# laptop does not have at all. Both have a round of a third machine, o.
cat >"$root/zen.was" <<'EOT'
self z
binding old-id
called m api
here policy/max_tier = "edit"
chains c1
chains c2
is binding m api ticket = "OLD-1"
is chains c1 machine = "m"
is chains c1 reason = "halted"
is chains c2 machine = "z"
is chains c2 reason = "own"
is round m api 1 candidate = "behind"
is round m api 1 cost_usd = 9
is round m api 2 candidate = "alone"
is round o api 1 candidate = "far"
item candidates/api = 5 old
item candidates/two = 4 same
item candidates/zed = 0 zed
round m api 1
round m api 2
round o api 1
value candidates/api/model = "old"
EOT
cat >"$root/laptop.was" <<'EOT'
self m
called m api
chains c1
chains c2
is chains c1 machine = "m"
is chains c2 machine = "z"
is chains c2 reason = "late"
is round m api 1 candidate = "big"
is round m api 1 tier = "edit"
item candidates/api = 7 new
item candidates/lap = 6 lap
item candidates/out = 8 removed
item candidates/two = 3 same
round m api 1
round o api 1
EOT
cat >"$root/shared.now" <<'EOT'
binding b1
called m api
chains c1
chains c2
is chains c1 machine = "m"
is chains c2 machine = "z"
is chains c2 reason = "own"
is round m api 1 candidate = "big"
is round m api 1 tier = "edit"
is round m api 2 candidate = "alone"
is round o api 1 candidate = "far"
item candidates/api = 7 new
item candidates/lap = 6 lap
item candidates/out = 8 removed
item candidates/two = 4 same
item candidates/zed = 0 zed
round m api 1
round m api 2
round o api 1
EOT
# pairs <what it says, or nothing where all is well> <sed for zen> <sed for both>
pairs() {
	{ printf 'self z\nhere policy/max_tier = "edit"\n' && cat "$root/shared.now"; } | sed "$2;$3" >"$root/zen.now"
	{ echo 'self m' && cat "$root/shared.now"; } | sed "$3" >"$root/laptop.now"
	if read_with paired "$root/zen.was" "$root/laptop.was" "$root/zen.now" "$root/laptop.now" >"$root/said" 2>&1; then
		[ -z "$1" ] || wrong "pairing may do this: $2 $3"
	else
		{ [ -n "$1" ] && grep -q "$1" "$root/said"; } || wrong "pairing with '$2' '$3' says: $(cat "$root/said")"
	fi
}
pairs '' '' ''
pairs 'item candidates/lap is gone' '' '/candidates.lap/d'
pairs 'item candidates/zed is gone' '' '/candidates.zed/d'
pairs 'item candidates/lap is gone' '/candidates.lap/d' ''
pairs 'item candidates/api is 5 old' '' 's/7 new/5 old/'
pairs 'item candidates/api is 7 other' '' 's/7 new/7 other/'
pairs 'item candidates/zed is 0 removed' '' 's/0 zed/0 removed/'
pairs '' 's/two = 4/two = 3/' ''
pairs 'item candidates/two is 9 same' '' 's/two = 4/two = 9/'
pairs 'here policy/max_tier is gone' '/^here/d' ''
pairs 'here policy/max_tier is "full"' 's/"edit"/"full"/' ''
pairs 'round m api 1 candidate is gone' '' '/m api 1 candidate/d'
pairs 'round m api 1 candidate is gone' '/m api 1 candidate/d' ''
pairs 'round m api 1 tier is gone' '' '/api 1 tier/d'
pairs 'round m api 2 candidate is gone' '' '/api 2 candidate/d'
pairs 'round o api 1 candidate is gone' '' '/^is round o/d'
pairs 'chains c2 reason is gone' '' '/c2 reason/d'
pairs 'chains c2 reason is "late"' '' 's/"own"/"late"/'
pairs '' 's/^self z$/&\nis round m api 1 cost_usd = 9/' ''
pairs 'candidate is "behind"' '' 's/"big"/"behind"/'
pairs 'candidate is "none"' '' 's/"big"/"none"/'
# Of a repository without a remote only its row says whose it is.
printf '%s\n' 'is project p1 machine = "m"' 'is project p2 consent = "no"' 'is project p2 machine = "z"' 'project p1' 'project p2' |
	tee -a "$root/laptop.was" "$root/shared.now" >>"$root/zen.was"
echo 'is project p1 consent = "yes"' >>"$root/zen.was"
pairs '' '' ''
pairs 'project p2 consent is gone' '' '/p2 consent/d'
pairs 'project p2 consent is "yes"' '' 's/p2 consent = "no"/p2 consent = "yes"/'
pairs 'called m api is gone' '/^called/d' ''
pairs 'round m api 1 is gone' '/^round/d' ''

# A round that a server held, and what two machines have of it. The laptop has a word of its own
# for the candidate, so the server's is in the file with what the server said.
said='{"row":{"Candidate":"big","CostUSD":2,"StartKind":"local","Outcome":"reported","StartedAt":"2026-01-01T00:00:00Z","ClosedAt":"2026-01-01T01:00:00Z"}}'
manifest=$(printf '%s' "$said" | sha256sum | cut -d' ' -f1)
for name in one zen laptop; do
	stores="$root/$name-held/state/relevo/.stores"
	mkdir -p "$stores/files/$(printf '%.2s' "$manifest")"
	cp "$root/c/.stores/"*.db "$stores/"
	cp -R "$root/c/.stores/files" "$stores/"
	printf '%s' "$said" >"$stores/files/$(printf '%.2s' "$manifest")/$manifest"
	sqlite3 -batch -bail "$stores/shared.db" "DELETE FROM round WHERE number = 2; UPDATE round SET start_kind = 'local', cost_usd = 2"
done
state() { echo "$root/$1-held/state/relevo"; }
sqlite3 -batch "$(state one)/.stores/shared.db" "UPDATE binding SET owner = 'k', link_id = 'b9';
	INSERT INTO served_round (binding_id, number, closed_at, manifest, needs) VALUES ('b1', 1, '2026-01-01T01:00:00.000Z', '', 2)"
for name in zen laptop; do
	sqlite3 -batch "$(state "$name")/.stores/shared.db" "UPDATE round SET start_kind = NULL;
		INSERT INTO round_file (binding_id, round, name, hash, bytes, mtime) VALUES ('b1', 1, '001-server-round-b1.json', '$manifest', 9, '2026-01-01T00:00:00.000Z')"
done
sqlite3 -batch "$(state laptop)/.stores/shared.db" "UPDATE round SET candidate = 'own word'"
! read_with served "$(state one)" >/dev/null 2>"$root/said" || wrong 'it knows without the old databases what a server has to hold'
grep -q 'has no relevo.db any more' "$root/said" || wrong "it says of a server without the old databases: $(cat "$root/said")"

# waits <yes or no> <SQL for the old data> <SQL for the stores>: whether every closed round that
# the old data of the server has waits to be collected.
waits() {
	rm -rf "$root/w" && mkdir -p "$root/w"
	cp -R "$(state one)/." "$root/w/"
	sqlite3 -batch -bail "$root/w/relevo.db" "$2"
	sqlite3 -batch -bail "$root/w/.stores/shared.db" "$3"
	read_with served "$root/w" >"$root/served" 2>"$root/said" && got=yes || got=no
	[ "$got" = "$1" ] || wrong "every closed round waits, $got: $2: $3: $(cat "$root/said")"
	[ "$got" = yes ] || grep -q 'do not wait to be collected' "$root/said" || wrong "it says of a round that does not wait: $(cat "$root/said")"
}
# The client's binding is at its fourth round. The first two have rows, and the third is in the
# log alone.
cp "$root/one/"relevo*.db "$(state one)/"
sed 's/"id":"[^"]*"/"id":"m"/' "$root/one/installation.json" >"$(state one)/installation.json"
sqlite3 -batch -bail "$(state one)/relevo.db" >/dev/null <<SQL
.dbconfig enable_trigger off
INSERT INTO binding_record (id, owner, name, state, round, cwd, record_json, created_at, updated_at, writer) VALUES
	('b1', 'k', 'api', 'active', 4, '/a', '{"state":"active","round":4,"serve":{"closed_round":3}}', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', 'm');
INSERT INTO binding (id, name, cwd, builder_mode, created_at, ingest_source, writer) VALUES ('h1', 'api', '/a', 'headless', '2026-01-01T00:00:00.000Z', 'live', 'm');
INSERT INTO round (id, binding_id, number, started_at, closed_at, outcome, switches) VALUES
	('r1', 'h1', 1, '2026-01-01T00:00:00.000Z', '2026-01-01T01:00:00.000Z', 'reported', 0),
	('r2', 'h1', 2, '2026-01-02T00:00:00.000Z', '2026-01-02T01:00:00.000Z', 'reported', 0);
INSERT INTO binding_event (record_id, seq, ts, round, direction, kind, confirmed, entry_json) VALUES
	('b1', 1, '2026-01-03T00:00:00.000Z', 3, 'to_builder', 'prompt', 0, '{}'),
	('b1', 2, '2026-01-03T01:00:00.000Z', 3, 'to_planner', 'report', 0, '{}'),
	('b1', 3, '2026-01-04T00:00:00.000Z', 4, 'to_builder', 'prompt', 0, '{}');
SQL
sqlite3 -batch -bail "$(state one)/.stores/shared.db" "INSERT INTO served_round (binding_id, number, closed_at, manifest, needs) VALUES
	('b1', 2, '2026-01-02T01:00:00.000Z', '', 2), ('b1', 3, '2026-01-03T01:00:00.000Z', '', 2)"
unsaid="UPDATE binding_record SET record_json = json_remove(record_json, '\$.serve.closed_round')"
row_of_4="INSERT INTO round (id, binding_id, number, started_at, closed_at, outcome, switches) VALUES ('r4', 'h1', 4, '2026-01-04T00:00:00.000Z', '2026-01-04T01:00:00.000Z', 'reported', 0)"
ended_4="UPDATE binding_record SET record_json = json_set(record_json, '\$.state', 'done')"
waits yes '' ''
waits yes "$row_of_4" ''
waits yes "$row_of_4; $ended_4" ''
waits yes "$unsaid" ''
waits yes "$unsaid; $row_of_4" ''
waits no "$unsaid; $row_of_4; $ended_4" ''
for n in 1 2 3; do
	waits no '' "DELETE FROM served_round WHERE number = $n"
	waits no "$unsaid" "DELETE FROM served_round WHERE number = $n"
done
waits no 'DELETE FROM binding_event' 'DELETE FROM served_round WHERE number = 3'
waits no '' "UPDATE served_round SET confirmed_at = '2026-01-05T00:00:00.000Z' WHERE number = 2"
waits no '' 'UPDATE served_round SET needs = 1 WHERE number = 2'
waits yes "UPDATE binding_record SET owner = ''" 'DELETE FROM served_round'
# A round of another server is that one's to offer, and here it only came with cloud sync.
of_other="UPDATE binding_record SET writer = 'o' WHERE id = 'b1'; UPDATE binding SET writer = 'o' WHERE id = 'h1'"
waits yes "$of_other" 'DELETE FROM served_round'
waits yes "$of_other" "UPDATE binding SET machine = 'o'"
[ "$(cat "$root/served")" = '[]' ] || wrong "it wants the rounds of another server: $(cat "$root/served")"
# A row can say that its round is open, although the server closed a later one.
stays() { [ "$(python3 -c 'import json, sys; print(*[r[1] for r in json.load(sys.stdin) if not r[5] and r[3] == "b9"])' <"$root/served")" = "$1" ] || wrong "of the rounds that nothing ended it names not $1: $(cat "$root/served")"; }
open_2="UPDATE round SET closed_at = NULL, outcome = 'open' WHERE id = 'r2'"
says_2="INSERT INTO binding_event (record_id, seq, ts, round, direction, kind, confirmed, entry_json) VALUES ('b1', 4, '2026-01-02T01:00:00.000Z', 2, 'to_planner',"
no_2='DELETE FROM served_round WHERE number = 2'
waits yes '' ''
stays ''
for of in "$open_2" "$open_2; $unsaid"; do
	waits yes "$of" "$no_2"
	stays 2
	waits yes "$of; $says_2 'pick', 0, '{}')" "$no_2"
	stays 2
	waits no "$of; $says_2 'report', 0, '{}')" "$no_2"
	waits yes "$of; $says_2 'report', 0, '{}')" ''
	stays ''
done
# It can have no row, only the prompt in the log.
waits yes "DELETE FROM round WHERE id = 'r2'; $says_2 'prompt', 0, '{}')" "$no_2"
stays 2
# The one that the binding is at may be open.
waits yes "$unsaid; $row_of_4; UPDATE round SET closed_at = NULL" 'DELETE FROM served_round WHERE number < 3'
stays '1 2'

# From here on it holds the first round alone.
sqlite3 -batch -bail "$(state one)/relevo.db" "DELETE FROM binding_event WHERE record_id = 'b1'; DELETE FROM round WHERE id = 'r2'" \
	"UPDATE binding_record SET record_json = json_set(record_json, '\$.serve.closed_round', 1) WHERE id = 'b1'" >/dev/null
sqlite3 -batch -bail "$(state one)/.stores/shared.db" 'DELETE FROM served_round WHERE number > 1'
read_with served "$(state one)" >"$root/served"
echo '{"sources":[]}' >"$root/reports"
# has <yes or no> <SQL for the laptop>
has() {
	cp "$(state laptop)/.stores/shared.db" "$root/kept.db"
	sqlite3 -batch -bail "$(state laptop)/.stores/shared.db" "$2"
	read_with collected "$(state zen)" "$(state laptop)" "$root/reports" "$(state one)" "$root/served" >"$root/said" 2>&1 && got=yes || got=no
	[ "$got" = "$1" ] || wrong "a machine with this has all of the round, $got: $2: $(cat "$root/said")"
	cp "$root/kept.db" "$(state laptop)/.stores/shared.db"
}
has yes ''
has no 'UPDATE round SET cost_usd = NULL'
has yes 'UPDATE round SET cost_usd = 0' # its own word
has no "UPDATE round SET candidate = ''"
has no "DELETE FROM round_file WHERE name LIKE '%server-round%'"
has no "UPDATE event SET entry = '{}'"
has no 'DELETE FROM event'
has no "DELETE FROM round_file WHERE name LIKE '%report%'"
# The link is at the server's end alone.
has yes "UPDATE binding SET id = 'b9'; UPDATE round SET binding_id = 'b9'; UPDATE round_file SET binding_id = 'b9'; UPDATE event SET binding_id = 'b9'"
other="UPDATE binding SET id = 'b8'; UPDATE round SET binding_id = 'b8'; UPDATE round_file SET binding_id = 'b8'; UPDATE event SET binding_id = 'b8'"
has no "$other"
# Where neither end has one, a binding of the machine is not the copy of any other.
sed -i 's/"b9"/""/' "$root/served"
has no "$other"
has yes ''

# A round that is not whole on both machines may only stay where no clone is here.
# because <yes or no> <what relevo says of it>
because() {
	python3 -c 'import json, sys
print(json.dumps({"sources": [{"name": "one-held", "problems": [{"binding": "api", "round": 1, "reason": reason} for reason in sys.argv[1:]]}]}))' "$2" ${3+"$3"} >"$root/reports"
	has "$1" 'DELETE FROM event'
}
because yes "binding \"api\" names no repository here to put the round's commits in"
because yes '"api" was given to this machine: relevo knows no clone of its repository here; bind something in one, and it is collected'
because yes "repository $root/nowhere: git binary unavailable: chdir $root/nowhere: no such file or directory"
because no "repository $root/clone: git binary unavailable"
because no 'not a git repository: fatal: not a git repository (or any of the parent directories): .git'
because no "binding \"api\" names no repository here to put the round's commits in" 'not a git repository'
because no 'the server cannot read its saved copy of 001-report.md'

# One that never ended is no machine's to take, and its server has to keep all of it.
echo '{"sources":[]}' >"$root/reports"
sed -i 's/, true\]\]$/, false]]/' "$root/served"
for sql in '' 'DELETE FROM event'; do
	has yes "$sql"
	grep -q '^1 more stay there, because nothing says that they ended, such as round 1 of api on one-held$' "$root/said" || wrong "it says of a round that never ended: $sql: $(cat "$root/said")"
done
sqlite3 -batch "$(state one)/.stores/shared.db" "DELETE FROM event"
has no 'DELETE FROM event'
# Nor may its server lose one that has no clone here.
sed -i 's/, false\]\]$/, true]]/' "$root/served"
because no "binding \"api\" names no repository here to put the round's commits in"

# A program that was replaced while it runs.
mkdir -p "$root/run/home"
# A copy of the shell, which waits for a line that never comes: where one program is all of
# coreutils, a copy of sleep does not run.
cp "$(command -v sh)" "$root/run/relevo"
mkfifo "$root/line"
exec 8<>"$root/line"
HOME="$root/run/home" "$root/run/relevo" -c 'read -r _' <&8 &
older=$!
sleep 0.2
read_with stopped "$root/run" || wrong 'a program that is still there counts as replaced'
rm "$root/run/relevo"
! read_with stopped "$root/run" 2>/dev/null || wrong 'the older program is not seen'
kill "$older"
wait "$older" 2>/dev/null || :
exec 8<&-
read_with stopped "$root/run" || wrong 'a program that ended counts as running'

# What a stop of the daemon says, one time after the other, and whether the daemon ended.
{
	cat <<'EOT'
work=$1 says=$2
as() { printf '%s\n' "$says"; }
EOT
	sed -n '/^stops_daemon() {$/,/^}$/p' "$here/rehearse-switch.sh"
	echo 'stops_daemon zen'
} >"$root/stops.sh"
mkdir "$root/stop"
# ends <yes or no> <what the stop says>
ends() {
	sh "$root/stops.sh" "$root/stop" "$2" && got=yes || got=no
	[ "$got" = "$1" ] || wrong "the daemon ended, $got: $2"
}
ends no 'no daemon is running' # it has not started yet
ends yes 'stopped daemon 7'
ends no 'relevo: relevo daemon: pid 7 did not stop within 5s'
ends no 'relevo: relevo daemon: a daemon holds the lock but its record could not be read'
ends yes 'no daemon is running'

printf 'another report' >"$root/a/.stores/files/$shard/$digest"
! read_with facts "$root/a" >/dev/null 2>&1 || wrong 'a damaged file is not seen'

[ "$fail" -eq 0 ] && echo 'rehearse-switch: ok'
exit "$fail"
