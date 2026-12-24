-- The private database: what never leaves this machine.

CREATE TABLE secret (
    name TEXT PRIMARY KEY,
    value BLOB NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE session_consent (
    harness_kind TEXT NOT NULL,
    session_id TEXT NOT NULL,
    answer TEXT,
    answer_at TEXT,
    told TEXT,
    told_at TEXT,
    PRIMARY KEY (harness_kind, session_id)
);

CREATE TABLE kv (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

-- What moves on every tick of a running round and means nothing elsewhere. See
-- store's live overlay.
CREATE TABLE live (
    binding_id TEXT PRIMARY KEY,
    doc TEXT NOT NULL
);

-- A process relevo may have started. The row is there before the process is, so a
-- relevo that dies in between leaves something to look for.
CREATE TABLE runner (
    binding_id TEXT NOT NULL,      -- or the chain's id, for one of its checks
    round INTEGER NOT NULL,        -- or the check's number in its chain
    part TEXT NOT NULL,            -- round, gate, check, consult/<id>
    owner TEXT NOT NULL,
    token TEXT NOT NULL,
    unit TEXT NOT NULL,            -- its scope, empty when it has none
    site TEXT NOT NULL,            -- the boot, process namespace and user it was started under
    state TEXT NOT NULL CHECK (state IN ('starting', 'running')),
    pid INTEGER NOT NULL DEFAULT 0,
    started_at INTEGER NOT NULL DEFAULT 0,
    log_path TEXT NOT NULL,
    at TEXT NOT NULL,
    -- JSON of what the start was about to save, NULL once the record in the shared
    -- file names the process.
    intent TEXT,
    PRIMARY KEY (binding_id, part, round)
);
CREATE INDEX runner_open ON runner(owner) WHERE intent IS NOT NULL;

-- Why this machine alone could not use a candidate, such as a start that failed.
CREATE TABLE local_limit (
    scope TEXT NOT NULL,           -- as usage_limit's
    subject TEXT NOT NULL,         -- a candidate token
    value TEXT NOT NULL,           -- JSON array of entries
    PRIMARY KEY (scope, subject)
);

-- The history of local_limit, with the columns of usage_limit_event.
CREATE TABLE local_limit_event (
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
CREATE INDEX local_limit_event_at ON local_limit_event(at_ms);

CREATE TABLE latency_sample (
    id TEXT PRIMARY KEY,
    at_ms INTEGER NOT NULL,
    token TEXT NOT NULL,
    host TEXT NOT NULL DEFAULT '',
    ttft_ms INTEGER NOT NULL,
    total_ms INTEGER NOT NULL,
    err TEXT NOT NULL DEFAULT '',
    machine TEXT NOT NULL
);
CREATE INDEX latency_sample_at ON latency_sample(at_ms);

-- The machines this one was paired with. Their names and keys are in the shared
-- database, so that no machine has two records of one.
CREATE TABLE peer (
    machine TEXT PRIMARY KEY,
    address TEXT NOT NULL DEFAULT '',      -- empty on the machine that invited
    fingerprint TEXT NOT NULL DEFAULT '',
    dials INTEGER NOT NULL,                -- 1 on the machine that joined
    paired_at TEXT NOT NULL,
    -- What the last exchange left.
    synced_at TEXT,
    behind INTEGER NOT NULL DEFAULT 0,     -- entries it had that this machine had not
    skew_ms INTEGER NOT NULL DEFAULT 0,    -- how far its clock is ahead
    version INTEGER NOT NULL DEFAULT 0,    -- the sync version it speaks
    error TEXT NOT NULL DEFAULT ''         -- a word, never the text of an error
);

-- How far each peer said it has each list.
CREATE TABLE peer_head (
    machine TEXT NOT NULL,
    list TEXT NOT NULL,
    number INTEGER NOT NULL,
    PRIMARY KEY (machine, list)
);

CREATE TABLE invite (
    id TEXT PRIMARY KEY,
    code BLOB NOT NULL,
    expires_at TEXT NOT NULL,
    tries INTEGER NOT NULL DEFAULT 0
);
