-- The shared database: the history and the settings of this installation.

-- store_meta holds the facts about this file that must change in the same
-- transaction as the rows they describe: the hybrid clock's position, the
-- settings' version and which of their sections are there but empty, what was
-- last captured from the settings files, and the two usage-limit ledgers.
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

-- When a usage limit or a repository's answer was last edited here. A setting
-- carries its own stamp.
CREATE TABLE config_write_stamp (
    key TEXT PRIMARY KEY,
    stamp TEXT NOT NULL
);

CREATE TABLE installation (
    id TEXT PRIMARY KEY,
    label TEXT NOT NULL,
    first_seen TEXT NOT NULL,
    last_seen TEXT NOT NULL
);

CREATE TABLE availability_event (
    id TEXT PRIMARY KEY,
    at_ms INTEGER NOT NULL,
    kind TEXT NOT NULL,
    provider TEXT NOT NULL,
    account TEXT NOT NULL DEFAULT '',
    token TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL,
    binding TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    since_ms INTEGER,
    machine TEXT NOT NULL
);

CREATE TABLE repo (
    id TEXT PRIMARY KEY,
    origin_url TEXT,
    common_dir TEXT,
    first_seen TEXT NOT NULL,
    mastermind_consent TEXT,
    consent_at TEXT,
    machine TEXT NOT NULL
);
CREATE UNIQUE INDEX repo_machine_common_dir_uidx ON repo(machine, common_dir) WHERE common_dir IS NOT NULL;
CREATE UNIQUE INDEX repo_machine_origin_url_uidx ON repo(machine, origin_url) WHERE origin_url IS NOT NULL;

CREATE TABLE mastermind (
    id TEXT PRIMARY KEY,
    harness_kind TEXT NOT NULL,
    session_id TEXT NOT NULL,
    transcript_locator TEXT,
    first_seen TEXT NOT NULL,
    last_seen TEXT NOT NULL,
    machine TEXT NOT NULL
);
CREATE UNIQUE INDEX mastermind_machine_harness_session_uidx ON mastermind(machine, harness_kind, session_id);

CREATE TABLE binding (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    repo_id TEXT REFERENCES repo(id),
    mastermind_id TEXT REFERENCES mastermind(id),
    feature TEXT,
    forked_from_binding_id TEXT REFERENCES binding(id),
    forked_from_round INTEGER,
    cwd TEXT NOT NULL,
    worktree TEXT,
    branch TEXT,
    base_commit TEXT,
    tier TEXT,
    gate TEXT,
    builder_mode TEXT NOT NULL,
    server TEXT,
    created_at TEXT NOT NULL,
    final_state TEXT,
    archived_at TEXT,
    archive_path TEXT,
    ingest_source TEXT NOT NULL,
    ticket TEXT,
    machine TEXT NOT NULL
);
CREATE INDEX binding_feature_idx ON binding(feature);
CREATE INDEX binding_mastermind_id_idx ON binding(mastermind_id);
CREATE UNIQUE INDEX binding_machine_name_created_at_uidx ON binding(machine, name, created_at);
CREATE INDEX binding_repo_id_idx ON binding(repo_id);

CREATE TABLE round (
    id TEXT PRIMARY KEY,
    binding_id TEXT NOT NULL REFERENCES binding(id),
    number INTEGER NOT NULL,
    started_at TEXT NOT NULL,
    closed_at TEXT,
    outcome TEXT NOT NULL,
    candidate TEXT,
    harness TEXT,
    provider TEXT,
    model TEXT,
    mode TEXT,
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
    switches INTEGER NOT NULL,
    actor TEXT NOT NULL DEFAULT 'builder',
    account TEXT,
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
    rusage_ev_oom_kill INTEGER
);
CREATE UNIQUE INDEX round_binding_number_uidx ON round(binding_id, number);
CREATE INDEX round_candidate_idx ON round(harness, provider, model);
CREATE INDEX round_started_at_idx ON round(started_at);

CREATE TABLE event (
    id TEXT PRIMARY KEY,
    binding_id TEXT NOT NULL REFERENCES binding(id),
    round_id TEXT REFERENCES round(id),
    seq INTEGER NOT NULL,
    ts TEXT NOT NULL,
    kind TEXT NOT NULL,
    direction TEXT NOT NULL,
    note TEXT,
    path TEXT,
    delivered_at TEXT,
    confirmed INTEGER NOT NULL,
    late INTEGER NOT NULL,
    flagged INTEGER,
    flagged_by TEXT,
    entry_json TEXT NOT NULL
);
CREATE INDEX event_binding_round_seq_idx ON event(binding_id, round_id, seq);
CREATE UNIQUE INDEX event_binding_seq_uidx ON event(binding_id, seq);

CREATE TABLE ingest_cursor (
    source TEXT PRIMARY KEY,
    byte_offset INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    whole_sha TEXT,
    updated_at TEXT NOT NULL
);

-- origin is the machine that made a record and machine the one that writes it.
-- A record made here and written elsewhere keeps its name taken here.
CREATE TABLE binding_record (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    state TEXT NOT NULL,
    round INTEGER NOT NULL,
    cwd TEXT NOT NULL,
    record_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    viewed_at TEXT,
    archived_at TEXT,
    origin TEXT NOT NULL,
    link_origin TEXT,
    link_id TEXT,
    machine TEXT NOT NULL
);
CREATE UNIQUE INDEX binding_record_machine_owner_name_uidx ON binding_record(machine, owner, name) WHERE archived_at IS NULL;

CREATE TABLE binding_event (
    record_id TEXT NOT NULL REFERENCES binding_record(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    ts TEXT NOT NULL,
    round INTEGER NOT NULL,
    direction TEXT NOT NULL,
    kind TEXT NOT NULL,
    confirmed INTEGER NOT NULL,
    delivered_at TEXT,
    route TEXT,
    entry_json TEXT NOT NULL,
    PRIMARY KEY (record_id, seq)
);

-- One file of a round. Its contents are in the files folder, under hash.
-- binding_id is a binding_record's id or a binding's: both name bindings whose
-- files are read here, so no one table can be referred to.
CREATE TABLE round_file (
    binding_id TEXT NOT NULL,
    name TEXT NOT NULL,
    round INTEGER NOT NULL,
    hash TEXT NOT NULL,
    bytes INTEGER NOT NULL,
    mtime TEXT NOT NULL,
    PRIMARY KEY (binding_id, name)
);
CREATE INDEX round_file_hash ON round_file(hash);
CREATE INDEX round_file_round ON round_file(binding_id, round);

CREATE TABLE chains (
    id TEXT PRIMARY KEY,
    machine TEXT NOT NULL,
    owner TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    status TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    phase TEXT NOT NULL,
    step TEXT NOT NULL,
    plan INTEGER NOT NULL,
    plans INTEGER NOT NULL,
    plan_paths TEXT NOT NULL,            -- JSON array of the stored plan copies
    corrections INTEGER NOT NULL DEFAULT 0,
    awaiting_member TEXT NOT NULL DEFAULT '',
    awaiting_round INTEGER NOT NULL DEFAULT 0,
    settings TEXT NOT NULL DEFAULT '{}', -- JSON of the resolved settings
    builder TEXT NOT NULL,
    reviewer TEXT NOT NULL DEFAULT '',
    planner TEXT NOT NULL DEFAULT '',
    security TEXT NOT NULL DEFAULT '',
    base TEXT NOT NULL DEFAULT '',
    branch TEXT NOT NULL DEFAULT '',
    repo TEXT NOT NULL DEFAULT '',
    worktree TEXT NOT NULL DEFAULT '',
    feature TEXT NOT NULL DEFAULT '',
    ticket TEXT NOT NULL DEFAULT '',
    server TEXT NOT NULL DEFAULT '',
    mastermind_id TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    plan_start_commit TEXT NOT NULL DEFAULT '',
    workflow TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT '',
    parent TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX chains_machine_owner_name_uidx ON chains(machine, owner, name);
CREATE INDEX chains_owner_builder_idx ON chains(owner, builder);
CREATE INDEX chains_owner_planner_idx ON chains(owner, planner);
CREATE INDEX chains_owner_reviewer_idx ON chains(owner, reviewer);
CREATE INDEX chains_owner_security_idx ON chains(owner, security);

CREATE TABLE chain_member (
    chain_id TEXT NOT NULL,
    binding TEXT NOT NULL,
    actor TEXT NOT NULL,
    seq INTEGER NOT NULL,
    PRIMARY KEY (chain_id, binding)
);
CREATE INDEX chain_member_binding_idx ON chain_member(binding);

CREATE TABLE chain_event (
    chain_id TEXT NOT NULL REFERENCES chains(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    ts TEXT NOT NULL,
    phase TEXT NOT NULL,
    step TEXT NOT NULL,
    member TEXT NOT NULL,
    round INTEGER NOT NULL,
    event TEXT NOT NULL,   -- JSON: {"kind":"builder_closed","outcome":"done","gate":"green"}
    action TEXT NOT NULL,  -- JSON: {"kind":"send","member":"x-rev","seed":"reviewer"}
    reason TEXT NOT NULL DEFAULT '',
    plan INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chain_id, seq)
);

CREATE TABLE chain_check (
    chain_id TEXT NOT NULL,
    run INTEGER NOT NULL,
    step TEXT NOT NULL,
    visit INTEGER NOT NULL,
    command TEXT NOT NULL,
    pid INTEGER NOT NULL DEFAULT 0,
    started_at INTEGER NOT NULL DEFAULT 0,
    attempt INTEGER NOT NULL DEFAULT 0,
    result TEXT NOT NULL DEFAULT '',
    exit_code INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    log TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    PRIMARY KEY (chain_id, run)
);
