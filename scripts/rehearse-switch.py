#!/usr/bin/env python3
"""scripts/rehearse-switch.py -- what rehearse-switch.sh reads and compares.

It reads the databases and the files of relevo with SQL and hashes of its own, and shares
nothing with relevo, so a mistake there is not made a second time here.

  clones <state>            the clones on this computer that old data names
  facts <state>             what the old databases, or the stores where there are any, hold
  was <state>               what the old databases hold, also where there are stores
  same <state> <state>      whether two paired machines have the same shared rows
  paired <facts> <facts> <facts> <facts>
                            whether two machines, by what they held before and what they hold
                            since they were paired, lost nothing by it
  stopped <folder>          whether nothing with a home in the folder runs a program that was
                            replaced, as the older relevo is
  asked <reports>           what the reports of machine collect say is still to do
  served <state>            the closed rounds held for clients since before the conversion, when
                            they are all those that the old databases have, and those that
                            should be closed and of which nothing says how they ended
  aside <state> <report>    the rounds that only stores set aside have, when the report of the
                            conversion names the same ones
  collected <zen> <laptop> <reports> (<state> <served>)...
                            whether both machines have every round that was held, and the server
                            still has the others
  ports <n>                 free ports of 127.0.0.1
  watch <folder> <file> <port>...
                            writes to the file each address that a process of the folder has
                            open and that is none of these ports of 127.0.0.1
  stop <folder>             ends the processes that were started with a home in the folder
"""
import collections
import glob
import hashlib
import json
import os
import re
import select
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time

STORES = '.stores'
# A name that starts like a round's file. The second kind only ever stood in a row, so relevo
# does not read it from the disk.
ROUND_FILE = re.compile(r'^(\d{3})-.')
ROW_ONLY = re.compile(r'^\d{3}-(diff\.patch|plan-diff\.patch|chain-diff\.patch|drift\.patch|builder-segments\.json'
                      r'|fork-conflict\.txt|[0-9a-f]{8}-(findings|ask)\.md)$')
DROPPED_SECRETS = ('turso.token', 'sync.key', 'r2.')
DROPPED_SETTINGS = ('sync', 'hooks', 'workflows', 'policy/notify', 'policy/serve/isolation')
# What each row is known by, and its columns that have the same names now. Not among them are
# the mastermind, which is another one where two rows of a session became one, and the note of a
# limit, which loses what may not leave the machine.
KEPT = {
    'chains': (['id'], """machine name reason phase step parent plan plans corrections awaiting_member awaiting_round workflow state
        builder reviewer planner security base branch feature ticket server plan_start_commit plan_paths repo worktree
        created_at status"""),
    'chain_member': (['chain_id', 'binding'], 'actor seq'),
    'chain_event': (['chain_id', 'seq'], 'ts phase step member round event action reason plan'),
    'chain_check': (['chain_id', 'run'], 'step visit command attempt result exit_code duration_ms note created_at'),
    'availability_event': (['id'], 'at_ms kind provider account token source binding since_ms'),
    'config_revision': (['rev'], 'at source message version changes snapshot'),
    'session_consent': (['harness_kind', 'session_id'], 'answer answer_at told told_at'),
}
# The names that the tables have now, where those are others.
STORED = {'chains': 'chain', 'availability_event': 'usage_limit_event', 'config_revision': 'setting_revision'}
ROUND = """started_at closed_at candidate harness provider model mode tier commits tree gate_result gate_exit gate_duration_ms
    in_tokens cache_tokens write_tokens out_tokens cost_usd cost_basis report_outcome switches actor account queue_wait_ms
    start_kind rusage_cpu_ms rusage_peak_mem_bytes rusage_base_bytes rusage_burst_bytes rusage_burst_secs
    rusage_cpu_some_usec rusage_cpu_full_usec rusage_mem_some_usec rusage_mem_full_usec rusage_io_some_usec
    rusage_io_full_usec rusage_ev_high rusage_ev_max rusage_ev_oom_kill outcome"""
BINDING = 'feature ticket branch base base_ref worktree repo gate tier actor shape'
# What an event's row says instead of its entry.
MOVED = ('path', 'confirmed', 'delivered_at', 'route', 'admitted_at')


def unzstd(body):
    """Unpacks one zstd frame. Python has a module for it since 3.14 only."""
    try:
        from compression import zstd
    except ImportError:
        return subprocess.run(['zstd', '-dcq'], input=body, stdout=subprocess.PIPE, check=True).stdout
    return zstd.decompress(body)


def sha(body):
    return hashlib.sha256(body).hexdigest()


def raw(value):
    return value.encode('utf-8', 'surrogateescape') if isinstance(value, str) else bytes(value or b'')


def moment(text):
    """A stored time to the millisecond, which both formats have."""
    day, _, rest = (text or '0001-01-01T00:00:00Z').partition('.')
    return day.rstrip('Z') + '.' + (rest.rstrip('Z') + '000')[:3]


def text_of(value):
    """A stored text. Bytes in it that are no UTF-8 became U+FFFD, one for each or one for all
    in a row."""
    return re.sub('\ufffd+', '\ufffd', raw(value).decode('utf-8', 'replace'))


def says(row, columns):
    """What the columns of a row say, for each that says anything. A long text is its hash."""
    for column in columns.split():
        value = row.get(column)
        if isinstance(value, (str, bytes)):
            value = text_of(value)
        if isinstance(value, float) and value.is_integer():
            value = int(value)  # a manifest says 2 of what a row has as 2.0
        if value and (column.endswith('_at') or column in ('at', 'ts', 'first_seen')):
            value = moment(value)
        value = plain(value, column)
        if value not in NOTHING:
            text = json.dumps(value, sort_keys=True)
            yield '%s = %s' % (column, text if len(text) <= 100 else sha(text.encode()))


def is_so(facts, what, row, columns):
    facts.update('is %s %s' % (what, said) for said in says(row, columns))


def round_columns(row):
    """An open round may close, so its outcome is no fact yet."""
    return ROUND if row['closed_at'] else ROUND.removesuffix(' outcome')


def table_facts(facts, table, found):
    key, columns = KEPT[table]
    for row in found:
        name = ' '.join([table] + [str(row[column]) for column in key])
        facts[name] = 1
        # The state of a chain that goes on is no fact either.
        is_so(facts, name, row, 'machine name builder branch created_at' if row.get('status') == 'running' else columns)


def rows(db, sql, *args):
    cursor = db.execute(sql, args)
    names = [column[0] for column in cursor.description]
    return (dict(zip(names, row)) for row in cursor)


def database(path, mode):
    db = sqlite3.connect('file:%s?mode=%s' % (path, mode), uri=True, timeout=60)
    db.text_factory = lambda b: b.decode('utf-8', 'surrogateescape')
    return db


def named(row, self_id):
    """What the two tables of bindings know one by. Their ids are not the same."""
    return '%s %s %s' % (row['writer'] or row['origin'] or self_id, row['name'], moment(row['created_at']))


class Old:
    """The two databases of the older relevo, read from a copy: SQLite writes beside a file it
    opens, and the older relevo takes that for a sign to convert it again."""

    def __init__(self, state):
        if not os.path.exists(os.path.join(state, 'relevo.db')):
            sys.exit('%s has no relevo.db any more' % state)
        self.state, self.dbs = state, []
        self.folder = tempfile.TemporaryDirectory()
        for name in ('relevo.db', 'relevo-local.db'):
            path = os.path.join(state, name)
            if not os.path.exists(path):
                continue
            for side in ('', '-wal'):
                if os.path.exists(path + side):
                    subprocess.run(['cp', '--', path + side, os.path.join(self.folder.name, name + side)], check=True)
            self.dbs.append(database(os.path.join(self.folder.name, name), 'rw'))

    def each(self, table, key):
        seen = set()
        for db in self.dbs:
            for row in rows(db, 'SELECT * FROM ' + table):
                at = tuple(row[column] for column in key)
                if at not in seen:
                    seen.add(at)
                    yield row

    def body(self, row, column):
        body = raw(row[column])
        return unzstd(body) if row.get(column + '_codec') else body

    def transcripts(self, owner):
        """The hashes of the two files that the lines of a round's transcript make."""
        whole = {column: hashlib.sha256() for column in ('record_json', 'rendered')}
        some = set()
        for db in self.dbs[:1]:
            for row in rows(db, "SELECT * FROM transcript WHERE owner_kind = 'round' AND owner_id = ? ORDER BY seq", owner):
                for column, digest in whole.items():
                    body = self.body(row, column)
                    if body:
                        some.add(column)
                    if body or column == 'record_json':
                        digest.update(body + b'\n')
        return [whole[column].hexdigest() for column in sorted(some)]


def self_of(state):
    with open(os.path.join(state, 'installation.json')) as f:
        return json.load(f)['id']


def old_facts(state):
    old, self_id = Old(state), self_of(state)
    facts = collections.Counter()
    live, copy, folders = {}, {}, {}
    for row in old.each('binding_record', ['id']):
        live[row['id']] = named(row, self_id)
        facts['binding ' + row['id']] = 1
        is_so(facts, 'binding ' + live[row['id']], json.loads(row['record_json']), BINDING)
        if not row['archived_at'] and (row['writer'] or row['origin'] or self_id) == self_id:
            folders[row['id']] = folder_of(state, row['owner'], row['name'])
    for row in old.each('binding', ['id']):
        copy[row['id']] = named(row, self_id)
        facts['called ' + copy[row['id']]] = 1
        if copy[row['id']] not in live.values():
            is_so(facts, 'binding ' + copy[row['id']], dict(row, base=row['base_commit']), 'feature ticket branch base worktree gate tier')
    rounds = {}
    for row in old.each('round', ['id']):
        rounds[row['id']] = copy[row['binding_id']], row['number']
        facts['round %s %d' % rounds[row['id']]] = 1
        is_so(facts, 'round %s %d' % rounds[row['id']], row, round_columns(row))
    # An event is in both logs or in one, so it counts as often as the log says that has it more.
    # Its entry is a fact of its own: the two logs can have one each.
    logs = collections.Counter(), collections.Counter()
    for row in old.each('binding_event', ['record_id', 'seq']):
        for line in event_lines(live[row['record_id']], row['round'], row, row['entry_json']):
            logs[0][line] += 1
        if row['round'] > 0:
            facts['round %s %d' % (live[row['record_id']], row['round'])] = 1
    for row in old.each('event', ['id']):
        number = json.loads(row['entry_json']).get('round', 0)
        for line in event_lines(copy[row['binding_id']], number, row, row['entry_json']):
            logs[1][line] += 1
    facts.update(logs[0] | logs[1])
    for row in old.each('round_file', ['record_id', 'name']):
        facts[file_line(live[row['record_id']], row['round'], sha(old.body(row, 'body')))] = 1
    for row in old.each('artifact', ['id']):
        facts[file_line(*rounds[row['round_id']], sha(old.body(row, 'text')))] = 1
    for owner, at in rounds.items():
        for digest in old.transcripts(owner):
            facts[file_line(*at, digest)] = 1
    for binding, folder in folders.items():
        for number, path in loose(folder):
            with open(path, 'rb') as f:
                facts[file_line(live[binding], number, sha(f.read()))] = 1
    old_settings(old, self_id, facts)
    old_projects(old, self_id, facts)
    return facts


def old_projects(old, self_id, facts):
    """The rows of one repository are one now, and so are those of one session."""
    projects, sessions = collections.defaultdict(list), collections.defaultdict(list)
    for row in old.each('repo', ['id']):
        machine = row['origin'] or self_id
        at = 'project ' + project_id(machine, row['origin_url'], row['common_dir'])
        # This machine's own answer stands before another one's, and then the newer one.
        projects[at].append((machine == self_id, row['consent_at'] or '', row['first_seen'], row['mastermind_consent']))
        is_so(facts, at, {'machine': whose(row, machine)}, 'machine')
        if machine == self_id and row['common_dir']:
            facts['directory ' + row['common_dir']] = 1
    for at, found in projects.items():
        _, answered, _, consent = max(found, key=lambda f: f[:2])
        facts[at] = 1
        is_so(facts, at, {'first_seen': min(f[2] for f in found), 'consent': consent, 'consent_at': answered}, PROJECT)
    for row in old.each('mastermind', ['id']):
        sessions[session_line(row['origin'] or self_id, row)].append(row)
    for at, found in sessions.items():
        facts[at] = 1
        said = [row for row in sorted(found, key=lambda row: moment(row['last_seen'])) if row['transcript_locator']]
        is_so(facts, at, said[-1] if said else {}, 'transcript_locator')
    for row in old.each('installation', ['id']):
        facts['machine ' + row['id']] = 1


PROJECT = 'first_seen consent consent_at'


def whose(row, machine):
    """The machine that a repository is on when it has no remote. Any other is of all that have it."""
    return None if row['origin_url'] else machine


def project_id(machine, url, folder):
    """The id that a repository has on every machine, or on its own where it has no remote."""
    known = 'url\0' + (plain(url, 'origin_url') or url) if url else 'dir\0%s\0%s' % (machine, folder or '')
    return 'p_' + sha(known.encode())[:26]


def session_line(machine, row):
    return 'session %s %s %s' % (machine, row['harness_kind'], row['session_id'])


def folder_of(state, owner, name):
    if not owner:
        return os.path.join(state, name)
    import base64
    digest = base64.b64decode(owner.partition(':')[2] + '=')
    return os.path.join(state, 'serve', 'bindings', digest.hex(), name)


def loose(folder):
    """The files of rounds that are still in a binding's folder. One in out/ stands before one
    of the same name beside it."""
    seen = set()
    for home in (os.path.join(folder, 'out'), folder):
        for base, folders, files in os.walk(home):
            folders[:] = [d for d in folders if not d.startswith('.') and (base != home or ROUND_FILE.match(d))]
            for name in files:
                path = os.path.join(base, name)
                rel = os.path.relpath(path, home)
                top = ROUND_FILE.match(rel)
                if not top or top[1] == '000' or ROW_ONLY.match(rel) or name.startswith('.') or os.path.islink(path):
                    continue
                if rel not in seen:
                    seen.add(rel)
                    yield int(top[1]), path


def old_settings(old, self_id, facts):
    said = {}
    for row in old.each('config_doc', ['name']):
        body = json.loads(row['body'])
        if isinstance(body, list):
            body = {item['name']: item for item in body if item.get('name')}  # one without a name gets one
        said.update(leaves(row['name'], body))
    for row in old.each('config_local', ['key']):
        here = leaves(row['key'], json.loads(row['patch']))
        said.update(here)
        facts.update('here %s = %s' % at for at in here.items() if not at[0].startswith(DROPPED_SETTINGS))
    facts.update('value %s = %s' % at for at in said.items() if not at[0].startswith(DROPPED_SETTINGS))
    chains = {row['id'] for row in old.each('chains', ['id'])}
    for table, (key, _) in KEPT.items():
        table_facts(facts, table, (dict(row, machine=row.get('origin') or self_id) for row in old.each(table, key)
                                   if table != 'chain_member' or row['chain_id'] in chains))
    for row in old.each('chains', ['id']):
        settings = json.loads(row['settings'] or '{}')
        rounds = settings.pop('round_settings', None)
        is_so(facts, 'chains ' + row['id'], {'settings': json.dumps(settings), 'round_settings': json.dumps(rounds)}, 'settings round_settings')
    for row in old.each('secret', ['name']):
        if not row['name'].startswith(DROPPED_SECRETS):
            facts['secret %s %s' % (row['name'], sha(raw(row['value'])))] = 1


def leaves(path, value):
    """The settings below a path, each with its value. A list is one."""
    if not isinstance(value, dict):
        return {path: json.dumps(value, sort_keys=True)}
    return {k: v for name, below in value.items() for k, v in leaves(path + '/' + name, below).items()}


def event_line(binding, number, row):
    # The direction has two names, and the logs may have one each.
    return 'event %s %d %s %s %s' % (binding, number, moment(row['ts']), row['kind'], row['direction'].replace('to_builder', 'to_runner'))


def entry_hash(entry):
    """What an entry says, but for what its row says now."""
    entry = json.loads(text_of(entry if isinstance(entry, str) else json.dumps(entry, ensure_ascii=False)))
    return sha(json.dumps(plain({k: v for k, v in entry.items() if k not in MOVED}), sort_keys=True).encode())


def event_lines(binding, number, row, *entries):
    line = event_line(binding, number, row)
    return [line] + ['is %s = %s' % (line, said) for said in sorted({entry_hash(entry) for entry in entries})]


def both_entries(row):
    """The entry of an event, and that of the older history where it said something else."""
    old = json.loads(row['old_entry'] or 'null')
    if old and not old.keys() - {'entry', 'columns', 'live'}:
        old = old.get('entry')
    return [row['entry'], old] if old else [row['entry']]


def file_line(binding, number, digest):
    return 'file %s %d %s' % (binding, number, digest)


def stores(folder, name='shared.db'):
    return database(os.path.join(folder, name), 'ro')


def read_file(folder, digest):
    """The contents of a stored file, None unless they are what its name says."""
    at = os.path.join(folder, 'files', digest[:2], digest)
    for path, unpack in ((at + '.zst', unzstd), (at, bytes)):
        if os.path.exists(path):
            with open(path, 'rb') as f:
                body = unpack(f.read())
            if sha(body) == digest:
                return body
    return None


def new_facts(folder):
    db, facts, whole = stores(folder), collections.Counter(), {}
    binding = {}
    for row in rows(db, 'SELECT * FROM binding'):
        binding[row['id']] = '%s %s %s' % (row['machine'], row['name'], moment(row['created_at']))
        facts['binding ' + row['id']] = 1
        # One that only the older history had gets the id that its own machine gave it.
        facts['called ' + binding[row['id']]] = 1
        said = {**json.loads(row['doc']), **json.loads(row['local_doc']), 'feature': row['feature'], 'ticket': row['ticket']}
        is_so(facts, 'binding ' + binding[row['id']], said, BINDING)
    for row in rows(db, 'SELECT * FROM round'):
        at = 'round %s %d' % (binding[row['binding_id']], row['number'])
        facts[at] = 1
        is_so(facts, at, row, round_columns(row))
    for row in rows(db, 'SELECT * FROM event'):
        for line in event_lines(binding[row['binding_id']], row['round'], row, *both_entries(row)):
            facts[line] += 1
    for row in rows(db, 'SELECT * FROM round_file'):
        digest = row['hash']
        if digest not in whole:
            whole[digest] = read_file(folder, digest) is not None
        if not whole[digest]:
            sys.exit('%s of round %d of %s is damaged or missing: %s' % (row['name'], row['round'], binding[row['binding_id']], digest))
        facts[file_line(binding[row['binding_id']], row['round'], digest)] = 1
    said = {}
    for row in rows(db, 'SELECT key, value, stamp FROM setting'):
        value = json.loads(row['value'] or 'null')
        said.update(leaves(row['key'], value) if row['value'] else {})
        # Nobody tells of the themes, so each machine has its own.
        whole = 'here' if row['key'] == 'themes' else 'item'
        facts['%s %s = %d %s' % (whole, row['key'], row['stamp'], sha(json.dumps(value, sort_keys=True).encode()) if row['value'] else 'removed')] = 1
    for row in rows(db, 'SELECT key, patch FROM setting_local'):
        here = leaves(row['key'], json.loads(row['patch']))
        said.update(here)
        facts.update('here %s = %s' % at for at in here.items())
    facts.update('value %s = %s' % at for at in said.items())
    private = stores(folder, 'private.db')
    for table in KEPT:
        table_facts(facts, table, rows(private if table == 'session_consent' else db, 'SELECT * FROM ' + STORED.get(table, table)))
    for row in rows(db, 'SELECT id, settings, round_settings FROM chain'):
        is_so(facts, 'chains ' + row['id'], row, 'settings round_settings')
    for row in rows(db, 'SELECT * FROM project'):
        facts['project ' + row['id']] = 1
        is_so(facts, 'project ' + row['id'], dict(row, machine=whose(row, row['machine'])), PROJECT + ' machine')
    for row in rows(db, 'SELECT common_dir FROM project_dir'):
        facts['directory ' + row['common_dir']] = 1
    for row in rows(db, 'SELECT * FROM session'):
        facts[session_line(row['machine'], row)] = 1
        is_so(facts, session_line(row['machine'], row), row, 'transcript_locator')
    for row in rows(db, 'SELECT id FROM machine'):
        facts['machine ' + row['id']] = 1
    table_facts(facts, 'availability_event', rows(private, 'SELECT * FROM local_limit_event'))
    for row in rows(private, 'SELECT name, value FROM secret'):
        facts['secret %s %s' % (row['name'], sha(raw(row['value'])))] = 1
    return facts


def facts(state):
    folder = os.path.join(state, STORES)
    show(state, new_facts(folder) if os.path.isdir(folder) else old_facts(state))


def was(state):
    show(state, old_facts(state))


def show(state, found):
    print('self ' + self_of(state))
    for line in sorted(found):
        for n in range(found[line]):
            print(line if n == 0 else '%s again %d' % (line, n))


def makers(key, said):
    """What can be the id of the machine that made the row which a value is of. The rows of a chain
    name no machine, but the chain does, and so does a repository without a remote."""
    words = key.split()
    table = 'chains' if words[1].startswith('chain') else words[1]
    return {json.loads(value) for value in said.get('is %s %s machine' % (table, words[2]), ())} or {*words}


def row_of(key):
    """The fact that a machine has the row which a value is of."""
    return re.sub('^binding ', 'called ', key.removeprefix('is ').rpartition(' ')[0])


def paired(*files):
    """Two machines were paired: where they said different things of one row, both say now what
    one of them did. Of an item of the settings that is the newer edit, and of a repository without
    a remote, a binding or a chain with what is below it what the machine said that made it, also
    where that is nothing. All else is as it was."""
    was, now = [], []
    for n, path in enumerate(files):
        said = collections.defaultdict(set)
        with open(path, encoding='utf-8', errors='surrogateescape') as f:
            for line in f.read().split('\n')[:-1]:
                key, _, value = line.partition(' = ')
                said[key].add(value)
        (was if n < 2 else now).append(said)
    lost = []
    for before, other, after in ((was[0], was[1], now[0]), (was[1], was[0], now[1])):
        own, others = ({key.partition(' ')[2] for key in said if key.startswith('self ')} for said in (before, other))
        for key in sorted(before.keys() | {key for key in other if key.startswith('item ')}):
            kind, held = key.partition(' ')[0], after.get(key, set())
            # A value is made of an item and of what is said here alone. And a binding of the
            # other machine can get the id that it has there, and then it is still called the same.
            if kind in ('value', 'binding'):
                continue
            if kind == 'item':
                known = before.get(key, set()) | other.get(key, set())
                newest = max(int(value.split()[0]) for value in known)
                # One edit can have two stamps, as UNTOLD says, so it is what it says that counts.
                last = {value.split()[1] for value in known if int(value.split()[0]) == newest}
                fine = held and held <= {value for value in known if value.split()[1] in last}
            elif kind == 'is':
                theirs, whose = other.get(key, set()), makers(key, before)
                known = held or whose & others and not theirs and row_of(key) in other
                fine = before[key] <= held or not whose & own and known and held <= theirs
            else:
                fine = before[key] <= held
            if not fine:
                lost.append('%s is %s and was %s' % (key, ' and '.join(sorted(held)) or 'gone',
                                                     ' or '.join(sorted(before.get(key, set()) | other.get(key, set())))))
    if lost:
        sys.exit('%d things are not what one of the two had, such as:\n%s' % (len(lost), '\n'.join(lost[:3])))


# What a machine tells no other one of a row, by table and for all tables.
UNTOLD = {
    '': ('updated_at',),
    # Both can have written the same value before there was a stamp to tell them apart, and the
    # older relevo could give one edit two stamps and keep the other one on each machine.
    'setting': ('position', 'machine', 'stamp'),
    'binding': ('cwd', 'local_doc', 'old_row'),
    'round': ('owes_entry',),
    # The first four repeat what the entry says.
    'event': ('round', 'ts', 'kind', 'direction', 'path', 'confirmed', 'delivered_at', 'route', 'admitted_at', 'old_entry'),
    'round_file': ('mtime',),
    'chain': ('plan_paths', 'repo', 'worktree', 'round_settings'),
    'chain_check': ('pid', 'started_at', 'log'),
    'list': ('ends_at',),
    'machine': ('first_seen', 'introduced_by', 'removed_at'),
}
# Of a binding or a chain that goes on, the others hear no more than this.
BEGUN = ('id', 'machine', 'name', 'project', 'feature', 'ticket', 'created_at')
# As a value these are one: nobody tells of a column that is empty.
NOTHING = ('', None, 0, '0', 'null', {}, [])
# A file of a round or a chain is told without the state folder that it lies in.
STATE_FILE = re.compile(r'^/(?:.*?/)?(\.chains/.*|[^/]+/(?:out/)?\d{3,}-.*)$')


def plain(value, key=''):
    """A value as it is told: nothing, zero and empty are one, a document is what it says, and a
    remote is without a login, or nothing when only one machine can reach it."""
    if isinstance(value, str):
        if key in ('origin_url', 'project_url'):
            return '' if re.match(r'^(?:file:|[^:]*/|[^:]*$)', value) else re.sub(r'^([a-z+]+://)?[^/]*@', r'\1', value)
        if value[:1] in ('{', '['):
            try:
                return plain(json.loads(value))
            except ValueError:
                pass
        path = STATE_FILE.match(value)
        return path[1] if path else value
    if isinstance(value, bytes):
        return value.hex()
    if isinstance(value, list):
        return [plain(item) for item in value]
    if isinstance(value, dict):
        kept = {k: plain(v, k) for k, v in value.items() if k not in ('updated_at', 'log_path')}
        return {k: v for k, v in kept.items() if v not in NOTHING}
    return value


def shared_rows(db, rounds_on):
    """Every row that two paired machines have alike. rounds_on has the round that a binding is at
    where it goes on: that one is not told before it ends. Themes are of no use any more, so
    nobody tells of them. What a machine did that is not paired came with the old data, and each
    has what cloud sync gave it."""
    mine = "owner = '' AND machine IN (SELECT machine FROM list)"
    own = "binding_id IN (SELECT id FROM binding WHERE %s)" % mine
    over = "chain_id IN (SELECT id FROM chain WHERE " + mine + " AND (status <> 'running' OR removed_at IS NOT NULL))"
    found = {}
    for table, which in (
            ('setting', "key <> 'themes'"), ('usage_limit', "scope <> 'serve' AND machine IN (SELECT machine FROM list)"),
            ('project', "machine IN (SELECT machine FROM list) AND id NOT IN (SELECT project FROM binding WHERE project IS NOT NULL AND owner <> '')"),
            ('binding', mine), ('round', own + ' AND number > 0'), ('event', own + ' AND round > 0'), ('round_file', own),
            ('chain', mine), ('chain_member', over), ('chain_event', over), ('chain_check', over),
            ('machine', "public_key <> ''"), ('list', '1'), ('entry', '1')):
        columns = 'list, number, hash' if table == 'entry' else '*'
        for row in rows(db, 'SELECT %s FROM %s WHERE %s' % (columns, table, which)):
            number = row.get('number') if table == 'round' else row.get('round')
            if 'binding_id' in row and number >= rounds_on.get(row['binding_id'], number + 1):
                continue
            goes_on = table == 'binding' and row['id'] in rounds_on or table == 'chain' and row['status'] == 'running'
            if goes_on and not row['removed_at']:
                row = {k: row[k] for k in BEGUN}
            left_out = UNTOLD[''] + UNTOLD.get(table, ())
            row = plain({k: v for k, v in row.items() if k not in left_out})
            if table != 'project' or 'origin_url' in row:
                found[table, json.dumps(row, sort_keys=True)] = row
    return found


def same(one, other):
    dbs = [stores(os.path.join(state, STORES)) for state in (one, other)]
    at = [{row['id']: row['round'] for row in rows(db, "SELECT id, round FROM binding WHERE state <> 'done' AND removed_at IS NULL")}
          for db in dbs]
    here, there = (shared_rows(db, {k: max(a.get(k, 0) for a in at) for k in own}) for db, own in zip(dbs, at))
    if here.keys() == there.keys():
        print('%d rows' % len(here))
        return
    said = []
    for ours, theirs in ((here, there), (there, here)):
        alone = sorted(ours.keys() - theirs.keys())
        said.append('%d rows that the other one has not' % len(alone))
        for table, text in alone[:3]:
            row = ours[table, text]
            near = max((r for at, r in theirs.items() if at[0] == table and at not in ours), default={},
                       key=lambda r: sum(r.get(k) == v for k, v in row.items()))
            wrong = ['%s %.120r and %.120r' % (k, row.get(k), near.get(k)) for k in sorted({*row, *near}) if row.get(k) != near.get(k)]
            said.append('  %s %s: %s' % (table, row.get('id') or row.get('key') or row.get('binding_id') or '', ', '.join(wrong[:3])))
    sys.exit('\n'.join(said))


# What only the computer that a round ran on can say of it.
OWN_WORD = ('start_kind', 'switches')
SERVER_ROUND = re.compile(r'^\d{3}-server-round(-.*)?\.json$')


def held(folder, which, key_of):
    """Every file and event of the rounds of the bindings that which selects, and what their rows
    say, by a key and number. A machine that has a word of its own for a column, which can be 0,
    keeps that, and the server's in the file with all that the server said."""
    db, out = stores(folder), collections.defaultdict(set)
    for b in list(rows(db, 'SELECT * FROM binding WHERE ' + which)):
        parts = collections.defaultdict(set)
        for row in rows(db, 'SELECT * FROM round WHERE binding_id = ?', b['id']):
            filled = {'any ' + column for column in ROUND.split() if column not in OWN_WORD and row[column] not in (None, '')}
            parts[row['number']] |= {'round', *says(row, round_columns(row)), *filled}
        for row in rows(db, 'SELECT round, name, hash FROM round_file WHERE binding_id = ?', b['id']):
            parts[row['round']].add('file ' + row['hash'])
            if SERVER_ROUND.match(row['name']):
                parts[row['round']].update(told_of(read_file(folder, row['hash'])))
        for row in rows(db, 'SELECT * FROM event WHERE binding_id = ?', b['id']):
            parts[row['round']].update(event_lines('', row['round'], row, row['entry']))
        for key in key_of(b):
            for number, has in parts.items():
                out[key, number] |= has
    return out


def told_of(manifest):
    """What a server's row said, by the names that it has in a manifest."""
    row = {name.lower(): value for name, value in (json.loads(manifest or '{}').get('row') or {}).items()}
    return says({column: row.get(column.replace('_', '')) for column in ROUND.split()}, ROUND)


def owed(state):
    """The closed rounds of clients that the old databases of a server have, by the id of their
    binding and their number, with its name. Its document says up to which one the server closed
    them. Where it does not, only the one that the binding is at is open. A round whose row does
    not say when it closed, or that has none, is closed when the log says how it ended. The second
    result are those of which neither does. What cloud sync brought of another server's rounds
    is not among them: that server offers them itself."""
    old, self_id = Old(state), self_of(state)
    names = {row['id']: named(row, self_id) for row in old.each('binding', ['id'])}
    rows_of, logged, ended = (collections.defaultdict(kind) for kind in (dict, set, set))
    for row in old.each('round', ['id']):
        rows_of[names[row['binding_id']]][row['number']] = row['closed_at']
    for row in old.each('binding_event', ['record_id', 'seq']):
        if row['round'] > 0:
            logged[row['record_id']].add(row['round'])
            if row['kind'] in ('report', 'exit', 'switch', 'stop'):
                ended[row['record_id']].add(row['round'])
    out, unsaid = {}, {}
    for row in old.each('binding_record', ['id']):
        if not row['owner'] or (row['writer'] or row['origin'] or self_id) != self_id:
            continue
        doc, has = json.loads(row['record_json']), rows_of[named(row, self_id)]
        last = (doc.get('serve') or {}).get('closed_round') or 0
        at = doc.get('round') if doc.get('state') == 'active' else 0
        closed = {n for n, closed_at in has.items() if closed_at} | ended[row['id']] | {last}
        for n in has.keys() | logged[row['id']] | {last}:
            if n > 0 and (n <= last if last else n != at):
                (out if n in closed else unsaid)[row['id'], n] = row['name']
    return out, unsaid


def served(state):
    folder, (old, unsaid) = os.path.join(state, STORES), owed(state)
    names = {(r['binding_id'], r['number']): (r['name'], r['link_id']) for r in rows(stores(folder), """SELECT s.binding_id, s.number,
        b.name, b.link_id FROM served_round s JOIN binding b ON b.id = s.binding_id
        WHERE s.needs = 2 AND s.confirmed_at IS NULL AND b.machine = ?""", self_of(state))}
    left_out = sorted(old.keys() - names.keys())
    if left_out:
        sys.exit('%d of %d closed rounds of clients do not wait to be collected, such as round %d of %s (%s)'
                 % (len(left_out), len(old), left_out[0][1], old[left_out[0]], left_out[0][0]))
    found = held(folder, "owner <> ''", lambda b: [b['id']])
    links = {row['id']: row['link_id'] for row in rows(stores(folder), 'SELECT id, link_id FROM binding')}
    unsaid = {key: (name, links.get(key[0])) for key, name in unsaid.items() if key not in names}
    json.dump([[*key, *name, sorted(found[key]), key in names] for key, name in sorted({**names, **unsaid}.items())], sys.stdout)


def copies(b):
    """The server's ids of which a machine's binding can be the copy. One that no machine had
    has the server's id, which is 26 long, with K and the machine's id behind it."""
    return {b['link_id'], b['id'][:26] if b['id'][26:27] == 'K' else b['id']}


def sources(reports):
    with open(reports) as f:
        for line in f:
            yield from json.loads(line)['sources']


def asked(reports):
    for source in sources(reports):
        if source['error']:
            print('error %s: %s' % (source['name'], source['error']))
        if source['waiting']:
            print('waiting %s: %d for %s' % (source['name'], source['waiting'], ' and '.join(source['waiting_for'])))


def no_clone(reason):
    """Whether relevo says that the repository of a round has no clone here: that it knows none, or
    that what a binding names is none. A repository of a server that is damaged is another matter."""
    named = re.match('repository (/.*?): ', reason)
    return ('relevo knows no clone of its repository here' in reason
            or "names no repository here to put the round's commits in" in reason
            or bool(named) and not os.path.exists(os.path.join(named[1], '.git')))


def collected(zen, laptop, reports, *servers):
    """Both machines have all of each round that a server held. One that no machine could take,
    because the clone of its repository is not here, has to be on its server still, and so has one
    that the server offers to nobody, because nothing says that it ended."""
    has = [held(os.path.join(state, STORES), "owner = ''", copies) for state in (zen, laptop)]
    problems = {(s['name'], p['binding'], p['round'], p['reason']) for s in sources(reports) for p in s['problems']}
    left, unsaid = 0, []
    for state, was in zip(servers[::2], servers[1::2]):
        name = os.path.basename(os.path.dirname(os.path.dirname(state)))
        with open(was) as f:
            rounds = json.load(f)
        still = held(os.path.join(state, STORES), "owner <> ''", lambda b: [b['id']])
        for binding, number, called, link, parts, offered in rounds:
            # The link can be known at one end only: to the machine's binding, or to the server's.
            missing = [part for part in parts for machine in has if part not in machine[binding, number] | machine[link or binding, number]]
            there = set(parts) <= still[binding, number]
            if not offered and there:
                unsaid.append('round %d of %s on %s' % (number, called, name))
                continue
            if not missing:
                continue
            why = [p[3] for p in problems if p[:3] == (name, called, number)]
            if not why or not all(map(no_clone, why)) or not there:
                sys.exit('round %d of %s (%s), which %s held, is not whole on both machines: %s %s'
                         % (number, called, binding, name, missing[0], why))
            left += 1
        print('%s held %d rounds' % (name, sum(offered for *_, offered in rounds)))
    print('%d of them stay there, because their repositories have no clone here' % left)
    if unsaid:
        print('%d more stay there, because nothing says that they ended, such as %s' % (len(unsaid), unsaid[0]))


def aside(state, report):
    """The rounds that only stores set aside have, which the conversion has to name."""
    self_id = self_of(state)
    with open(report) as f:
        named = {(r['binding'], r['number'], r['started']) for r in json.load(f)['aside']}
    sql = """SELECT b.id, b.name, r.number, r.started_at FROM round r JOIN binding b ON b.id = r.binding_id WHERE b.machine = ?"""
    now = {(r['id'], r['number'], r['started_at']) for r in rows(stores(os.path.join(state, STORES)), sql, self_id)}
    only = {(r['name'], r['number'], r['started_at']) for folder in glob.glob(glob.escape(state) + '/.stores.aside-*')
            for r in rows(stores(folder), sql, self_id) if (r['id'], r['number'], r['started_at']) not in now}
    if named != only:
        sys.exit('of the rounds that only the stores set aside have, the conversion names %d and there are %d: %s'
                 % (len(named), len(only), sorted(named ^ only)[:3]))
    for line in sorted(only):
        print(*line)


def clones(state):
    old, seen = Old(state), set()
    for row in old.each('binding_record', ['id']):
        doc = json.loads(row['record_json'])
        seen |= {doc.get('repo'), doc.get('worktree'), row['cwd']}
    seen |= {os.path.dirname(row['common_dir'] or '') for row in old.each('repo', ['id'])}
    print('\n'.join(sorted(p for p in seen if p and os.path.exists(os.path.join(p, '.git')))))


def stopped(folder):
    for pid in ours(folder):
        try:
            if os.readlink('/proc/%d/exe' % pid).endswith(' (deleted)'):
                sys.exit('process %d still runs' % pid)
        except OSError:
            pass  # it ended


def ports(n):
    held = [socket.create_server(('127.0.0.1', 0)) for _ in range(int(n))]
    print(' '.join(str(s.getsockname()[1]) for s in held))


def ours(folder):
    """The processes whose home is in the folder. Nothing else has one there."""
    home = b'\0HOME=' + os.fsencode(folder) + b'/'
    for name in os.listdir('/proc'):
        try:
            with open('/proc/%s/environ' % name, 'rb') as f:
                if name.isdigit() and home in b'\0' + f.read():
                    yield int(name)
        except OSError:
            pass  # it ended, or it is another user's


def address(text):
    host, port = text.split(':')
    words = [bytes.fromhex(host[i:i + 8])[::-1] for i in range(0, len(host), 8)]
    host = socket.inet_ntop(socket.AF_INET if len(words) == 1 else socket.AF_INET6, b''.join(words))
    return host.replace('::ffff:', ''), int(port, 16)


def strange(folder, allowed):
    sockets = set()
    for pid in ours(folder):
        try:
            links = [os.readlink(e.path) for e in os.scandir('/proc/%d/fd' % pid)]
        except OSError:
            continue  # it ended
        sockets |= {link[8:-1] for link in links if link.startswith('socket:[')}
    for table in ('tcp', 'tcp6', 'udp', 'udp6'):
        try:
            with open('/proc/net/' + table) as f:
                lines = f.read().splitlines()[1:]
        except OSError:
            continue  # this system has no IPv6
        for fields in map(str.split, lines):
            if fields[9] not in sockets:
                continue
            here, there = address(fields[1]), address(fields[2])
            if there[1] == 0:
                there = here  # it listens
            if there[0] != '127.0.0.1' or not {here[1], there[1]} & allowed:
                yield '%s %s:%d' % (table, *there)


def watch(folder, out, *allowed):
    allowed, seen, parent = {int(p) for p in allowed}, set(), os.getppid()
    while os.getppid() == parent:
        for line in set(strange(folder, allowed)) - seen:
            seen.add(line)
            with open(out, 'a') as f:
                print(line, file=f)
        time.sleep(0.2)


def stop(folder):
    for how, limit in ((signal.SIGTERM, 60), (signal.SIGKILL, 10)):
        until = time.monotonic() + limit
        asked = set()
        while time.monotonic() < until:
            left = [pid for pid in ours(folder) if pid != os.getpid()]
            if not left:
                return
            for pid in set(left) - asked:
                try:
                    # The handle stays with this one process when its number is given to another.
                    handle = os.pidfd_open(pid)
                    if pid in ours(folder):
                        signal.pidfd_send_signal(handle, how)
                    asked.add(pid)
                    select.select([handle], [], [], 0.2)
                    os.close(handle)
                except ProcessLookupError:
                    pass
            time.sleep(0.05)
    sys.exit('still running: %s' % left)


if __name__ == '__main__':
    commands = {'facts': facts, 'was': was, 'same': same, 'asked': asked, 'served': served, 'collected': collected, 'aside': aside,
                'paired': paired, 'stopped': stopped, 'clones': clones, 'ports': ports, 'watch': watch, 'stop': stop}
    if len(sys.argv) < 2 or sys.argv[1] not in commands:
        sys.exit(__doc__)
    commands[sys.argv[1]](*sys.argv[2:])
