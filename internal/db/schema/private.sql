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
