-- Deterministic Holt v1 SQLite schema and seed fixture.
-- Matches the initial Go schema introduced in commit 3f1c2ba.

CREATE TABLE memories (
    id TEXT PRIMARY KEY,
    bucket TEXT NOT NULL CHECK (bucket IN ('personal', 'team')),
    scope TEXT NOT NULL,
    title TEXT NOT NULL,
    content TEXT NOT NULL,
    tags_json TEXT NOT NULL,
    source_harness TEXT NOT NULL,
    embedding_json TEXT,
    occurrence_count INTEGER NOT NULL DEFAULT 1,
    access_count INTEGER NOT NULL DEFAULT 0,
    last_accessed_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_memories_bucket_scope ON memories(bucket, scope);
CREATE INDEX idx_memories_updated_at ON memories(updated_at DESC);

CREATE VIRTUAL TABLE memories_fts USING fts5(
    memory_id UNINDEXED,
    title,
    content,
    tags,
    scope
);

CREATE TABLE access_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    memory_id TEXT NOT NULL,
    action TEXT NOT NULL,
    query TEXT NOT NULL DEFAULT '',
    caller TEXT NOT NULL DEFAULT '',
    accessed_at TEXT NOT NULL
);

CREATE INDEX idx_access_log_memory_id ON access_log(memory_id);
CREATE INDEX idx_access_log_accessed_at ON access_log(accessed_at DESC);

-- Seeded memories (12 rows total: 8 embedded with 8-dim vectors, 4 NULL embeddings).
INSERT INTO memories (
    id, bucket, scope, title, content, tags_json, source_harness, embedding_json,
    occurrence_count, access_count, last_accessed_at, created_at, updated_at
) VALUES
(
    'v1-001', 'team', 'backend',
    'SQLite WAL mode policy for 0ttr-hq/holt',
    '@alice confirmed that 0ttr-hq/holt runs SQLite in WAL mode with synchronous=NORMAL and busy_timeout=5000.',
    '["sqlite","wal","storage"]', 'claude-code',
    '[0.91,0.12,0.08,0.04,0.15,0.07,0.03,0.11]',
    3, 7, '2026-06-12T10:15:00Z',
    '2026-01-10T09:00:00Z', '2026-06-10T14:30:00Z'
),
(
    'v1-002', 'team', 'ops',
    'Kubernetes rollout strategy',
    'Production clusters in Kubernetes use RollingUpdate with maxUnavailable=0 and readiness probes checked by @bob.',
    '["kubernetes","deploy","ops"]', 'codex',
    '[0.10,0.92,0.14,0.05,0.08,0.21,0.06,0.09]',
    2, 4, '2026-06-11T18:20:00Z',
    '2026-01-15T11:30:00Z', '2026-05-28T16:45:00Z'
),
(
    'v1-003', 'team', 'backend',
    'Ollama embedding endpoint defaults',
    'Local hybrid search connects to Ollama using nomic-embed-text; fallback to FTS5 only when unreachable.',
    '["ollama","embeddings","search"]', 'cli',
    '[0.82,0.09,0.22,0.03,0.31,0.11,0.08,0.05]',
    1, 2, '2026-06-05T08:00:00Z',
    '2026-02-01T12:00:00Z', '2026-02-01T12:00:00Z'
),
(
    'v1-004', 'personal', 'global',
    'Preferred café notes and Unicode check',
    'Keep naïve résumé parser tests passing with UTF-8 strings like 東京 and café across all endpoints.',
    '["unicode","i18n"]', 'claude-code',
    '[0.07,0.05,0.88,0.19,0.06,0.13,0.24,0.08]',
    1, 0, NULL,
    '2026-02-10T07:45:00Z', '2026-02-14T09:10:00Z'
),
(
    'v1-005', 'team', 'frontend',
    'Design token spacing scale',
    'All dashboard panels align to a 4px spacing grid reviewed by @carol in the frontend repo.',
    '["css","design","ui"]', 'cursor',
    NULL,
    1, 1, '2026-05-01T12:00:00Z',
    '2026-02-18T15:00:00Z', '2026-04-30T11:20:00Z'
),
(
    'v1-006', 'personal', 'backend',
    'Go benchmark flags reminder',
    'Use go test -bench=. -benchmem -count=5 before comparing parser allocations.',
    '[]', 'cli',
    NULL,
    4, 9, '2026-06-14T22:00:00Z',
    '2026-03-01T10:00:00Z', '2026-06-14T21:55:00Z'
),
(
    'v1-007', 'team', 'ops',
    'Backup verification schedule',
    '@alice and @dave verify nightly SQLite snapshots from Kubernetes cron jobs every Monday morning.',
    '["backup","ops","sqlite"]', 'api',
    '[0.45,0.78,0.06,0.11,0.18,0.09,0.04,0.16]',
    2, 5, '2026-06-09T09:30:00Z',
    '2026-03-12T08:15:00Z', '2026-06-01T08:00:00Z'
),
(
    'v1-008', 'personal', 'global',
    'Keyboard shortcut cheatsheet',
    'Mapped tmux prefix to Ctrl-a and enabled vi copy mode for faster terminal navigation.',
    '["tmux","terminal"]', 'cli',
    '[0.05,0.08,0.15,0.89,0.04,0.12,0.22,0.09]',
    1, 0, NULL,
    '2026-03-20T19:00:00Z', '2026-03-20T19:00:00Z'
),
(
    'v1-009', 'team', 'frontend',
    'Accessibility focus ring standard',
    'Keyboard users rely on a 2px high-contrast focus ring on buttons, links, and dialog close controls.',
    '["a11y","frontend"]', 'codex',
    '[0.08,0.11,0.25,0.14,0.09,0.87,0.17,0.06]',
    1, 3, '2026-05-19T14:10:00Z',
    '2026-04-02T13:40:00Z', '2026-05-10T10:05:00Z'
),
(
    'v1-010', 'team', 'global',
    'Release freeze checklist',
    'Cut release branches from 0ttr-hq/holt after CI passes go vet, tests, and static binary checks.',
    '[]', 'github-bot',
    NULL,
    2, 2, '2026-06-08T16:00:00Z',
    '2026-04-15T09:00:00Z', '2026-06-08T15:50:00Z'
),
(
    'v1-011', 'personal', 'ops',
    'SSH key rotation log',
    'Rotated homelab deploy keys and removed legacy RSA keys from bastion hosts.',
    '["security","ssh"]', 'cli',
    '[0.12,0.68,0.04,0.09,0.11,0.07,0.66,0.13]',
    1, 0, NULL,
    '2026-05-03T20:30:00Z', '2026-05-03T20:30:00Z'
),
(
    'v1-012', 'personal', 'frontend',
    '日本語フォントフォールバック確認',
    'Verify Noto Sans JP renders cleanly alongside Inter for mixed Japanese and English headings.',
    '["fonts","日本語","frontend"]', 'claude-code',
    NULL,
    1, 1, '2026-06-02T11:11:00Z',
    '2026-05-21T06:25:00Z', '2026-05-21T06:25:00Z'
);

-- Matching v1 memories_fts entries (5 columns: no mentions column yet).
INSERT INTO memories_fts (memory_id, title, content, tags, scope) VALUES
('v1-001', 'SQLite WAL mode policy for 0ttr-hq/holt', '@alice confirmed that 0ttr-hq/holt runs SQLite in WAL mode with synchronous=NORMAL and busy_timeout=5000.', 'sqlite wal storage', 'backend'),
('v1-002', 'Kubernetes rollout strategy', 'Production clusters in Kubernetes use RollingUpdate with maxUnavailable=0 and readiness probes checked by @bob.', 'kubernetes deploy ops', 'ops'),
('v1-003', 'Ollama embedding endpoint defaults', 'Local hybrid search connects to Ollama using nomic-embed-text; fallback to FTS5 only when unreachable.', 'ollama embeddings search', 'backend'),
('v1-004', 'Preferred café notes and Unicode check', 'Keep naïve résumé parser tests passing with UTF-8 strings like 東京 and café across all endpoints.', 'unicode i18n', 'global'),
('v1-005', 'Design token spacing scale', 'All dashboard panels align to a 4px spacing grid reviewed by @carol in the frontend repo.', 'css design ui', 'frontend'),
('v1-006', 'Go benchmark flags reminder', 'Use go test -bench=. -benchmem -count=5 before comparing parser allocations.', '', 'backend'),
('v1-007', 'Backup verification schedule', '@alice and @dave verify nightly SQLite snapshots from Kubernetes cron jobs every Monday morning.', 'backup ops sqlite', 'ops'),
('v1-008', 'Keyboard shortcut cheatsheet', 'Mapped tmux prefix to Ctrl-a and enabled vi copy mode for faster terminal navigation.', 'tmux terminal', 'global'),
('v1-009', 'Accessibility focus ring standard', 'Keyboard users rely on a 2px high-contrast focus ring on buttons, links, and dialog close controls.', 'a11y frontend', 'frontend'),
('v1-010', 'Release freeze checklist', 'Cut release branches from 0ttr-hq/holt after CI passes go vet, tests, and static binary checks.', '', 'global'),
('v1-011', 'SSH key rotation log', 'Rotated homelab deploy keys and removed legacy RSA keys from bastion hosts.', 'security ssh', 'ops'),
('v1-012', '日本語フォントフォールバック確認', 'Verify Noto Sans JP renders cleanly alongside Inter for mixed Japanese and English headings.', 'fonts 日本語 frontend', 'frontend');

-- Historical access_log entries to verify preservation across migrations.
INSERT INTO access_log (memory_id, action, query, caller, accessed_at) VALUES
('v1-001', 'search', 'WAL mode', 'claude-code', '2026-06-10T15:00:00Z'),
('v1-001', 'get', '', 'cli', '2026-06-12T10:15:00Z'),
('v1-002', 'search', 'Kubernetes rollout', 'codex', '2026-06-11T18:20:00Z'),
('v1-006', 'get', '', 'cli', '2026-06-14T22:00:00Z'),
('v1-007', 'search', 'nightly snapshot', 'api', '2026-06-09T09:30:00Z'),
('v1-010', 'batch_get', '', 'github-bot', '2026-06-08T16:00:00Z');
