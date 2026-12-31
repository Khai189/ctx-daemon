-- Local, disposable data. Decisions are an index over .ctx/decisions and are
-- rebuilt from it; deleting this database loses only live edit claims.
CREATE TABLE IF NOT EXISTS decisions (
    worktree TEXT NOT NULL,
    id       TEXT NOT NULL,
    body     TEXT NOT NULL,
    PRIMARY KEY (worktree, id)
);

CREATE TABLE IF NOT EXISTS decision_files (
    worktree    TEXT NOT NULL,
    decision_id TEXT NOT NULL,
    path        TEXT NOT NULL,
    PRIMARY KEY (worktree, decision_id, path)
);

CREATE VIRTUAL TABLE IF NOT EXISTS decisions_fts USING fts5(
    worktree UNINDEXED, id UNINDEXED, title, rationale, rejected_alternatives
);

CREATE TABLE IF NOT EXISTS claims (
    repo       TEXT NOT NULL,
    path       TEXT NOT NULL,
    session    TEXT NOT NULL,
    author     TEXT NOT NULL,
    editor     TEXT NOT NULL,
    branch     TEXT NOT NULL,
    summary    TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    PRIMARY KEY (repo, path, session)
);
