-- The shared database: the history and the settings of this installation.

-- store_meta holds the facts about this file that must change in the same
-- transaction as the rows they describe: the hybrid clock's position, the
-- settings' version and which of their sections are there but empty, what was last
-- captured from the settings files, and which list of changes is this machine's.
CREATE TABLE store_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);

-- One row per item of the settings: "candidates/sonnet", "actors/builder", or
-- "policy" for a section edited as a whole. A removed item keeps its row, so that
-- its removal can win over an older edit made elsewhere.
CREATE TABLE setting (
    key TEXT PRIMARY KEY,
    value TEXT,                    -- NULL exactly when removed
    stamp INTEGER NOT NULL,        -- of the last edit a person made; 0 is none
    machine TEXT NOT NULL,         -- which machine that edit was made on
    updated_at TEXT NOT NULL,
    position INTEGER NOT NULL,     -- orders the items of a section that is a list; 0 in the others
    removed INTEGER NOT NULL DEFAULT 0,
    CHECK ((value IS NULL) = (removed = 1))
);

-- What this machine overrides: one merge patch over one setting. Local, like
-- nothing else here that a person sets.
CREATE TABLE setting_local (
    key TEXT PRIMARY KEY,
    patch TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE setting_revision (
    rev INTEGER PRIMARY KEY,
    at TEXT NOT NULL,
    source TEXT NOT NULL,
    message TEXT NOT NULL,
    version INTEGER NOT NULL,      -- the settings' version after this write
    changes TEXT NOT NULL,         -- JSON array; "[]" only for a baseline
    snapshot TEXT NOT NULL         -- all the shared settings after the write
);

-- Local: an edit that lost to one from another machine, until the owner saw it.
CREATE TABLE setting_conflict (
    key TEXT NOT NULL,
    kept_stamp INTEGER NOT NULL,
    kept_machine TEXT NOT NULL,
    lost_stamp INTEGER NOT NULL,
    lost_machine TEXT NOT NULL,
    lost_rev INTEGER NOT NULL,
    at TEXT NOT NULL,
    seen_at TEXT,
    PRIMARY KEY (key, lost_stamp, lost_machine)
);

-- The usage limits a provider enforces on an account, which every machine that
-- uses it meets. What only this machine ran into is local_limit in the private
-- database. A cleared limit keeps its row, so that the clear can win over an older
-- reading of the limit.
CREATE TABLE usage_limit (
    scope TEXT NOT NULL,           -- '' this machine's rounds, 'serve' those it runs for clients
    subject TEXT NOT NULL,         -- "anthropic" or "anthropic@work"
    value TEXT,                    -- JSON array of entries; NULL exactly when cleared
    stamp INTEGER NOT NULL,
    machine TEXT NOT NULL,         -- which machine that edit was made on
    updated_at TEXT NOT NULL,
    PRIMARY KEY (scope, subject)
);

-- Every usage limit that was hit or cleared. Nothing deletes a row; what reads
-- the table asks for a window of it.
CREATE TABLE usage_limit_event (
    id TEXT PRIMARY KEY,
    machine TEXT NOT NULL,
    at_ms INTEGER NOT NULL,
    kind TEXT NOT NULL,
    provider TEXT NOT NULL,
    account TEXT NOT NULL DEFAULT '',
    token TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL,
    binding TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    since_ms INTEGER
);
CREATE INDEX usage_limit_event_at ON usage_limit_event(at_ms);

-- A repository, under an id that two machines make alike from its remote URL. One
-- without a remote is known by its directory on one machine.
CREATE TABLE project (
    id TEXT PRIMARY KEY,
    origin_url TEXT UNIQUE,
    label TEXT NOT NULL,
    first_seen TEXT NOT NULL,
    machine TEXT NOT NULL,         -- which machine made the row, or the answer stamp dates
    consent TEXT,
    consent_at TEXT,
    stamp INTEGER NOT NULL DEFAULT 0  -- of the last answer a person gave or took back; 0 is none
);

-- Local: which project a git common directory of this machine belongs to.
CREATE TABLE project_dir (
    common_dir TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES project(id)
);

-- Local: the harness sessions that owned bindings.
CREATE TABLE session (
    id TEXT PRIMARY KEY,
    machine TEXT NOT NULL,
    harness_kind TEXT NOT NULL,
    session_id TEXT NOT NULL,
    transcript_locator TEXT,
    first_seen TEXT NOT NULL,
    last_seen TEXT NOT NULL,
    UNIQUE (machine, harness_kind, session_id)
);

-- One binding, live or not. Its rounds, events and files stay when it leaves the
-- live list, and its name is free again: what belongs to it is found by its id.
CREATE TABLE binding (
    id TEXT PRIMARY KEY,
    machine TEXT NOT NULL,                  -- the one that writes it
    owner TEXT NOT NULL DEFAULT '',         -- the client a server holds it for
    name TEXT NOT NULL,
    project TEXT,
    project_url TEXT,
    feature TEXT,
    ticket TEXT,
    state TEXT NOT NULL,
    round INTEGER NOT NULL,
    mastermind_id TEXT,
    server TEXT,
    created_at TEXT NOT NULL,
    finished_at TEXT,                       -- when its state last became done
    removed_at TEXT,                        -- off the live list; the history stays
    doc TEXT NOT NULL,                      -- the JSON document without local fields
    link_machine TEXT NOT NULL DEFAULT '',
    link_id TEXT NOT NULL DEFAULT '',
    -- local
    cwd TEXT NOT NULL DEFAULT '',
    local_doc TEXT NOT NULL DEFAULT '{}',
    updated_at TEXT NOT NULL,
    old_row TEXT                            -- JSON: what only an older relevo's history row had, or had otherwise
);
CREATE UNIQUE INDEX binding_live_name ON binding(machine, owner, name) WHERE removed_at IS NULL;
CREATE INDEX binding_name ON binding(name);
CREATE INDEX binding_link ON binding(link_machine, link_id) WHERE link_id <> '';

-- One round, computed from its binding's log in the transaction that writes the
-- log. The columns up to server repeat the binding's, so that a history needs no
-- other table.
CREATE TABLE round (
    binding_id TEXT NOT NULL REFERENCES binding(id),
    number INTEGER NOT NULL,
    machine TEXT NOT NULL,
    owner TEXT NOT NULL DEFAULT '',
    binding_name TEXT NOT NULL,
    project TEXT,
    project_url TEXT,
    feature TEXT,
    ticket TEXT,
    mastermind_id TEXT,
    server TEXT,
    started_at TEXT NOT NULL,
    closed_at TEXT,
    outcome TEXT NOT NULL,
    needs_owner TEXT,                       -- the reason, while it waits for the owner
    candidate TEXT,
    account TEXT,
    harness TEXT,
    provider TEXT,
    model TEXT,
    mode TEXT,
    actor TEXT,
    tier TEXT,
    commits INTEGER,
    tree TEXT,
    gate_result TEXT,
    gate_exit INTEGER,
    gate_duration_ms INTEGER,
    in_tokens INTEGER,
    cache_tokens INTEGER,
    write_tokens INTEGER,
    out_tokens INTEGER,
    cost_usd REAL,
    cost_basis TEXT,
    report_outcome TEXT,
    switches INTEGER NOT NULL DEFAULT 0,
    queue_wait_ms INTEGER,
    start_kind TEXT,
    rusage_cpu_ms INTEGER,
    rusage_peak_mem_bytes INTEGER,
    rusage_base_bytes INTEGER,
    rusage_burst_bytes INTEGER,
    rusage_burst_secs INTEGER,
    rusage_cpu_some_usec INTEGER,
    rusage_cpu_full_usec INTEGER,
    rusage_mem_some_usec INTEGER,
    rusage_mem_full_usec INTEGER,
    rusage_io_some_usec INTEGER,
    rusage_io_full_usec INTEGER,
    rusage_ev_high INTEGER,
    rusage_ev_max INTEGER,
    rusage_ev_oom_kill INTEGER,
    -- local
    owes_entry INTEGER NOT NULL DEFAULT 0,  -- 1 while news of it waits for its last file
    PRIMARY KEY (binding_id, number)
);
CREATE INDEX round_owes_entry ON round(binding_id) WHERE owes_entry = 1;
CREATE INDEX round_started ON round(started_at);
CREATE INDEX round_open ON round(machine) WHERE closed_at IS NULL;

CREATE TABLE event (
    binding_id TEXT NOT NULL REFERENCES binding(id),
    seq INTEGER NOT NULL,
    round INTEGER NOT NULL,
    ts TEXT NOT NULL,
    kind TEXT NOT NULL,
    direction TEXT NOT NULL,
    entry TEXT NOT NULL,                    -- the JSON log entry without path and delivery facts
    -- local
    path TEXT,
    confirmed INTEGER NOT NULL DEFAULT 0,
    delivered_at TEXT,
    route TEXT,
    admitted_at TEXT,
    old_entry TEXT,                         -- what an older relevo's history said, where it differed
    PRIMARY KEY (binding_id, seq)
);
CREATE INDEX event_round ON event(binding_id, round);
CREATE INDEX event_unconfirmed ON event(binding_id) WHERE confirmed = 0;

-- One file of a round. Its contents are in the files folder, under hash.
CREATE TABLE round_file (
    binding_id TEXT NOT NULL REFERENCES binding(id),
    name TEXT NOT NULL,
    round INTEGER NOT NULL,
    hash TEXT NOT NULL,
    bytes INTEGER NOT NULL,
    mtime TEXT NOT NULL,
    PRIMARY KEY (binding_id, name)
);
CREATE INDEX round_file_hash ON round_file(hash);
CREATE INDEX round_file_round ON round_file(binding_id, round);

-- Local, on a server: which closed rounds it holds for a client, and which of them
-- the client has.
CREATE TABLE served_round (
    binding_id TEXT NOT NULL REFERENCES binding(id),
    number INTEGER NOT NULL,
    closed_at TEXT NOT NULL,
    manifest TEXT NOT NULL,                 -- the manifest's hash; '' when none was made
    confirmed_at TEXT,
    needs INTEGER NOT NULL DEFAULT 1,       -- 2 for one from before the conversion, which any client may collect
    PRIMARY KEY (binding_id, number)
);

CREATE TABLE chain (
    id TEXT PRIMARY KEY,
    machine TEXT NOT NULL,
    owner TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    status TEXT NOT NULL,
    reason TEXT,
    phase TEXT,
    step TEXT,
    parent TEXT,
    plan INTEGER,
    plans INTEGER,
    corrections INTEGER,
    awaiting_member TEXT,
    awaiting_round INTEGER,
    workflow TEXT,
    state TEXT,
    settings TEXT,                          -- JSON of the resolved settings
    builder TEXT,
    reviewer TEXT,
    planner TEXT,
    security TEXT,
    base TEXT,
    branch TEXT,
    project TEXT,
    feature TEXT,
    ticket TEXT,
    server TEXT,
    mastermind_id TEXT,
    plan_start_commit TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    removed_at TEXT,
    -- local
    plan_paths TEXT,                        -- JSON array of the stored plan copies
    repo TEXT,
    worktree TEXT,
    round_settings TEXT                     -- JSON by actor: what the chain's rounds run with
);
CREATE UNIQUE INDEX chain_live_name ON chain(machine, owner, name) WHERE removed_at IS NULL;
-- The daemon asks for the chain of each binding every few seconds, and this answers without
-- reading the documents of the chains.
CREATE INDEX chain_live_members ON chain(machine, owner, builder, reviewer, planner, security) WHERE removed_at IS NULL;

CREATE TABLE chain_member (
    chain_id TEXT NOT NULL REFERENCES chain(id) ON DELETE CASCADE,
    binding TEXT NOT NULL,
    actor TEXT NOT NULL,
    seq INTEGER NOT NULL,
    PRIMARY KEY (chain_id, binding)
);
CREATE INDEX chain_member_binding ON chain_member(binding);

CREATE TABLE chain_event (
    chain_id TEXT NOT NULL REFERENCES chain(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    ts TEXT NOT NULL,
    phase TEXT,
    step TEXT,
    member TEXT,
    round INTEGER,
    event TEXT NOT NULL,   -- JSON: {"kind":"builder_closed","outcome":"done","gate":"green"}
    action TEXT,           -- JSON: {"kind":"send","member":"x-rev","seed":"reviewer"}
    reason TEXT,
    plan INTEGER,
    PRIMARY KEY (chain_id, seq)
);

CREATE TABLE chain_check (
    chain_id TEXT NOT NULL REFERENCES chain(id) ON DELETE CASCADE,
    run INTEGER NOT NULL,
    step TEXT,
    visit INTEGER,
    command TEXT,
    attempt INTEGER,
    result TEXT,
    exit_code INTEGER,
    duration_ms INTEGER,
    note TEXT,
    created_at TEXT NOT NULL,
    -- local
    pid INTEGER,
    started_at INTEGER,
    log TEXT,
    PRIMARY KEY (chain_id, run)
);

-- The machines of the owner. One with no public key is known only from rows it wrote.
CREATE TABLE machine (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    public_key TEXT NOT NULL DEFAULT '',
    first_seen TEXT NOT NULL,
    introduced_by TEXT,
    removed_at TEXT
);

-- The lists of changes: this machine's own and the others'. A machine has one list and one
-- key for life, so what it says is in one order on every machine.
CREATE TABLE list (
    id TEXT PRIMARY KEY,
    machine TEXT NOT NULL,
    public_key TEXT NOT NULL,
    ends_at INTEGER                -- the last number accepted, once its machine was removed or lost its key
);
CREATE UNIQUE INDEX list_machine ON list(machine);

-- An entry is written in the transaction of the change it tells of and never changes.
CREATE TABLE entry (
    list TEXT NOT NULL REFERENCES list(id),
    number INTEGER NOT NULL,
    at TEXT NOT NULL,
    kind TEXT NOT NULL,
    key TEXT NOT NULL,
    value BLOB NOT NULL,           -- zstd of the JSON value
    files TEXT NOT NULL,           -- JSON array of hashes, sorted
    hash BLOB NOT NULL,
    signature BLOB NOT NULL,
    applied INTEGER NOT NULL,      -- 0: this version can do nothing with it, so it is tried again at a start
    PRIMARY KEY (list, number)
) WITHOUT ROWID;
CREATE INDEX entry_unapplied ON entry(list, number) WHERE applied = 0;
CREATE INDEX entry_key ON entry(kind, key);
