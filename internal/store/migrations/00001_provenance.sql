-- +goose Up
-- Session git provenance: what git reported in each harvested session's
-- working directory, sampled while the session ran. One row per (harness,
-- session, working directory), one per distinct (branch, HEAD) seen there.
-- Timestamps are Unix seconds. Forward-only: no Down section (ADR-0037).
--
-- Governing: SPEC-0007 REQ "Session Git Provenance"

CREATE TABLE provenance_sessions (
    harness       TEXT    NOT NULL,
    session_id    TEXT    NOT NULL,
    adapter       TEXT    NOT NULL DEFAULT '',
    workdir       TEXT    NOT NULL,
    -- origin is the remote URL with credentials stripped; empty when the
    -- repository has no origin or the directory is not a repository.
    origin        TEXT    NOT NULL DEFAULT '',
    -- first_head is the HEAD at the directory's first sample, empty when it
    -- had none: a pair is authored only if its HEAD differs from it.
    first_head    TEXT    NOT NULL DEFAULT '',
    first_seen_at INTEGER NOT NULL,
    last_seen_at  INTEGER NOT NULL,
    PRIMARY KEY (harness, session_id, workdir)
) STRICT;

CREATE TABLE provenance_heads (
    harness       TEXT    NOT NULL,
    session_id    TEXT    NOT NULL,
    workdir       TEXT    NOT NULL,
    -- branch is empty on a detached HEAD.
    branch        TEXT    NOT NULL DEFAULT '',
    head          TEXT    NOT NULL CHECK (length(head) > 0),
    authored      INTEGER NOT NULL DEFAULT 0 CHECK (authored IN (0, 1)),
    first_seen_at INTEGER NOT NULL,
    last_seen_at  INTEGER NOT NULL,
    PRIMARY KEY (harness, session_id, workdir, branch, head),
    FOREIGN KEY (harness, session_id, workdir)
        REFERENCES provenance_sessions (harness, session_id, workdir)
        ON DELETE CASCADE
) STRICT;

CREATE INDEX provenance_sessions_last_seen ON provenance_sessions (last_seen_at);
