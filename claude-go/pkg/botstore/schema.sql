-- Super Desk bot.db schema. All statements are idempotent (IF NOT EXISTS).

CREATE TABLE IF NOT EXISTS bot_items (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL DEFAULT '',
    meta TEXT NOT NULL DEFAULT '',
    subject_key TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'needs_you',
    irreversible INTEGER NOT NULL DEFAULT 0,
    tier TEXT NOT NULL DEFAULT '',
    options_json TEXT NOT NULL DEFAULT '[]',
    resolution_json TEXT NOT NULL DEFAULT '',
    origin_chat_msg_id TEXT NOT NULL DEFAULT '',
    snooze_until TEXT NOT NULL DEFAULT '',
    dedupe_key TEXT NOT NULL DEFAULT '',
    version INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_bot_items_active_dedupe
    ON bot_items(user_id, dedupe_key)
    WHERE state IN ('needs_you', 'snoozed') AND dedupe_key <> '';
CREATE INDEX IF NOT EXISTS idx_bot_items_user_state ON bot_items(user_id, state);
CREATE INDEX IF NOT EXISTS idx_bot_items_user_updated ON bot_items(user_id, updated_at);

CREATE TABLE IF NOT EXISTS questions (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    item_id TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    subject_key TEXT NOT NULL DEFAULT '',
    question TEXT NOT NULL DEFAULT '',
    options_json TEXT NOT NULL DEFAULT '[]',
    allow_multiple INTEGER NOT NULL DEFAULT 0,
    state TEXT NOT NULL DEFAULT 'open',
    answer_text TEXT NOT NULL DEFAULT '',
    answer_option_id TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    answered_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_questions_user_run_state ON questions(user_id, run_id, state);
CREATE INDEX IF NOT EXISTS idx_questions_item_id ON questions(item_id);

CREATE TABLE IF NOT EXISTS runs (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    subject_key TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    host_run_id TEXT NOT NULL DEFAULT '',
    parent_run_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'queued',
    prompt TEXT NOT NULL DEFAULT '',
    reply TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    model_alias TEXT NOT NULL DEFAULT '',
    attempt INTEGER NOT NULL DEFAULT 1,
    fence_token INTEGER NOT NULL DEFAULT 1,
    lease_owner TEXT NOT NULL DEFAULT '',
    lease_until TEXT NOT NULL DEFAULT '',
    result_card_json TEXT NOT NULL DEFAULT '',
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    started_at TEXT NOT NULL DEFAULT '',
    finished_at TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    cancel_reason TEXT NOT NULL DEFAULT '',
    cancel_source TEXT NOT NULL DEFAULT '',
    budget_json TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_runs_user_subject_state ON runs(user_id, subject_key, state);
CREATE INDEX IF NOT EXISTS idx_runs_session_state ON runs(session_id, state);
CREATE INDEX IF NOT EXISTS idx_runs_user_state ON runs(user_id, state);

CREATE TABLE IF NOT EXISTS run_inputs (
    id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    subject_key TEXT NOT NULL DEFAULT '',
    user_id TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    text TEXT NOT NULL DEFAULT '',
    disposition TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'queued',
    created_at TEXT NOT NULL,
    consumed_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_run_inputs_user_session_state ON run_inputs(user_id, session_id, state);

CREATE TABLE IF NOT EXISTS subjects (
    user_id TEXT NOT NULL,
    key TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    species TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL DEFAULT '',
    host TEXT NOT NULL DEFAULT '',
    color TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT '',
    bubble TEXT NOT NULL DEFAULT '',
    progress REAL,
    steer INTEGER NOT NULL DEFAULT 0,
    supplement INTEGER NOT NULL DEFAULT 0,
    session_id TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL DEFAULT '',
    template_hash TEXT NOT NULL DEFAULT '',
    updated_seq INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (user_id, key)
);
CREATE INDEX IF NOT EXISTS idx_subjects_user ON subjects(user_id);

CREATE TABLE IF NOT EXISTS chat_messages (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    seq INTEGER NOT NULL UNIQUE
);
CREATE INDEX IF NOT EXISTS idx_chat_messages_user_seq ON chat_messages(user_id, seq);

CREATE TABLE IF NOT EXISTS event_log (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id TEXT NOT NULL,
    type TEXT NOT NULL,
    entity_id TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_event_log_user_seq ON event_log(user_id, seq);

CREATE TABLE IF NOT EXISTS desk_layouts (
    user_id TEXT PRIMARY KEY,
    version INTEGER NOT NULL DEFAULT 1,
    doc_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

-- Internal revision snapshots for exact three-way layout merges.
CREATE TABLE IF NOT EXISTS desk_layout_revs (
    user_id TEXT NOT NULL,
    version INTEGER NOT NULL,
    doc_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (user_id, version)
);

CREATE TABLE IF NOT EXISTS confirm_tokens (
    token_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    action_hash TEXT NOT NULL,
    summary TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL,
    used_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS wakeups (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    subject_key TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    due_at TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT '',
    ref_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'pending',
    created_at TEXT NOT NULL,
    done_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_wakeups_user_due ON wakeups(user_id, due_at);

CREATE TABLE IF NOT EXISTS focus_states (
    user_id TEXT PRIMARY KEY,
    active INTEGER NOT NULL DEFAULT 0,
    until TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS receipts (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    action_id TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    response_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (user_id, action_id)
);

CREATE TABLE IF NOT EXISTS legacy_id_map (
    legacy_kind TEXT NOT NULL,
    legacy_id TEXT NOT NULL,
    bot_id TEXT NOT NULL,
    imported_at TEXT NOT NULL,
    PRIMARY KEY (legacy_kind, legacy_id)
);
